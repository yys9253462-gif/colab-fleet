package app

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54P152BoundEndpointLookupPropagatesNonDeterministicErrors 验证 P1-52：
// 旧网页已绑定端点分支在清单缺凭据补查笔记本时，非 404/412 的网络错误、5xx、401、429 必须立即上抛，
// 绝不可静默吞错继续把缺凭据的实例写入 Owned；仅 404/412 允许沿用原清单项。
func TestS54P152BoundEndpointLookupPropagatesNonDeterministicErrors(t *testing.T) {
	const incompleteListed = `[{"endpoint":"ep-bound-a100","accelerator":"A100"}]`
	boundClaim := racer.ReviewClaim{
		Kind:         "legacy",
		Endpoint:     "ep-bound-a100",
		NotebookHash: colab.GenerateNotebookHash(),
		Accelerator:  "A100",
		PostIntent:   true,
		ObservedAt:   time.Now(),
	}

	t.Run("网络中断与5xx及401与429错误必须上抛", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			status  int
			body    string
			wantErr error
		}{
			{"网络断连", 0, "", nil},
			{"服务端500", http.StatusInternalServerError, `{"error":"internal"}`, nil},
			{"服务端503", http.StatusServiceUnavailable, `{"error":"unavailable"}`, nil},
			{"授权失效401", http.StatusUnauthorized, `{"error":"unauthorized"}`, colab.ErrAuth},
			{"限流429", http.StatusTooManyRequests, `{"error":"rate limit"}`, colab.ErrRateLimit},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out, err := reviewLegacyReply(t, boundClaim, tc.status, tc.body, 1, incompleteListed)
				if err == nil {
					t.Fatalf("已绑定端点补查遇 %s 不得静默吞错返回 err=nil（owned=%d uncertain=%t）", tc.name, len(out.Owned), out.Uncertain)
				}
				if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
					t.Fatalf("期望错误链包含 %v，实际：%v", tc.wantErr, err)
				}
			})
		}
	})

	t.Run("404与412允许沿用原清单项不报错", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{"无对应笔记本404", http.StatusNotFound, `{"error":"not found"}`},
			{"配额已满412", http.StatusPreconditionFailed, `{"error":"too many assignments"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				out, err := reviewLegacyReply(t, boundClaim, tc.status, tc.body, 1, incompleteListed)
				if err != nil {
					t.Fatalf("已绑定端点补查遇 %s 应沿用原清单项，实际报错：%v", tc.name, err)
				}
				if len(out.Owned) != 1 || out.Owned[0].ColabEndpoint != "ep-bound-a100" {
					t.Fatalf("期望沿用原清单项找回 ep-bound-a100，实际 owned=%d", len(out.Owned))
				}
			})
		}
	})
}
