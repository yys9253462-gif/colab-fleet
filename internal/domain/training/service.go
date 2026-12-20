package training

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	remoteRoot                = "/content/nexus_train"
	minSourceSec              = 60
	maxSourceSec              = 15 * 60
	maxSourceBytes            = 45 << 20 // 15 分钟 24kHz 单声道 16 位约 43 MB
	resultMark                = "__NEXUS_TRAIN__"
	pendingExportFailPrefix   = "pending-export-fail:"
	pendingExportResumePrefix = "pending-export-resume:"
)

var (
	jobIDRe = regexp.MustCompile(`^train-[a-f0-9]{12}$`)

	// pollInterval 训练状态巡检间隔（单测可安全缩窄）。
	pollInterval = 20 * time.Second

	// ownerHeartbeatInterval 多控制面归属租约续约间隔（单测可安全缩窄）。
	ownerHeartbeatInterval = 30 * time.Second
	// staleOwnerTimeout 多控制面任务心跳超时判定阈值（单测可安全缩窄）。
	staleOwnerTimeout = 3 * time.Minute
	// ownerRecoveryInterval 多控制面失联任务后台巡检间隔（单测可安全缩窄）。
	ownerRecoveryInterval = time.Minute
)

func specOf(model string) ModelSpec {
	if m, ok := Models[model]; ok {
		return m
	}
	return Models["voxcpm2"]
}

// prepEntry 记录进行中录音整理任务的取消控制句柄，用于区分用户主动取消与服务优雅停机。
type prepEntry struct {
	mu            sync.Mutex
	cancel        context.CancelFunc
	userCancelled bool
	cancelling    bool
}

// markCancelIntent 在下发远端取消前先置本地取消意向，阻断后台整理协程抢先误标 failed。
func (e *prepEntry) markCancelIntent() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.userCancelled = true
	e.cancelling = true
	e.mu.Unlock()
}

func (e *prepEntry) isCancelInProgress() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cancelling
}

func (e *prepEntry) markUserCancelled() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.userCancelled = true
	e.cancelling = false
	cancel := e.cancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *prepEntry) isUserCancelled() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.userCancelled
}

// Service 训练任务服务。
type Service struct {
	store   *db.Store
	nodes   NodeOps
	drive   DriveMounter
	voices  VoiceRegistry
	dataDir string
	mode    core.RuntimeMode

	mu               sync.Mutex
	instanceID       string
	clusterOwnership bool
	recoveryStarted  bool
	watching         map[string]string
	watchStops       map[string]watchStop
	launching        map[string]bool
	launchStops      map[string]watchStop
	finalizing       map[string]bool
	prep             map[string]*prepEntry
	prepCancelling   map[string]int
	bg               sync.WaitGroup
	stop             chan struct{}
	stopOnce         sync.Once
	baseCtx          context.Context
	baseCancel       context.CancelFunc
	nowFn            func(context.Context) (time.Time, error)
	diskFreeBytesFn  func(string) (uint64, error)
	diskReserveBytes uint64
}

func NewService(store *db.Store, nodes NodeOps, drive DriveMounter, voices VoiceRegistry, dataDir string, mode core.RuntimeMode) *Service {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	clusterMode := store != nil && store.Dialect == db.DialectPostgres
	s := &Service{
		store:            store,
		drive:            drive,
		voices:           voices,
		dataDir:          filepath.Join(dataDir, "training"),
		mode:             mode,
		instanceID:       "train-ctrl-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		clusterOwnership: clusterMode,
		watching:         map[string]string{},
		watchStops:       map[string]watchStop{},
		launching:        map[string]bool{},
		launchStops:      map[string]watchStop{},
		finalizing:       map[string]bool{},
		prep:             map[string]*prepEntry{},
		prepCancelling:   map[string]int{},
		stop:             make(chan struct{}),
		baseCtx:          baseCtx,
		baseCancel:       baseCancel,
	}
	s.nodes = liveTrainingNodes{service: s, remote: nodes}
	return s
}

func (s *Service) isPrepCancelInProgress(id string) bool {
	s.mu.Lock()
	entry := s.prep[id]
	cancelling := s.prepCancelling[id] > 0
	s.mu.Unlock()
	return cancelling || entry.isCancelInProgress()
}

func (s *Service) isFinalizingArchive(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finalizing[id]
}

func (s *Service) setFinalizingArchive(id string, active bool) {
	s.mu.Lock()
	if active {
		s.finalizing[id] = true
	} else {
		delete(s.finalizing, id)
	}
	s.mu.Unlock()
}

// SetInstanceID 设置当前控制面实例唯一标识，用于多副本集群下区分训练任务归属。
func (s *Service) SetInstanceID(instanceID string) {
	clean := strings.TrimSpace(instanceID)
	if clean == "" {
		return
	}
	s.mu.Lock()
	s.instanceID = clean
	s.mu.Unlock()
}

// SetClusterOwnership 显式开启或关闭多控制面实例归属保护（PostgreSQL 默认自动开启，SQLite 单机默认关闭）。
func (s *Service) SetClusterOwnership(enabled bool) {
	s.mu.Lock()
	s.clusterOwnership = enabled
	s.mu.Unlock()
}

func (s *Service) getInstanceID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.instanceID
}

func (s *Service) isClusterOwnership() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clusterOwnership
}

// ShutdownContext 返回随服务优雅停机取消的根上下文，供训练协程与外层协同监听。
func (s *Service) ShutdownContext() context.Context {
	return s.baseCtx
}

func (s *Service) isShuttingDown() bool {
	select {
	case <-s.stop:
		return true
	default:
		return s.baseCtx.Err() != nil
	}
}

// HasActiveTrainingOnNode 查询指定节点当前是否存在活跃训练任务（准备中/训练中/归档中）。
// 供显卡池停机、节点重置、自动部署选卡与智能体认领等跨模块互斥护栏统一调用。
func (s *Service) HasActiveTrainingOnNode(ctx context.Context, nodeID string) (bool, error) {
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" || s.store == nil || s.store.SQL == nil {
		return false, nil
	}
	var cnt int
	err := s.store.SQL.QueryRowContext(
		ctx,
		`SELECT COUNT(1) FROM training_jobs WHERE node_id = ? AND status IN (?, ?, ?) AND finished_at = ''`,
		cleanID, StatusPreparing, StatusTraining, StatusSaving,
	).Scan(&cnt)
	if err != nil {
		return false, err
	}
	return cnt > 0, nil
}

func (s *Service) jobDir(id string) string { return filepath.Join(s.dataDir, id) }
func remoteJobDir(id string) string        { return remoteRoot + "/" + id }

// Start 服务启动后先清理崩溃残留孤儿暂存文件，再恢复监控未结束的任务，并在多控制面模式下启动失联任务巡检。
func (s *Service) Start(ctx context.Context) {
	if s.isShuttingDown() {
		return
	}
	s.cleanupOrphanArtifacts(ctx)
	s.RecoverStaleJobs(ctx)
	s.mu.Lock()
	if s.recoveryStarted || s.isShuttingDown() {
		s.mu.Unlock()
		return
	}
	s.recoveryStarted = true
	s.bg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.bg.Done()
		interval := ownerRecoveryInterval
		if interval <= 0 {
			interval = time.Minute
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.baseCtx.Done():
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.RecoverStaleJobs(s.baseCtx)
			}
		}
	}()
}

// orphanArtifactGrace 内修改过的暂存文件视为可能在用：另一副本可能刚写入 source.wav 还未登记任务。
const orphanArtifactGrace = 10 * time.Minute

// recentlyModified 判断条目修改时间是否仍在宽限期内；读取失败时按在用处理。
func recentlyModified(info os.FileInfo, err error) bool {
	return err != nil || time.Since(info.ModTime()) < orphanArtifactGrace
}

