package training

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

const (
	remoteRoot     = "/content/nexus_train"
	remoteScript   = remoteRoot + "/bin/voice_train.py"
	minSourceSec   = 60
	maxSourceSec   = 15 * 60
	maxSourceBytes = 45 << 20 // 15 分钟 24kHz 单声道 16 位约 43 MB
	pollInterval   = 20 * time.Second
	resultMark     = "__NEXUS_TRAIN__"
)

var (
	jobIDRe      = regexp.MustCompile(`^train-[a-f0-9]{12}$`)
	safeFileName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,80}$`)
)

// pythonCmd 选定节点上的 Python：整理录音用独立的转写环境（首次自动创建），训练与导出用所选模型的部署环境。
func pythonCmd(sub string, spec ModelSpec) string {
	if sub == "prep" {
		return `E=/opt/nexus-envs/nexus-asr; [ -w /opt/nexus-envs ] || E="$HOME/.local/opt/nexus-envs/nexus-asr"; PY="$E/bin/python"
if ! "$PY" -c "import funasr, librosa, soundfile, torch" >/dev/null 2>&1; then
  command -v uv >/dev/null 2>&1 || python3 -m pip install -q uv >/dev/null 2>&1
  uv venv -q --python 3.11 "$E" >/dev/null 2>&1; uv pip install -q --python "$PY" torch torchaudio funasr librosa soundfile >/tmp/nexus_asr_env.log 2>&1 || { echo "` + resultMark + `{\"ok\":false,\"error\":\"创建语音识别环境失败\"}"; tail -c 800 /tmp/nexus_asr_env.log >&2; exit 0; }
fi`
	}
	return `PY=/opt/nexus-envs/` + spec.Env + `/bin/python; [ -x "$PY" ] || PY="$HOME/.local/opt/nexus-envs/` + spec.Env + `/bin/python"; [ -x "$PY" ] || { echo "` + resultMark + `{\"ok\":false,\"error\":\"这张卡上没有 ` + spec.Label + ` 运行环境，请先部署 ` + spec.Label + `\"}"; exit 0; }`
}

func specOf(model string) ModelSpec {
	if m, ok := Models[model]; ok {
		return m
	}
	return Models["voxcpm2"]
}

// Service 训练任务服务。
type Service struct {
	store   *db.Store
	nodes   NodeOps
	drive   DriveMounter
	voices  VoiceRegistry
	dataDir string
	mode    core.RuntimeMode

	mu       sync.Mutex
	watching map[string]bool
	bg       sync.WaitGroup
	stop     chan struct{}
}

func NewService(store *db.Store, nodes NodeOps, drive DriveMounter, voices VoiceRegistry, dataDir string, mode core.RuntimeMode) *Service {
	return &Service{store: store, nodes: nodes, drive: drive, voices: voices, dataDir: filepath.Join(dataDir, "training"),
		mode: mode, watching: map[string]bool{}, stop: make(chan struct{})}
}

func (s *Service) jobDir(id string) string { return filepath.Join(s.dataDir, id) }
func remoteJobDir(id string) string        { return remoteRoot + "/" + id }

// Start 服务启动后恢复监控未结束的任务。
func (s *Service) Start(ctx context.Context) {
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT id, status FROM training_jobs WHERE status IN (?, ?, ?)`, StatusPreparing, StatusTraining, StatusSaving)
	if err != nil {
		return
	}
	type pend struct{ id, status string }
	var list []pend
	for rows.Next() {
		var p pend
		if rows.Scan(&p.id, &p.status) == nil {
			list = append(list, p)
		}
	}
	_ = rows.Close()
	for _, p := range list {
		if p.status == StatusPreparing {
			s.fail(ctx, p.id, "服务重启打断了录音整理，请删除任务后重新上传")
			continue
		}
		s.watch(p.id)
	}
}

