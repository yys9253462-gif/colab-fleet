package gateway

import (
	"fmt"
	"strings"
	"testing"
)

// TestS55M1805AnthropicStreamFallbackNonObjectArgsNormalized 验证 S55-P1-30（M18-05）：
// 克劳德流式 <tool_call> 标签兜底遇到数组、纯文本等非 JSON 对象类型 arguments 时，
// 必须先归一化为合法顶层 JSON 对象 "{}" 再送入 handleToolDelta，
// 既满足 Anthropic 协议 tool_use.input 必为对象的契约，又不致 toolArgumentState.invalid 永久阻塞后续工具与超 1 MiB 正文。
func TestS55M1805AnthropicStreamFallbackNonObjectArgsNormalized(t *testing.T) {
	toolsJSON := `[
		{"name":"get_weather","input_schema":{"type":"object","properties":{"city":{"type":"string"},"meta":{"type":"object"}}}},
		{"name":"ping","input_schema":{"type":"object","properties":{},"additionalProperties":false}}
	]`

	t.Run("正文标签数组型参数归一化为对象且不阻塞后续工具与超1MiB正文", func(t *testing.T) {
		bigText := strings.Repeat("甲", 400*1024) // 约 1.2 MiB UTF-8 正文，若前工具卡住会触发 queueText 1 MiB 422
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"content":"<tool_call>{\"name\":\"get_weather\",\"arguments\":[\"北京\"]}</tool_call>"}}]}`,
			`{"choices":[{"delta":{"content":"<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"上海\"}}</tool_call>"}}]}`,
			fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, bigText),
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		})
		if got.stopReason != "tool_use" {
			t.Fatalf("期望 stop_reason=tool_use，实际 %q", got.stopReason)
		}
		var tools []*verifiedAnthropicBlock
		var textTotal int
		for _, blk := range got.blocks {
			if blk.kind == "tool_use" {
				tools = append(tools, blk)
			} else if blk.kind == "text" {
				textTotal += blk.text.Len()
			}
		}
		if len(tools) != 2 {
			t.Fatalf("期望产出 2 条 tool_use，实际 %d", len(tools))
		}
		if tools[0].jsonArgs.String() != "{}" {
			t.Fatalf("数组型 arguments 必须归一化为 \"{}\"，实际 %q", tools[0].jsonArgs.String())
		}
		if tools[1].jsonArgs.String() != `{"city":"上海"}` {
			t.Fatalf("第二条工具参数异常：%q", tools[1].jsonArgs.String())
		}
		if textTotal != len(bigText) {
			t.Fatalf("超 1 MiB 后续正文应实时完整刷出，期望 %d 字节，实际 %d", len(bigText), textTotal)
		}
	})

	t.Run("正文标签纯文本参数与思考标签数组参数均归一化为对象", func(t *testing.T) {
		gotText := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"content":"<tool_call>{\"name\":\"get_weather\",\"arguments\":\"北京\"}</tool_call>"}}]}`,
			`{"choices":[{"delta":{"content":"后续正文"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		})
		if gotText.stopReason != "tool_use" || len(gotText.blocks) != 2 ||
			gotText.blocks[0].kind != "tool_use" || gotText.blocks[0].jsonArgs.String() != "{}" ||
			gotText.blocks[1].kind != "text" || gotText.blocks[1].text.String() != "后续正文" {
			t.Fatalf("纯文本参数未归一化为对象或阻塞后续正文：stop=%q blocks=%+v", gotText.stopReason, gotText.blocks)
		}

		gotThink := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"reasoning_content":"<tool_call>{\"name\":\"get_weather\",\"arguments\":[1,2]}</tool_call>"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		})
		if gotThink.stopReason != "tool_use" || len(gotThink.blocks) != 1 ||
			gotThink.blocks[0].kind != "tool_use" || gotThink.blocks[0].jsonArgs.String() != "{}" {
			t.Fatalf("思考兜底数组型参数未归一化为对象：stop=%q blocks=%+v", gotThink.stopReason, gotThink.blocks)
		}
	})

	t.Run("合法对象解包字符串字段并保留大整数及清洗零参垃圾键", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"content":"<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"深圳\",\"meta\":\"{\\\"id\\\":9007199254740993}\"}}</tool_call>"}}]}`,
			`{"choices":[{"delta":{"content":"<tool_call>{\"name\":\"ping\",\"arguments\":{\"ping\":\"junk\"}}</tool_call>"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		})
		if len(got.blocks) != 2 {
			t.Fatalf("期望 2 条 tool_use，实际 %d", len(got.blocks))
		}
		if !strings.Contains(got.blocks[0].jsonArgs.String(), `"meta":{"id":9007199254740993}`) {
			t.Fatalf("合法对象字符串字段解包或大整数精度异常：%q", got.blocks[0].jsonArgs.String())
		}
		if got.blocks[1].jsonArgs.String() != "{}" {
			t.Fatalf("零参兜底调用应清洗同名垃圾键为 \"{}\"，实际 %q", got.blocks[1].jsonArgs.String())
		}
	})
}