// cleanupOrphanArtifacts 在服务启动时清理未被活跃归档引用的孤儿暂存目录、试听残片及非准备任务的遗留原录音。
func (s *Service) cleanupOrphanArtifacts(ctx context.Context) {
	if s.isShuttingDown() || s.store == nil || s.store.SQL == nil {
		return
	}
	now, clockErr := s.sharedNow(ctx)
	if clockErr != nil {
		now = time.Now().UTC()
	}
	activeSaving := map[string]bool{}
	activePreparing := map[string]bool{}
	anyActiveOtherSaving := false
	clusterMode := s.isClusterOwnership()

	rows, err := s.store.Reader().QueryContext(ctx,
		`SELECT id, status, COALESCE(owner_id, ''), COALESCE(owner_heartbeat_at, '') FROM training_jobs WHERE status IN (?, ?) AND finished_at = ''`,
		StatusPreparing, StatusSaving,
	)
	if err != nil {
		// 清单不完整就无法区分孤儿与在用文件，整体跳过本次清理。
		slog.Warn("启动清理读取训练任务清单失败，跳过本次清理", "error", err)
		return
	}
	inventoryErr := func() error {
		defer rows.Close()
		for rows.Next() {
			var id, st, ownerID, hb string
			if scanErr := rows.Scan(&id, &st, &ownerID, &hb); scanErr != nil {
				return scanErr
			}
			if st == StatusPreparing {
				activePreparing[id] = true
				continue
			}
			s.mu.Lock()
			localWatch := s.watching[id] != ""
			s.mu.Unlock()
			freshCluster := false
			if clusterMode && ownerID != "" {
				if at, ok := core.ParseUTCTimestamp(hb); ok && now.Sub(at) < staleOwnerTimeout {
					freshCluster = true
				}
			}
			if localWatch || freshCluster {
				activeSaving[id] = true
				if freshCluster {
					anyActiveOtherSaving = true
				}
			}
		}
		return rows.Err()
	}()
	if inventoryErr != nil {
		slog.Warn("启动清理遍历训练任务清单失败，跳过本次清理", "error", inventoryErr)
		return
	}

	if s.voices != nil {
		if probe := s.voices.VoiceLoraDir("voice-000000000000"); probe != "" {
			loraRoot := filepath.Dir(probe)
			if entries, readErr := os.ReadDir(loraRoot); readErr == nil {
				for _, ent := range entries {
					name := ent.Name()
					if !strings.HasPrefix(name, ".nexus-archive-") || ent.Type()&os.ModeSymlink != 0 {
						continue
					}
					if anyActiveOtherSaving && !strings.HasSuffix(name, "-previous") {
						continue
					}
					if recentlyModified(ent.Info()) {
						continue
					}
					target := filepath.Join(loraRoot, name)
					if rmErr := os.RemoveAll(target); rmErr != nil {
						slog.Warn("启动清理孤儿归档暂存目录失败", "path", target, "error", rmErr)
					}
				}
			}
		}
	}

	if entries, readErr := os.ReadDir(s.dataDir); readErr == nil {
		for _, ent := range entries {
			if !ent.IsDir() || ent.Type()&os.ModeSymlink != 0 {
				continue
			}
			jobID := ent.Name()
			if !jobIDRe.MatchString(jobID) {
				continue
			}
			jobPath := filepath.Join(s.dataDir, jobID)
			if !activeSaving[jobID] {
				if files, fErr := os.ReadDir(jobPath); fErr == nil {
					for _, f := range files {
						fname := f.Name()
						if f.Type()&os.ModeSymlink != 0 {
							continue
						}
						if strings.HasPrefix(fname, ".sample-") && strings.HasSuffix(fname, ".part") && !recentlyModified(f.Info()) {
							partPath := filepath.Join(jobPath, fname)
							if rmErr := os.Remove(partPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
								slog.Warn("启动清理孤儿试听临时文件失败", "path", partPath, "error", rmErr)
							}
						}
					}
				}
			}
			if !activePreparing[jobID] {
				srcPath := filepath.Join(jobPath, "source.wav")
				if info, lErr := os.Lstat(srcPath); lErr == nil && info.Mode().IsRegular() && !recentlyModified(info, nil) {
					if rmErr := os.Remove(srcPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
						slog.Warn("启动清理遗留本地原录音失败", "path", srcPath, "error", rmErr)
					}
				}
			}
		}
	}
}

