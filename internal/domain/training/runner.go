package training

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// pythonCmd 选定节点上的 Python：整理录音用独立的转写环境（首次自动创建），训练与导出用所选模型的部署环境。
func pythonCmd(sub string, spec ModelSpec) string {
	if sub == "status" || sub == "cancel" || sub == "cleanup" {
		return "PY=python3"
	}
	if sub == "prep" {
		return `E=/opt/nexus-envs/nexus-asr; [ -w /opt/nexus-envs ] || E="$HOME/.local/opt/nexus-envs/nexus-asr"; PY="$E/bin/python"
if ! "$PY" -c "import funasr, librosa, soundfile, torch" >/dev/null 2>&1; then
  mkdir -p "$(dirname "$E")" >/dev/null 2>&1 || true
  _install_asr() {
    if ! "$PY" -c "import funasr, librosa, soundfile, torch" >/dev/null 2>&1; then
      command -v uv >/dev/null 2>&1 || python3 -m pip install -q uv >/dev/null 2>&1
      uv venv -q --python 3.11 "$E" >/dev/null 2>&1; uv pip install -q --python "$PY" torch torchaudio funasr librosa soundfile >"$call/asr.log" 2>&1
    fi
  }
  if command -v flock >/dev/null 2>&1; then
    ( flock -x 9; _install_asr ) 9>"${E}.lock"
  else
    _install_asr
  fi || { echo "` + resultMark + `{\"ok\":false,\"error\":\"创建语音识别环境失败\"}"; tail -c 800 "$call/asr.log" >&2; exit 0; }
fi`
	}
	return `PY=/opt/nexus-envs/` + spec.Env + `/bin/python; [ -x "$PY" ] || PY="$HOME/.local/opt/nexus-envs/` + spec.Env + `/bin/python"; [ -x "$PY" ] || { echo "` + resultMark + `{\"ok\":false,\"error\":\"这张卡上没有 ` + spec.Label + ` 运行环境，请先部署 ` + spec.Label + `\"}"; exit 0; }`
}

func shellQuote(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }

var (
	// errStageStopUnconfirmed 表示准备或导出阶段失败后尚未收到远端明确停止回执，禁止提前释放节点占用。
	errStageStopUnconfirmed = errors.New("未确认远端阶段进程已停止")
	// voiceCacheIDRe 严格限定可清理的远端私有音色缓存目录名，阻断路径穿越与命令注入。
	voiceCacheIDRe = regexp.MustCompile(`^voice-[a-f0-9]{12}$`)
)

type cleanupVoiceCacheKey struct{}

// withCleanupVoiceCache 为仅存云盘（save_server=0）导出、取消或清理命令附加远端私有音色缓存安全清理标识。
func withCleanupVoiceCache(ctx context.Context, voiceID string) context.Context {
	clean := strings.TrimSpace(voiceID)
	if !voiceCacheIDRe.MatchString(clean) {
		return ctx
	}
	return context.WithValue(ctx, cleanupVoiceCacheKey{}, clean)
}

func cleanupVoiceCacheFrom(ctx context.Context) string {
	v, _ := ctx.Value(cleanupVoiceCacheKey{}).(string)
	if !voiceCacheIDRe.MatchString(v) {
		return ""
	}
	return v
}

// remoteVoiceCacheCleanupSnippet 生成逐级校验非符号链接与属主的远端私有音色缓存清理函数，
// 在 save_server=0 场景试听生成完毕后立即回收 1~8 GiB 临时硬链接/权重副本。
func remoteVoiceCacheCleanupSnippet(voiceID string) string {
	return `_cleanup_tmp_voice_cache() {
  H="${HOME:-}"
  OK=0
  if [ -n "$H" ] && [ "$H" != "/" ] && [ "$H" != "/tmp" ] && [ ! -L "$H" ] && [ -d "$H" ]; then
    BASE="$H/.cache/colab-nexus/voice_loras"
    OK=1
    for d in "$H/.cache" "$H/.cache/colab-nexus" "$BASE"; do
      if [ -L "$d" ] || [ ! -d "$d" ] || [ ! -O "$d" ]; then OK=0; break; fi
    done
  else
    BASE="/tmp/colab-nexus-voice-loras-$(id -u)"
    if [ ! -L "$BASE" ] && [ -d "$BASE" ] && [ -O "$BASE" ]; then OK=1; fi
  fi
  if [ "$OK" = "1" ]; then
    TARGET="$BASE/` + voiceID + `"
    if [ ! -L "$TARGET" ] && [ -d "$TARGET" ] && [ -O "$TARGET" ]; then
      rm -rf -- "$TARGET" >/dev/null 2>&1 || true
    fi
  fi
}
`
}

