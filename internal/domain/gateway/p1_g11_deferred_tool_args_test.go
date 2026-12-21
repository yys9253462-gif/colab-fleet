package gateway_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

// g11StreamBody 走真实 OpenAI 流式代理，返回客户端收到的原始 SSE 文本。
func g11StreamBody(t *testing.T, frames ...string) (int, string) {
	t.Helper()
	code, body, _ := g11StreamRepeat(t, 1, frames...)
	return code, body
}

// g11StreamRepeat 在同一部署上重复发送 n 次相同的流式请求，返回最后一次结果和网关服务。
func g11StreamRepeat(t *testing.T, n int, frames ...string) (int, string, *gateway.Service) {
	t.Helper()
	h := newGatewayHarness(t, core.ModeLive)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range frames {
			fmt.Fprintf(w, "data: {\"choices\":[%s]}\n\n", frame)
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	h.seedDeployment(t, "g11", "G4", up.URL, "fixture", "openai-chat", "live", "{}", 10, 500)
	key := createTestAPIKey(t, h)
	var rec *httptest.ResponseRecorder
	for i := 0; i < n; i++ {
		rec = postOpenAIChat(t, h.router, key, `{
		"model":"fixture","stream":true,"messages":[{"role":"user","content":"测试"}],
		"tools":[{"type":"function","function":{"name":"a","parameters":{"type":"object","properties":{"x":{"type":"string"}}}}}]
	}`)
	}
	return rec.Code, rec.Body.String(), h.gwSvc
}

// g11ToolArgs 按工具索引拼接客户端收到的参数增量，同时返回流内错误事件。
func g11ToolArgs(t *testing.T, body string) (map[int]string, map[int]string, []string) {
	t.Helper()
	args := make(map[int]string)
	names := make(map[int]string)
	var errs []string
	for _, frame := range strings.Split(strings.TrimSpace(body), "\n\n") {
		raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(frame), "data:"))
		if raw == "" || raw == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []streamOrderChoice
			Error   *struct{ Message, Type, Code string }
		}
		if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
			t.Fatalf("SSE 帧无法解析 %.200q：%v", raw, err)
		}
		if chunk.Error != nil {
			errs = append(errs, chunk.Error.Code+"："+chunk.Error.Message)
		}
		for _, ch := range chunk.Choices {
			for _, tool := range ch.Delta.Tools {
				args[tool.Index] += tool.Function.Arguments
				if tool.Function.Name != "" {
					names[tool.Index] = tool.Function.Name
				}
			}
		}
	}
	return args, names, errs
}

// TestP1G11DeferredToolNameKeepsCachedArgs 验证 G11：函数名晚于参数前缀到达，
// 且第二帧 id、type、index 与首帧相同，客户端仍须收到缓存前缀与尾部合并后的完整参数。
func TestP1G11DeferredToolNameKeepsCachedArgs(t *testing.T) {
	code, body := g11StreamBody(t,
		`{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"arguments":"{\"x\":"}}]}}`,
		`{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"a","arguments":"\"v\"}"}}]}}`,
		`{"delta":{},"finish_reason":"tool_calls"}`)
	if code != http.StatusOK {
		t.Fatalf("状态码 %d", code)
	}
	args, names, errs := g11ToolArgs(t, body)
	if len(errs) > 0 {
		t.Fatalf("短参数不应报错：%v", errs)
	}
	if names[0] != "a" || args[0] != `{"x":"v"}` || !json.Valid([]byte(args[0])) {
		t.Fatalf("缓存的参数前缀丢失：name=%q arguments=%q（期望 {\"x\":\"v\"}）", names[0], args[0])
	}
}

// TestP1G11DeferredToolArgsOverflowReportsError 验证 G11：函数名迟迟不到、缓存参数超过 64 KiB 时，
// 网关必须向客户端发出明确的错误事件，不得静默丢弃前缀后只下发尾部。
func TestP1G11DeferredToolArgsOverflowReportsError(t *testing.T) {
	prefix := `{"x":"` + strings.Repeat("k", 64*1024)
	prefixJSON, _ := json.Marshal(prefix)
	code, body := g11StreamBody(t,
		`{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"arguments":`+string(prefixJSON)+`}}]}}`,
		`{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"a","arguments":"\"}"}}]}}`,
		`{"delta":{},"finish_reason":"tool_calls"}`)
	// 首有效帧尚未写出即触发 64 KiB 暂存超限时直接返回真实 HTTP 422（不伪装假 200），仍带明确 tool_arguments_too_large 错误体。
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("状态码 %d（期望 422）", code)
	}
	args, _, errs := g11ToolArgs(t, body)
	if len(errs) != 1 || !strings.Contains(errs[0], "tool_arguments_too_large") {
		t.Fatalf("超过缓存上限应返回明确错误事件，实际 errors=%v 收到参数 %d 字节", errs, len(args[0]))
	}
	if got := args[0]; got != "" {
		t.Fatalf("超限后不得下发残缺参数，实际收到 %d 字节：%.40q", len(got), got)
	}
	if strings.Contains(body, "data: [DONE]") {
		t.Fatal("超限终止后不应再发送 [DONE]")
	}
}

// TestP1G11OverflowDoesNotTripNodeCircuit 验证：参数超限是模型输出问题，反复出现也不能把健康节点熔断。
func TestP1G11OverflowDoesNotTripNodeCircuit(t *testing.T) {
	prefix := `{"x":"` + strings.Repeat("k", 64*1024)
	prefixJSON, _ := json.Marshal(prefix)
	_, _, svc := g11StreamRepeat(t, 6,
		`{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"arguments":`+string(prefixJSON)+`}}]}}`,
		`{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"a","arguments":"\"}"}}]}}`,
		`{"delta":{},"finish_reason":"tool_calls"}`)
	if svc.IsCircuitOpen("g11") {
		t.Fatal("工具参数超限被计入节点熔断，健康节点被摘除")
	}
}