// RecoverStaleJobs 按实例归属与心跳状态安全恢复本机或失联实例遗留的未结束任务，
// 绝不误杀其他存活控制面副本正在执行的 preparing 任务，也绝不重复拉起同一任务的归档监控。
func (s *Service) RecoverStaleJobs(ctx context.Context) {
	if s.isShuttingDown() {
		return
	}
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil || mode != core.ModeLive {
		return
	}
	rows, err := s.store.SQL.QueryContext(ctx, `SELECT j.id, j.status, COALESCE(j.owner_id, ''), COALESCE(j.owner_heartbeat_at, ''), j.owner_token, j.updated_at, j.node_id, j.model,
 COALESCE(j.error, ''), COALESCE(j.voice_id, ''), j.save_server, j.save_drive, COALESCE(j.drive_path, ''), COALESCE(j.finished_at, ''), j.lora_bytes, COALESCE(j.name, ''),
 n.id IS NULL, COALESCE(n.status='stopped' AND n.verified_stopped=1,FALSE)
 FROM training_jobs j LEFT JOIN pool_nodes n ON n.id = j.node_id
 WHERE j.status IN (?, ?, ?) AND (n.id IS NULL OR n.mode = ?)`, StatusPreparing, StatusTraining, StatusSaving, mode)
	if err != nil {
		slog.Warn("查询待恢复训练任务失败", "error", err)
		return
	}
	type pend struct {
		id, status, ownerID, heartbeat, token, updated, nodeID, model, errText, voiceID string
		drivePath, finishedAt, name                                                     string
		loraBytes                                                                       int64
		saveServer, saveDrive, missing, stopped                                         bool
	}
	var list []pend
	for rows.Next() {
		var p pend
		var ss, sd int
		if rows.Scan(&p.id, &p.status, &p.ownerID, &p.heartbeat, &p.token, &p.updated, &p.nodeID, &p.model, &p.errText, &p.voiceID, &ss, &sd, &p.drivePath, &p.finishedAt, &p.loraBytes, &p.name, &p.missing, &p.stopped) == nil {
			p.saveServer = ss == 1
			p.saveDrive = sd == 1
			list = append(list, p)
		}
	}
	_ = rows.Close()

	myID := s.getInstanceID()
	clusterMode := s.isClusterOwnership()
	now, clockErr := s.sharedNow(ctx)
	if clockErr != nil {
		slog.Warn("读取训练恢复基准时钟失败", "error", clockErr)
		return
	}
	nowISO := now.Format(time.RFC3339Nano)

	for _, p := range list {
		if s.isShuttingDown() {
			return
		}
		s.mu.Lock()
		prepEntryRef := s.prep[p.id]
		localPrep := prepEntryRef != nil
		localPrepCancel := s.prepCancelling[p.id] > 0
		localWatch := s.watching[p.id] != "" || s.launching[p.id]
		s.mu.Unlock()
		jobSnapshot := Job{
			ID:         p.id,
			Status:     p.status,
			Model:      p.model,
			Name:       p.name,
			VoiceID:    p.voiceID,
			SaveServer: p.saveServer,
			SaveDrive:  p.saveDrive,
			DrivePath:  p.drivePath,
			FinishedAt: p.finishedAt,
			LoraBytes:  p.loraBytes,
		}
		archiveReady := p.status == StatusSaving && s.hasCompletedArchive(ctx, jobSnapshot)
		allowBrokenVoice := p.status == StatusSaving && !archiveReady && s.hasBrokenRegisteredArchive(ctx, jobSnapshot)
		// 节点已删除或已确认停机时，本地启动或监控协程可能卡在半开连接或失联退避睡眠里：
		// 按当前租约原子收回为失败并立即打断本地启动/监控协程，不再因本地在跑而跳过；
		// 但已完成有效归档、仅待零显卡写库收尾的 saving 任务必须豁免，防止误杀已存成果。
		if p.status != StatusPreparing && localWatch && (p.missing || p.stopped) && !archiveReady {
			if changed, err := s.reclaimStoppedNodeJobWithBrokenVoice(ctx, p.id, p.status, p.nodeID, p.ownerID, p.token, "", p.missing, p.stopped, allowBrokenVoice, nowISO); err != nil {
				slog.Warn("回收停机节点上的训练任务失败", "job", p.id, "error", err)
			} else if changed {
				s.interruptWatch(p.id)
				slog.Warn("节点已确认停机或已删除，已回收本地执行中的训练任务", "job", p.id, "status", p.status)
			}
			continue
		}
		// 节点已删除或已确认停机时不再被本地挂起的 prepEntry 挡住，允许巡检立即收回破除 25 分钟僵尸态；
		// 本机正在主动取消的 preparing 任务（即使 s.prep 已退出清除）同样跳过，避免巡检抢占误标重启失败。
		if (p.status == StatusPreparing && (localPrep || localPrepCancel) && !p.missing && !p.stopped) || (p.status != StatusPreparing && localWatch) {
			continue
		}

		// 旧版本尚未写入归属标识。给准备、启动和长归档留出正常执行时间；
		// 主动释放租约有明确标记，不需要等待兼容窗口。
		legacyPrep := p.status == StatusPreparing && (p.token == "" || p.token == "released")
		if legacyPrep && !p.missing && !p.stopped || clusterMode && p.status != StatusPreparing && p.ownerID == "" && p.token == "" {
			grace := 40 * time.Minute
			if p.status == StatusSaving {
				grace = 3 * time.Hour
			}
			if at, ok := core.ParseUTCTimestamp(p.updated); ok && now.Sub(at) < grace {
				continue
			}
		}
		// 单机与多副本集群模式统一遵守非空归属的新鲜心跳租约（含准备阶段主动取消租约），
		// 绝不误杀存活实例或抢占进行中的主动取消；但节点已删除或已确认停机且未完成有效归档的任务允许立即收回，
		// 已完成有效归档的 saving 任务仍保留给原副本继续零显卡收尾。
		if p.ownerID != "" && !((p.missing || p.stopped) && !archiveReady) {
			if at, ok := core.ParseUTCTimestamp(p.heartbeat); ok && now.Sub(at) < staleOwnerTimeout {
				continue
			}
		}

		if p.status == StatusPreparing {
			msg := "服务重启打断了录音整理，请删除任务后重新上传"
			if clusterMode && p.ownerID != "" && p.ownerID != myID {
				msg = "原控制面实例失联打断了录音整理，请删除任务后重新上传"
			}
			// 先认领过期租约，确保已恢复心跳的控制面不会被取消。保留远端阶段标识，
			// 收不到确认时继续占用节点，后续巡检可以使用同一标识重试。
			if p.missing {
				msg = "原节点记录已被删除，已结束本地录音整理任务。远端状态未知，请人工核对远端进程与计费。"
			} else if p.stopped {
				msg = "节点已确认停机，录音整理已中断，请重新上传"
			} else if trimmedErr := strings.TrimSpace(p.errText); trimmedErr != "" {
				msg = core.RedactSecrets(trimmedErr)
			}
			if !jobIDRe.MatchString(p.id) {
				slog.Warn("缺少可验证的原准备阶段标识，保留任务占用", "job", p.id)
				continue
			}
			owner := myID + "-recovery"
			claimHB := p.heartbeat
			if p.missing || p.stopped {
				claimHB = ""
			}
			claim, err := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs SET owner_id=?,owner_heartbeat_at=? WHERE id=? AND node_id=? AND status=? AND owner_id=? AND (?='' OR owner_heartbeat_at=?) AND owner_token=?`, owner, nowISO, p.id, p.nodeID, StatusPreparing, p.ownerID, claimHB, claimHB, p.token)
			if err != nil {
				slog.Warn("认领中断的准备任务失败", "job", p.id, "error", err)
				continue
			}
			if n, e := claim.RowsAffected(); e != nil || n != 1 {
				continue
			}
			if prepEntryRef != nil && (p.missing || p.stopped) {
				prepEntryRef.markUserCancelled()
			}
			p.ownerID, p.heartbeat = owner, nowISO
			lease := ownerLease{owner, p.token}
			stopCtx, cancel := context.WithTimeout(lease.bind(ctx), 15*time.Second)
			switch {
			case p.missing, p.stopped:
				// 仅收回本地占用，不对已删除或确认停机的节点发出远端命令。
			case legacyPrep:
				err = s.confirmLegacyPrepIdle(stopCtx, p.nodeID, p.id, p.model)
			default:
				err = s.confirmPrepStop(stopCtx, p.nodeID, p.id, p.model, p.token)
			}
			cancel()
			if err != nil {
				s.releaseOwnerLease(lease.bind(ctx), p.id, []string{StatusPreparing})
				slog.Warn("未确认中断的录音整理已停止，保留节点占用", "job", p.id)
				continue
			}
			var changed int64
			err = db.RunWithRetry(ctx, 3, func() error {
				res, err := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs
     SET status=?, error=?, message='',finished_at=?,owner_id='',owner_heartbeat_at='',owner_token='',
     voice_id=CASE WHEN save_server=0 THEN '' ELSE voice_id END, updated_at=?
     WHERE id=? AND status=? AND owner_id=? AND owner_heartbeat_at=? AND owner_token=? AND node_id=?
       AND (NOT ? OR NOT EXISTS (SELECT 1 FROM pool_nodes n WHERE n.id=training_jobs.node_id))
       AND (NOT ? OR EXISTS (SELECT 1 FROM pool_nodes n WHERE n.id=training_jobs.node_id AND n.mode='live' AND n.status='stopped' AND n.verified_stopped=1))`,
					StatusFailed, msg, nowISO, nowISO, p.id, StatusPreparing, p.ownerID, p.heartbeat, p.token, p.nodeID, p.missing, p.stopped)
				if err != nil {
					return err
				}
				changed, err = res.RowsAffected()
				return err
			})
			if err != nil {
				s.releaseOwnerLease(lease.bind(ctx), p.id, []string{StatusPreparing})
				slog.Error("回收中断的录音整理任务失败", "job", p.id, "error", err)
			} else if changed > 0 {
				slog.Warn("训练准备任务已按重启/失联策略回收", "job", p.id, "prev_owner", p.ownerID)
			} else {
				s.releaseOwnerLease(lease.bind(ctx), p.id, []string{StatusPreparing})
			}
			continue
		}

		// 节点已删除或已确认停机且未完成有效归档时，统一走单步原子的 reclaimStoppedNodeJob 结束任务并释放占用：
		// 不再进入两步认领与无护栏失败更新分支（防止多控制面下裸租约令牌的 saving 任务在刚登记音色或刚落库云盘时被误杀，
		// 也避免抢夺原副本正在 finishArchive 的租约）；已完成有效归档的 saving 任务继续认领走零显卡收尾。
		// 传空串 heartbeat 避免与他机 30 秒续约冲突，待原副本下次心跳检测归属丢失自动中断本地协程。
		if (p.missing || p.stopped) && !archiveReady {
			if changed, err := s.reclaimStoppedNodeJobWithBrokenVoice(ctx, p.id, p.status, p.nodeID, p.ownerID, p.token, "", p.missing, p.stopped, allowBrokenVoice, nowISO); err != nil {
				slog.Warn("回收停机节点上的训练任务失败", "job", p.id, "error", err)
			} else if changed {
				slog.Warn("节点已确认停机或已删除，已结束接管的训练任务", "job", p.id, "status", p.status)
			}
			continue
		}

		// 处理在线节点导出阶段中断后尚未确认远端停止、或未正常释放原租约令牌的 saving 任务：
		// 必须先按原阶段令牌确认停止，再决定回收失败或继续归档，严禁绕过停止确认并发二次导出；
		// 认领与终结均补齐三条原子护栏作为纵深防御，绝不误杀已登记音色或已落库云盘回执的任务。
		isPendingFail := strings.HasPrefix(p.token, pendingExportFailPrefix)
		isPendingResume := strings.HasPrefix(p.token, pendingExportResumePrefix)
		isRawExportToken := p.token != "" && p.token != "released" && !isPendingFail && !isPendingResume
		if p.status == StatusSaving && !archiveReady && (isPendingFail || isPendingResume || isRawExportToken) {
			isResume := isPendingResume || isRawExportToken
			exportToken := strings.TrimPrefix(strings.TrimPrefix(p.token, pendingExportFailPrefix), pendingExportResumePrefix)
			if !jobIDRe.MatchString(p.id) || exportToken == "" {
				slog.Warn("缺少可验证的原导出阶段标识，保留任务占用", "job", p.id)
				continue
			}
			owner := myID + "-recovery"
			claimedToken := p.token
			if isRawExportToken {
				// 将写标失败或崩溃遗留的裸令牌升级为待确认前缀，确保后续 releaseOwnerLease 绝不将其改写为 released。
				claimedToken = pendingExportResumePrefix + exportToken
			}
			claim, err := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs SET owner_id=?,owner_heartbeat_at=?,owner_token=?
     WHERE id=? AND node_id=? AND status=? AND owner_id=? AND owner_heartbeat_at=? AND owner_token=?
       AND finished_at = ''
       AND NOT (status = 'saving' AND save_server = 0 AND save_drive = 1 AND TRIM(drive_path) <> '')
       AND NOT (status = 'saving' AND save_server = 1 AND TRIM(voice_id) <> '' AND NOT ? AND EXISTS (SELECT 1 FROM voice_profiles v WHERE v.id = training_jobs.voice_id AND v.kind = 'lora'))`,
				owner, nowISO, claimedToken, p.id, p.nodeID, StatusSaving, p.ownerID, p.heartbeat, p.token, allowBrokenVoice)
			if err != nil {
				slog.Warn("认领待确认停止的导出任务失败", "job", p.id, "error", err)
				continue
			}
			if n, e := claim.RowsAffected(); e != nil || n != 1 {
				continue
			}
			p.ownerID, p.heartbeat, p.token = owner, nowISO, claimedToken
			lease := ownerLease{owner: owner, token: claimedToken}
			stopCtx, cancel := context.WithTimeout(lease.bind(ctx), 15*time.Second)
			if (!p.saveServer || !isResume) && s.shouldCleanupRemoteVoiceCache(ctx, p.id, p.voiceID, p.saveServer) {
				stopCtx = withCleanupVoiceCache(stopCtx, p.voiceID)
			}
			err = s.confirmStageStop(stopCtx, p.nodeID, "export", p.id, specOf(p.model), exportToken)
			cancel()
			if err != nil {
				s.releaseOwnerLease(lease.bind(ctx), p.id, []string{StatusSaving})
				slog.Warn("未确认中断的导出阶段已停止，保留节点占用", "job", p.id)
				continue
			}
			if isResume {
				nextLease := s.newLease()
				var claimed int64
				err = db.RunWithRetry(ctx, 3, func() error {
					res, e := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs
     SET owner_id=?, owner_heartbeat_at=?, owner_token=?
     WHERE id=? AND status=? AND owner_id=? AND owner_heartbeat_at=? AND owner_token=?`,
						nextLease.owner, nowISO, nextLease.token, p.id, StatusSaving, p.ownerID, p.heartbeat, p.token)
					if e != nil {
						return e
					}
					claimed, e = res.RowsAffected()
					return e
				})
				if err == nil && claimed == 1 {
					s.watch(p.id, nextLease)
				} else {
					s.releaseOwnerLease(lease.bind(ctx), p.id, []string{StatusSaving})
					if err != nil {
						slog.Warn("交接已确认停止的导出任务续传租约失败，已释放临时恢复租约", "job", p.id, "error", err)
					}
				}
				continue
			}
			msg := "导出阶段连接中断，远端已确认停止"
			if trimmedErr := strings.TrimSpace(p.errText); trimmedErr != "" {
				msg = core.RedactSecrets(trimmedErr)
			}
			var changed int64
			err = db.RunWithRetry(ctx, 3, func() error {
				res, e := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs
     SET status=?, error=?, message='', finished_at=?, owner_id='', owner_heartbeat_at='', owner_token='',
     voice_id=CASE WHEN save_server=0 THEN '' ELSE voice_id END, updated_at=?
     WHERE id=? AND status=? AND owner_id=? AND owner_heartbeat_at=? AND owner_token=? AND node_id=?
       AND finished_at = ''
       AND NOT (status = 'saving' AND save_server = 0 AND save_drive = 1 AND TRIM(drive_path) <> '')
       AND NOT (status = 'saving' AND save_server = 1 AND TRIM(voice_id) <> '' AND NOT ? AND EXISTS (SELECT 1 FROM voice_profiles v WHERE v.id = training_jobs.voice_id AND v.kind = 'lora'))`,
					StatusFailed, msg, nowISO, nowISO, p.id, StatusSaving, p.ownerID, p.heartbeat, p.token, p.nodeID, allowBrokenVoice)
				if e != nil {
					return e
				}
				changed, e = res.RowsAffected()
				return e
			})
			if err != nil {
				s.releaseOwnerLease(lease.bind(ctx), p.id, []string{StatusSaving})
				slog.Error("回收已确认停止的导出任务失败", "job", p.id, "error", err)
			} else if changed > 0 {
				slog.Warn("中断的导出任务已确认远端停止并释放节点", "job", p.id)
			} else {
				s.releaseOwnerLease(lease.bind(ctx), p.id, []string{StatusSaving})
			}
			continue
		}
		// 认领不刷新 updated_at，避免丢失回执的任务每次接管都重新等待启动超时。
		lease := s.newLease()
		var claimed int64
		err := db.RunWithRetry(ctx, 3, func() error {
			res, err := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs
     SET owner_id=?, owner_heartbeat_at=?, owner_token=?
     WHERE id=? AND status=? AND owner_id=? AND owner_heartbeat_at=? AND owner_token=?`,
				lease.owner, nowISO, lease.token, p.id, p.status, p.ownerID, p.heartbeat, p.token)
			if err != nil {
				return err
			}
			claimed, err = res.RowsAffected()
			return err
		})
		if err != nil {
			slog.Warn("恢复训练任务认领失败，将在下轮重试", "job", p.id, "error", err)
		} else if claimed == 1 {
			s.watch(p.id, lease)
		}
	}
}

