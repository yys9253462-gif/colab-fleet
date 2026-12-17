package workbench

import (
	"context"
	"github.com/coder/websocket"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type streamFixture struct {
	t       *testing.T
	dir     string
	python  string
	limit   chan time.Duration
	stopped chan struct{}
}

func (f *streamFixture) Exec(ctx context.Context, _ NodeTarget, _ string, code string, timeout time.Duration) (ExecOutput, error) {
	if len(code) > 16384 {
		f.t.Error("文件正文进入命令参数")
		return ExecOutput{ExitCode: 1}, nil
	}
	if strings.Contains(code, "slow") {
		f.limit <- timeout
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
		close(f.stopped)
		return ExecOutput{}, ctx.Err()
	}
	if strings.Contains(code, "large") {
		return ExecOutput{Stdout: strings.Repeat("星", 200000)}, nil
	}
	return ExecOutput{Stdout: code}, nil
}
func (f *streamFixture) ExecPythonInput(ctx context.Context, _ NodeTarget, code string, in io.Reader, _ time.Duration) (ExecOutput, error) {
	if len(code) > 16384 {
		f.t.Fatal("远端命令参数过长")
	}
	pyBin := f.python
	if pyBin == "" {
		pyBin = findLocalPython(f.t)
	}
	cmd := exec.CommandContext(ctx, pyBin, "-I", "-B", "-X", "utf8", "-c", code)
	cmd.Dir = f.dir
	cmd.Stdin = in
	out, err := cmd.CombinedOutput()
	return ExecOutput{Stdout: string(out)}, err
}
func isolatedStream(t *testing.T, mode core.RuntimeMode) (*Service, *streamFixture) {
	t.Helper()
	dir := t.TempDir()
	store, err := db.Open(t.Context(), filepath.Join(dir, "test.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if _, err := store.SQL.Exec("INSERT INTO pool_nodes(id,name,source_type,gpu_type,status,mode,last_heartbeat_at,created_at,updated_at) VALUES('demo','demo','ssh','T4','running',?,'2026','2026','2026')", string(mode)); err != nil {
		t.Fatal(err)
	}
	f := &streamFixture{t: t, dir: dir, limit: make(chan time.Duration, 1), stopped: make(chan struct{})}
	return NewService(store, WithDefaultMode(mode), WithExecutor(f)), f
}
func TestWorkbenchWriteFullLimitStdin(t *testing.T) {
	svc, f := isolatedStream(t, core.ModeLive)
	f.python = findLocalPython(t)
	data := strings.Repeat("星", MaxRemoteFileSizeBytes/3) + "!"
	if _, err := svc.WriteFileContent(t.Context(), "demo", RemoteFileWriteInput{Path: "output.txt", Content: data}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(f.dir, "output.txt"))
	if err != nil || string(got) != data {
		t.Fatal("实际落盘内容不符")
	}
}
func TestSimulationRefusesDirectoryOverwrite(t *testing.T) {
	svc, _ := isolatedStream(t, core.ModeSimulation)
	for _, p := range []string{"dir/test", "file"} {
		if _, err := svc.WriteFileContent(t.Context(), "demo", RemoteFileWriteInput{Path: p, Content: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"dir", "file/test"} {
		if _, err := svc.WriteFileContent(t.Context(), "demo", RemoteFileWriteInput{Path: p, Content: "bad"}); err == nil {
			t.Errorf("%s 同名目录或父文件冲突未拒绝", p)
		}
	}
}
func TestWorkbenchLimitsStoredOutput(t *testing.T) {
	svc, _ := isolatedStream(t, core.ModeLive)
	rec, err := svc.ExecCode(t.Context(), "demo", ExecRequest{Code: "large"})
	if err != nil || len(rec.Stdout) != 600000 {
		t.Fatal("即时回显丢失", err)
	}
	var got string
	if err := svc.store.Reader().QueryRow("SELECT stdout FROM workbench_executions WHERE id=?", rec.ID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if len(got) > 256*1024 {
		t.Errorf("落库过大 %d", len(got))
	}
	rows, err := svc.ListExecHistory(t.Context(), "demo", 200)
	if err != nil || len(rows) != 1 || len(rows[0].Stdout) > 32*1024 {
		t.Fatal("历史预览未受限", err)
	}
}
func TestTerminalDisconnectAndCancel(t *testing.T) {
	for _, action := range []string{"disconnect", "cancel"} {
		t.Run(action, func(t *testing.T) {
			svc, f := isolatedStream(t, core.ModeLive)
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer c.CloseNow()
				serveTerminalLoop(r.Context(), c, svc, NodeTarget{ID: "demo", SourceType: "ssh"}, nil)
			}))
			defer srv.Close()
			c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer c.CloseNow()
			if _, _, err := c.Read(ctx); err != nil {
				t.Fatal(err)
			}
			if err := c.Write(ctx, websocket.MessageText, []byte("cd /tmp # comment")); err != nil {
				t.Fatal(err)
			}
			if _, msg, err := c.Read(ctx); err != nil || strings.Contains(string(msg), "# comment") || !strings.Contains(string(msg), "pwd") {
				t.Error("cd 行末注释吞掉目录回显")
			}
			if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"slow","timeout_seconds":125}`)); err != nil {
				t.Fatal(err)
			}
			select {
			case limit := <-f.limit:
				if limit != 125*time.Second {
					t.Errorf("执行时限 %v", limit)
				}
			case <-ctx.Done():
				t.Fatal("未发出命令")
			}
			if action == "cancel" {
				if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"cancel"}`)); err != nil {
					t.Fatal(err)
				}
			} else {
				c.CloseNow()
			}
			select {
			case <-f.stopped:
			case <-time.After(500 * time.Millisecond):
				t.Fatal("执行未被及时取消")
			}
			if action == "cancel" {
				if err := c.Write(ctx, websocket.MessageText, []byte("pwd")); err != nil {
					t.Fatal(err)
				}
				for _, want := range []string{"取消", "pwd"} {
					if _, msg, err := c.Read(ctx); err != nil || !strings.Contains(string(msg), want) {
						t.Fatal("取消与下条命令乱序", err)
					}
				}
			}
		})
	}
}

func TestWorkbenchRemoteRootSlash(t *testing.T) {
	svc, _ := isolatedStream(t, core.ModeLive)
	executor := &pythonCaptureExec{}
	svc.executor = executor
	_, _ = svc.ListFiles(t.Context(), "demo", "sub")
	code := "import os,posixpath,json;os.supports_dir_fd=set();os.path=posixpath;os.sep='/';os.path.realpath=lambda x: '/' if x=='.' else x;os.listdir=lambda _: [];os.path.isdir=lambda _:True\n" + executor.lastCode
	pyBin := findLocalPython(t)
	cmd := exec.CommandContext(t.Context(), pyBin, "-I", "-B", "-c", code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("根目录子项越界误报: %s %v", out, err)
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed != "[]" && !strings.Contains(trimmed, `"items": []`) {
		t.Fatalf("根目录子项返回异常: %s", trimmed)
	}
}
