package racer

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestS54S53P205SSEHeartbeatStorageErrorDoesNotEmitSessionRevoked 验证 S53-P2-05：
// 实时事件流心跳复核遇到连续存储读故障时，应主动断开迫使客户端重连重新鉴权，
// 但绝不得误发 event: session_revoked 导致前端清除有效管理员登录态；真实注销仍正常下发 session_revoked。
func TestS54S53P205SSEHeartbeatStorageErrorDoesNotEmitSessionRevoked(t *testing.T) {
	t.Run("连续两次存储读故障主动断开但不下发session_revoked", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		env.svc.sseHeartbeatInterval = 35 * time.Millisecond
		ts := httptest.NewServer(env.router)
		t.Cleanup(ts.Close)

		reqCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/racer/stream?mode=live&replay=0", nil)
		req.Header.Set("Authorization", "Bearer "+env.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("建立 SSE 流失败：%v", err)
		}
		defer resp.Body.Close()

		gotReady := make(chan struct{})
		done := make(chan string, 1)
		go func() {
			var buf strings.Builder
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				line := sc.Text()
				buf.WriteString(line)
				buf.WriteByte('\n')
				if strings.Contains(line, "event: ready") {
					select {
					case <-gotReady:
					default:
						close(gotReady)
					}
				}
			}
			done <- buf.String()
		}()

		select {
		case <-gotReady:
		case <-time.After(2 * time.Second):
			t.Fatal("未收到 SSE 就绪帧")
		}

		// 制造只读查询 admin_sessions 连续报错的存储故障，测试结束后恢复表名保证清理正常。
		if _, err := env.store.SQL.Exec(`ALTER TABLE admin_sessions RENAME TO admin_sessions_s54_fault`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = env.store.SQL.Exec(`ALTER TABLE admin_sessions_s54_fault RENAME TO admin_sessions`)
		})

		select {
		case body := <-done:
			if strings.Contains(body, "event: session_revoked") || strings.Contains(body, `"type":"session_revoked"`) {
				t.Fatalf("连续存储读故障误发了 session_revoked，会清除有效管理员登录态：%s", body)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("连续两次存储读故障后 SSE 流未主动断开")
		}
	})

	t.Run("真实注销会话仍立即下发session_revoked", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		env.svc.sseHeartbeatInterval = 35 * time.Millisecond
		ts := httptest.NewServer(env.router)
		t.Cleanup(ts.Close)

		reqCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/racer/stream?mode=live&replay=0", nil)
		req.Header.Set("Authorization", "Bearer "+env.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("建立 SSE 流失败：%v", err)
		}
		defer resp.Body.Close()

		gotReady := make(chan struct{})
		done := make(chan string, 1)
		go func() {
			var buf strings.Builder
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				line := sc.Text()
				buf.WriteString(line)
				buf.WriteByte('\n')
				if strings.Contains(line, "event: ready") {
					select {
					case <-gotReady:
					default:
						close(gotReady)
					}
				}
			}
			done <- buf.String()
		}()

		select {
		case <-gotReady:
		case <-time.After(2 * time.Second):
			t.Fatal("未收到 SSE 就绪帧")
		}

		if err := env.authSvc.Logout(t.Context(), env.token); err != nil {
			t.Fatal(err)
		}

		select {
		case body := <-done:
			if !strings.Contains(body, "event: session_revoked") {
				t.Fatalf("真实注销会话后必须下发 session_revoked，实际：%s", body)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("真实注销会话后 SSE 流未及时断开")
		}
	})
}