// Shutdown 停止后台监控（训练进程在显卡上独立运行，不受影响，重启后自动接着监控）。
func (s *Service) Shutdown() {
	if mounts, ok := s.drive.(interface{ CloseDriveMounts() }); ok {
		mounts.CloseDriveMounts()
	}
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	done := make(chan struct{})
	go func() { s.bg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
}

func wavSeconds(b []byte) (float64, error) {
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return 0, errors.New("录音必须是 WAV")
	}
	var rate, ch, bits, format int
	dataLen := -1
	for off := 12; off+8 <= len(b); {
		id := string(b[off : off+4])
		size := int(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		body := off + 8
		if body+size > len(b) {
			if id != "data" {
				return 0, errors.New("WAV 文件已损坏")
			}
			size = len(b) - body
		}
		switch id {
		case "fmt ":
			if size < 16 {
				return 0, errors.New("WAV 格式块无效")
			}
			format = int(binary.LittleEndian.Uint16(b[body:]))
			ch = int(binary.LittleEndian.Uint16(b[body+2:]))
			rate = int(binary.LittleEndian.Uint32(b[body+4:]))
			bits = int(binary.LittleEndian.Uint16(b[body+14:]))
		case "data":
			dataLen = size
		}
		off = body + size + size%2
	}
	if format != 1 || bits != 16 || ch < 1 || ch > 2 || rate < 16000 || rate > 48000 || dataLen <= 0 {
		return 0, errors.New("仅支持 16 位 PCM WAV（网页上传会自动转换）")
	}
	return float64(dataLen) / float64(rate*ch*2), nil
}

// modelPort 返回该节点上运行中的所选模型部署端口；没有时返回 0。
func (s *Service) modelPort(ctx context.Context, nodeID string, spec ModelSpec) int {
	var params string
	err := s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(params_json, '{}') FROM recipe_deployments
		WHERE node_id = ? AND LOWER(model_name) LIKE ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)
		ORDER BY created_at DESC LIMIT 1`, nodeID, spec.DeployLike).Scan(&params)
	if err != nil {
		return 0
	}
	var p struct {
		Port any `json:"port"`
	}
	_ = json.Unmarshal([]byte(params), &p)
	switch v := p.Port.(type) {
	case float64:
		if v > 0 && v < 65536 {
			return int(v)
		}
	case string:
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 && n < 65536 {
			return n
		}
	}
	return 8090
}

func (s *Service) nodeName(ctx context.Context, nodeID string) (string, string, error) {
	var name, status string
	err := s.store.Reader().QueryRowContext(ctx, `SELECT name, status FROM pool_nodes WHERE id = ?`, nodeID).Scan(&name, &status)
	return name, status, err
}

// Create 保存录音并在后台开始整理（上传到卡、切句、识别文字）。
func (s *Service) Create(ctx context.Context, in CreateInput) (Job, error) {
	name, err := s.voices.ValidateVoiceName(ctx, in.Name)
	if err != nil {
		return Job{}, fmt.Errorf("%w: %s", ErrInvalid, strings.TrimPrefix(err.Error(), "请求参数无效: "))
	}
	nodeID := strings.TrimSpace(in.NodeID)
	nodeName, status, err := s.nodeName(ctx, nodeID)
	if err != nil {
		return Job{}, fmt.Errorf("%w: 找不到这张卡", ErrInvalid)
	}
	if status != "running" {
		return Job{}, fmt.Errorf("%w: 这张卡当前不在运行中", ErrInvalid)
	}
	model := in.Model
	if model == "" {
		model = "voxcpm2"
	}
	spec, ok := Models[model]
	if !ok {
		return Job{}, fmt.Errorf("%w: 不支持训练这个模型", ErrInvalid)
	}
	if s.modelPort(ctx, nodeID, spec) == 0 {
		hint := spec.Label
		if model == "qwen3tts" {
			hint = "Qwen3-TTS CustomVoice 或 VoiceDesign"
		}
		return Job{}, fmt.Errorf("%w: 这张卡上还没有部署 %s，请先到模型配方广场把它部署到这张卡", ErrInvalid, hint)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(in.AudioB64))
	if err != nil {
		return Job{}, fmt.Errorf("%w: 录音数据不是有效的 base64", ErrInvalid)
	}
	if len(raw) > maxSourceBytes {
		return Job{}, fmt.Errorf("%w: 录音过大，请控制在 15 分钟以内", ErrInvalid)
	}
	sec, err := wavSeconds(raw)
	if err != nil {
		return Job{}, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	if sec < minSourceSec || sec > maxSourceSec+1 {
		return Job{}, fmt.Errorf("%w: 录音时长需在 1～15 分钟之间（建议 5～10 分钟），当前 %.0f 秒", ErrInvalid, sec)
	}
	lang := in.Language
	if lang == "" {
		lang = "auto"
	}
	id := "train-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	dir := s.jobDir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Job{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "source.wav"), raw, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return Job{}, err
	}
	now := core.UTCNowISO()
	err = s.reserveNode(ctx, nodeID, `INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, message, source_seconds, steps, created_at, updated_at)
		VALUES (?, 'voice', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, model, lang, name, nodeID, StatusPreparing, "正在把录音上传到显卡", sec, spec.DefaultSteps, now, now)
	if err != nil {
		_ = os.RemoveAll(dir)
		return Job{}, err
	}
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		s.prepare(context.Background(), id, nodeID, lang)
	}()
	j, err := s.Get(ctx, id)
	if err == nil {
		j.NodeName = nodeName
	}
	return j, err
}