// runScript 推送最新的节点脚本并执行一个子命令，返回脚本输出的 JSON。
func (s *Service) runScript(ctx context.Context, nodeID, sub, jobID string, spec ModelSpec, args map[string]any, timeout time.Duration) (map[string]any, error) {
	argJSON, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("训练参数无效：%w", err)
	}
	marker := "__NEXUS_VT_" + strings.ReplaceAll(uuid.NewString(), "-", "") + "__"
	lease, hasLease := leaseFrom(ctx)
	wrappedStage := (sub == "prep" || sub == "export") && hasLease && lease.token != ""
	cleanupID := ""
	if sub == "export" || sub == "cancel" || sub == "cleanup" {
		cleanupID = cleanupVoiceCacheFrom(ctx)
	}
	// 每次执行使用独立目录，避免状态查询、手动取消和后台保存互相截断源码或覆盖日志。
	var stagePrefix, stageSuffix string
	if cleanupID != "" {
		stagePrefix = remoteVoiceCacheCleanupSnippet(cleanupID)
		if wrappedStage {
			// 独立阶段子壳拥有独立 EXIT/TERM 陷阱，不覆盖外层清理 $call 的陷阱。
			stagePrefix += "trap '_cleanup_tmp_voice_cache' EXIT\ntrap '_cleanup_tmp_voice_cache; exit 143' TERM INT\n"
		}
		stageSuffix = "_cleanup_tmp_voice_cache; "
	}
	stageCmd := stagePrefix + pythonCmd(sub, spec) + "\n" + `"$PY" "$call"/voice_train.py ` + sub + " " + shellQuote(remoteJobDir(jobID)) + " " + shellQuote(string(argJSON)) + ` 2>"$call/stderr"
rc=$?; [ $rc -ne 0 ] && { echo "` + resultMark + `{\"ok\":false,\"error\":\"训练脚本异常退出（$rc）\"}"; tail -c 1500 "$call/stderr" >&2; }; ` + stageSuffix + `exit 0`
	if wrappedStage {
		opts, _ := json.Marshal(map[string]string{"stage": sub, "token": lease.token})
		stageCmd = `export call; python3 "$call"/voice_train.py stage ` + shellQuote(remoteJobDir(jobID)) + " " + shellQuote(string(opts)) + " " + shellQuote(stageCmd)
	}
	cmd := `umask 077
mkdir -p ` + remoteRoot + `/bin || exit 1
call=$(mktemp -d ` + remoteRoot + `/bin/call.XXXXXXXX) || exit 1
trap 'rm -f -- "$call/voice_train.py" "$call/stderr" "$call/asr.log"; rmdir -- "$call" 2>/dev/null || true' EXIT
cat > "$call/voice_train.py" <<'` + marker + "' || exit 1\n" + runtimes.VoiceTrainScript() + "\n" + marker + "\n" +
		stageCmd
	// 为 timeout 显式派生带截止时间的子上下文，避免外层无截止时间时超时无法取消并触发远端阶段回收。
	execCtx := ctx
	var cancelExec context.CancelFunc
	if timeout > 0 {
		execCtx, cancelExec = context.WithTimeout(ctx, timeout)
	}
	stdout, stderr, exitCode, err := s.nodes.ExecNodeCommand(execCtx, nodeID, cmd, timeout)
	if cancelExec != nil {
		cancelExec()
	}
	ensureStageStopped := func(cause error) error {
		if !wrappedStage {
			return cause
		}
		// 若同实例 cancelPreparing 已在主动下发 confirmPrepStop，跳过重复并发取消。
		if sub == "prep" && s.isPrepCancelInProgress(jobID) {
			return cause
		}
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if cleanupID != "" {
			cleanCtx = withCleanupVoiceCache(cleanCtx, cleanupID)
		}
		stopErr := s.confirmStageStop(cleanCtx, nodeID, sub, jobID, spec, lease.token)
		cancel()
		if stopErr != nil {
			return fmt.Errorf("%s（%w：%s）", cause.Error(), errStageStopUnconfirmed, core.RedactSecrets(stopErr.Error()))
		}
		return cause
	}
	if err != nil {
		baseErr := fmt.Errorf("连接显卡失败：%s", core.RedactSecrets(err.Error()))
		return nil, ensureStageStopped(baseErr)
	}
	stdout = strings.TrimRight(stdout, "\r\n")
	last := stdout[strings.LastIndexByte(stdout, '\n')+1:]
	line, ok := strings.CutPrefix(last, resultMark)
	if !ok || exitCode != 0 {
		baseErr := fmt.Errorf("显卡没有返回结果：%s", tailText(stderr+stdout, 400))
		return nil, ensureStageStopped(baseErr)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(line), &out); err != nil {
		return nil, ensureStageStopped(errors.New("显卡返回的结果无法解析"))
	}
	if ok, _ := out["ok"].(bool); !ok {
		msg, _ := out["error"].(string)
		msg = core.RedactSecrets(strings.TrimSpace(msg))
		if t := strings.TrimSpace(stderr); t != "" && strings.Contains(msg, "异常退出") {
			msg += "：" + tailText(t, 600)
		}
		return out, errors.New(msg)
	}
	return out, nil
}

