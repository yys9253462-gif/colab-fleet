package gateway_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

// 等客户端实际读到错误正文后再取消，避免误测成「响应头前取消」。
type cancelOnBodyRead struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b cancelOnBodyRead) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.cancel()
	}
	return n, err
}

type cancelOnErrorBodyTransport struct{ cancel context.CancelFunc }

func (tr cancelOnErrorBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err == nil && resp.StatusCode >= 400 {
		resp.Body = cancelOnBodyRead{resp.Body, tr.cancel}
	}
	return resp, err
}

func TestStreamUpstreamStalledErrorBody(t *testing.T) {
	for _, api := range []struct{ path, protocol, terminator string }{
		{"/v1/chat/completions", "openai-chat", "[DONE]"},
		{"/v1/messages", "anthropic", "message_stop"},
	} {
		for _, tc := range []struct {
			name         string
			upstreamCode int
			callerCancel bool
			wantStatus   int
		}{
			{"参数错误保留原因", 400, false, 400},
			{"服务不可用切换备用", 503, false, 200},
			{"客户端取消", 503, true, 499},
		} {
			t.Run(api.protocol+"/"+tc.name, func(t *testing.T) {
				var primaryHits, backupHits atomic.Int32
				primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					primaryHits.Add(1)
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.upstreamCode)
					_, _ = io.WriteString(w, `{"error":{"message":"测试节点错误详情"}}`)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				}))
				defer primary.Close()
				backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					backupHits.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"备用回答\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				}))
				defer backup.Close()

				h := newGatewayHarness(t, core.ModeLive)
				gateway.WithStreamIdleTimeout(150 * time.Millisecond)(h.gwSvc)
				strategy, threshold, retries := "highest_balance", 1, 1
				if _, err := h.gwSvc.UpdateConfig(context.Background(), gateway.GatewayConfigPatchInput{
					RoutingStrategy: &strategy, CircuitBreakerThreshold: &threshold, MaxRetries: &retries,
				}); err != nil {
					t.Fatal(err)
				}
				h.seedDeployment(t, "primary", "GPU", primary.URL, "text", "openai-chat", "live", "{}", 1, 100)
				h.seedDeployment(t, "backup", "GPU", backup.URL, "text", "openai-chat", "live", "{}", 1, 10)
				key := createTestAPIKey(t, h)

				// 最外层期限只给旧实现在测试中退出，新实现应靠网关自身的期限完成。
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if tc.callerCancel {
					gateway.WithHTTPClient(&http.Client{Transport: cancelOnErrorBodyTransport{cancel}})(h.gwSvc)
				}
				req := httptest.NewRequest(http.MethodPost, api.path, strings.NewReader(`{"model":"text","messages":[{"role":"user","content":"你好"}],"stream":true}`)).WithContext(ctx)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+key)
				rec := httptest.NewRecorder()
				h.router.ServeHTTP(rec, req)
				if ctx.Err() == context.DeadlineExceeded {
					t.Fatal("网关一直等到客户端的兜底期限，未限时结束上游错误正文读取")
				}
				if rec.Code != tc.wantStatus || primaryHits.Load() != 1 {
					t.Fatalf("客户端得到 %d（预期 %d），主节点收到 %d 次请求", rec.Code, tc.wantStatus, primaryHits.Load())
				}
				wantBackup := tc.wantStatus == 200
				wantNode := "primary"
				if wantBackup {
					wantNode = "backup"
					if backupHits.Load() != 1 || !strings.Contains(rec.Body.String(), api.terminator) {
						t.Fatalf("备用节点收到 %d 次请求，未得到完整回答：%s", backupHits.Load(), rec.Body.String())
					}
				} else if backupHits.Load() != 0 {
					t.Errorf("意外切换到备用节点 %d 次", backupHits.Load())
				}
				if tc.wantStatus == 400 && !strings.Contains(rec.Body.String(), "测试节点错误详情") {
					t.Errorf("丢失上游已返回的错误详情：%s", rec.Body.String())
				}
				if h.gwSvc.IsCircuitOpen("primary") != wantBackup || h.gwSvc.IsCircuitOpen("backup") {
					t.Errorf("节点熔断状态错误：%v", h.gwSvc.OpenCircuitNodes())
				}
				var total, matched int
				if err := h.store.Reader().QueryRow(`SELECT COUNT(*), COUNT(CASE WHEN protocol=? AND node_id=? AND status_code=? THEN 1 END)
					FROM gateway_requests`, api.protocol, wantNode, tc.wantStatus).Scan(&total, &matched); err != nil || total != 1 || matched != 1 {
					t.Errorf("日志共 %d 条，匹配本次调用 %d 条：%v", total, matched, err)
				}
			})
		}
	}
}