func shellQuote(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }

// runScript 推送最新的节点脚本并执行一个子命令，返回脚本输出的 JSON。
func (s *Service) runScript(ctx context.Context, nodeID, sub, jobID string, spec ModelSpec, args map[string]any, timeout time.Duration) (map[string]any, error) {
	argJSON, _ := json.Marshal(args)
	marker := "__NEXUS_VT_" + strings.ReplaceAll(uuid.NewString(), "-", "") + "__"
	cmd := "mkdir -p " + remoteRoot + "/bin && cat > " + remoteScript + " <<'" + marker + "'\n" + runtimes.VoiceTrainScript() + "\n" + marker + "\n" +
		pythonCmd(sub, spec) + "\n\"$PY\" " + remoteScript + " " + sub + " " + shellQuote(remoteJobDir(jobID)) + " " + shellQuote(string(argJSON)) + " 2>/tmp/nexus_train_" + sub + ".err\n" +
		`rc=$?; [ $rc -ne 0 ] && { echo "` + resultMark + `{\"ok\":false,\"error\":\"训练脚本异常退出（$rc）\"}"; tail -c 1500 /tmp/nexus_train_` + sub + `.err >&2; }; exit 0`
	stdout, stderr, _, err := s.nodes.ExecNodeCommand(ctx, nodeID, cmd, timeout)
	if err != nil {
		return nil, fmt.Errorf("连接显卡失败：%v", err)
	}
	idx := strings.LastIndex(stdout, resultMark)
	if idx < 0 {
		return nil, fmt.Errorf("显卡没有返回结果：%s", tailText(stderr+stdout, 400))
	}
	line := stdout[idx+len(resultMark):]
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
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

func (s *Service) update(ctx context.Context, id, set string, args ...any) error {
	args = append(args, core.UTCNowISO(), id)
	return db.RunWithRetry(ctx, 3, func() error {
		_, e := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs SET `+set+`, updated_at = ? WHERE id = ?`, args...)
		return e
	})
}

// 轮询和停止命令的回执都可能迟到，只允许它们修改仍在训练中的任务。
func (s *Service) updateTraining(ctx context.Context, id, set string, args ...any) error {
	args = append(args, core.UTCNowISO(), id, StatusTraining)
	return db.RunWithRetry(ctx, 3, func() error {
		res, err := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs SET `+set+`, updated_at = ? WHERE id = ? AND status = ?`, args...)
		if err != nil {
			return err
		}
		changed, err := res.RowsAffected()
		if err == nil && changed == 0 {
			return fmt.Errorf("%w: 训练状态已变化，请刷新查看", ErrConflict)
		}
		return err
	})
}

func (s *Service) fail(ctx context.Context, id, msg string) {
	slog.Warn("训练任务失败", "job", id, "error", msg)
	s.update(ctx, id, "status = ?, error = ?, message = '', finished_at = ?", StatusFailed, msg, core.UTCNowISO())
}