// tailText 清洗非法字符与零字节、先执行全量凭据脱敏再按字符数截尾，防止边界切片泄露半截凭据。
func tailText(s string, n int) string {
	cleaned := strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", "")
	cleaned = core.RedactSecrets(strings.TrimSpace(cleaned))
	r := []rune(cleaned)
	if len(r) > n {
		r = r[len(r)-n:]
	}
	return string(r)
}

// StartTraining 按用户修改后的文字写训练清单并在显卡上启动训练。
func (s *Service) StartTraining(ctx context.Context, id string, in StartInput) (Job, error) {
	j, err := s.Get(ctx, id)
	if err != nil {
		return Job{}, err
	}
	if err := s.requireLiveNode(ctx, j.NodeID); err != nil {
		return Job{}, err
	}
	if j.Status != StatusReview {
		return Job{}, fmt.Errorf("%w: 只有在「检查文字」阶段才能开始训练", ErrConflict)
	}
	if !in.SaveServer && !in.SaveDrive {
		return Job{}, fmt.Errorf("%w: 请至少选择一个保存位置", ErrInvalid)
	}
	if in.SaveServer && s.voices != nil {
		if _, err := s.voices.ValidateVoiceName(ctx, j.Name); err != nil {
			return Job{}, fmt.Errorf("%w: %s", ErrInvalid, strings.TrimPrefix(err.Error(), "请求参数无效: "))
		}
	}
	if in.SaveDrive {
		st := s.DriveState(ctx, j.NodeID)
		if !st.Mounted {
			return Job{}, fmt.Errorf("%w: 谷歌云盘还没有挂载到这张卡，请先完成云盘授权", ErrInvalid)
		}
	}
	edits := map[int]SegmentEdit{}
	for _, e := range in.Segments {
		edits[e.Idx] = e
	}
	var manifest bytes.Buffer
	used := 0
	for i := range j.Segments {
		if e, ok := edits[j.Segments[i].Idx]; ok {
			j.Segments[i].Text = strings.TrimSpace(e.Text)
			j.Segments[i].Enabled = e.Enabled
		}
		seg := j.Segments[i]
		if !seg.Enabled || seg.Text == "" {
			continue
		}
		line, _ := json.Marshal(map[string]any{"audio": fmt.Sprintf("clips/%04d.wav", seg.Idx), "text": seg.Text, "dur": seg.End - seg.Start})
		manifest.Write(line)
		manifest.WriteByte('\n')
		used++
	}
	if used < 10 {
		return Job{}, fmt.Errorf("%w: 至少保留 10 句有文字的录音才能训练，当前 %d 句", ErrInvalid, used)
	}
	spec := specOf(j.Model)
	steps := in.Steps
	if steps == 0 {
		steps = spec.DefaultSteps
	}
	if steps < spec.MinSteps || steps > spec.MaxSteps {
		return Job{}, fmt.Errorf("%w: %s 的训练步数需在 %d～%d 之间", ErrInvalid, spec.Label, spec.MinSteps, spec.MaxSteps)
	}
	segJSON, _ := json.Marshal(j.Segments)
	at, err := s.sharedNow(ctx)
	if err != nil {
		return Job{}, err
	}
	now := at.Format(time.RFC3339Nano)
	lease := s.newLease()
	ctx, cancelLaunch := context.WithCancel(lease.bind(ctx))
	var leaseLost atomic.Bool
	onLeaseLost := func() {
		leaseLost.Store(true)
		cancelLaunch()
	}
	s.mu.Lock()
	if s.launching[id] || s.isShuttingDown() {
		s.mu.Unlock()
		cancelLaunch()
		return Job{}, ErrConflict
	}
	s.bg.Add(1)
	defer s.bg.Done()
	s.launching[id] = true
	s.launchStops[id] = watchStop{token: lease.token, cancel: onLeaseLost}
	s.mu.Unlock()
	defer func() {
		cancelLaunch()
		s.mu.Lock()
		delete(s.launching, id)
		if s.launchStops[id].token == lease.token {
			delete(s.launchStops, id)
		}
		s.mu.Unlock()
	}()
	checkVoiceName := ""
	if in.SaveServer {
		checkVoiceName = j.Name
	}
	err = s.reserveNodeWithVoiceCheck(ctx, j.NodeID, spec, id, checkVoiceName, `UPDATE training_jobs SET status = ?, message = ?, segments_json = ?, steps = ?, save_server = ?, save_drive = ?,
		drive_dataset = ?, progress_step = 0, progress_total = ?, started_at = '', error = '', owner_id = ?, owner_token = ?, owner_heartbeat_at = ?, updated_at = ? WHERE id = ? AND status = ?`,
		StatusTraining, "正在启动训练", string(segJSON), steps, b2i(in.SaveServer), b2i(in.SaveDrive), b2i(in.SaveDrive && in.DriveDataset), steps, lease.owner, lease.token, now, now, id, StatusReview)
	if err != nil {
		return Job{}, err
	}
	stopShutdown := context.AfterFunc(s.baseCtx, cancelLaunch)
	defer stopShutdown()
	stopHB := s.runOwnerHeartbeat(ctx, id, []string{StatusTraining}, onLeaseLost)
	defer stopHB()
	upCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	err = s.nodes.UploadToNode(upCtx, j.NodeID, remoteJobDir(id)+"/train_manifest.jsonl", bytes.NewReader(manifest.Bytes()))
	cancel()
	if err != nil {
		if leaseLost.Load() {
			return Job{}, fmt.Errorf("%w: 训练启动期间失去任务归属，请刷新查看", ErrConflict)
		}
		return s.rejectLaunch(ctx, id, fmt.Errorf("写入训练清单失败：%w", err))
	}
	if leaseLost.Load() {
		return Job{}, fmt.Errorf("%w: 训练启动期间失去任务归属，请刷新查看", ErrConflict)
	}
	if err := ctx.Err(); err != nil {
		return s.rejectLaunch(ctx, id, err)
	}
	if err := s.renewLease(ctx, id, StatusTraining); err != nil {
		if errors.Is(err, ErrConflict) {
			return Job{}, fmt.Errorf("%w: 训练启动期间失去任务归属，请刷新查看", ErrConflict)
		}
		return s.rejectLaunch(ctx, id, err)
	}
	out, err := s.runScript(ctx, j.NodeID, "train", id, spec, map[string]any{"model": spec.ID, "steps": steps, "language": j.Language}, launchTimeout)
	if err != nil {
		if leaseLost.Load() {
			return Job{}, fmt.Errorf("%w: 训练启动期间失去任务归属，请刷新查看", ErrConflict)
		}
		if out != nil {
			return s.rejectLaunch(ctx, id, fmt.Errorf("%w: %s", ErrInvalid, err.Error()))
		}
		stopHB()
		s.watch(id, lease)
		return Job{}, fmt.Errorf("未收到训练启动回执，正在核实显卡状态：%w", err)
	}
	dbCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	msg := fmt.Sprintf("%s 训练已启动（%d 句）", spec.Label, used)
	err = s.finishPendingLaunch(dbCtx, id, StatusTraining, msg, s.sharedNowISO(dbCtx))
	if !errors.Is(err, ErrConflict) {
		stopHB()
		s.watch(id, lease)
	}
	if err != nil {
		return Job{}, fmt.Errorf("显卡已启动训练，记录启动时间失败：%w", err)
	}
	return s.Get(dbCtx, id)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Service) watch(id string, lease ownerLease) {
	watchToken := lease.token
	if watchToken == "" {
		watchToken = "watch-" + uuid.NewString()
	}
	s.mu.Lock()
	if s.isShuttingDown() {
		s.mu.Unlock()
		s.releaseOwnerLease(lease.bind(context.Background()), id, []string{StatusTraining, StatusSaving})
		return
	}
	// 按当前活跃租约令牌去重，防止旧监控尚未完成退出清理时吞掉新租约的监控启动。
	if s.watching[id] == watchToken {
		s.mu.Unlock()
		return
	}
	s.watching[id] = watchToken
	watchCtx, watchCancel := context.WithCancel(s.baseCtx)
	s.watchStops[id] = watchStop{token: watchToken, cancel: watchCancel}
	s.bg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.bg.Done()
		defer func() {
			s.mu.Lock()
			if s.watching[id] == watchToken {
				delete(s.watching, id)
			}
			if s.watchStops[id].token == watchToken {
				delete(s.watchStops, id)
			}
			s.mu.Unlock()
			watchCancel()
		}()
		s.monitor(watchCtx, id, lease)
	}()
}