// BeginShutdown 非阻塞提前通知训练服务进入优雅停机态：立即取消根上下文、停止新归档并唤醒等待中的监控与准备协程。
// 供 Application.MarkShuttingDown() 毫秒级触发，绝不阻塞主流程。
func (s *Service) BeginShutdown() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		close(s.stop)
		s.baseCancel()
		s.mu.Unlock()
	})
}

// Shutdown 停止后台监控（训练进程在显卡上独立运行，归档任务保留 saving 状态，重启后自动断点续传）。
func (s *Service) Shutdown() {
	_ = s.ShutdownWithTimeout(10 * time.Second)
}

// ShutdownWithTimeout 在指定超时预算内优雅等待训练与云盘挂载后台协程全部收敛，返回是否按时收尾。
func (s *Service) ShutdownWithTimeout(timeout time.Duration) bool {
	s.BeginShutdown()
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	done := make(chan struct{})
	go func() {
		if mounts, ok := s.drive.(interface{ CloseDriveMounts() }); ok {
			mounts.CloseDriveMounts()
		}
		s.bg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// runOwnerHeartbeat 在任务执行期间周期性续约数据库归属心跳；若归属被回收或任务已退出目标状态，立即触发 onLost 取消本地协程。
func (s *Service) runOwnerHeartbeat(ctx context.Context, id string, expectedStatuses []string, onLost func()) (stop func()) {
	if len(expectedStatuses) == 0 {
		return func() {}
	}
	hbCtx, hbCancel := context.WithCancel(ctx)
	done := make(chan struct{})
	lease, _ := leaseFrom(ctx)
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(expectedStatuses)), ",")
	query := `UPDATE training_jobs SET owner_heartbeat_at = ? WHERE id = ? AND owner_id = ? AND owner_token = ? AND status IN (` + placeholders + `)`

	go func() {
		defer close(done)
		interval := ownerHeartbeatInterval
		if interval <= 0 {
			interval = 30 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		lastSuccess := time.Now()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				checkCtx, cancel := context.WithTimeout(hbCtx, 8*time.Second)
				var affected int64
				err := db.RunWithRetry(checkCtx, 2, func() error {
					now, clockErr := s.sharedNow(checkCtx)
					if clockErr != nil {
						return clockErr
					}
					args := make([]any, 0, 4+len(expectedStatuses))
					args = append(args, now.Format(time.RFC3339Nano), id, lease.owner, lease.token)
					for _, st := range expectedStatuses {
						args = append(args, st)
					}
					res, execErr := s.store.SQL.ExecContext(checkCtx, query, args...)
					if execErr != nil {
						return execErr
					}
					affected, execErr = res.RowsAffected()
					return execErr
				})
				cancel()
				if err == nil && affected > 0 {
					lastSuccess = time.Now()
					continue
				}
				if (err == nil || time.Since(lastSuccess) >= staleOwnerTimeout/2) && hbCtx.Err() == nil {
					if onLost != nil {
						onLost()
					}
					return
				}
			}
		}
	}()
	return func() {
		hbCancel()
		<-done
	}
}

