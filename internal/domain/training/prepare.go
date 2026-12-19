package training

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func wavSeconds(b []byte) (float64, error) {
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return 0, errors.New("录音必须是 WAV")
	}
	var rate, ch, bits, format int
	dataLen := -1
	for off := 12; off <= len(b)-8; {
		id := string(b[off : off+4])
		declared := binary.LittleEndian.Uint32(b[off+4 : off+8])
		body := off + 8
		if uint64(declared) > uint64(len(b)-body) {
			return 0, errors.New("WAV 文件已损坏")
		}
		size := int(declared)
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
		off = body + size
		if size%2 != 0 && off < len(b) {
			off++
		}
	}
	if format != 1 || bits != 16 || ch < 1 || ch > 2 || rate < 16000 || rate > 48000 || dataLen <= 0 {
		return 0, errors.New("仅支持 16 位 PCM WAV（网页上传会自动转换）")
	}
	return float64(dataLen) / float64(rate*ch*2), nil
}

// modelPort 返回该节点上运行中的所选模型部署端口；没有时返回 0。
func (s *Service) modelPort(ctx context.Context, nodeID string, spec ModelSpec) int {
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT COALESCE(model_name, ''), COALESCE(params_json, '{}') FROM recipe_deployments
		WHERE node_id = ? AND mode = 'live' AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)
		ORDER BY created_at DESC`, nodeID)
	if err != nil {
		return 0
	}
	defer rows.Close()
	for rows.Next() {
		var modelName, params string
		if scanErr := rows.Scan(&modelName, &params); scanErr != nil {
			continue
		}
		if !matchesModelSpec(modelName, spec) {
			continue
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
	return 0
}

func (s *Service) nodeName(ctx context.Context, nodeID string) (string, string, error) {
	var name, status string
	err := s.store.Reader().QueryRowContext(ctx, `SELECT name, status FROM pool_nodes WHERE id = ? AND mode = 'live'`, nodeID).Scan(&name, &status)
	return name, status, err
}

// Create 保存录音并在后台开始整理（上传到卡、切句、识别文字）。
func (s *Service) Create(ctx context.Context, in CreateInput) (Job, error) {
	if err := s.requireLiveNode(ctx, strings.TrimSpace(in.NodeID)); err != nil {
		return Job{}, err
	}
	name, err := s.voices.ValidateVoiceName(ctx, in.Name)
	if err != nil {
		return Job{}, fmt.Errorf("%w: %s", ErrInvalid, strings.TrimPrefix(err.Error(), "请求参数无效: "))
	}
	nodeID := strings.TrimSpace(in.NodeID)
	nodeName, status, err := s.nodeName(ctx, nodeID)
	if err != nil {
		return Job{}, fmt.Errorf("%w: 找不到这张卡", ErrInvalid)
	}
	if status != "running" && status != "warm" {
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
	at, err := s.sharedNow(ctx)
	if err != nil {
		_ = os.RemoveAll(dir)
		return Job{}, err
	}
	now := at.Format(time.RFC3339Nano)
	lease := s.newLease()
	prepCtx, prepCancel := context.WithCancel(lease.bind(s.baseCtx))
	entry := &prepEntry{cancel: prepCancel}
	s.mu.Lock()
	if s.isShuttingDown() {
		s.mu.Unlock()
		prepCancel()
		_ = os.RemoveAll(dir)
		return Job{}, ErrConflict
	}
	s.bg.Add(1)
	s.prep[id] = entry
	s.mu.Unlock()
	err = s.reserveNode(ctx, nodeID, spec, `INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, message, source_seconds, steps, owner_id, owner_token, owner_heartbeat_at, created_at, updated_at)
		VALUES (?, 'voice', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, model, lang, name, nodeID, StatusPreparing, "正在把录音上传到显卡", sec, spec.DefaultSteps, lease.owner, lease.token, now, now, now)
	if err != nil {
		prepCancel()
		s.bg.Done()
		s.mu.Lock()
		delete(s.prep, id)
		s.mu.Unlock()
		_ = os.RemoveAll(dir)
		return Job{}, err
	}
	go func() {
		defer s.bg.Done()
		defer func() {
			prepCancel()
			s.mu.Lock()
			if s.prep[id] == entry {
				delete(s.prep, id)
			}
			s.mu.Unlock()
		}()
		s.prepare(prepCtx, entry, id, nodeID, lang)
	}()
	j, err := s.Get(ctx, id)
	if err == nil {
		j.NodeName = nodeName
	}
	return j, err
}

