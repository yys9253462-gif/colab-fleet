package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS53AnthropicStreamDeferredToolName 验证 P1-14 的相邻路径：Claude 流式接口转接 OpenAI 上游时，
// 首帧仅开槽带编号、或省略索引且函数名晚到，客户端收到的 tool_use 编号、名称与完整参数都不能丢。
func TestS53AnthropicStreamDeferredToolName(t *testing.T) {
	for _, tc := range []struct {
		name, wantID string
		frames       []string
	}{
		{"带索引首帧仅开槽", "call_1", []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"read","arguments":"{\"n\":1}"}}]}}]}`,
		}},
		{"无索引函数名晚到", "call_2", []string{
			`{"choices":[{"delta":{"tool_calls":[{"id":"call_2","type":"function","function":{"arguments":"{\"n\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"read","arguments":"1}"}}]}}]}`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, data := range append(tc.frames, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`, "[DONE]") {
					fmt.Fprintf(w, "data: %s\n\n", data)
				}
			}))
			defer upstream.Close()
			seedR29NodeAndDep(t, svc, "node-s53", upstream.URL, "org/s53", "openai-chat", "live", "", "", false)
			body := `{"model":"org/s53","stream":true,"messages":[{"role":"user","content":"go"}],"tools":[{"name":"read","input_schema":{"type":"object","properties":{"n":{"type":"integer"}}}}]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("状态码 %d", rec.Code)
			}
			got := parseAndVerifyAnthropicSSE(t, rec.Body.String())
			var tools []string
			for _, b := range got.blocks {
				if b.kind == "tool_use" {
					tools = append(tools, b.id+"|"+b.name+"|"+b.jsonArgs.String())
				}
			}
			if len(tools) != 1 || tools[0] != tc.wantID+`|read|{"n":1}` {
				t.Fatalf("tool_use 不完整：%v\n%s", tools, rec.Body.String())
			}
		})
	}
}