// releaseOwnerLease 优雅停机退出前主动释放本机持有的任务租约，不改动任务状态（保留 saving/training 供新实例秒级续传）。
func (s *Service) releaseOwnerLease(ctx context.Context, id string, statuses []string) {
	if s.store == nil || s.store.SQL == nil || len(statuses) == 0 {
		return
	}
	lease, _ := leaseFrom(ctx)
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",")
	query := `UPDATE training_jobs SET owner_id = '', owner_heartbeat_at = '', owner_token = CASE WHEN status='preparing' OR owner_token LIKE 'pending-export-%' THEN owner_token ELSE 'released' END WHERE id = ? AND owner_id = ? AND owner_token = ? AND status IN (` + placeholders + `)`
	args := make([]any, 0, 3+len(statuses))
	args = append(args, id, lease.owner, lease.token)
	for _, st := range statuses {
		args = append(args, st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = db.RunWithRetry(ctx, 2, func() error {
		_, err := s.store.SQL.ExecContext(ctx, query, args...)
		return err
	})
}

func (s *Service) fail(ctx context.Context, id, msg string) {
	msg = core.RedactSecrets(msg)
	slog.Warn("训练任务失败", "job", id, "error", msg)
	// 仅保存云盘时，预分配的编号只用于显卡生成试听，并不对应服务器音色。
	err := s.updateSaving(ctx, id, `status = ?, error = ?, message = '', finished_at = ?,
		owner_id = '', owner_heartbeat_at = '', owner_token = '',
		voice_id = CASE WHEN save_server = 0 THEN '' ELSE voice_id END`, StatusFailed, msg, s.sharedNowISO(ctx))
	if err != nil && !errors.Is(err, ErrConflict) {
		slog.Error("记录训练失败状态失败", "job", id, "error", err)
	}
}

func (s *Service) failPreparing(ctx context.Context, id, msg string) {
	msg = core.RedactSecrets(msg)
	slog.Warn("录音整理任务失败", "job", id, "error", msg)
	err := s.updatePreparing(ctx, id, `status = ?, error = ?, message = '', finished_at = ?,
		owner_id = '', owner_heartbeat_at = '', owner_token = ''`, StatusFailed, msg, s.sharedNowISO(ctx))
	if err != nil && !errors.Is(err, ErrConflict) {
		slog.Error("记录录音整理失败状态失败", "job", id, "error", err)
	}
}

const jobCols = `j.id, j.kind, j.model, j.language, j.name, j.node_id, COALESCE(n.name, ''), j.status, j.message, j.source_seconds, j.segments_json, j.steps,
	j.save_server, j.save_drive, j.drive_dataset, j.progress_step, j.progress_total, j.loss, j.error, j.voice_id, j.drive_path,
	j.lora_bytes, j.started_at, j.finished_at, j.created_at, j.updated_at, j.sample_available,j.owner_id,j.owner_token`

// countJSONArrayElements 轻量统计 JSON 数组顶层元素个数，避免列表接口反序列化大量 Segment 结构体。
func countJSONArrayElements(raw string) int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return 0
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &rawItems); err != nil {
		return 0
	}
	return len(rawItems)
}

func (s *Service) scanJob(row interface{ Scan(...any) error }, withSegments bool) (Job, error) {
	var j Job
	var segs string
	var ss, sd, dd int
	err := row.Scan(&j.ID, &j.Kind, &j.Model, &j.Language, &j.Name, &j.NodeID, &j.NodeName, &j.Status, &j.Message, &j.SourceSeconds, &segs, &j.Steps,
		&ss, &sd, &dd, &j.ProgressStep, &j.ProgressTotal, &j.Loss, &j.Error, &j.VoiceID, &j.DrivePath,
		&j.LoraBytes, &j.StartedAt, &j.FinishedAt, &j.CreatedAt, &j.UpdatedAt, &j.samplePublished, &j.lease.owner, &j.lease.token)
	if err != nil {
		return j, err
	}
	j.SaveServer, j.SaveDrive, j.DriveDataset = ss == 1, sd == 1, dd == 1
	if withSegments {
		var list []Segment
		_ = json.Unmarshal([]byte(segs), &list)
		j.SegmentCount = len(list)
		j.Segments = list
	} else {
		j.SegmentCount = countJSONArrayElements(segs)
	}
	j.HasSample = j.Status == StatusDone && s.hasSavedSample(j)
	return j, nil
}

func (s *Service) Get(ctx context.Context, id string) (Job, error) {
	if !jobIDRe.MatchString(id) {
		return Job{}, ErrNotFound
	}
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil {
		return Job{}, err
	}
	if mode != core.ModeLive {
		return Job{}, ErrNotFound
	}
	j, err := s.scanJob(s.store.Reader().QueryRowContext(ctx, `SELECT `+jobCols+` FROM training_jobs j LEFT JOIN pool_nodes n ON n.id = j.node_id WHERE j.id = ? AND (n.id IS NULL OR n.mode = ?)`, id, mode), true)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	return j, err
}

func (s *Service) List(ctx context.Context) ([]Job, error) {
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil {
		return nil, err
	}
	if mode != core.ModeLive {
		return []Job{}, nil
	}
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT `+jobCols+` FROM training_jobs j LEFT JOIN pool_nodes n ON n.id = j.node_id WHERE n.id IS NULL OR n.mode = ? ORDER BY j.created_at DESC LIMIT 100`, mode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, err := s.scanJob(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// nodeReclaimState 复用失联巡检的节点已删除或已确认停机判据，决定取消接口是否允许跳过远端探测直接本地收回。
func (s *Service) nodeReclaimState(ctx context.Context, nodeID string) (missing, verifiedStopped bool, err error) {
	var status string
	var verified int
	err = s.store.Reader().QueryRowContext(
		ctx,
		`SELECT status, COALESCE(verified_stopped, 0) FROM pool_nodes WHERE id = ? AND mode = 'live'`,
		nodeID,
	).Scan(&status, &verified)
	if errors.Is(err, sql.ErrNoRows) {
		var anyCount int
		if cErr := s.store.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM pool_nodes WHERE id = ?`, nodeID).Scan(&anyCount); cErr != nil {
			return false, false, cErr
		}
		return anyCount == 0, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return false, status == "stopped" && verified == 1, nil
}

