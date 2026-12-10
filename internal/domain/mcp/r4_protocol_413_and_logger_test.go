// 本文件验证第 4 轮红队 MCP 协议合规：超大体标准 413、通知帧 202 vs 显式 id:null 200、GET 隐藏工具与 SSE 探测 405，以及 WithRequestLogger 覆盖。
package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
)

func TestR4MCP413OversizeNotificationComplianceAndGetHardening(t *testing.T) {
	_, r, _, mcpKey, _ := setupMCPTest(t)

	// 1. GET /mcp 普通访问隐藏 available_tools；携带 Accept: text/event-stream 按规范返回 405 + Allow: POST。
	reqGet := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	recGet := httptest.NewRecorder()
	r.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK || strings.Contains(recGet.Body.String(), "available_tools") {
		t.Fatalf("GET /mcp 应返回 200 且隐藏工具清单: code=%d body=%s", recGet.Code, recGet.Body.String())
	}

	reqSSE := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	reqSSE.Header.Set("Accept", "text/event-stream")
	recSSE := httptest.NewRecorder()
	r.ServeHTTP(recSSE, reqSSE)
	if recSSE.Code != http.StatusMethodNotAllowed || !strings.Contains(recSSE.Header().Get("Allow"), "POST") {
		t.Fatalf("GET /mcp SSE 探测应返回 405 + Allow:POST: code=%d allow=%q", recSSE.Code, recSSE.Header().Get("Allow"))
	}

	// 2. 超大请求体（> 1 MB）必须返回标准 HTTP 413 Payload Too Large JSON 错误体（绝不可返回 200）。
	oversizeBody := `{"jsonrpc":"2.0","id":9,"method":"ping","params":{"pad":"` + strings.Repeat("A", 1024*1024+128) + `"}}`
	reqBig := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(oversizeBody))
	reqBig.Header.Set("Content-Type", "application/json")
	reqBig.Header.Set("Authorization", "Bearer "+mcpKey)
	recBig := httptest.NewRecorder()
	r.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("MCP 超过 1MB 请求体必须返回 HTTP 413，实际 code=%d body=%s", recBig.Code, recBig.Body.String())
	}

	// 3. JSON-RPC 2.0 通知帧（任意无 id 字段的方法）必须返回 HTTP 202 Accepted 且空响应体。
	for _, notif := range []string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"client/heartbeat"}`,
	} {
		reqN := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(notif))
		reqN.Header.Set("Content-Type", "application/json")
		reqN.Header.Set("Authorization", "Bearer "+mcpKey)
		recN := httptest.NewRecorder()
		r.ServeHTTP(recN, reqN)
		if recN.Code != http.StatusAccepted || recN.Body.Len() != 0 {
			t.Fatalf("无 id 通知帧 %s 预期 202 空体，实际 code=%d len=%d", notif, recN.Code, recN.Body.Len())
		}
	}

	// 4. 显式 "id": null 是合法请求而非通知，必须返回 HTTP 200 且响应体严格回显 "id": null。
	reqNullID := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":null,"method":"ping"}`))
	reqNullID.Header.Set("Content-Type", "application/json")
	reqNullID.Header.Set("Authorization", "Bearer "+mcpKey)
	recNullID := httptest.NewRecorder()
	r.ServeHTTP(recNullID, reqNullID)
	if recNullID.Code != http.StatusOK {
		t.Fatalf("显式 id:null 请求预期 HTTP 200，实际 %d body=%s", recNullID.Code, recNullID.Body.String())
	}
	var nullResp map[string]json.RawMessage
	if err := json.Unmarshal(recNullID.Body.Bytes(), &nullResp); err != nil || string(bytes.TrimSpace(nullResp["id"])) != "null" {
		t.Fatalf("显式 id:null 响应未正确回显 id:null: %s", recNullID.Body.String())
	}

	// 5. 覆盖 WithRequestLogger 与 RateLimitError 包装。
	var loggedCount atomic.Int32
	customRouter := chi.NewRouter()
	svc := mcp.NewService(
		nil,
		mcp.WithKeyVerifier(func(_ context.Context, _, _ string) (string, int, error) {
			return "key-rl-1", http.StatusTooManyRequests, &mcp.RateLimitError{
				RetryAfterSeconds: 42,
				Err:               errors.New("每分钟限流测试"),
			}
		}),
		mcp.WithRequestLogger(func(_ context.Context, keyID, _ string, statusCode int, _ int64, _ string) {
			if keyID == "key-rl-1" && statusCode == http.StatusTooManyRequests {
				loggedCount.Add(1)
			}
		}),
	)
	mcp.MountMCP(customRouter, svc)
	reqRL := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	reqRL.Header.Set("Content-Type", "application/json")
	recRL := httptest.NewRecorder()
	customRouter.ServeHTTP(recRL, reqRL)
	if recRL.Code != http.StatusTooManyRequests || recRL.Header().Get("Retry-After") != "42" || loggedCount.Load() != 1 {
		t.Fatalf("MCP 限流头与 WithRequestLogger 回调异常: code=%d retry=%q logged=%d", recRL.Code, recRL.Header().Get("Retry-After"), loggedCount.Load())
	}
	rlPlain := &mcp.RateLimitError{}
	if rlPlain.Error() == "" || rlPlain.Unwrap() != nil {
		t.Fatalf("空 RateLimitError 兜底行为异常: %q %v", rlPlain.Error(), rlPlain.Unwrap())
	}
}
