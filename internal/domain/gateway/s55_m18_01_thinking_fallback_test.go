package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func runAnthropicStreamFixtureWithBodyExtra(t *testing.T, toolsJSON, extraFields string, frames []string) verifiedAnthropicStream {
	t.Helper()
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, data := range frames {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-s55-anth", upstream.URL, "org/s55-anth", "openai-chat", "live", "", "", false)
	extra := ""
	if strings.TrimSpace(extraFields) != "" {
		extra = "," + extraFields
	}
	body := fmt.Sprintf(`{"model":"org/s55-anth","stream":true,"messages":[{"role":"user","content":"go"}],"tools":%s%s}`, toolsJSON, extra)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("x-api-key", apiKey)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	return parseAndVerifyAnthropicSSE(t, rec.Body.String())
}

// TestS55M1801AnthropicStreamThinkingFallbackDeferred 验证 S55-P1-26（M18-01）：
// 克劳德流式思考阶段严禁实时抢先发射工具调用；思考草稿若后续跟随正常正文、原生工具调用或正文标签调用，
// 必须立即作废思考候选调用并按原序保留思考文本，绝不误改 stop_reason 或在禁用并行时顶掉原生调用；
// 仅当整条流结束且全程无原生调用且正文为空时才在流尾发射思考中提取的候选调用。
func TestS55M1801AnthropicStreamThinkingFallbackDeferred(t *testing.T) {
	toolsJSON := `[
		{"name":"delete_file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}},
		{"name":"get_weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}
	]`

	t.Run("思考草稿演练并否决后输出正文须保持end_turn且不发射工具", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"reasoning_content":"先假设调用 <tool_call>{\"name\":\"delete_file\",\"arguments\":{\"path\":\"/tmp/a\"}}</tool_call> 不对，不应该删文件。"}}]}`,
			`{"choices":[{"delta":{"content":"不需要删除任何文件。"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		})
		if got.stopReason != "end_turn" {
			t.Fatalf("思考草稿否决后输出正文必须返回 end_turn，实际 %q", got.stopReason)
		}
		for _, blk := range got.blocks {
			if blk.kind == "tool_use" {
				t.Fatalf("思考草稿已被后续正文否决，绝不应发射 tool_use 块：blocks=%+v", got.blocks)
			}
		}
		if len(got.blocks) != 2 || got.blocks[0].kind != "thinking" || got.blocks[1].kind != "text" {
			t.Fatalf("期望 thinking+text 两块，实际 blocks=%+v", got.blocks)
		}
		wantThink := `先假设调用 <tool_call>{"name":"delete_file","arguments":{"path":"/tmp/a"}}</tool_call> 不对，不应该删文件。`
		if got.blocks[0].thinking.String() != wantThink {
			t.Fatalf("作废思考候选后须按原顺序保留思考全文，期望 %q，实际 %q", wantThink, got.blocks[0].thinking.String())
		}
		if got.blocks[1].text.String() != "不需要删除任何文件。" {
			t.Fatalf("正文内容异常：%q", got.blocks[1].text.String())
		}
	})

	t.Run("思考草稿后接原生调用在禁用并行下不顶掉原生调用", func(t *testing.T) {
		got := runAnthropicStreamFixtureWithBodyExtra(t, toolsJSON, `"tool_choice":{"type":"auto","disable_parallel_tool_use":true}`, []string{
			`{"choices":[{"delta":{"reasoning_content":"草稿 <tool_call>{\"name\":\"delete_file\",\"arguments\":{\"path\":\"/tmp/bad\"}}</tool_call> 还是改查天气吧"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_real_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"北京\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if got.stopReason != "tool_use" {
			t.Fatalf("期望 stop_reason=tool_use，实际 %q", got.stopReason)
		}
		var tools []string
		var toolArgs []string
		for _, blk := range got.blocks {
			if blk.kind == "tool_use" {
				tools = append(tools, blk.name)
				toolArgs = append(toolArgs, blk.jsonArgs.String())
			}
		}
		if len(tools) != 1 || tools[0] != "get_weather" || toolArgs[0] != `{"city":"北京"}` {
			t.Fatalf("禁用并行时思考草稿不得顶掉原生工具调用，期望唯一 get_weather，实际 tools=%v args=%v blocks=%+v", tools, toolArgs, got.blocks)
		}
	})

	t.Run("思考草稿后接原生调用在普通模式不产生幽灵调用", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"reasoning_content":"尝试 <tool_call>{\"name\":\"delete_file\",\"arguments\":{\"path\":\"/tmp/x\"}}</tool_call>"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_real_2","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"上海\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		var tools []string
		for _, blk := range got.blocks {
			if blk.kind == "tool_use" {
				tools = append(tools, blk.name)
			}
		}
		if len(tools) != 1 || tools[0] != "get_weather" {
			t.Fatalf("普通模式下思考草稿不得产生幽灵工具调用，期望仅 get_weather，实际 tools=%v", tools)
		}
	})

	t.Run("思考草稿后接正文标签调用仅执行正文调用且保留思考原文", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"reasoning_content":"思考中 <tool_call>{\"name\":\"delete_file\",\"arguments\":{\"path\":\"/tmp/old\"}}</tool_call>"}}]}`,
			`{"choices":[{"delta":{"content":"<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"深圳\"}}</tool_call>"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		})
		var tools []string
		for _, blk := range got.blocks {
			if blk.kind == "tool_use" {
				tools = append(tools, blk.name)
			}
		}
		if len(tools) != 1 || tools[0] != "get_weather" {
			t.Fatalf("正文存在标签调用时不得发射思考草稿调用，期望仅 get_weather，实际 tools=%v blocks=%+v", tools, got.blocks)
		}
	})

	t.Run("全程无原生调用且正文为空时流尾正常发射思考提取调用", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"reasoning_content":"先分析<tool_"}}]}`,
			`{"choices":[{"delta":{"reasoning_content":"call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"成都\"}}</tool_call>"}}]}`,
			`{"choices":[{"delta":{"content":"   \n"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		})
		if got.stopReason != "tool_use" {
			t.Fatalf("仅思考含标签且正文空白时期望 stop_reason=tool_use，实际 %q", got.stopReason)
		}
		var tools []string
		var toolArgs []string
		for _, blk := range got.blocks {
			if blk.kind == "tool_use" {
				tools = append(tools, blk.name)
				toolArgs = append(toolArgs, blk.jsonArgs.String())
			}
		}
		if len(tools) != 1 || tools[0] != "get_weather" || toolArgs[0] != `{"city":"成都"}` {
			t.Fatalf("流尾思考兜底发射异常：tools=%v args=%v blocks=%+v", tools, toolArgs, got.blocks)
		}
	})
}
