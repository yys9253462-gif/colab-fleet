package gateway_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

type textResponseRecorder struct {
	*httptest.ResponseRecorder
	statuses   []int
	cancelOnOK context.CancelFunc
}

func (w *textResponseRecorder) WriteHeader(code int) {
	w.statuses = append(w.statuses, code)
	w.ResponseRecorder.WriteHeader(code)
	if code == http.StatusOK && w.cancelOnOK != nil {
		w.cancelOnOK()
	}
}

func TestTextGatewayDistinguishesCallerCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, path, protocol string
		stream               bool
	}{
		{"聊天", "/v1/chat/completions", "openai-chat", false},
		{"流式聊天", "/v1/chat/completions", "openai-chat", true},
		{"向量", "/v1/embeddings", "openai-embeddings", false},
		{"消息", "/v1/messages", "anthropic", false},
		{"流式消息", "/v1/messages", "anthropic", true},
	} {
		stages := []string{"响应头前取消", "上游超时"}
		if tc.stream {
			stages = append(stages, "响应头发出后取消")
		}
		for _, stage := range stages {
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				// 竞态检测下新建临时数据库和执行迁移可能超过五秒，不能消耗请求的取消预算。
				h := newGatewayHarness(t, core.ModeLive)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var primaryHits, backupHits atomic.Int32
				primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					primaryHits.Add(1)
					_, _ = io.Copy(io.Discard, r.Body)
					switch stage {
					case "响应头前取消":
						cancel()
					case "响应头发出后取消":
						w.Header().Set("Content-Type", "text/event-stream")
						// 发出首个有效词元触发网关下发 HTTP 200 响应头，随后保持流打开等待调用方取消。
						_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"首字\"}}]}\n\n")
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
				}))
				defer primary.Close()
				backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					backupHits.Add(1)
					if tc.stream {
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"好\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
						return
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"choices":[{"message":{"content":"好"},"finish_reason":"stop"}],"data":[{"index":0,"embedding":[1]}]}`)
				}))
				defer backup.Close()

				var attempts []string
				gateway.WithEndpointResolver(func(_ context.Context, id, endpoint, _ string) (string, error) {
					attempts = append(attempts, id)
					return endpoint, nil
				})(h.gwSvc)
				if stage == "上游超时" {
					if tc.stream {
						gateway.WithStreamHeaderTimeout(250 * time.Millisecond)(h.gwSvc)
					} else {
						gateway.WithHTTPClient(&http.Client{Timeout: 250 * time.Millisecond})(h.gwSvc)
					}
				}
				strategy, threshold, retries := "highest_balance", 1, 1
				if _, err := h.gwSvc.UpdateConfig(ctx, gateway.GatewayConfigPatchInput{
					RoutingStrategy: &strategy, CircuitBreakerThreshold: &threshold, MaxRetries: &retries,
				}); err != nil {
					t.Fatal(err)
				}
				h.seedDeployment(t, "primary", "GPU", primary.URL, "text", "openai-chat", "live", "{}", 1, 100)
				h.seedDeployment(t, "backup", "GPU", backup.URL, "text", "openai-chat", "live", "{}", 1, 10)
				body := fmt.Sprintf(`{"model":"text","messages":[{"role":"user","content":"好"}],"input":"好","stream":%t}`, tc.stream)
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+createTestAPIKey(t, h))
				rec := &textResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
				if stage == "响应头发出后取消" {
					rec.cancelOnOK = cancel
				}
				requestCtx, stop := context.WithTimeout(ctx, 5*time.Second)
				defer stop()
				h.router.ServeHTTP(rec, req.WithContext(requestCtx))

				wantHTTP, wantLogStatus, wantNode := 499, 499, "primary"
				wantAttempts, wantBackupHits := []string{"primary"}, int32(0)
				if stage == "上游超时" {
					wantHTTP, wantLogStatus, wantNode = http.StatusOK, http.StatusOK, "backup"
					wantAttempts, wantBackupHits = []string{"primary", "backup"}, 1
				} else if stage == "响应头发出后取消" {
					wantHTTP = http.StatusOK
				}
				if !slices.Equal(attempts, wantAttempts) || primaryHits.Load() != 1 || backupHits.Load() != wantBackupHits {
					t.Errorf("尝试节点 %v；主、备实际收到 %d、%d 个请求", attempts, primaryHits.Load(), backupHits.Load())
				}
				if !slices.Equal(rec.statuses, []int{wantHTTP}) {
					t.Errorf("响应状态写入 %v，期望只写一次 %d", rec.statuses, wantHTTP)
				}
				if h.gwSvc.IsCircuitOpen("primary") != (stage == "上游超时") || h.gwSvc.IsCircuitOpen("backup") {
					t.Errorf("熔断节点 %v", h.gwSvc.OpenCircuitNodes())
				}
				var total, matching int
				if err := h.store.Reader().QueryRow(`SELECT COUNT(*), COUNT(CASE WHEN protocol=? AND node_id=? AND status_code=? THEN 1 END) FROM gateway_requests`,
					tc.protocol, wantNode, wantLogStatus).Scan(&total, &matching); err != nil {
					t.Fatal(err)
				}
				if total != 1 || matching != 1 {
					t.Errorf("请求日志共 %d 条，匹配 %s、%s、%d 的有 %d 条", total, tc.protocol, wantNode, wantLogStatus, matching)
				}
			})
		}
	}
}
