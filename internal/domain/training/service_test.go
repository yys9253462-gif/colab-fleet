package training_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/training"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func wav(seconds float64, rate int) []byte {
	data := make([]byte, int(seconds*float64(rate))*2)
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+len(data)))
	b.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(rate), uint32(rate * 2), uint16(2), uint16(16)} {
		_ = binary.Write(&b, binary.LittleEndian, v)
	}
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(data)))
	b.Write(data)
	return b.Bytes()
}

// fakeNode 模拟显卡：记录上传文件，按子命令返回脚本结果。
type fakeNode struct {
	mu      sync.Mutex
	files   map[string][]byte
	cmds    []string
	polls   int
	failSub string
}

func (f *fakeNode) ExecNodeCommand(_ context.Context, _ string, cmd string, _ time.Duration) (string, string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, cmd)
	sub := ""
	for _, s := range []string{" prep ", " train ", " status ", " export ", " cancel ", " cleanup "} {
		if strings.Contains(cmd, "voice_train.py"+s) {
			sub = strings.TrimSpace(s)
		}
	}
	if strings.HasPrefix(cmd, "test -d /content/drive") {
		return "NO\n", "", 0, nil
	}
	if sub == f.failSub && sub != "" {
		return `__NEXUS_TRAIN__{"ok":false,"error":"模拟失败"}` + "\n", "", 0, nil
	}
	switch sub {
	case "prep":
		parts := make([]string, 12)
		for i := range parts {
			parts[i] = fmt.Sprintf(`{"idx":%d,"start":0,"end":3,"text":"第%d句文字"}`, i, i)
		}
		return `__NEXUS_TRAIN__{"ok":true,"total_sec":120,"segments":[` + strings.Join(parts, ",") + "]}\n", "", 0, nil
	case "train":
		return `__NEXUS_TRAIN__{"ok":true,"steps":200,"batch":2}` + "\n", "", 0, nil
	case "status":
		f.polls++
		if f.polls < 2 {
			return `__NEXUS_TRAIN__{"ok":true,"state":"running","step":50,"total":200,"loss":0.7}` + "\n", "", 0, nil
		}
		return `__NEXUS_TRAIN__{"ok":true,"state":"done","step":200,"total":200,"loss":0.6}` + "\n", "", 0, nil
	case "export":
		f.files["/content/nexus_train/x/out/lora_weights.safetensors"] = []byte("LORA")
		return fmt.Sprintf(`__NEXUS_TRAIN__{"ok":true,"files":{"lora_weights.safetensors":{"size":4},"lora_config.json":{"size":2},"sample.wav":{"size":%d}}}`, len(wav(1, 16000))) + "\n", "", 0, nil
	case "cancel", "cleanup":
		return `__NEXUS_TRAIN__{"ok":true}` + "\n", "", 0, nil
	}
	return "", "", 0, errors.New("unexpected command")
}

func (f *fakeNode) UploadToNode(_ context.Context, _ string, p string, r io.Reader) error {
	b, err := io.ReadAll(r)
	f.mu.Lock()
	f.files[p] = b
	f.mu.Unlock()
	return err
}

func (f *fakeNode) DownloadFromNode(_ context.Context, _ string, p string, w io.Writer) error {
	switch {
	case strings.HasSuffix(p, "lora_weights.safetensors"):
		_, err := w.Write([]byte("LORA"))
		return err
	case strings.HasSuffix(p, "lora_config.json"):
		_, err := w.Write([]byte("{}"))
		return err
	case strings.HasSuffix(p, "sample.wav"):
		_, err := w.Write(wav(1, 16000))
		return err
	}
	return errors.New("no such file")
}

type gwAdapter struct{ gw *gateway.Service }

func (a gwAdapter) ValidateVoiceName(ctx context.Context, n string) (string, error) {
	return a.gw.ValidateVoiceName(ctx, n)
}
func (a gwAdapter) RegisterTrainedVoice(ctx context.Context, id, name, note, model string, sample []byte) (training.VoiceProfileRef, error) {
	v, err := a.gw.RegisterTrainedVoice(ctx, id, name, note, model, sample)
	return training.VoiceProfileRef{ID: v.ID, Name: v.Name}, err
}
func (a gwAdapter) VoiceLoraDir(id string) string { return a.gw.VoiceLoraDir(id) }