func (s *Service) prepare(ctx context.Context, entry *prepEntry, id, nodeID, lang string) {
	if entry.isUserCancelled() || s.isShuttingDown() || ctx.Err() != nil {
		if !entry.isUserCancelled() && s.isShuttingDown() {
			s.releaseOwnerLease(ctx, id, []string{StatusPreparing})
		}
		return
	}
	// 持续续约归属心跳：若其他副本取消了该准备任务，心跳归零会立刻反向取消本机阻塞中的上传或切句。
	stopHB := s.runOwnerHeartbeat(ctx, id, []string{StatusPreparing}, func() {
		entry.markUserCancelled()
	})
	defer stopHB()

	handleAbortOrFail := func(errMsg string) {
		if entry.isUserCancelled() {
			return
		}
		if s.isShuttingDown() {
			s.releaseOwnerLease(ctx, id, []string{StatusPreparing})
			return
		}
		dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		s.failPreparing(dbCtx, id, errMsg)
	}

	srcPath := filepath.Join(s.jobDir(id), "source.wav")
	f, err := os.Open(srcPath)
	if err != nil {
		handleAbortOrFail("本地录音文件丢失")
		return
	}
	upCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	err = s.nodes.UploadToNode(upCtx, nodeID, remoteJobDir(id)+"/source.wav", f)
	cancel()
	_ = f.Close()
	if err != nil {
		handleAbortOrFail("上传录音到显卡失败：" + err.Error())
		return
	}
	// 原始录音已完整上传至远端节点，本地副本不再需要，立即回收以防长期累积打满控制面磁盘。
	if rmErr := os.Remove(srcPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		slog.Warn("上传录音后清理本地原录音副本失败", "job", id, "path", srcPath, "error", rmErr)
	}
	if entry.isUserCancelled() || s.isShuttingDown() || ctx.Err() != nil {
		if !entry.isUserCancelled() && s.isShuttingDown() {
			s.releaseOwnerLease(ctx, id, []string{StatusPreparing})
		}
		return
	}
	if err := s.updatePreparing(ctx, id, "message = ?", "正在切分句子并识别文字（首次需准备识别环境和模型，约 1～3 分钟）"); err != nil {
		if errors.Is(err, ErrConflict) || entry.isUserCancelled() {
			return
		}
		if s.isShuttingDown() {
			s.releaseOwnerLease(ctx, id, []string{StatusPreparing})
			return
		}
		handleAbortOrFail("记录录音整理阶段失败")
		return
	}
	runCtx, cancel2 := context.WithTimeout(ctx, 25*time.Minute)
	out, err := s.runScript(runCtx, nodeID, "prep", id, Models["voxcpm2"], map[string]any{"language": lang}, 25*time.Minute)
	cancel2()
	if err != nil {
		if entry.isUserCancelled() {
			return
		}
		if errors.Is(err, errStageStopUnconfirmed) {
			if !s.isShuttingDown() {
				dbCtx, cancelDB := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				_ = s.updatePreparing(dbCtx, id, "error = ?, message = ?", core.RedactSecrets(err.Error()), "录音整理连接中断，正在确认远端进程停止")
				cancelDB()
			}
			// 远端停止尚未获明确回执，保留 preparing 与原阶段令牌 owner_token，仅释放 owner_id 交由失联巡检继续确认。
			s.releaseOwnerLease(ctx, id, []string{StatusPreparing})
			slog.Warn("录音整理失败且未确认远端进程停止，保留节点占用待巡检回收", "job", id, "error", core.RedactSecrets(err.Error()))
			return
		}
		handleAbortOrFail(err.Error())
		return
	}
	if entry.isUserCancelled() {
		return
	}
	if s.isShuttingDown() {
		s.releaseOwnerLease(ctx, id, []string{StatusPreparing})
		return
	}
	rawSegs, _ := json.Marshal(out["segments"])
	var segs []Segment
	_ = json.Unmarshal(rawSegs, &segs)
	for i := range segs {
		segs[i].Enabled = strings.TrimSpace(segs[i].Text) != ""
	}
	b, _ := json.Marshal(segs)
	dbCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	if err := s.updatePreparing(dbCtx, id, "status = ?, message = ?, segments_json = ?, owner_id = '', owner_heartbeat_at = '', owner_token = ''",
		StatusReview, fmt.Sprintf("已切成 %d 句，请检查文字后开始训练", len(segs)), string(b)); err != nil && !errors.Is(err, ErrConflict) {
		handleAbortOrFail("录音已整理，保存待审结果失败")
	}
}