func (s *Service) prepare(ctx context.Context, id, nodeID, lang string) {
	f, err := os.Open(filepath.Join(s.jobDir(id), "source.wav"))
	if err != nil {
		s.fail(ctx, id, "本地录音文件丢失")
		return
	}
	upCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	err = s.nodes.UploadToNode(upCtx, nodeID, remoteJobDir(id)+"/source.wav", f)
	cancel()
	_ = f.Close()
	if err != nil {
		s.fail(ctx, id, "上传录音到显卡失败："+err.Error())
		return
	}
	s.update(ctx, id, "message = ?", "正在切分句子并识别文字（首次需准备识别环境和模型，约 1～3 分钟）")
	runCtx, cancel2 := context.WithTimeout(ctx, 25*time.Minute)
	out, err := s.runScript(runCtx, nodeID, "prep", id, Models["voxcpm2"], map[string]any{"language": lang}, 25*time.Minute)
	cancel2()
	if err != nil {
		s.fail(ctx, id, err.Error())
		return
	}
	rawSegs, _ := json.Marshal(out["segments"])
	var segs []Segment
	_ = json.Unmarshal(rawSegs, &segs)
	for i := range segs {
		segs[i].Enabled = strings.TrimSpace(segs[i].Text) != ""
	}
	b, _ := json.Marshal(segs)
	s.update(ctx, id, "status = ?, message = ?, segments_json = ?", StatusReview, fmt.Sprintf("已切成 %d 句，请检查文字后开始训练", len(segs)), string(b))
}

const jobCols = `j.id, j.kind, j.model, j.language, j.name, j.node_id, COALESCE(n.name, ''), j.status, j.message, j.source_seconds, j.segments_json, j.steps,
	j.save_server, j.save_drive, j.drive_dataset, j.progress_step, j.progress_total, j.loss, j.error, j.voice_id, j.drive_path,
	j.lora_bytes, j.started_at, j.finished_at, j.created_at, j.updated_at`

func (s *Service) scanJob(row interface{ Scan(...any) error }, withSegments bool) (Job, error) {
	var j Job
	var segs string
	var ss, sd, dd int
	err := row.Scan(&j.ID, &j.Kind, &j.Model, &j.Language, &j.Name, &j.NodeID, &j.NodeName, &j.Status, &j.Message, &j.SourceSeconds, &segs, &j.Steps,
		&ss, &sd, &dd, &j.ProgressStep, &j.ProgressTotal, &j.Loss, &j.Error, &j.VoiceID, &j.DrivePath,
		&j.LoraBytes, &j.StartedAt, &j.FinishedAt, &j.CreatedAt, &j.UpdatedAt)
	if err != nil {
		return j, err
	}
	j.SaveServer, j.SaveDrive, j.DriveDataset = ss == 1, sd == 1, dd == 1
	var list []Segment
	_ = json.Unmarshal([]byte(segs), &list)
	j.SegmentCount = len(list)
	if withSegments {
		j.Segments = list
	}
	if _, err := os.Stat(filepath.Join(s.jobDir(j.ID), "sample.wav")); err == nil {
		j.HasSample = true
	}
	return j, nil
}

func (s *Service) Get(ctx context.Context, id string) (Job, error) {
	if !jobIDRe.MatchString(id) {
		return Job{}, ErrNotFound
	}
	j, err := s.scanJob(s.store.Reader().QueryRowContext(ctx, `SELECT `+jobCols+` FROM training_jobs j LEFT JOIN pool_nodes n ON n.id = j.node_id WHERE j.id = ?`, id), true)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	return j, err
}