func setup(t *testing.T) (*training.Service, *gateway.Service, *db.Store, *fakeNode, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dir, "t.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := core.UTCNowISO()
	mustExec := func(q string, a ...any) {
		if _, err := store.SQL.Exec(q, a...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at)
		VALUES ('acc1','a','a@example.test','pro_plus','compute','active',100,100,1,?,?)`, now, now)
	mustExec(`INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb, gpu_util_percent,
		cu_per_hour, status, endpoint_url, mode, verified_stopped, last_heartbeat_at, created_at, updated_at)
		VALUES ('node1','卡1','colab','acc1','G4',96,0,200,0,0,12,'running','','live',0,?,?,?)`, now, now, now)
	mustExec(`INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, params_json, model_name, mode, created_at)
		VALUES ('dep1','model-voxcpm2','VoxCPM2','node1','running','{"port":8091}','openbmb/VoxCPM2','live',?)`, now)
	node := &fakeNode{files: map[string][]byte{}}
	gw := gateway.NewService(store, gateway.WithVoiceLoras(filepath.Join(dir, "voice_loras"), nil))
	svc := training.NewService(store, node, nil, gwAdapter{gw: gw}, dir, core.ModeLive)
	t.Cleanup(svc.Shutdown)
	return svc, gw, store, node, dir
}

func waitStatus(t *testing.T, svc *training.Service, id, want string) training.Job {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		j, err := svc.Get(context.Background(), id)
		if err == nil && j.Status == want {
			return j
		}
		if err == nil && j.Status == training.StatusFailed && want != training.StatusFailed {
			t.Fatalf("任务失败: %s", j.Error)
		}
		time.Sleep(20 * time.Millisecond)
	}
	j, _ := svc.Get(context.Background(), id)
	t.Fatalf("等待状态 %s 超时，当前 %s %s", want, j.Status, j.Error)
	return j
}

func TestVoiceTrainingFullFlow(t *testing.T) {
	svc, gw, _, node, dir := setup(t)
	ctx := context.Background()
	for _, bad := range []training.CreateInput{
		{Name: "alloy", NodeID: "node1", AudioB64: base64.StdEncoding.EncodeToString(wav(90, 16000))},
		{Name: "短", NodeID: "node1", AudioB64: base64.StdEncoding.EncodeToString(wav(20, 16000))},
		{Name: "无卡", NodeID: "node-x", AudioB64: base64.StdEncoding.EncodeToString(wav(90, 16000))},
	} {
		if _, err := svc.Create(ctx, bad); !errors.Is(err, training.ErrInvalid) {
			t.Fatalf("应拒绝 %q: %v", bad.Name, err)
		}
	}
	j, err := svc.Create(ctx, training.CreateInput{Name: "我的训练声音", NodeID: "node1", AudioB64: base64.StdEncoding.EncodeToString(wav(90, 16000))})
	if err != nil {
		t.Fatal(err)
	}
	j = waitStatus(t, svc, j.ID, training.StatusReview)
	if len(j.Segments) != 12 || !j.Segments[0].Enabled {
		t.Fatalf("切句结果异常: %+v", j.Segments)
	}
	if _, ok := node.files["/content/nexus_train/"+j.ID+"/source.wav"]; !ok {
		t.Fatal("录音没有上传到显卡")
	}
	second, err := svc.Create(ctx, training.CreateInput{Name: "第二个", NodeID: "node1", AudioB64: base64.StdEncoding.EncodeToString(wav(90, 16000))})
	if err != nil {
		t.Fatalf("review 阶段不占用显卡，应允许新建: %v", err)
	}
	waitStatus(t, svc, second.ID, training.StatusReview)
	// 云盘未挂载时不能选择存云盘；至少一个保存位置
	if _, err := svc.StartTraining(ctx, j.ID, training.StartInput{SaveDrive: true}); !errors.Is(err, training.ErrInvalid) {
		t.Fatalf("云盘未挂载应拒绝: %v", err)
	}
	if _, err := svc.StartTraining(ctx, j.ID, training.StartInput{}); !errors.Is(err, training.ErrInvalid) {
		t.Fatalf("未选保存位置应拒绝: %v", err)
	}
	edits := []training.SegmentEdit{{Idx: j.Segments[0].Idx, Text: "改过的文字", Enabled: true}, {Idx: j.Segments[1].Idx, Enabled: false}}
	for _, s := range j.Segments[2:] {
		edits = append(edits, training.SegmentEdit{Idx: s.Idx, Text: s.Text, Enabled: true})
	}
	if _, err := svc.StartTraining(ctx, j.ID, training.StartInput{Segments: edits, Steps: 200, SaveServer: true}); err != nil {
		t.Fatal(err)
	}
	manifest := string(node.files["/content/nexus_train/"+j.ID+"/train_manifest.jsonl"])
	if strings.Count(manifest, "\n") != 11 || !strings.Contains(manifest, "改过的文字") {
		t.Fatalf("训练清单异常: %s", manifest)
	}
	_ = dir
	done := waitStatusSlow(t, svc, j.ID, training.StatusDone)
	if done.VoiceID == "" || !done.HasSample || done.LoraBytes != 4 {
		t.Fatalf("完成后的结果异常: %+v", done)
	}
	b, err := os.ReadFile(filepath.Join(gw.VoiceLoraDir(done.VoiceID), "lora_weights.safetensors"))
	if err != nil || string(b) != "LORA" {
		t.Fatalf("LoRA 没有保存到服务器: %v", err)
	}
	voices, _ := gw.ListVoices(ctx)
	found := false
	for _, v := range voices {
		if v.ID == done.VoiceID && v.Kind == "lora" && v.Name == "我的训练声音" {
			found = true
		}
	}
	if !found {
		t.Fatalf("训练音色没有登记: %+v", voices)
	}
	if err := gw.DeleteVoice(ctx, done.VoiceID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(gw.VoiceLoraDir(done.VoiceID)); !os.IsNotExist(err) {
		t.Fatal("删除音色后 LoRA 文件应一并删除")
	}
	if err := svc.Delete(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
}

func waitStatusSlow(t *testing.T, svc *training.Service, id, want string) training.Job {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		j, err := svc.Get(context.Background(), id)
		if err == nil && j.Status == want {
			return j
		}
		if err == nil && j.Status == training.StatusFailed {
			t.Fatalf("任务失败: %s", j.Error)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("等待 %s 超时", want)
	return training.Job{}
}

func TestVoiceTrainingPrepFailureIsReported(t *testing.T) {
	svc, _, _, node, _ := setup(t)
	node.failSub = "prep"
	j, err := svc.Create(context.Background(), training.CreateInput{Name: "失败的", NodeID: "node1", AudioB64: base64.StdEncoding.EncodeToString(wav(70, 16000))})
	if err != nil {
		t.Fatal(err)
	}
	f := waitStatus(t, svc, j.ID, training.StatusFailed)
	if !strings.Contains(f.Error, "模拟失败") {
		t.Fatalf("失败原因未透出: %q", f.Error)
	}
}
