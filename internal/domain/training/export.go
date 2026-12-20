package training

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// finishArchiveRetryBase 归档最终写库失败时的指数退避基准间隔（单测可缩窄）。
var finishArchiveRetryBase = time.Second

// finishArchiveMaxRetries 归档最终写库失败后最多追加的重试次数（不含首次写入）。
var finishArchiveMaxRetries = 5

// failUnlessShuttingDown 仅在非服务优雅停机时将任务标为失败；
// 优雅停机取消或隧道关闭引发的中断绝不覆写 saving 状态，确保重启后断点续传。
func (s *Service) failUnlessShuttingDown(ctx context.Context, id, msg string) {
	if s.isShuttingDown() || errors.Is(ctx.Err(), context.Canceled) {
		slog.Info("服务正在优雅停机，保留训练任务归档状态待重启断点续传", "job", id)
		return
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	s.fail(dbCtx, id, msg)
}

// hasCompletedArchive 判断归档中任务是否已具备可脱离显卡独立收尾的有效成果。
// 满足以下任一条件即应豁免停机/删卡误杀与取消覆写，交由零显卡 resumeSavedArchive 收尾为 done：
// 1. finishArchive 写库重试耗尽后已记录 finished_at 标记；
// 2. 仅存云盘（save_server=0）且已落库非空 drive_path 回执；
// 3. 保存服务器（save_server=1）且音色已登记归属本任务，本地权重与配置均完整。
func (s *Service) hasCompletedArchive(ctx context.Context, j Job) bool {
	if j.Status != StatusSaving {
		return false
	}
	if s.isFinalizingArchive(j.ID) {
		return true
	}
	if strings.TrimSpace(j.FinishedAt) != "" {
		return true
	}
	if j.SaveDrive && !j.SaveServer && strings.TrimSpace(j.DrivePath) != "" {
		return true
	}
	if j.SaveServer && strings.TrimSpace(j.VoiceID) != "" && s.voices != nil {
		spec := specOf(j.Model)
		registered, err := s.registeredArchive(ctx, j, spec)
		if err == nil && registered {
			size, sizeErr := localArchiveSize(s.voices.VoiceLoraDir(j.VoiceID), spec, j.LoraBytes)
			if sizeErr == nil && size > 0 {
				return true
			}
		}
	}
	return false
}

// hasBrokenRegisteredArchive 判断数据库已登记该训练音色但服务器本地权重目录缺失或损坏（localArchiveSize <= 0 或读取失败）。
// 仅在非本地收尾期且无其他存活控制面实例持新鲜租约（避免多副本并发刚登记未写 done 时被无共享盘副本误杀）时返回 true，
// 用于与 hasCompletedArchive 对齐回收/取消 SQL 护栏，彻底根治任务永久卡死 saving 锁死节点（P1-075 / T-04）。
func (s *Service) hasBrokenRegisteredArchive(ctx context.Context, j Job) bool {
	if j.Status != StatusSaving || !j.SaveServer || strings.TrimSpace(j.VoiceID) == "" || s.voices == nil {
		return false
	}
	if s.isFinalizingArchive(j.ID) || strings.TrimSpace(j.FinishedAt) != "" {
		return false
	}
	// 核查实时租约归属与心跳新鲜度：若其他控制面实例正持新鲜租约（极可能刚完成 RegisterTrainedVoice 正待 finishArchive），保守不放行。
	var ownerID, hb string
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(owner_id,''), COALESCE(owner_heartbeat_at,'') FROM training_jobs WHERE id = ?`, j.ID).Scan(&ownerID, &hb); err != nil {
		return false
	}
	ownerID = strings.TrimSpace(ownerID)
	if ownerID != "" && ownerID != s.getInstanceID() {
		now, clockErr := s.sharedNow(ctx)
		if clockErr != nil {
			return false
		}
		if at, ok := core.ParseUTCTimestamp(hb); ok && now.Sub(at) < staleOwnerTimeout {
			return false
		}
	}
	spec := specOf(j.Model)
	registered, err := s.registeredArchive(ctx, j, spec)
	if err != nil || !registered {
		return false
	}
	size, sizeErr := localArchiveSize(s.voices.VoiceLoraDir(j.VoiceID), spec, j.LoraBytes)
	return sizeErr != nil || size <= 0
}

// save 在显卡上导出结果（含试听），按选择下载到服务器并登记音色、复制到谷歌云盘。
// 返回 keepLease=true 表示导出未确认停止且写待确认令牌失败，调用方退出时必须跳过 releaseOwnerLease 保留原令牌。
func (s *Service) save(ctx context.Context, j Job) (keepLease bool) {
	if s.isShuttingDown() || ctx.Err() != nil {
		return false
	}
	spec := specOf(j.Model)
	j.DrivePath = strings.TrimSpace(j.DrivePath)
	// 仅存云盘的任务已有成功回执时，写回最终状态无需再连接显卡。
	if j.SaveDrive && !j.SaveServer && j.DrivePath != "" {
		s.resumeSavedArchive(ctx, j, spec, j.LoraBytes)
		return
	}
	if j.VoiceID == "" {
		j.VoiceID = "voice-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		if err := s.updateSaving(ctx, j.ID, "voice_id = ?", j.VoiceID); err != nil {
			if errors.Is(err, ErrConflict) {
				return
			}
			s.failUnlessShuttingDown(ctx, j.ID, "保存训练音色编号失败："+err.Error())
			return
		}
	}
	var registered bool
	if j.SaveServer {
		var err error
		registered, err = s.registeredArchive(ctx, j, spec)
		if err != nil {
			s.failUnlessShuttingDown(ctx, j.ID, "核对训练音色失败："+err.Error())
			return
		}
		if registered {
			size, err := localArchiveSize(s.voices.VoiceLoraDir(j.VoiceID), spec, j.LoraBytes)
			if err != nil {
				s.failUnlessShuttingDown(ctx, j.ID, "读取已登记训练结果失败："+err.Error())
				return
			}
			if size > 0 {
				s.resumeSavedArchive(ctx, j, spec, size)
				return
			}
		}
	}
	if s.isShuttingDown() || ctx.Err() != nil {
		return
	}
	if j.SaveServer {
		if s.voices == nil {
			s.failUnlessShuttingDown(ctx, j.ID, "服务器未配置音色存放目录")
			return
		}
		vdir := s.voices.VoiceLoraDir(j.VoiceID)
		if vdir == "" {
			s.failUnlessShuttingDown(ctx, j.ID, "服务器未配置音色存放目录")
			return
		}
		// 导出前先核查控制面目标卷至少满足安全预留阈值，避免在无可用空间时白耗显卡导出时间。
		if err := s.checkDiskSpace(filepath.Dir(vdir), 0); err != nil {
			s.failUnlessShuttingDown(ctx, j.ID, "导出前磁盘校验失败："+err.Error())
			return
		}
	}
	args := map[string]any{"voice_id": j.VoiceID, "port": s.modelPort(ctx, j.NodeID, spec)}
	if j.SaveDrive && j.DrivePath == "" && !registered {
		idTail := j.ID
		if len(idTail) > 4 {
			idTail = idTail[len(idTail)-4:]
		}
		driveName := j.Name + "-" + time.Now().In(time.FixedZone("CST", 8*3600)).Format("20060102-1504")
		if idTail != "" {
			driveName += "-" + idTail
		}
		args["drive_dir"] = driveName
		args["drive_dataset"] = j.DriveDataset
	}
	if leaseErr := s.renewLease(ctx, j.ID, StatusSaving); leaseErr != nil {
		return
	}
	exportCtx := ctx
	if !j.SaveServer && j.VoiceID != "" {
		// 仅存云盘场景下预分配音色编号仅供试听合成，导出脚本退出后立即清理远端私有音色缓存目录。
		exportCtx = withCleanupVoiceCache(ctx, j.VoiceID)
	}
	out, err := s.runScript(exportCtx, j.NodeID, "export", j.ID, spec, args, 40*time.Minute)
	if err != nil {
		// 节点已删除或已确认停机时远端不可能再停止确认，直接结束，不进入待确认停止态继续占用。
		if errors.Is(err, errStageStopUnconfirmed) && ctx.Err() == nil && !s.isShuttingDown() {
			if missing, stopped, stateErr := s.nodeReclaimState(ctx, j.NodeID); stateErr == nil && (missing || stopped) {
				s.failUnlessShuttingDown(ctx, j.ID, "节点已确认停机或已删除，导出训练结果中断："+err.Error())
				return
			}
		}
		if errors.Is(err, errStageStopUnconfirmed) {
			if lease, hasLease := leaseFrom(ctx); hasLease && lease.token != "" {
				dbCtx, cancelDB := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				var markErr error
				if s.isShuttingDown() || errors.Is(ctx.Err(), context.Canceled) {
					markErr = s.updateSaving(dbCtx, j.ID,
						"owner_id = '', owner_heartbeat_at = '', owner_token = ?",
						pendingExportResumePrefix+lease.token)
				} else {
					markErr = s.updateSaving(dbCtx, j.ID,
						"error = ?, message = ?, owner_id = '', owner_heartbeat_at = '', owner_token = ?",
						"导出训练结果失败："+core.RedactSecrets(err.Error()), "导出阶段连接中断，正在确认远端进程停止", pendingExportFailPrefix+lease.token)
				}
				cancelDB()
				if markErr != nil && !errors.Is(markErr, ErrConflict) {
					slog.Error("导出阶段未确认停止且写入待确认令牌失败，保留原租约令牌禁止释放为 released", "job", j.ID, "error", markErr)
					return true
				}
				slog.Warn("导出阶段失败且未确认远端进程停止，保留节点占用待巡检回收", "job", j.ID, "error", core.RedactSecrets(err.Error()))
				return false
			}
		}
		s.failUnlessShuttingDown(ctx, j.ID, "导出训练结果失败："+err.Error())
		return
	}
	if s.isShuttingDown() || ctx.Err() != nil {
		return
	}
	if leaseErr := s.renewLease(ctx, j.ID, StatusSaving); leaseErr != nil {
		return
	}
	var loraBytes int64
	if files, ok := out["files"].(map[string]any); ok {
		if w, ok := files[spec.WeightFile].(map[string]any); ok {
			sz, _ := w["size"].(float64)
			loraBytes = int64(sz)
		}
	}
	var notes []string
	drivePath := j.DrivePath
	if j.SaveDrive && drivePath == "" {
		path, _ := out["drive_path"].(string)
		problem, _ := out["drive_error"].(string)
		var warning string
		switch {
		case registered:
			warning = "重启前的云盘保存结果未能确认，请到云盘核对"
		case strings.TrimSpace(problem) != "":
			warning = "云盘保存失败：" + sanitizeTrainingPublicText(problem, 200)
		case strings.TrimSpace(path) == "":
			warning = "未确认谷歌云盘保存位置，请到云盘核对"
		default:
			drivePath = strings.TrimSpace(path)
			// 云盘复制先于服务器下载完成。及时记录回执，后续下载中断也能找到已保存的副本。
			if err := s.updateSaving(ctx, j.ID, "drive_path = ?, lora_bytes = ?, sample_available = ?", drivePath, loraBytes, false); err != nil {
				if errors.Is(err, ErrConflict) {
					return
				}
				s.failUnlessShuttingDown(ctx, j.ID, "记录云盘保存位置失败："+err.Error()+"，请到云盘核对："+drivePath)
				return
			}
			j.LoraBytes = loraBytes
		}
		if warning != "" {
			if !j.SaveServer {
				s.failUnlessShuttingDown(ctx, j.ID, warning+"。请先核对云盘和显卡上的训练结果，暂勿删除任务或释放显卡。")
				return
			}
			notes = append(notes, warning)
		}
	}
	if s.isShuttingDown() || ctx.Err() != nil {
		return
	}
	_, sampleErr := s.publishTrainingSample(ctx, j, out)
	hasSample := sampleErr == nil
	if sampleErr != nil {
		if s.isShuttingDown() || ctx.Err() != nil {
			return
		}
		notes = append(notes, sampleErr.Error())
	}
	// 试听若已落盘替换，即使恰逢优雅停机也需用独立短超时把可用标记写回库，防续传永久丢失试听。
	sampleDBCtx := ctx
	var cancelSampleDB context.CancelFunc
	if sampleErr == nil {
		sampleDBCtx, cancelSampleDB = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	}
	sampleUpdateErr := s.updateSaving(sampleDBCtx, j.ID, "sample_available = ?", sampleErr == nil)
	if cancelSampleDB != nil {
		cancelSampleDB()
	}
	if s.isShuttingDown() || ctx.Err() != nil {
		return
	}
	if sampleUpdateErr != nil {
		if errors.Is(sampleUpdateErr, ErrConflict) {
			return
		}
		// 仅存云盘且已落库云盘回执时，试听仅为可选附件，绝不因写试听标记失败将已成功的云盘归档标红失败。
		if j.SaveDrive && !j.SaveServer && drivePath != "" {
			slog.Warn("记录仅存云盘任务试听状态失败，保留云盘成果继续收尾", "job", j.ID, "error", sampleUpdateErr)
			notes = append(notes, "记录训练试听状态失败")
		} else {
			s.failUnlessShuttingDown(ctx, j.ID, "记录训练试听状态失败："+sampleUpdateErr.Error())
			return
		}
	}
	if j.SaveServer {
		vdir := s.voices.VoiceLoraDir(j.VoiceID)
		if vdir == "" {
			s.failUnlessShuttingDown(ctx, j.ID, "服务器未配置音色存放目录")
			return
		}
		if err := os.MkdirAll(filepath.Dir(vdir), 0o700); err != nil {
			s.failUnlessShuttingDown(ctx, j.ID, "创建归档父目录失败："+err.Error())
			return
		}
		stage, err := os.MkdirTemp(filepath.Dir(vdir), ".nexus-archive-")
		if err != nil {
			s.failUnlessShuttingDown(ctx, j.ID, "创建归档暂存目录失败："+err.Error())
			return
		}
		cleanupStage := func() { _ = os.RemoveAll(stage) }
		defer cleanupStage()
		if err := s.downloadLora(ctx, j, out, stage); err != nil {
			// 先删除暂存目录再落盘失败状态，保证外部观测到 failed 时无临时目录残留。
			cleanupStage()
			s.failUnlessShuttingDown(ctx, j.ID, "下载训练结果到服务器失败："+err.Error())
			return
		}
		if s.isShuttingDown() || ctx.Err() != nil {
			return
		}
		// 下载可能持续数十分钟，其他请求可能在这段时间内登记了同名音色。
		registered, err = s.registeredArchive(ctx, j, spec)
		if err != nil {
			cleanupStage()
			s.failUnlessShuttingDown(ctx, j.ID, "核对训练音色失败："+err.Error())
			return
		}
		if !registered && j.LoraBytes != loraBytes {
			// 只有未随云盘回执记录的大小才需要另行保存。
			if err := s.updateSaving(ctx, j.ID, "lora_bytes = ?", loraBytes); err != nil {
				cleanupStage()
				if errors.Is(err, ErrConflict) {
					return
				}
				s.failUnlessShuttingDown(ctx, j.ID, "保存训练归档信息失败："+err.Error())
				return
			}
		}
		if leaseErr := s.renewLease(ctx, j.ID, StatusSaving); leaseErr != nil {
			return
		}
		// 权重已完整下载到本机并即将原子发布登记，后续不再依赖显卡；置本地收尾护栏防止同机停机巡检或取消拆裂状态。
		s.setFinalizingArchive(j.ID, true)
		defer s.setFinalizingArchive(j.ID, false)
		newDirectory, err := publishArchive(stage, vdir, registered)
		if err != nil {
			cleanupStage()
			s.failUnlessShuttingDown(ctx, j.ID, "发布训练权重失败："+err.Error())
			return
		}
		if !registered {
			// 目录已发布，此时取消必须完成登记或清理本轮新目录，且不可删除接管者已登记的数据。
			finish, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer done()
			if leaseErr := s.renewLease(finish, j.ID, StatusSaving); leaseErr != nil {
				if newDirectory != nil {
					cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					if !errors.Is(leaseErr, ErrConflict) || s.shouldDiscardAfterLeaseConflict(cleanCtx, j.ID) {
						_ = s.discardUnregisteredArchive(cleanCtx, j, vdir, newDirectory)
					}
					cleanCancel()
				}
				return
			}
			var sampleBytes []byte
			if hasSample {
				if b, readErr := readRegularFileNoFollow(filepath.Join(s.jobDir(j.ID), "sample.wav"), maxSampleBytes); readErr == nil {
					sampleBytes = b
				}
			}
			if _, err := s.voices.RegisterTrainedVoice(finish, j.VoiceID, j.Name, spec.Label+" 训练任务 "+j.ID, spec.ID, sampleBytes); err != nil {
				if newDirectory != nil {
					// 使用独立短超时上下文而非已可能耗尽的 finish，确保停机取消或登记超时后可靠清理 4~8 GiB 未登记目录。
					cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
					leaseErr := s.renewLease(cleanCtx, j.ID, StatusSaving)
					if leaseErr == nil || !errors.Is(leaseErr, ErrConflict) || s.shouldDiscardAfterLeaseConflict(cleanCtx, j.ID) {
						err = errors.Join(err, s.discardUnregisteredArchive(cleanCtx, j, vdir, newDirectory))
					}
					cleanCancel()
					if errors.Is(leaseErr, ErrConflict) {
						cleanupStage()
						return
					}
				}
				cleanupStage()
				s.failUnlessShuttingDown(ctx, j.ID, "登记音色失败："+err.Error())
				return
			}
		}
	}
	if finishErr := s.finishArchive(ctx, j, spec, drivePath, loraBytes, notes); errors.Is(finishErr, ErrConflict) && j.SaveServer && strings.TrimSpace(j.VoiceID) != "" {
		checkCtx, checkCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		latest, readErr := s.Get(checkCtx, j.ID)
		checkCancel()
		if readErr == nil && (latest.Status == StatusFailed || latest.Status == StatusCancelled) {
			slog.Warn("音色已登记入库但训练任务被并发终结，存在音色与任务状态分裂风险，请核对音色库与任务记录",
				"job", j.ID, "voice_id", j.VoiceID, "status", latest.Status, "drive_path", drivePath)
		}
	}
	return false
}

// shouldDiscardAfterLeaseConflict 在 publishArchive 后 renewLease 报租约冲突时复查任务最新状态：
// 仅当任务已进入 failed/cancelled 终态（或记录已删除）而非被他实例接管继续 saving/done 时，才清理本次未登记的新目录。
func (s *Service) shouldDiscardAfterLeaseConflict(ctx context.Context, id string) bool {
	latest, err := s.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return true
	}
	if err != nil {
		return false
	}
	return latest.Status == StatusFailed || latest.Status == StatusCancelled
}

func (s *Service) resumeSavedArchive(ctx context.Context, j Job, spec ModelSpec, size int64) {
	var notes []string
	if !s.hasSavedSample(j) {
		notes = append(notes, "该任务的本地试听不可用")
	}
	if j.SaveDrive && j.DrivePath == "" {
		notes = append(notes, "重启前的云盘保存结果未能确认，请到云盘核对")
	}
	_ = s.finishArchive(ctx, j, spec, j.DrivePath, size, notes)
}

// finishArchive 写回归档完成状态并清空租约：遇写库错误时执行可中断的指数退避重试，
// 归档已完成时不再依赖显卡。收尾失败保留凭据，供下一轮巡检仅重试写回结果。
func (s *Service) finishArchive(ctx context.Context, j Job, spec ModelSpec, drivePath string, loraBytes int64, notes []string) error {
	voiceID := ""
	msg := "已完成"
	if j.SaveServer {
		voiceID = j.VoiceID
		msg = "已完成，可在 " + spec.Label + " 里选择音色「" + j.Name + "」"
	}
	if drivePath != "" {
		msg += "；已存到谷歌云盘：" + drivePath
	}
	if len(notes) > 0 {
		msg += "（" + strings.Join(notes, "；") + "）"
	}

	maxRetries := finishArchiveMaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}
	baseDelay := finishArchiveRetryBase
	if baseDelay <= 0 {
		baseDelay = time.Second
	}

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if s.isShuttingDown() || ctx.Err() != nil {
			slog.Info("服务正在优雅停机，保留训练任务 saving 状态待重启完成收尾", "job", j.ID)
			return context.Canceled
		}
		if attempt > 0 {
			backoff := baseDelay << (attempt - 1)
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				slog.Info("服务正在优雅停机，保留训练任务 saving 状态待重启完成收尾", "job", j.ID)
				return context.Canceled
			case <-s.stop:
				timer.Stop()
				slog.Info("服务正在优雅停机，保留训练任务 saving 状态待重启完成收尾", "job", j.ID)
				return context.Canceled
			case <-timer.C:
			}
		}
		writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := s.updateSaving(writeCtx, j.ID,
			"status = ?, error = '', message = ?, voice_id = ?, drive_path = ?, lora_bytes = ?, finished_at = ?, owner_id = '', owner_heartbeat_at = '', owner_token = ''",
			StatusDone, msg, voiceID, drivePath, loraBytes, s.sharedNowISO(writeCtx),
		)
		cancel()
		if err == nil || errors.Is(err, ErrConflict) {
			return err
		}
		lastErr = err
		slog.Warn("记录训练归档完成状态失败，准备退避重试", "job", j.ID, "attempt", attempt+1, "error", err)
	}

	// 最终登记结果已可独立恢复。用 finished_at 标记无需显卡的收尾任务，不误判为失败；落库错误须脱敏屏蔽底层 SQL。
	pendingCtx, cancelPending := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelPending()
	safeLastErr := sanitizeTrainingPersistedError(lastErr)
	if err := s.updateSaving(pendingCtx, j.ID, "message=?, error=?, drive_path=?, lora_bytes=?, finished_at=?",
		"归档已保存，等待重试写入完成状态", safeLastErr, drivePath, loraBytes, s.sharedNowISO(pendingCtx)); err != nil {
		return errors.Join(lastErr, err)
	}
	return lastErr
}

func (s *Service) downloadLora(ctx context.Context, j Job, out map[string]any, tmp string) error {
	files, _ := out["files"].(map[string]any)
	spec := specOf(j.Model)
	// 只传输当前模型声明的权重和配置。额外文件既不创建也不下载。
	names := []string{spec.WeightFile, spec.ConfigFile}
	var totalNeed uint64
	for i, name := range names {
		meta, _ := files[name].(map[string]any)
		size, _ := meta["size"].(float64)
		var maxBytes int64 = 8 << 30
		if i == 1 {
			maxBytes = 4 << 20
		} else if j.Model != "qwen3tts" {
			maxBytes = 1 << 30
		}
		if size <= 0 || size > float64(maxBytes) || float64(int64(size)) != size {
			return fmt.Errorf("%s 缺失或大小超出允许范围", name)
		}
		totalNeed += uint64(int64(size))
	}
	if err := s.checkDiskSpace(tmp, totalNeed); err != nil {
		return err
	}
	dctx, cancel := context.WithTimeout(ctx, 90*time.Minute)
	defer cancel()
	for _, name := range names {
		f, err := os.Create(filepath.Join(tmp, name))
		if err != nil {
			return err
		}
		meta, _ := files[name].(map[string]any)
		declared, _ := meta["size"].(float64)
		err = s.downloadArchiveFile(dctx, j, name, meta, &limitedWriter{w: f, n: int64(declared)})
		err = errors.Join(err, f.Close())
		if err != nil {
			return err
		}
		if meta != nil {
			want, _ := meta["size"].(float64)
			st, _ := os.Stat(filepath.Join(tmp, name))
			if st == nil || int64(want) != st.Size() {
				return fmt.Errorf("%s 大小不一致，传输不完整", name)
			}
		}
	}
	if size, err := localArchiveSize(tmp, specOf(j.Model), 0); err != nil {
		return err
	} else if size == 0 {
		return errors.New("导出结果缺少训练权重或配置")
	}
	return nil
}

// SegmentAudio 取回某一句切好的录音（供页面试听核对文字）。
func (s *Service) SegmentAudio(ctx context.Context, id string, idx int) ([]byte, error) {
	j, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if j.Status != StatusReview || idx < 0 || idx > 5000 {
		return nil, fmt.Errorf("%w: 当前阶段不能试听切片", ErrConflict)
	}
	var buf bytes.Buffer
	dctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s.nodes.DownloadFromNode(dctx, j.NodeID, fmt.Sprintf("%s/clips/%04d.wav", remoteJobDir(id), idx), &limitedWriter{w: &buf, n: 2 << 20}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Sample 返回训练完成后的试听录音（使用防符号链接、防管道阻塞限长读取）。
func (s *Service) Sample(ctx context.Context, id string) ([]byte, error) {
	job, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !job.HasSample {
		return nil, ErrNotFound
	}
	b, err := readRegularFileNoFollow(filepath.Join(s.jobDir(id), "sample.wav"), maxSampleBytes)
	if err != nil || len(b) == 0 {
		return nil, ErrNotFound
	}
	return b, nil
}

// LoraFile 返回训练结果文件路径（供下载）。
func (s *Service) LoraFile(ctx context.Context, id string) (string, string, error) {
	archive, err := s.openWeightDownload(ctx, id)
	if err != nil {
		return "", "", err
	}
	return archive.file.Name(), archive.name, archive.file.Close()
}

type limitedWriter struct {
	w io.Writer
	n int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > l.n {
		return 0, errors.New("文件过大")
	}
	l.n -= int64(len(p))
	return l.w.Write(p)
}