// watchStop 保存本地监控协程的取消入口，供节点确认停机或删除后打断挂起的归档传输与退避睡眠。
type watchStop struct {
	token  string
	cancel context.CancelFunc
}

// interruptWatch 取消该任务当前的本地启动或监控协程。只应在任务已按租约落为终态后调用。
func (s *Service) interruptWatch(id string) {
	s.mu.Lock()
	watchCancel := s.watchStops[id].cancel
	launchCancel := s.launchStops[id].cancel
	s.mu.Unlock()
	if watchCancel != nil {
		watchCancel()
	}
	if launchCancel != nil {
		launchCancel()
	}
}

// lostTransportThreshold 连续查询失败次数达到此值（约 3 分钟）后进入失联待核。
const lostTransportThreshold = 9

// lostTransportMessage 失联待核时写入任务说明，前端按原训练中状态显示并保留停止入口。
const lostTransportMessage = "失联待核：连续 3 分钟连不上显卡，尚未确认远端训练已停止，显卡继续保留给本任务。" +
	"恢复连接后会自动继续；也可点停止训练，或在显卡池确认停机后自动释放。"

// pendingLaunchIdleMessage 启动回执丢失转交监控后、远端回报空闲且尚在 15 分钟等待期内时写入，
// 既替代过期的「正在启动训练」或失联待核提示，也让多控制面集群模式可安全放行取消，且不刷新 updated_at 基准。
const pendingLaunchIdleMessage = "已恢复连接，显卡暂未启动训练；可点停止训练，或等待超时后自动退回草稿。"