func (s *Service) List(ctx context.Context) ([]Job, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT `+jobCols+` FROM training_jobs j LEFT JOIN pool_nodes n ON n.id = j.node_id ORDER BY j.created_at DESC LIMIT 100`)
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

// StartTraining 按用户修改后的文字写训练清单并在显卡上启动训练。
func (s *Service) StartTraining(ctx context.Context, id string, in StartInput) (Job, error) {
	j, err := s.Get(ctx, id)
	if err != nil {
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
	err = s.reserveNode(ctx, j.NodeID, `UPDATE training_jobs SET status = ?, message = ?, segments_json = ?, steps = ?, save_server = ?, save_drive = ?,
		drive_dataset = ?, progress_step = 0, progress_total = ?, started_at = '', error = '', updated_at = ? WHERE id = ? AND status = ?`,
		StatusTraining, "正在启动训练", string(segJSON), steps, b2i(in.SaveServer), b2i(in.SaveDrive), b2i(in.SaveDrive && in.DriveDataset), steps, core.UTCNowISO(), id, StatusReview)
	if err != nil {
		return Job{}, err
	}
	upCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	err = s.nodes.UploadToNode(upCtx, j.NodeID, remoteJobDir(id)+"/train_manifest.jsonl", bytes.NewReader(manifest.Bytes()))
	cancel()
	if err != nil {
		return s.rejectLaunch(ctx, id, fmt.Errorf("写入训练清单失败：%w", err))
	}
	if err := ctx.Err(); err != nil {
		return s.rejectLaunch(ctx, id, err)
	}
	out, err := s.runScript(ctx, j.NodeID, "train", id, spec, map[string]any{"model": spec.ID, "steps": steps, "language": j.Language}, launchTimeout)
	if err != nil {
		if out != nil {
			return s.rejectLaunch(ctx, id, fmt.Errorf("%w: %s", ErrInvalid, err.Error()))
		}
		s.watch(id)
		return Job{}, fmt.Errorf("未收到训练启动回执，正在核实显卡状态：%w", err)
	}
	dbCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	msg := fmt.Sprintf("%s 训练已启动（%d 句）", spec.Label, used)
	err = s.finishPendingLaunch(dbCtx, id, StatusTraining, msg, core.UTCNowISO())
	s.watch(id)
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

func (s *Service) watch(id string) {
	s.mu.Lock()
	if s.watching[id] {
		s.mu.Unlock()
		return
	}
	s.watching[id] = true
	s.mu.Unlock()
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.watching, id)
			s.mu.Unlock()
		}()
		s.monitor(id)
	}()
}

func (s *Service) monitor(id string) {
	ctx := context.Background()
	failures := 0
	for {
		j, err := s.Get(ctx, id)
		if err != nil {
			return
		}
		switch j.Status {
		case StatusSaving:
			s.save(ctx, j)
			return
		case StatusTraining:
		default:
			return
		}
		out, err := s.runScript(ctx, j.NodeID, "status", id, specOf(j.Model), nil, 2*time.Minute)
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
				writeErr = s.updateTraining(ctx, id, "progress_step = ?, progress_total = ?, loss = ?, message = ?, started_at = CASE WHEN started_at = '' THEN ? ELSE started_at END",
					int(step), int(total), loss, specOf(j.Model).Label+" "+stage, core.UTCNowISO())
			case "done":
				writeErr = s.updateTraining(ctx, id, "status = ?, message = ?, progress_step = ?, loss = ?", StatusSaving, "训练完成，正在保存结果", int(total), loss)
				if writeErr == nil {
					continue // 下一轮从已持久化的 saving 状态进入归档。
				}
			case "cancelled":
				writeErr = s.recordStopped(ctx, id)
				if writeErr == nil {
					return
				}
			default:
				if out["state"] == "idle" && j.StartedAt == "" {
					// 回执丢失后引导命令可能仍在准备模型。等启动时限过去并确认空闲，再允许重试。
					reservedAt, err := time.Parse(time.RFC3339, j.UpdatedAt)
					if err == nil && time.Since(reservedAt) < launchTimeout {
						break
					}
					writeErr = s.finishPendingLaunch(ctx, id, StatusReview, "显卡未启动训练，可以重试", "")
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
			writeErr = s.updateTraining(ctx, id, "status = ?, error = ?, message = '', finished_at = ?", StatusFailed, failure, core.UTCNowISO())
			if writeErr == nil {
				slog.Warn("训练任务失败", "job", id, "error", failure)
				return
			}
		}
		if errors.Is(writeErr, ErrConflict) {
			return
		}
		if writeErr != nil {
			slog.Warn("训练回执写入失败，将重新巡检", "job", id, "error", writeErr)
		}
		select {
		case <-s.stop:
			return
		case <-time.After(pollInterval):
		}
	}
}

// save 在显卡上导出结果（含试听），按选择下载到服务器并登记音色、复制到谷歌云盘。
func (s *Service) save(ctx context.Context, j Job) {
	if j.VoiceID == "" {
		j.VoiceID = "voice-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		if err := s.update(ctx, j.ID, "voice_id = ?", j.VoiceID); err != nil {
			s.fail(ctx, j.ID, "保存训练音色编号失败："+err.Error())
			return
		}
	}
	spec := specOf(j.Model)
	var registered bool
	if j.SaveServer {
		var err error
		registered, err = s.registeredArchive(ctx, j, spec)
		if err != nil {
			s.fail(ctx, j.ID, "核对训练音色失败："+err.Error())
			return
		}
		if registered {
			size, err := localArchiveSize(s.voices.VoiceLoraDir(j.VoiceID), spec, j.LoraBytes)
			if err != nil {
				s.fail(ctx, j.ID, "读取已登记训练结果失败："+err.Error())
				return
			}
			if size > 0 {
				var notes []string
				if j.SaveDrive && j.DrivePath == "" {
					notes = append(notes, "重启前的云盘保存结果未能确认，请到云盘核对")
				}
				s.finishArchive(ctx, j, spec, j.DrivePath, size, notes)
				return
			}
		}
	}
	args := map[string]any{"voice_id": j.VoiceID, "port": s.modelPort(ctx, j.NodeID, spec)}
	if j.SaveDrive && j.DrivePath == "" && !registered {
		args["drive_dir"] = j.Name + "-" + time.Now().In(time.FixedZone("CST", 8*3600)).Format("20060102-1504")
		args["drive_dataset"] = j.DriveDataset
	}
	out, err := s.runScript(ctx, j.NodeID, "export", j.ID, spec, args, 40*time.Minute)
	if err != nil {
		s.fail(ctx, j.ID, "导出训练结果失败："+err.Error())
		return
	}
	var notes []string
	drivePath, _ := out["drive_path"].(string)
	if drivePath == "" {
		drivePath = j.DrivePath
	}
	if de, _ := out["drive_error"].(string); de != "" {
		notes = append(notes, "云盘保存失败："+de)
	}
	if se, _ := out["sample_error"].(string); se != "" {
		notes = append(notes, "试听生成失败")
	}
	if registered && j.SaveDrive && j.DrivePath == "" {
		notes = append(notes, "重启前的云盘保存结果未能确认，请到云盘核对")
	}
	dir := s.jobDir(j.ID)
	var sample []byte
	if f, err := os.Create(filepath.Join(dir, "sample.wav.part")); err == nil {
		dErr := s.nodes.DownloadFromNode(ctx, j.NodeID, remoteJobDir(j.ID)+"/out/sample.wav", f)
		_ = f.Close()
		if dErr == nil {
			_ = os.Rename(filepath.Join(dir, "sample.wav.part"), filepath.Join(dir, "sample.wav"))
			sample, _ = os.ReadFile(filepath.Join(dir, "sample.wav"))
		} else {
			_ = os.Remove(filepath.Join(dir, "sample.wav.part"))
		}
	}
	var loraBytes int64
	if files, ok := out["files"].(map[string]any); ok {
		if w, ok := files[spec.WeightFile].(map[string]any); ok {
			sz, _ := w["size"].(float64)
			loraBytes = int64(sz)
		}
	}
	if j.SaveServer {
		vdir := s.voices.VoiceLoraDir(j.VoiceID)
		if vdir == "" {
			s.fail(ctx, j.ID, "服务器未配置音色存放目录")
			return
		}
		if err := os.MkdirAll(filepath.Dir(vdir), 0o700); err != nil {
			s.fail(ctx, j.ID, "创建归档父目录失败："+err.Error())
			return
		}
		stage, err := os.MkdirTemp(filepath.Dir(vdir), ".nexus-archive-")
		if err != nil {
			s.fail(ctx, j.ID, "创建归档暂存目录失败："+err.Error())
			return
		}
		defer os.RemoveAll(stage)
		if err := s.downloadLora(ctx, j, out, stage); err != nil {
			s.fail(ctx, j.ID, "下载训练结果到服务器失败："+err.Error())
			return
		}
		// 下载可能持续数十分钟，其他请求可能在这段时间内登记了同名音色。
		registered, err = s.registeredArchive(ctx, j, spec)
		if err != nil {
			s.fail(ctx, j.ID, "核对训练音色失败："+err.Error())
			return
		}
		if !registered {
			// 登记音色后即使进程中断，恢复时也能核对权重大小并保留云盘回执。
			if err := s.update(ctx, j.ID, "lora_bytes = ?, drive_path = ?", loraBytes, drivePath); err != nil {
				s.fail(ctx, j.ID, "保存训练归档信息失败："+err.Error())
				return
			}
		}
		newDirectory, err := publishArchive(stage, vdir, registered)
		if err != nil {
			s.fail(ctx, j.ID, "发布训练权重失败："+err.Error())
			return
		}
		if !registered {
			if _, err := s.voices.RegisterTrainedVoice(ctx, j.VoiceID, j.Name, spec.Label+" 训练任务 "+j.ID, spec.ID, sample); err != nil {
				if newDirectory != nil {
					err = errors.Join(err, s.discardUnregisteredArchive(ctx, j, vdir, newDirectory))
				}
				s.fail(ctx, j.ID, "登记音色失败："+err.Error())
				return
			}
		}
	}
	s.finishArchive(ctx, j, spec, drivePath, loraBytes, notes)
}

func (s *Service) finishArchive(ctx context.Context, j Job, spec ModelSpec, drivePath string, loraBytes int64, notes []string) {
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
	if err := s.update(ctx, j.ID, "status = ?, message = ?, voice_id = ?, drive_path = ?, lora_bytes = ?, finished_at = ?",
		StatusDone, msg, voiceID, drivePath, loraBytes, core.UTCNowISO()); err != nil {
		slog.Error("记录训练归档完成状态失败", "job", j.ID, "error", err)
	}
}

func (s *Service) downloadLora(ctx context.Context, j Job, out map[string]any, tmp string) error {
	files, _ := out["files"].(map[string]any)
	for name := range files {
		if name == "sample.wav" || !safeFileName.MatchString(name) {
			continue
		}
		f, err := os.Create(filepath.Join(tmp, name))
		if err != nil {
			return err
		}
		dctx, cancel := context.WithTimeout(ctx, 90*time.Minute)
		err = s.nodes.DownloadFromNode(dctx, j.NodeID, remoteJobDir(j.ID)+"/out/"+name, f)
		cancel()
		err = errors.Join(err, f.Close())
		if err != nil {
			return err
		}
		if meta, ok := files[name].(map[string]any); ok {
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

// Cancel 停止训练。
func (s *Service) Cancel(ctx context.Context, id string) error {
	j, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if j.Status != StatusTraining {
		return fmt.Errorf("%w: 只能停止训练中的任务", ErrConflict)
	}
	if j.StartedAt == "" {
		return fmt.Errorf("%w: 正在确认训练是否启动，请稍后重试", ErrConflict)
	}
	out, err := s.runScript(ctx, j.NodeID, "cancel", id, specOf(j.Model), nil, 2*time.Minute)
	if err != nil {
		return err
	}
	if stopped, ok := out["stopped"].(bool); ok && !stopped {
		return fmt.Errorf("%w: 显卡上的训练已结束，请刷新查看结果", ErrConflict)
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err = s.recordStopped(dbCtx, id)
	if err != nil && !errors.Is(err, ErrConflict) {
		return fmt.Errorf("显卡已确认停止训练，记录停止状态失败：%w", err)
	}
	return err
}

func (s *Service) recordStopped(ctx context.Context, id string) error {
	err := s.updateTraining(ctx, id, "status = ?, message = '已停止', finished_at = ?", StatusCancelled, core.UTCNowISO())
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
	res, err := s.store.SQL.ExecContext(ctx, `DELETE FROM training_jobs WHERE id = ? AND status NOT IN (?, ?, ?)`,
		id, StatusPreparing, StatusTraining, StatusSaving)
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("%w: 任务进行中，请先停止", ErrConflict)
	}
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	_, _ = s.runScript(cctx, j.NodeID, "cleanup", id, specOf(j.Model), nil, 80*time.Second)
	cancel()
	_ = os.RemoveAll(s.jobDir(id))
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

// Sample 返回训练完成后的试听录音。
func (s *Service) Sample(ctx context.Context, id string) ([]byte, error) {
	if !jobIDRe.MatchString(id) {
		return nil, ErrNotFound
	}
	b, err := os.ReadFile(filepath.Join(s.jobDir(id), "sample.wav"))
	if err != nil {
		return nil, ErrNotFound
	}
	return b, nil
}

// LoraFile 返回训练结果文件路径（供下载）。
func (s *Service) LoraFile(ctx context.Context, id string) (string, string, error) {
	j, err := s.Get(ctx, id)
	if err != nil {
		return "", "", err
	}
	dir := s.voices.VoiceLoraDir(j.VoiceID)
	p := filepath.Join(dir, specOf(j.Model).WeightFile)
	if dir == "" {
		return "", "", ErrNotFound
	}
	if _, err := os.Stat(p); err != nil {
		return "", "", ErrNotFound
	}
	return p, j.Name + "-" + j.Model + "-" + specOf(j.Model).WeightFile, nil
}

type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > l.n {
		return 0, errors.New("文件过大")
	}
	l.n -= len(p)
	return l.w.Write(p)
}

// DriveState 查询这张卡是否已挂载谷歌云盘。
func (s *Service) DriveState(ctx context.Context, nodeID string) DriveStatus {
	stdout, _, _, err := s.nodes.ExecNodeCommand(ctx, nodeID, `test -d /content/drive/MyDrive && echo MOUNTED || echo NO`, 45*time.Second)
	if err != nil {
		return DriveStatus{Message: "连接显卡失败：" + err.Error()}
	}
	if strings.Contains(stdout, "MOUNTED") {
		return DriveStatus{Mounted: true, Message: "谷歌云盘已挂载"}
	}
	return DriveStatus{Message: "谷歌云盘未挂载"}
}

// BeginDrive 开始挂载谷歌云盘，返回需要用户打开的授权链接。
func (s *Service) BeginDrive(ctx context.Context, nodeID string) (DriveStatus, error) {
	if st := s.DriveState(ctx, nodeID); st.Mounted {
		return st, nil
	}
	if s.drive == nil {
		return DriveStatus{}, fmt.Errorf("%w: 当前环境不支持挂载谷歌云盘", ErrInvalid)
	}
	url, err := s.drive.BeginDriveMount(ctx, nodeID)
	if err != nil {
		return DriveStatus{}, err
	}
	if url == "" {
		return s.DriveState(ctx, nodeID), nil
	}
	return DriveStatus{AuthURL: url, Pending: true, Message: "请在新窗口打开谷歌授权页并同意，完成后点「我已授权」"}, nil
}

// FinishDrive 用户完成授权后继续挂载。
func (s *Service) FinishDrive(ctx context.Context, nodeID string) (DriveStatus, error) {
	if s.drive == nil {
		return DriveStatus{}, fmt.Errorf("%w: 当前环境不支持挂载谷歌云盘", ErrInvalid)
	}
	if err := s.drive.FinishDriveMount(ctx, nodeID); err != nil {
		return DriveStatus{}, err
	}
	st := s.DriveState(ctx, nodeID)
	if !st.Mounted {
		return st, fmt.Errorf("%w: 云盘仍未挂载，请确认已在谷歌授权页点了「允许」后重试", ErrInvalid)
	}
	return st, nil
}
