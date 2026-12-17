package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/coder/websocket"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type receiptStub string

func (r receiptStub) Exec(context.Context, NodeTarget, string, string, time.Duration) (ExecOutput, error) {
	return ExecOutput{Stdout: string(r)}, nil
}
func (r receiptStub) ExecPythonInput(context.Context, NodeTarget, string, io.Reader, time.Duration) (ExecOutput, error) {
	return ExecOutput{Stdout: string(r)}, nil
}
func r33Workbench(t *testing.T, mode core.RuntimeMode) *Service {
	s, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "wb.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	now := core.UTCNowISO()
	_, err = s.SQL.Exec(`INSERT INTO pool_nodes(id,name,source_type,gpu_type,vram_total_gb,status,mode,last_heartbeat_at,created_at,updated_at) VALUES ('n','本地替身','ssh','test',16,'running',?,?,?,?)`, mode, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	return NewService(s, WithDefaultMode(mode))
}
func TestR33FileReceipt(t *testing.T) {
	s := r33Workbench(t, core.ModeLive)
	for _, reply := range []string{"", "not json", `{"etag":"bad","size":1}`, `{"size":2,"etag":"` + contentSHA256Hex([]byte("x")) + `"}`} {
		s.executor = receiptStub(reply)
		if _, err := s.WriteFileContent(t.Context(), "n", RemoteFileWriteInput{Path: "x", Content: "x"}); err == nil {
			t.Errorf("接受错误写回执 %q", reply)
		}
	}
	s.executor = receiptStub(`{"b64":"eA==","etag":"bad"}`)
	if _, err := s.ReadFileContent(t.Context(), "n", "x"); err == nil {
		t.Fatal("接受损坏内容")
	}
}
func TestR33CreateOnly(t *testing.T) {
	for _, mode := range []core.RuntimeMode{core.ModeLive, core.ModeSimulation} {
		s := r33Workbench(t, mode)
		s.executor = localPyExec{dir: t.TempDir(), python: findLocalPython(t)}
		req := RemoteFileWriteInput{Path: "new.txt", Content: "one", ExpectedETag: "new"}
		if _, err := s.WriteFileContent(t.Context(), "n", req); err != nil {
			t.Error(mode, err)
			continue
		}
		req.Content = "two"
		if _, err := s.WriteFileContent(t.Context(), "n", req); !errors.Is(err, ErrFileConflict) {
			t.Error(mode, err)
		}
	}
}
func TestR33SnippetVersion(t *testing.T) {
	s := r33Workbench(t, core.ModeSimulation)
	for _, v := range []SnippetCreateInput{{Command: "x", Title: strings.Repeat("甲", 81)}, {Command: strings.Repeat("a", 4097), Title: "x"}, {Title: "x", Command: "x", Description: strings.Repeat("甲", 241)}} {
		if _, err := s.CreateSnippet(t.Context(), v); !errors.Is(err, ErrInvalidInput) {
			t.Error("未拦截超长书签", err)
		}
	}
	base, err := s.CreateSnippet(t.Context(), SnippetCreateInput{Title: "a", Command: "b"})
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range []string{"first", "second"} {
		var p SnippetPatchInput
		if err := json.Unmarshal([]byte(`{"command":"`+v+`","expected_updated_at":"`+base.UpdatedAt+`"}`), &p); err != nil {
			t.Fatal(err)
		}
		_, err = s.UpdateSnippet(t.Context(), base.ID, p)
		if i == 0 && err != nil || i == 1 && !errors.Is(err, ErrSnippetConflict) {
			t.Fatal("并发版本校验错误", i, err)
		}
	}
}
func TestR33TerminalCD(t *testing.T) {
	for cmd, want := range map[string]string{"cd '/content/models' && cd .. && pwd": "/content", "cd x && pwd": "/content/x", "cd '/content/a' && cd ../b && pwd": "/content/b"} {
		if got := simulateExec(NodeTarget{}, "bash", cmd); got.Stdout != want+"\n" {
			t.Errorf("%s: %q", cmd, got.Stdout)
		}
	}
}
func TestR33TerminalQueue(t *testing.T) {
	stub := newV27TerminalExecStub()
	srv, _ := newV27WSTerminalFixture(t, stub, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c := dialV27WS(t, ctx, srv)
	if err := c.Write(ctx, websocket.MessageText, []byte("slow_task")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stub.slowStarted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for range terminalMaxPendingCommands + 1 {
		if err := c.Write(ctx, websocket.MessageText, []byte("pwd")); err != nil {
			t.Fatal(err)
		}
	}
	for {
		_, _, err := c.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
				t.Fatal(err)
			}
			break
		}
	}
}
func TestR33FileLockIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX flock，另在 Linux 执行")
	}
	for _, script := range []string{"testdata/lock_identity.py", "testdata/r35_save.py"} {
		cmd := exec.Command(findLocalPython(t), "-I", "-B", script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %s", script, err, out)
		}
	}
}