// reclaimCancelledByNodeState 在原子条件更新内复核节点已删除或已确认停机状态，随后将本地任务安全置为 cancelled。
func (s *Service) reclaimCancelledByNodeState(ctx context.Context, j Job, status, msg string, missing, verifiedStopped bool) error {
	allowBrokenVoice := status == StatusSaving && !s.hasCompletedArchive(ctx, j) && s.hasBrokenRegisteredArchive(ctx, j)
	var changed int64
	err := db.RunWithRetry(ctx, 3, func() error {
		now, clockErr := s.sharedNow(ctx)
		if clockErr != nil {
			return clockErr
		}
		nowISO := now.Format(time.RFC3339Nano)
		res, execErr := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs
 SET status = ?, message = ?, finished_at = ?, owner_id = '', owner_heartbeat_at = '', owner_token = '',
     voice_id = CASE WHEN save_server = 0 THEN '' ELSE voice_id END, updated_at = ?
 WHERE id = ? AND status = ? AND owner_id = ? AND owner_token = ? AND node_id = ?
   AND finished_at = ''
   AND NOT (status = 'saving' AND save_server = 0 AND save_drive = 1 AND TRIM(drive_path) <> '')
   AND NOT (status = 'saving' AND save_server = 1 AND TRIM(voice_id) <> '' AND NOT ? AND EXISTS (SELECT 1 FROM voice_profiles v WHERE v.id = training_jobs.voice_id AND v.kind = 'lora'))
   AND (NOT ? OR NOT EXISTS (SELECT 1 FROM pool_nodes n WHERE n.id = training_jobs.node_id))
   AND (NOT ? OR EXISTS (SELECT 1 FROM pool_nodes n WHERE n.id = training_jobs.node_id AND n.mode = 'live' AND n.status = 'stopped' AND n.verified_stopped = 1))`,
			StatusCancelled, msg, nowISO, nowISO, j.ID, status, j.lease.owner, j.lease.token, j.NodeID, allowBrokenVoice, missing, verifiedStopped)
		if execErr != nil {
			return execErr
		}
		changed, execErr = res.RowsAffected()
		return execErr
	})
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("%w: 训练状态或归属已变化，请刷新查看", ErrConflict)
	}
	return nil
}

// Cancel 停止准备中或训练中的任务。
func (s *Service) Cancel(ctx context.Context, id string) error {
	j, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	ctx = j.lease.bind(ctx)
	if j.Status == StatusPreparing {
		return s.cancelPreparing(ctx, j)
	}
	if j.Status != StatusTraining && j.Status != StatusSaving {
		return fmt.Errorf("%w: 只能停止准备中、训练中或归档中的任务", ErrConflict)
	}
	if j.Status == StatusSaving && s.hasCompletedArchive(ctx, j) {
		return fmt.Errorf("%w: 训练结果已完成归档，正在完成最终记录，无需停止，请稍后刷新查看", ErrConflict)
	}
	missing, verifiedStopped, stateErr := s.nodeReclaimState(ctx, j.NodeID)
	if stateErr != nil {
		return stateErr
	}
	if missing || verifiedStopped {
		what := "训练"
		if j.Status == StatusSaving {
			what = "归档"
		}
		msg := "节点已确认停机，已停止本地" + what + "任务"
		if missing {
			msg = "原节点记录已被删除，已停止本地" + what + "任务（远端状态未知，请人工核对远端进程与计费）"
		}
		dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		err = s.reclaimCancelledByNodeState(dbCtx, j, j.Status, msg, missing, verifiedStopped)
		if err == nil {
			// 先按租约原子落盘，再打断本地挂起的监控或归档传输，迟到的写回会因状态已变被拒绝。
			s.interruptWatch(id)
		}
		if errors.Is(err, ErrConflict) {
			latest, readErr := s.Get(dbCtx, id)
			if readErr != nil {
				return readErr
			}
			if latest.Status == StatusCancelled {
				return nil
			}
		}
		return err
	}
	if j.Status == StatusSaving {
		return s.cancelOnlineSaving(ctx, j)
	}
	if j.StartedAt == "" {
		// 只有启动流程仍在进行时才拒绝；启动回执丢失后已转交巡检的任务允许下发幂等的远端取消。
		// 多控制面模式下无法得知其他实例是否仍在启动，仅在已进入失联待核或已恢复核实空闲后放行。
		s.mu.Lock()
		launching := s.launching[id]
		s.mu.Unlock()
		if launching || s.isClusterOwnership() && j.Message != lostTransportMessage && j.Message != pendingLaunchIdleMessage {
			return fmt.Errorf("%w: 正在确认训练是否启动，请稍后重试", ErrConflict)
		}
	}
	out, err := s.runScript(ctx, j.NodeID, "cancel", id, specOf(j.Model), nil, 2*time.Minute)
	if err != nil {
		return err
	}
	if stopped, ok := out["stopped"].(bool); ok && !stopped && !cancelConfirmedIdle(out) {
		// 启动回执丢失（started_at 为空）且远端 cancel 返 stopped:false 时，
		// 可能是远端从未启动训练（idle）或已跑完（done）；需再核对一次远端 status 区分，避免假 409 锁卡或误杀已完成成果。
		allowIdleCancel := false
		if j.StartedAt == "" {
			stOut, stErr := s.runScript(ctx, j.NodeID, "status", id, specOf(j.Model), nil, 30*time.Second)
			if stErr != nil {
				return stErr
			}
			state, _ := stOut["state"].(string)
			allowIdleCancel = state == "idle" || state == "cancelled"
		}
		if !allowIdleCancel {
			return fmt.Errorf("%w: 显卡上的训练已结束，请刷新查看结果", ErrConflict)
		}
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err = s.recordStopped(dbCtx, id)
	if err == nil {
		s.interruptWatch(id)
	}
	if err != nil && !errors.Is(err, ErrConflict) {
		return fmt.Errorf("显卡已确认停止训练，记录停止状态失败：%w", err)
	}
	return err
}

// cancelConfirmedIdle 识别远端取消脚本明确返回的空闲幂等字段（兼容 idle、already_idle 与 state="idle"）。
func cancelConfirmedIdle(out map[string]any) bool {
	if idle, _ := out["idle"].(bool); idle {
		return true
	}
	if alreadyIdle, _ := out["already_idle"].(bool); alreadyIdle {
		return true
	}
	state, _ := out["state"].(string)
	return state == "idle"
}

// cancelPreparing 立即取消卡住或不再需要的录音整理任务，释放节点占用不再最长锁卡 35 分钟。
func (s *Service) cancelPreparing(ctx context.Context, j Job) error {
	s.mu.Lock()
	entry := s.prep[j.ID]
	s.mu.Unlock()
	missing, verifiedStopped, stateErr := s.nodeReclaimState(ctx, j.NodeID)
	if stateErr != nil {
		return stateErr
	}
	// 节点已确认停机或已删除时跳过远端探测，立即中断本地阻塞协程并在原子更新内复核节点状态后收回。
	if missing || verifiedStopped {
		if entry != nil {
			entry.markUserCancelled()
		}
		msg := "节点已确认停机，已停止本地录音整理任务"
		if missing {
			msg = "原节点记录已被删除，已停止本地录音整理任务（远端状态未知，请人工核对远端进程与计费）"
		}
		dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		err := s.reclaimCancelledByNodeState(dbCtx, j, StatusPreparing, msg, missing, verifiedStopped)
		if errors.Is(err, ErrConflict) {
			latest, readErr := s.Get(dbCtx, j.ID)
			if readErr != nil {
				return readErr
			}
			if latest.Status == StatusCancelled {
				return nil
			}
			return fmt.Errorf("%w: 录音整理已结束，请刷新查看结果", ErrConflict)
		}
		if err != nil {
			return fmt.Errorf("记录取消录音整理状态失败：%w", err)
		}
		return nil
	}
	if j.lease.token == "" || j.lease.token == "released" {
		return fmt.Errorf("%w: 缺少原准备阶段标识，无法安全确认停止", ErrConflict)
	}
	// 先登记本机取消中计数（不依赖 s.prep 是否仍存在），再在库内以取消归属占住 preparing 行（同时保留原 owner_token）
	// 并置本地取消意向，彻底阻断远端强杀或每分钟单机巡检抢先写 failed 导致返 409。
	s.mu.Lock()
	s.prepCancelling[j.ID]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.prepCancelling[j.ID] <= 1 {
			delete(s.prepCancelling, j.ID)
		} else {
			s.prepCancelling[j.ID]--
		}
		s.mu.Unlock()
	}()
	cancelOwner := s.getInstanceID() + "-cancel-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	nowISO := s.sharedNowISO(ctx)
	if err := s.updatePreparing(ctx, j.ID, "owner_id = ?, owner_heartbeat_at = ?, message = ?", cancelOwner, nowISO, "正在停止录音整理"); err != nil {
		if errors.Is(err, ErrConflict) {
			latest, readErr := s.Get(ctx, j.ID)
			if readErr != nil {
				return readErr
			}
			if latest.Status == StatusCancelled {
				return nil
			}
			if latest.Status != StatusPreparing {
				return fmt.Errorf("%w: 录音整理已结束，请刷新查看结果", ErrConflict)
			}
			return fmt.Errorf("%w: 录音整理状态正在变更，请稍后重试", ErrConflict)
		}
		return fmt.Errorf("记录取消录音整理意向失败：%w", err)
	}
	if entry != nil {
		entry.markCancelIntent()
	}
	cancelLease := ownerLease{owner: cancelOwner, token: j.lease.token}
	cancelCtx := cancelLease.bind(ctx)
	// 远端先禁止本轮准备再清理同会话进程。缺少有效回执时不释放训练占用，保留原阶段令牌供重试或巡检回收。
	err := s.confirmPrepStop(cancelCtx, j.NodeID, j.ID, j.Model, j.lease.token)
	if err != nil {
		s.releaseOwnerLease(cancelCtx, j.ID, []string{StatusPreparing})
		if entry != nil {
			entry.markUserCancelled()
		}
		return err
	}
	if entry != nil {
		entry.markUserCancelled()
	}
	dbCtx, cancel := context.WithTimeout(cancelLease.bind(context.WithoutCancel(ctx)), 10*time.Second)
	defer cancel()
	err = s.updatePreparing(dbCtx, j.ID,
		"status = ?, message = '已停止', finished_at = ?, owner_id = '', owner_heartbeat_at = '', owner_token = ''",
		StatusCancelled, s.sharedNowISO(dbCtx),
	)
	if errors.Is(err, ErrConflict) {
		latest, readErr := s.Get(dbCtx, j.ID)
		if readErr != nil {
			return readErr
		}
		if latest.Status == StatusCancelled {
			return nil
		}
		return fmt.Errorf("%w: 录音整理已结束，请刷新查看结果", ErrConflict)
	}
	if err != nil {
		return fmt.Errorf("记录取消录音整理状态失败：%w", err)
	}
	return nil
}

// cancelOnlineSaving 在节点在线且尚未完成本地登记/云盘回执的前提下，先原子夺取导出租约阻止后台 save() 抢写 failed（P1-072 / T-01），
// 再通过 export 阶段令牌安全中止挂起的远端导出并释放节点占用。
func (s *Service) cancelOnlineSaving(ctx context.Context, j Job) error {
	if s.hasCompletedArchive(ctx, j) {
		return fmt.Errorf("%w: 训练结果已完成归档，正在完成最终记录，无需停止，请稍后刷新查看", ErrConflict)
	}
	exportToken := strings.TrimPrefix(strings.TrimPrefix(j.lease.token, pendingExportFailPrefix), pendingExportResumePrefix)
	if exportToken == "" || exportToken == "released" {
		return fmt.Errorf("%w: 训练结果正在归档，缺少原导出阶段标识，节点在显卡池确认停机后可以停止", ErrConflict)
	}
	allowBrokenVoice := s.hasBrokenRegisteredArchive(ctx, j)
	cancelLease := ownerLease{
		owner: s.getInstanceID() + "-cancel-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8],
		token: pendingExportFailPrefix + exportToken,
	}
	// 先在数据库原子夺取/作废原后台 save() 协程的租约，避免 confirmStageStop 强杀远端进程后原协程先落库 failed 引发 HTTP 409。
	var claimed int64
	claimErr := db.RunWithRetry(ctx, 3, func() error {
		now, clockErr := s.sharedNow(ctx)
		if clockErr != nil {
			return clockErr
		}
		nowISO := now.Format(time.RFC3339Nano)
		res, execErr := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs
 SET owner_id = ?, owner_heartbeat_at = ?, owner_token = ?
 WHERE id = ? AND status = ? AND owner_id = ? AND owner_token = ? AND node_id = ?
   AND finished_at = ''
   AND NOT (status = 'saving' AND save_server = 0 AND save_drive = 1 AND TRIM(drive_path) <> '')
   AND NOT (status = 'saving' AND save_server = 1 AND TRIM(voice_id) <> '' AND NOT ? AND EXISTS (SELECT 1 FROM voice_profiles v WHERE v.id = training_jobs.voice_id AND v.kind = 'lora'))`,
			cancelLease.owner, nowISO, cancelLease.token, j.ID, StatusSaving, j.lease.owner, j.lease.token, j.NodeID, allowBrokenVoice)
		if execErr != nil {
			return execErr
		}
		claimed, execErr = res.RowsAffected()
		return execErr
	})
	if claimErr != nil {
		return fmt.Errorf("夺取导出取消租约失败：%w", claimErr)
	}
	if claimed != 1 {
		latest, readErr := s.Get(ctx, j.ID)
		if readErr != nil {
			return readErr
		}
		if latest.Status == StatusCancelled {
			return nil
		}
		return fmt.Errorf("%w: 训练结果归档状态已变化，请刷新查看", ErrConflict)
	}
	stopCtx, cancelStop := context.WithTimeout(cancelLease.bind(ctx), 20*time.Second)
	if s.shouldCleanupRemoteVoiceCache(ctx, j.ID, j.VoiceID, j.SaveServer) {
		stopCtx = withCleanupVoiceCache(stopCtx, j.VoiceID)
	}
	err := s.confirmStageStop(stopCtx, j.NodeID, "export", j.ID, specOf(j.Model), exportToken)
	cancelStop()
	if err != nil {
		// 未确认远端导出停止时保留 pending-export-fail-<exportToken> 令牌并释放临时取消归属，交由巡检或下次重试继续安全停止。
		s.releaseOwnerLease(cancelLease.bind(ctx), j.ID, []string{StatusSaving})
		return err
	}
	dbCtx, cancelDB := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelDB()
	var changed int64
	err = db.RunWithRetry(dbCtx, 3, func() error {
		now, clockErr := s.sharedNow(dbCtx)
		if clockErr != nil {
			return clockErr
		}
		nowISO := now.Format(time.RFC3339Nano)
		res, execErr := s.store.SQL.ExecContext(dbCtx, `UPDATE training_jobs
 SET status = ?, message = '已停止', finished_at = ?, owner_id = '', owner_heartbeat_at = '', owner_token = '',
     voice_id = CASE WHEN save_server = 0 THEN '' ELSE voice_id END, updated_at = ?
 WHERE id = ? AND status = ? AND owner_id = ? AND owner_token = ? AND node_id = ?
   AND finished_at = ''
   AND NOT (status = 'saving' AND save_server = 0 AND save_drive = 1 AND TRIM(drive_path) <> '')
   AND NOT (status = 'saving' AND save_server = 1 AND TRIM(voice_id) <> '' AND NOT ? AND EXISTS (SELECT 1 FROM voice_profiles v WHERE v.id = training_jobs.voice_id AND v.kind = 'lora'))`,
			StatusCancelled, nowISO, nowISO, j.ID, StatusSaving, cancelLease.owner, cancelLease.token, j.NodeID, allowBrokenVoice)
		if execErr != nil {
			return execErr
		}
		changed, execErr = res.RowsAffected()
		return execErr
	})
	if err != nil {
		s.releaseOwnerLease(cancelLease.bind(dbCtx), j.ID, []string{StatusSaving})
		return fmt.Errorf("显卡已确认停止导出，记录停止状态失败：%w", err)
	}
	if changed == 1 {
		s.interruptWatch(j.ID)
		return nil
	}
	latest, readErr := s.Get(dbCtx, j.ID)
	if readErr != nil {
		return readErr
	}
	if latest.Status == StatusCancelled {
		return nil
	}
	return fmt.Errorf("%w: 训练结果归档状态已变化，请刷新查看", ErrConflict)
}

