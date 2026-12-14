package training

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

// runScript 推送最新的节点脚本并执行一个子命令，返回脚本输出的 JSON。
func (s *Service) runScript(ctx context.Context, nodeID, sub, jobID string, spec ModelSpec, args map[string]any, timeout time.Duration) (map[string]any, error) {
	argJSON, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("训练参数无效：%w", err)
	}
	marker := "__NEXUS_VT_" + strings.ReplaceAll(uuid.NewString(), "-", "") + "__"
	// 每次执行使用独立目录，避免状态查询、手动取消和后台保存互相截断源码或覆盖日志。
	stageCmd := pythonCmd(sub, spec) + "\n" + `"$PY" "$call"/voice_train.py ` + sub + " " + shellQuote(remoteJobDir(jobID)) + " " + shellQuote(string(argJSON)) + ` 2>"$call/stderr"
rc=$?; [ $rc -ne 0 ] && { echo "` + resultMark + `{\"ok\":false,\"error\":\"训练脚本异常退出（$rc）\"}"; tail -c 1500 "$call/stderr" >&2; }; exit 0`
	if sub == "prep" || sub == "export" {
		if lease, ok := leaseFrom(ctx); ok {
			opts, _ := json.Marshal(map[string]string{"stage": sub, "token": lease.token})
			stageCmd = `export call; python3 "$call"/voice_train.py stage ` + shellQuote(remoteJobDir(jobID)) + " " + shellQuote(string(opts)) + " " + shellQuote(stageCmd)
		}
	}
	cmd := `umask 077
mkdir -p ` + remoteRoot + `/bin || exit 1
call=$(mktemp -d ` + remoteRoot + `/bin/call.XXXXXXXX) || exit 1
trap 'rm -f -- "$call/voice_train.py" "$call/stderr" "$call/asr.log"; rmdir -- "$call" 2>/dev/null || true' EXIT
cat > "$call/voice_train.py" <<'` + marker + "' || exit 1\n" + runtimes.VoiceTrainScript() + "\n" + marker + "\n" +
		stageCmd
	stdout, stderr, exitCode, err := s.nodes.ExecNodeCommand(ctx, nodeID, cmd, timeout)
	if err != nil {
		if (sub == "prep" || sub == "export") && ctx.Err() != nil {
			if lease, ok := leaseFrom(ctx); ok && lease.token != "" {
				cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				_, _ = s.runScript(cleanCtx, nodeID, "cancel", jobID, spec, map[string]any{"stage": sub, "token": lease.token}, 10*time.Second)
				cancel()
			}
		}
		return nil, fmt.Errorf("连接显卡失败：%v", err)
	}
	stdout = strings.TrimRight(stdout, "\r\n")
	last := stdout[strings.LastIndexByte(stdout, '\n')+1:]
	line, ok := strings.CutPrefix(last, resultMark)
	if !ok || exitCode != 0 {
		return nil, fmt.Errorf("显卡没有返回结果：%s", tailText(stderr+stdout, 400))
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(line), &out); err != nil {
		return nil, fmt.Errorf("显卡返回的结果无法解析")
	}
	if ok, _ := out["ok"].(bool); !ok {
		msg, _ := out["error"].(string)
		if t := strings.TrimSpace(stderr); t != "" && strings.Contains(msg, "异常退出") {
			msg += "：" + tailText(t, 600)
		}
		return out, errors.New(msg)
	}
	return out, nil
}

func tailText(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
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
	s.mu.Lock()
	if s.launching[id] || s.isShuttingDown() {
		s.mu.Unlock()
		return Job{}, ErrConflict
	}
	s.bg.Add(1)
	defer s.bg.Done()
	s.launching[id] = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.launching, id); s.mu.Unlock() }()
	lease := s.newLease()
	ctx = lease.bind(ctx)
	err = s.reserveNode(ctx, j.NodeID, spec, `UPDATE training_jobs SET status = ?, message = ?, segments_json = ?, steps = ?, save_server = ?, save_drive = ?,
		drive_dataset = ?, progress_step = 0, progress_total = ?, started_at = '', error = '', owner_id = ?, owner_token = ?, owner_heartbeat_at = ?, updated_at = ? WHERE id = ? AND status = ?`,
		StatusTraining, "正在启动训练", string(segJSON), steps, b2i(in.SaveServer), b2i(in.SaveDrive), b2i(in.SaveDrive && in.DriveDataset), steps, lease.owner, lease.token, now, now, id, StatusReview)
	if err != nil {
		return Job{}, err
	}
	ctx, cancelLaunch := context.WithCancel(ctx)
	defer cancelLaunch()
	stopShutdown := context.AfterFunc(s.baseCtx, cancelLaunch)
	defer stopShutdown()
	var leaseLost atomic.Bool
	stopHB := s.runOwnerHeartbeat(ctx, id, []string{StatusTraining}, func() {
		leaseLost.Store(true)
		cancelLaunch()
	})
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
	s.mu.Lock()
	if s.isShuttingDown() {
		s.mu.Unlock()
		s.releaseOwnerLease(lease.bind(context.Background()), id, []string{StatusTraining, StatusSaving})
		return
	}
	if s.watching[id] {
		s.mu.Unlock()
		return
	}
	s.watching[id] = true
	s.bg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.bg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.watching, id)
			s.mu.Unlock()
		}()
		s.monitor(id, lease)
	}()
}

func (s *Service) monitor(id string, lease ownerLease) {
	monCtx, monCancel := context.WithCancel(lease.bind(s.baseCtx))
	defer monCancel()
	stopHB := s.runOwnerHeartbeat(monCtx, id, []string{StatusTraining, StatusSaving}, monCancel)
	defer stopHB()
	defer func() {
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
			s.save(monCtx, j)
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
			if failures >= 9 {
				failure = "连续 3 分钟连不上显卡，训练中断（显卡可能已被回收）：" + err.Error()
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
				writeErr = s.updateTraining(monCtx, id, "status = ?, message = ?, progress_step = ?, loss = ?", StatusSaving, "训练完成，正在保存结果", int(total), loss)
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
		case <-time.After(pollInterval):
		}
	}
}
