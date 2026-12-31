package gateway_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

func TestMediaFailoverDistinguishesCallerCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, path, protocol, model string
		callerCancels               bool
	}{
		{"图像取消", "/v1/images/generations", "openai-image", "media", true},
		{"视频取消", "/v1/videos/generations", "openai-video", "media", true},
		{"合成取消", "/v1/audio/speech", "audio-speech", "media", true},
		{"转写取消", "/v1/audio/transcriptions", "audio-transcriptions", "whisper", true},
		{"上游超时", "/v1/images/generations", "openai-image", "media", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/cancel") {
					// 模拟远端运行时确认已中断该同步任务（stopped=true），允许网关按策略切换备用节点。
					id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/images/jobs/"), "/cancel")
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"job_id":"`+id+`","status":"cancelled","stopped":true}`)
					return
				}
				_, _ = io.Copy(io.Discard, r.Body)
				if tc.callerCancels {
					cancel()
				}
				<-r.Context().Done()
			}))
			defer primary.Close()
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":[{"url":"https://example.test/image.png"}]}`)
			}))
			defer backup.Close()
			var attempts []string
			h := newGatewayHarness(t, core.ModeLive)
			gateway.WithEndpointResolver(func(_ context.Context, nodeID, endpoint, protocol string) (string, error) {
				attempts = append(attempts, nodeID)
				return endpoint, nil
			})(h.gwSvc)
			if !tc.callerCancels {
				gateway.WithHTTPClient(&http.Client{Timeout: 500 * time.Millisecond})(h.gwSvc)
			}
			key := createTestAPIKey(t, h)
			strategy, threshold, retries := "highest_balance", 1, 1
			_, err := h.gwSvc.UpdateConfig(ctx, gateway.GatewayConfigPatchInput{
				RoutingStrategy: &strategy, CircuitBreakerThreshold: &threshold, MaxRetries: &retries,
			})
			if err != nil {
				t.Fatal(err)
			}
			h.seedDeployment(t, "primary", "GPU", primary.URL, tc.model, tc.protocol, "live", "{}", 1, 100)
			h.seedDeployment(t, "backup", "GPU", backup.URL, tc.model, tc.protocol, "live", "{}", 1, 10)
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"media","input":"测试","prompt":"测试"}`))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			if tc.path == "/v1/audio/transcriptions" {
				req = transcriptionUpload(t, key, 512, "json")
			}
			rec := httptest.NewRecorder()
			h.router.ServeHTTP(rec, req.WithContext(ctx))

			wantAttempts, wantStatus, wantNode := []string{"primary"}, 499, "primary"
			if !tc.callerCancels {
				wantAttempts, wantStatus, wantNode = []string{"primary", "backup"}, http.StatusOK, "backup"
			}
			if !slices.Equal(attempts, wantAttempts) {
				t.Errorf("尝试节点 %v，期望 %v", attempts, wantAttempts)
			}
			if h.gwSvc.IsCircuitOpen("primary") != !tc.callerCancels || h.gwSvc.IsCircuitOpen("backup") {
				t.Errorf("熔断节点 %v", h.gwSvc.OpenCircuitNodes())
			}
			var count int
			if err := h.store.Reader().QueryRow("SELECT COUNT(*) FROM gateway_requests WHERE status_code=? AND node_id=?", wantStatus, wantNode).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Errorf("状态码 %d、节点 %s 的记录有 %d 条，期望 1", wantStatus, wantNode, count)
			}
			if !tc.callerCancels && rec.Code != http.StatusOK {
				t.Errorf("上游超时后备用节点应返回成功，实际 %d", rec.Code)
			}
		})
	}
}