func (s *Service) recordStopped(ctx context.Context, id string) error {
	err := s.updateTraining(ctx, id, "status = ?, message = '已停止', finished_at = ?, owner_id = '', owner_heartbeat_at = '', owner_token = ''", StatusCancelled, s.sharedNowISO(ctx))
	if errors.Is(err, ErrConflict) {
		// 轮询可能已在停止请求返回前记录了同一份停止回执。
		job, readErr := s.Get(ctx, id)
		if readErr != nil {
			return readErr
		}
		if job.Status == StatusCancelled {
			return nil
		}
	}
	return err
}

// Delete 删除任务记录、服务器上的录音与试听，并尽力清理显卡上的临时文件；已登记的音色不受影响。
func (s *Service) Delete(ctx context.Context, id string) error {
	j, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	var res sql.Result
	err = db.RunWithRetry(ctx, 3, func() error {
		var writeErr error
		res, writeErr = s.store.SQL.ExecContext(ctx, `DELETE FROM training_jobs WHERE id = ? AND status NOT IN (?, ?, ?)`,
			id, StatusPreparing, StatusTraining, StatusSaving)
		return writeErr
	})
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		// 区分并发删除导致记录已不存在（404）与任务状态切入进行中（409）。
		if _, getErr := s.Get(ctx, id); errors.Is(getErr, ErrNotFound) {
			return ErrNotFound
		} else if getErr != nil {
			return getErr
		}
		return fmt.Errorf("%w: 任务进行中，请先停止", ErrConflict)
	}
	if err := os.RemoveAll(s.jobDir(id)); err != nil {
		return fmt.Errorf("已删除记录，清理本地录音失败: %w", err)
	}
	cleanupVoiceCache := s.shouldCleanupRemoteVoiceCache(ctx, j.ID, j.VoiceID, j.SaveServer)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isShuttingDown() {
		s.bg.Add(1)
		go func() {
			defer s.bg.Done()
			cctx, cancel := context.WithTimeout(s.baseCtx, 80*time.Second)
			defer cancel()
			if cleanupVoiceCache {
				cctx = withCleanupVoiceCache(cctx, j.VoiceID)
			}
			if _, err := s.runScript(cctx, j.NodeID, "cleanup", id, specOf(j.Model), nil, 80*time.Second); err != nil {
				slog.Warn("训练记录已删除，未确认远端临时文件清理结果", "job", id)
			}
		}()
	}
	return nil
}

