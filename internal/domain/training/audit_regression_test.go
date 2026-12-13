package training

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

type auditTrainingNode struct {
	NodeOps
	commands, downloads []string
	deadline            bool
}

func (n *auditTrainingNode) ExecNodeCommand(_ context.Context, _, cmd string, _ time.Duration) (string, string, int, error) {
	n.commands = append(n.commands, cmd)
	return resultMark + "{\"ok\":true}", "", 0, nil
}
func (n *auditTrainingNode) DownloadFromNode(ctx context.Context, _, p string, w io.Writer) error {
	n.downloads = append(n.downloads, p)
	_, n.deadline = ctx.Deadline()
	_, err := w.Write([]byte("ok"))
	return err
}

func auditTrainingService(t *testing.T) (*Service, *auditTrainingNode, Job) {
	t.Helper()
	dir := t.TempDir()
	store, err := db.Open(t.Context(), filepath.Join(dir, "training.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	node := &auditTrainingNode{}
	s := NewService(store, node, nil, nil, dir, core.ModeLive)
	t.Cleanup(s.Shutdown)
	j := Job{ID: "train-aabbccddeeff", NodeID: "n", Model: "voxcpm2"}
	for _, q := range []string{
		`INSERT INTO pool_nodes (id,name,source_type,gpu_type,vram_total_gb,vram_used_gb,disk_total_gb,disk_used_gb,gpu_util_percent,cu_per_hour,status,endpoint_url,mode,verified_stopped,last_heartbeat_at,created_at,updated_at) VALUES('n','测试','ssh','T4',16,0,90,0,0,0,'running','','live',0,'','','')`,
		`INSERT INTO training_jobs(id,name,node_id,model,status,created_at,updated_at) VALUES('train-aabbccddeeff','测试','n','voxcpm2','done','','')`,
	} {
		if _, err := store.SQL.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(s.jobDir(j.ID), 0700); err != nil {
		t.Fatal(err)
	}
	return s, node, j
}

func TestTrainingAuditCommandsIsolated(t *testing.T) {
	s, n, j := auditTrainingService(t)
	for _, sub := range []string{"status", "cancel", "cleanup"} {
		if _, err := s.runScript(t.Context(), j.NodeID, sub, j.ID, specOf(j.Model), nil, time.Minute); err != nil {
			t.Fatal(err)
		}
		cmd := n.commands[len(n.commands)-1]
		if strings.Contains(cmd, "cat > "+remoteRoot+"/bin/voice_train.py") || !strings.Contains(cmd, "mktemp") || strings.Contains(cmd, "2>/tmp/nexus_train_"+sub+".err") {
			t.Errorf("%s 仍覆写共享文件", sub)
		}
		if !strings.Contains(cmd, "PY=python3") {
			t.Errorf("%s 控制命令仍依赖模型环境", sub)
		}
	}
}

func TestTrainingAuditTransfers(t *testing.T) {
	s, n, j := auditTrainingService(t)
	meta := func(size float64) map[string]any { return map[string]any{"size": size} }
	files := map[string]any{"sample.wav": meta(2)}
	out := map[string]any{"files": files}
	if _, err := s.publishTrainingSample(t.Context(), j, out); err != nil || !n.deadline {
		t.Errorf("试听没有独立超时 %v", err)
	}
	n.downloads = nil
	files["sample.wav"] = meta(1 << 30)
	if _, err := s.publishTrainingSample(t.Context(), j, out); err == nil || len(n.downloads) != 0 {
		t.Error("超大试听不应发起下载")
	}
	n.downloads = nil
	files["lora_weights.safetensors"] = meta(2)
	files["lora_config.json"] = meta(2)
	files["other.txt"] = meta(2)
	if err := s.downloadLora(t.Context(), j, out, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if len(n.downloads) != 2 {
		t.Error("下载了非模型文件")
	}
	n.downloads = nil
	files["lora_weights.safetensors"] = meta(256 << 30)
	if err := s.downloadLora(t.Context(), j, out, t.TempDir()); err == nil || len(n.downloads) != 0 {
		t.Error("异常权重应在传输前拒绝")
	}
}

func TestTrainingAuditMode(t *testing.T) {
	s, n, j := auditTrainingService(t)
	q := func(stmt string) {
		if _, err := s.store.SQL.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	q(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,status,params_json,model_name,mode,created_at) VALUES('dep','model-voxcpm2','测试','n','running','{"port":9000}','openbmb/VoxCPM2','simulation','')`)
	if s.modelPort(t.Context(), "n", specOf(j.Model)) != 0 {
		t.Error("真实模式匹配到演练模型")
	}
	q(`INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','')`)
	if _, err := s.Get(t.Context(), j.ID); !errors.Is(err, ErrNotFound) {
		t.Error("看到了另一模式的记录")
	}
	if _, err := s.runScript(t.Context(), "n", "status", j.ID, specOf(j.Model), nil, time.Minute); err == nil {
		t.Error("允许演练模式执行远端命令")
	}
	q(`UPDATE pool_nodes SET mode='simulation'`)
	s.DriveState(t.Context(), "n")
	if len(n.commands) > 0 {
		t.Fatal("演练不应请求远端")
	}
}

func TestTrainingAuditDeleteRetry(t *testing.T) {
	s, _, j := auditTrainingService(t)
	if _, err := s.store.SQL.Exec(`CREATE TRIGGER transient_busy BEFORE DELETE ON training_jobs BEGIN SELECT RAISE(ABORT,'database is locked'); END`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if err := s.Delete(ctx, j.ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("删除遇临时锁未重试到取消：%v", err)
	}
	if _, err := s.Get(t.Context(), j.ID); err != nil {
		t.Fatal("失败时丢失任务")
	}
}

func TestTrainingAuditNodeScript(t *testing.T) {
	py, err := exec.LookPath("python")
	if err != nil {
		py, err = exec.LookPath("python3")
	}
	if err != nil {
		t.Skip("缺 Python 解释器")
	}
	cfg, err := os.ReadFile("testdata/voice_audit.py")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, py, "-B", "-I", "-X", "utf8", "-c", string(cfg))
	cmd.Dir = t.TempDir()
	cmd.Stdin = bytes.NewBufferString(runtimes.VoiceTrainScript())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("隔离训练脚本失败 %v %s", err, out)
	}
}
