package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P270Workbench503AndTerminalErrorFrameSanitized 验证 P2-70：
// 工作台 503 响应与交互终端 error 帧对外收口为分类中文原因，不裸露本机绝对路径、原始数据库报错与敏感协议头。
func TestS54P270Workbench503AndTerminalErrorFrameSanitized(t *testing.T) {
	sensitiveCases := []struct {
		name      string
		execErr   error
		forbidden []string
	}{
		{
			name:    "本机绝对路径错误不透出路径与系统调用",
			execErr: errors.New("lstat /var/lib/colab-nexus-v2/cli-profiles/acc-1/credentials.json: no such file or directory"),
			forbidden: []string{
				"/var/lib/colab-nexus-v2",
				"credentials.json",
				"lstat",
			},
		},
		{
			name:    "原始数据库错误不透出SQL与驱动细节",
			execErr: errors.New("未找到算力节点 node-r45-a 隧道参数: sql: no rows in result set (SQLITE_BUSY)"),
			forbidden: []string{
				"sql:",
				"SQLITE_BUSY",
				"no rows in result set",
			},
		},
		{
			name:    "含敏感协议头错误不透出Colab令牌与Cookie",
			execErr: errors.New("upstream 401: X-Goog-Colab-Token: FAKE-COLAB-TOKEN-TEST-ONLY; Cookie: SID=FAKE-COOKIE-TEST-ONLY; Set-Cookie: HSID=FAKE-SETCOOKIE-TEST-ONLY; Proxy-Authorization: Basic RkFLRS1URVNU"),
			forbidden: []string{
				"FAKE-COLAB-TOKEN-TEST-ONLY",
				"FAKE-COOKIE-TEST-ONLY",
				"FAKE-SETCOOKIE-TEST-ONLY",
				"RkFLRS1URVNU",
				"X-Goog-Colab-Token",
			},
		},
	}

	var curErr error
	execStub := NodeExecutorFunc(func(context.Context, NodeTarget, string, string, time.Duration) (ExecOutput, error) {
		return ExecOutput{}, curErr
	})
	_, authSvc, svc, router, token := newR45TestEnv(t, core.ModeLive, execStub)
	srv := httptest.NewServer(router)
	defer srv.Close()

	for _, tc := range sensitiveCases {
		t.Run(tc.name, func(t *testing.T) {
			curErr = tc.execErr

			// 1. 服务层 + HTTP 503 核验。
			_, err := svc.ExecCode(t.Context(), "node-r45-a", ExecRequest{Language: "bash", Code: "whoami"})
			if !errors.Is(err, ErrRemoteUnavailable) {
				t.Fatalf("期望 ErrRemoteUnavailable，实际 %v", err)
			}
			if !strings.Contains(err.Error(), "未确认远端退出码") {
				t.Fatalf("错误提示应保留「未确认远端退出码」语义，实际 %q", err.Error())
			}

			req := httptest.NewRequest(http.MethodPost, "/api/workbench/node-r45-a/exec", bytes.NewBufferString(`{"language":"bash","code":"whoami"}`))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("HTTP 状态码期望 503，实际 %d body=%s", rec.Code, rec.Body.String())
			}
			bodyStr := rec.Body.String()
			for _, bad := range tc.forbidden {
				if strings.Contains(bodyStr, bad) {
					t.Fatalf("工作台 503 响应体裸露底层敏感内容 %q：%s", bad, bodyStr)
				}
			}

			// 2. 交互终端 WS error 帧核验。
			ticket, _, _, err := authSvc.IssueStreamTicket("workbench_ws", token)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/workbench/ws/node-r45-a?ticket="+ticket, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			// 读欢迎帧
			if _, _, err := conn.Read(ctx); err != nil {
				t.Fatal(err)
			}
			if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"whoami"}`)); err != nil {
				t.Fatal(err)
			}
			var frame wsServerFrame
			for {
				_, raw, rErr := conn.Read(ctx)
				if rErr != nil {
					t.Fatal(rErr)
				}
				if json.Unmarshal(raw, &frame) != nil || frame.Type == "pong" {
					continue
				}
				break
			}
			if frame.Type != "error" || !strings.Contains(frame.Message, "未确认远端退出码") {
				t.Fatalf("终端期望下发含「未确认远端退出码」的 error 帧，实际 %+v", frame)
			}
			for _, bad := range tc.forbidden {
				if strings.Contains(frame.Message, bad) {
					t.Fatalf("交互终端 error 帧裸露底层敏感内容 %q：%s", bad, frame.Message)
				}
			}
		})
	}

	// 3. 交互终端执行成功但写历史表遇数据库底层故障（表缺失）时，WS error 帧不得裸露 SQLite 表名或原始报错。
	t.Run("终端写历史库报错不透出原始数据库错误", func(t *testing.T) {
		okExec := NodeExecutorFunc(func(context.Context, NodeTarget, string, string, time.Duration) (ExecOutput, error) {
			return ExecOutput{ExitCode: 0, Stdout: "ok\n"}, nil
		})
		store2, authSvc2, _, router2, tok2 := newR45TestEnv(t, core.ModeLive, okExec)
		srv2 := httptest.NewServer(router2)
		defer srv2.Close()

		ticket, _, _, err := authSvc2.IssueStreamTicket("workbench_ws", tok2)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv2.URL, "http")+"/api/workbench/ws/node-r45-a?ticket="+ticket, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(ctx); err != nil {
			t.Fatal(err)
		}

		// 破坏历史表以触发保存历史报错（不影响会话校验与节点查询）。
		if _, err := store2.SQL.Exec(`DROP TABLE workbench_executions`); err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"echo hi"}`)); err != nil {
			t.Fatal(err)
		}
		var frame wsServerFrame
		for {
			_, raw, rErr := conn.Read(ctx)
			if rErr != nil {
				t.Fatal(rErr)
			}
			if json.Unmarshal(raw, &frame) != nil || frame.Type == "pong" {
				continue
			}
			break
		}
		if frame.Type != "error" {
			t.Fatalf("期望返回 error 帧，实际 %+v", frame)
		}
		for _, bad := range []string{"no such table", "workbench_executions", "sqlite", "SQL logic error"} {
			if strings.Contains(strings.ToLower(frame.Message), strings.ToLower(bad)) {
				t.Fatalf("终端历史库报错帧不应泄露底层库明细 %q：%s", bad, frame.Message)
			}
		}
	})

	// 4. 服务端日志脱敏兜底：遮蔽 X-Goog-Colab-Token / Cookie / Set-Cookie / Proxy-Authorization。
	masked := redactWorkbenchLogError("X-Goog-Colab-Token: FAKE-CTOK-0001; Cookie: SID=FAKE-CK-0001; Set-Cookie: HSID=FAKE-SC-0001; Proxy-Authorization: Basic RkFLRV9QUk9YWV9URVNU")
	for _, secret := range []string{"FAKE-CTOK-0001", "FAKE-CK-0001", "FAKE-SC-0001", "RkFLRV9QUk9YWV9URVNU"} {
		if strings.Contains(masked, secret) {
			t.Fatalf("服务端日志脱敏漏遮蔽 %q：%s", secret, masked)
		}
	}
}