// shouldCleanupRemoteVoiceCache 判断清理远端任务目录或回收导出失败任务时，是否应同步清理远端私有音色缓存。
// 仅存云盘（save_server=0）任务直接清理；保存服务器（save_server=1）任务仅在确认音色未入库且无其他任务引用时才清理，
// 防止归档失败删除任务后残留 1~8 GiB 孤儿缓存，同时绝不误删已登记音色的远端缓存。
func (s *Service) shouldCleanupRemoteVoiceCache(ctx context.Context, jobID, voiceID string, saveServer bool) bool {
	cleanID := strings.TrimSpace(voiceID)
	if !voiceCacheIDRe.MatchString(cleanID) {
		return false
	}
	if !saveServer {
		return true
	}
	var refs int
	err := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT (SELECT COUNT(*) FROM voice_profiles WHERE id = ?) +
		 (SELECT COUNT(*) FROM training_jobs WHERE voice_id = ? AND id <> ?)`,
		cleanID, cleanID, jobID,
	).Scan(&refs)
	return err == nil && refs == 0
}

func (s *Service) confirmStageStop(ctx context.Context, nodeID, stage, id string, spec ModelSpec, token string) error {
	label := "阶段"
	switch stage {
	case "prep":
		label = "准备"
	case "export":
		label = "导出"
	}
	if token == "" || token == "released" {
		return fmt.Errorf("%w: 缺少原%s阶段标识，无法安全确认停止", ErrConflict, label)
	}
	out, err := s.runScript(ctx, nodeID, "cancel", id, spec, map[string]any{"stage": stage, "token": token}, 15*time.Second)
	if err != nil {
		return fmt.Errorf("未能确认远端%s进程停止：%w", label, err)
	}
	if stopped, _ := out["stopped"].(bool); !stopped {
		return fmt.Errorf("%w: 远端%s进程尚未停止", ErrConflict, label)
	}
	return nil
}

func (s *Service) confirmPrepStop(ctx context.Context, nodeID, id, model, token string) error {
	return s.confirmStageStop(ctx, nodeID, "prep", id, specOf(model), token)
}

// 没有原始阶段令牌的旧任务不得尝试终止任意进程，只接受明确的空闲证明。
func (s *Service) confirmLegacyPrepIdle(ctx context.Context, nodeID, id, model string) error {
	out, err := s.runScript(ctx, nodeID, "cancel", id, specOf(model), map[string]any{"verify_idle": true}, 15*time.Second)
	if err != nil {
		return err
	}
	if idle, _ := out["idle"].(bool); !idle {
		return ErrConflict
	}
	return nil
}

// reclaimStoppedNodeJob 在节点已删除或已确认停机时，按任务当前归属原子结束训练中或归档中的任务并释放占用。
// heartbeat 为空时不校验心跳（本地监控仍在续约）；更新条件内复核节点状态，防止节点期间被重新纳管。
func (s *Service) reclaimStoppedNodeJob(ctx context.Context, id, status, nodeID, owner, token, heartbeat string, missing, stopped bool, nowISO string) (bool, error) {
	return s.reclaimStoppedNodeJobWithBrokenVoice(ctx, id, status, nodeID, owner, token, heartbeat, missing, stopped, false, nowISO)
}

func (s *Service) reclaimStoppedNodeJobWithBrokenVoice(ctx context.Context, id, status, nodeID, owner, token, heartbeat string, missing, stopped, allowBrokenVoice bool, nowISO string) (bool, error) {
	what := "训练"
	if status == StatusSaving {
		what = "归档"
	}
	msg := "节点已确认停机，" + what + "已中断"
	if missing {
		msg = "原节点记录已被删除，已结束本地" + what + "任务。远端状态未知，请人工核对远端进程与计费。"
	}
	var changed int64
	err := db.RunWithRetry(ctx, 3, func() error {
		res, e := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs
     SET status=?, error=?, message='', finished_at=?, owner_id='', owner_heartbeat_at='', owner_token='',
     voice_id=CASE WHEN save_server=0 THEN '' ELSE voice_id END, updated_at=?
     WHERE id=? AND status=? AND owner_id=? AND owner_token=? AND node_id=? AND (?='' OR owner_heartbeat_at=?)
       AND finished_at = ''
       AND NOT (status = 'saving' AND save_server = 0 AND save_drive = 1 AND TRIM(drive_path) <> '')
       AND NOT (status = 'saving' AND save_server = 1 AND TRIM(voice_id) <> '' AND NOT ? AND EXISTS (SELECT 1 FROM voice_profiles v WHERE v.id = training_jobs.voice_id AND v.kind = 'lora'))
       AND (NOT ? OR NOT EXISTS (SELECT 1 FROM pool_nodes n WHERE n.id=training_jobs.node_id))
       AND (NOT ? OR EXISTS (SELECT 1 FROM pool_nodes n WHERE n.id=training_jobs.node_id AND n.mode='live' AND n.status='stopped' AND n.verified_stopped=1))`,
			StatusFailed, msg, nowISO, nowISO, id, status, owner, token, nodeID, heartbeat, heartbeat, allowBrokenVoice, missing, stopped)
		if e != nil {
			return e
		}
		changed, e = res.RowsAffected()
		return e
	})
	return changed == 1, err
}
