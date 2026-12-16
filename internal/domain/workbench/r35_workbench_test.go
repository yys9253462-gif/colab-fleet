package workbench

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/coder/websocket"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestR35RegisteredTerminal(t *testing.T) {
	for _, mode := range []string{"空闲吊销", "执行中吊销", "登记锁忙", "登记失效"} {
		t.Run(mode, func(t *testing.T) {
			s, f := isolatedStream(t, core.ModeLive)
			bounded := make(chan bool, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer c.CloseNow()
				s.serveRegisteredTerminal(r.Context(), c, NodeTarget{ID: "demo", SourceType: "ssh"}, "fixture", func(ctx context.Context) (bool, error) {
					_, ok := ctx.Deadline()
					select {
					case bounded <- ok:
					default:
					}
					if mode == "登记锁忙" {
						return false, errors.New("database is locked")
					}
					return mode != "登记失效", nil
				})
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer c.CloseNow()
			select {
			case ok := <-bounded:
				if !ok {
					t.Error("登记复核没有超时")
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if strings.HasSuffix(mode, "吊销") {
				if _, _, err = c.Read(ctx); err != nil {
					t.Fatal(err)
				}
				if mode == "执行中吊销" {
					if err := c.Write(ctx, websocket.MessageText, []byte("slow")); err != nil {
						t.Fatal(err)
					}
					select {
					case <-f.limit:
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
				s.DisconnectSessionTerminals("fixture", false)
				s.DisconnectSessionTerminals("fixture", false)
			}
			_, raw, err := c.Read(ctx)
			var frame wsServerFrame
			if err != nil || json.Unmarshal(raw, &frame) != nil || frame.Type != "error" {
				t.Fatal("缺失错误帧", err)
			}
			_, _, err = c.Read(ctx)
			want := websocket.StatusPolicyViolation
			if mode == "登记锁忙" {
				want = websocket.StatusTryAgainLater
				if strings.Contains(frame.Message, "失效") {
					t.Error("瞬时故障误报失效")
				}
			}
			if websocket.CloseStatus(err) != want {
				t.Errorf("关闭码 %v，期望 %v", err, want)
			}
			if mode == "执行中吊销" {
				select {
				case <-f.stopped:
				case <-ctx.Done():
					t.Fatal("在途命令未停止")
				}
			}
		})
	}
}
func TestR35TerminalDirectory(t *testing.T) {
	type sentCall struct {
		lang string
		cmd  string
	}
	calls := make(chan sentCall, 1)
	s, _ := newV27WSTerminalFixture(t, NodeExecutorFunc(func(_ context.Context, _ NodeTarget, lang, cmd string, _ time.Duration) (ExecOutput, error) {
		calls <- sentCall{lang: lang, cmd: cmd}
		return ExecOutput{Stdout: "/workspace/model\n"}, nil
	}), nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c := dialV27WS(t, ctx, s)
	for _, command := range []string{"cd /workspace/model", "cd x\ry", "cd $(pwd)", "cd x > logfile", "from __future__ import annotations\nprint('ok')"} {
		lang := "bash"
		if strings.Contains(command, "print('ok')") {
			lang = "python"
		}
		b, _ := json.Marshal(wsClientFrame{Type: "exec", Command: command, Language: lang})
		if err := c.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.Read(ctx); err != nil {
			t.Fatal(err)
		}
		got := <-calls
		if lang == "python" {
			// 外层壳负责切换到先前记录的目录并经标准输入传入脚本，绝不侵入脚本正文破坏前置导入语句。
			if got.lang != "bash" || !strings.HasPrefix(got.cmd, "cd '/workspace/model'"+cwdGuardSuffix+"python3 - <<'") {
				t.Fatalf("Python 外层目录切换包装异常: lang=%q cmd=%q", got.lang, got.cmd)
			}
			if strings.Contains(got.cmd, "os.chdir") {
				t.Fatalf("严禁在 Python 正文顶部插入 chdir 语句: %q", got.cmd)
			}
			// 抽取嵌套脚本文档块并用本机解释器实跑，确认前置特性导入语句完整无语法错误。
			firstNL := strings.IndexByte(got.cmd, '\n')
			lastNL := strings.LastIndexByte(got.cmd, '\n')
			if firstNL < 0 || lastNL <= firstNL {
				t.Fatalf("未生成合法多行脚本块: %q", got.cmd)
			}
			innerPy := got.cmd[firstNL+1 : lastNL]
			py := localPyExec{python: findLocalPython(t), dir: t.TempDir()}
			out, err := py.Exec(ctx, NodeTarget{}, "python", innerPy, time.Second)
			if err != nil || strings.TrimSpace(out.Stdout) != "ok" {
				t.Fatalf("外层包装内的原始 Python 脚本执行异常: out=%+v err=%v", out, err)
			}
		}
		if lang == "bash" && command != "cd /workspace/model" && strings.HasSuffix(got.cmd, " && pwd") {
			t.Error("复杂命令误更新目录", command)
		}
	}
}
func TestR35ReadEnvelopeAndEncodedVersion(t *testing.T) {
	s := r33Workbench(t, core.ModeLive)
	for _, reply := range []string{"", "eA==", `{"b64":"eA=="}`, `{"etag":"` + contentSHA256Hex(nil) + `"}`} {
		s.executor = receiptStub(reply)
		if _, err := s.ReadFileContent(t.Context(), "n", "file"); err == nil {
			t.Error("无完整信封被接受", reply)
		}
	}
	cap := &r35Capture{}
	s.executor = cap
	v := "version-test-value"
	_, _ = s.WriteFileContent(t.Context(), "n", RemoteFileWriteInput{Path: "file", Content: "x", ExpectedETag: v, ExpectedModifiedAt: "time-value"})
	if strings.Contains(cap.lastCode, v) || !strings.Contains(cap.lastCode, base64.StdEncoding.EncodeToString([]byte(v))) {
		t.Error("版本标记未编码")
	}
}
func TestR35SnippetOrdering(t *testing.T) {
	s := r33Workbench(t, core.ModeSimulation)
	for _, at := range []string{"2026-01-01T00:00:00Z", "2026-01-01T00:00:00.1Z", "2026-01-01T00:00:00.11Z"} {
		if _, err := s.store.SQL.Exec("INSERT INTO workbench_snippets(id,title,command,category,description,created_at,updated_at) VALUES(?,'test','fixture','general','','',?)", at, at); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.ListSnippets(t.Context(), "")
	if err != nil || len(list) != 3 || !strings.HasSuffix(list[0].ID, ".11Z") {
		t.Error("旧版本列表次序错误", err)
	}
	item, err := s.CreateSnippet(t.Context(), SnippetCreateInput{Title: "test", Command: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.UpdateSnippet(t.Context(), item.ID, SnippetPatchInput{ExpectedUpdatedAt: item.UpdatedAt})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{item.CreatedAt, item.UpdatedAt, next.UpdatedAt} {
		if !regexp.MustCompile(`\.\d{9}Z$`).MatchString(v) {
			t.Error("书签时间精度混用", v)
		}
	}
	if next.UpdatedAt <= item.UpdatedAt {
		t.Error("版本未单调推进")
	}
}

type r35Capture struct{ pythonCaptureExec }

func (e *r35Capture) ExecPythonInput(_ context.Context, _ NodeTarget, code string, _ io.Reader, _ time.Duration) (ExecOutput, error) {
	e.lastCode = code
	return ExecOutput{}, nil
}