// monitorBackoff 失联后逐步拉长巡检间隔，最长为常规间隔的 15 倍。
func monitorBackoff(failures int) time.Duration {
	if failures < lostTransportThreshold {
		return pollInterval
	}
	return pollInterval * time.Duration(min(failures-lostTransportThreshold+2, 15))
}

func (s *Service) monitor(parent context.Context, id string, lease ownerLease) {
	monCtx, monCancel := context.WithCancel(lease.bind(parent))
	defer monCancel()
	stopHB := s.runOwnerHeartbeat(monCtx, id, []string{StatusTraining, StatusSaving}, monCancel)
	defer stopHB()
	keepLease := false
	defer func() {
		if keepLease {
			return
		}
		// 监控异常退出时也主动释放，供下一次巡检续传。
		s.releaseOwnerLease(monCtx, id, []string{StatusTraining, StatusSaving})
	}()

	failures := 0
	for {
		if s.isShuttingDown() || monCtx.Err() != nil {
			return
		}
		j, err := s.Get(monCtx, id)
		if err != nil || j.lease != lease {
			return
		}
		switch j.Status {
		case StatusSaving:
			keepLease = s.save(monCtx, j)
			return
		case StatusTraining:
		default:
			return
		}
		out, err := s.runScript(monCtx, j.NodeID, "status", id, specOf(j.Model), nil, 2*time.Minute)
		if s.isShuttingDown() || monCtx.Err() != nil {
			return
		}
		var writeErr error
		var failure string
		if err != nil {
			failures++
			// 连不上不等于远端已停：节点已删除或在显卡池确认停机时立即结束任务、释放占用，不必等满失联阈值；
			// 否则满阈值后保留节点占用，标为失联待核并退避继续巡检，用户仍可从停止入口人工终止。
			missing, verifiedStopped, stateErr := s.nodeReclaimState(monCtx, j.NodeID)
			if stateErr == nil && (missing || verifiedStopped) {
				failure = "连不上显卡，且节点已确认停机或已删除，训练中断：" + core.RedactSecrets(err.Error())
			} else if failures >= lostTransportThreshold && j.Message != lostTransportMessage {
				writeErr = s.updateTrainingKeepUpdatedAt(monCtx, id, "message = ?", lostTransportMessage)
			}
		} else {
			failures = 0
			step, _ := out["step"].(float64)
			total, _ := out["total"].(float64)
			loss, _ := out["loss"].(float64)
			switch out["state"] {
			case "running":
				stage, _ := out["stage"].(string)
				if stage == "" {
					stage = "训练中"
				}
				writeErr = s.updateTraining(monCtx, id, "progress_step = ?, progress_total = ?, loss = ?, message = ?, started_at = CASE WHEN started_at = '' THEN ? ELSE started_at END",
					int(step), int(total), loss, specOf(j.Model).Label+" "+stage, s.sharedNowISO(monCtx))
			case "done":
				progressTotal := int(total)
				if progressTotal <= 0 {
					progressTotal = j.ProgressTotal
				}
				progressStep := int(total)
				if progressStep <= 0 && int(step) > 0 {
					progressStep = int(step)
				}
				if progressStep <= 0 {
					progressStep = progressTotal
				}
				writeErr = s.updateTraining(
					monCtx, id,
					"status = ?, message = ?, progress_step = ?, progress_total = ?, loss = ?, started_at = CASE WHEN started_at = '' THEN ? ELSE started_at END",
					StatusSaving, "训练完成，正在保存结果", progressStep, progressTotal, loss, s.sharedNowISO(monCtx),
				)
				if writeErr == nil {
					continue // 下一轮从已持久化的 saving 状态进入归档。
				}
			case "cancelled":
				writeErr = s.recordStopped(monCtx, id)
				if writeErr == nil {
					return
				}
			default:
				if out["state"] == "idle" && j.StartedAt == "" {
					// 回执丢失后引导命令可能仍在准备模型。等启动时限过去并确认空闲，再允许重试。
					reservedAt, ok := core.ParseUTCTimestamp(j.UpdatedAt)
					now, clockErr := s.sharedNow(monCtx)
					if clockErr != nil || (ok && now.Sub(reservedAt) < launchTimeout) {
						if j.Message != pendingLaunchIdleMessage {
							writeErr = s.updateTrainingKeepUpdatedAt(monCtx, id, "message = ?", pendingLaunchIdleMessage)
						}
						break
					}
					writeErr = s.finishPendingLaunch(monCtx, id, StatusReview, "显卡未启动训练，可以重试", "")
					if writeErr == nil {
						return
					}
					break
				}
				tail, _ := out["error_tail"].(string)
				if tail == "" {
					tail = "训练进程意外结束"
				}
				failure = "训练失败：" + tailText(tail, 1200)
			}
		}
		if failure != "" {
			writeErr = s.updateTraining(monCtx, id, "status = ?, error = ?, message = '', finished_at = ?, owner_id = '', owner_heartbeat_at = '', owner_token = ''", StatusFailed, failure, s.sharedNowISO(monCtx))
			if writeErr == nil {
				slog.Warn("训练任务失败", "job", id, "error", failure)
				return
			}
		}
		if errors.Is(writeErr, ErrConflict) {
			return
		}
		if writeErr != nil {
			if s.isShuttingDown() || monCtx.Err() != nil {
				return
			}
			slog.Warn("训练回执写入失败，将重新巡检", "job", id, "error", writeErr)
		}
		select {
		case <-monCtx.Done():
			return
		case <-s.stop:
			return
		case <-time.After(monitorBackoff(failures)):
		}
	}
}
