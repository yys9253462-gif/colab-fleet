package gateway

import "testing"

// TestS55M1808SingleTagCommaSeparatedMultiToolAndTruncatedReject 验证 S55-P2-47（M18-08）：
// 1）extractBalancedJSONObject 与 parseSingleToolCallBody 遇到逗号分隔多对象或逗号后半截断残串时，
//
//	绝不回退剥离单对象而静默吞掉第二条调用；
//
// 2）parseToolCallBody 与 extractToolCallTagsFromText（含双协议流式）完整提取单标签内逗号分隔多条调用，
//
//	遇后半截断整体拒绝并原样保留字面文本。
func TestS55M1808SingleTagCommaSeparatedMultiToolAndTruncatedReject(t *testing.T) {
	allowed := map[string]struct{}{"read": {}, "write": {}}

	t.Run("extractBalancedJSONObject与单对象解析拒绝逗号分隔多对象及后半截断", func(t *testing.T) {
		for _, raw := range []string{
			`{"name":"read","arguments":{"x":1}}, {"name":"write","arguments":{"y":2}}`,
			`{"name":"read","arguments":{"x":1}},{"name":"write","arguments":{"y":`,
			`{"name":"read","arguments":{"x":1}},, {"name":"write","arguments":{"y":2}}`,
		} {
			if extracted, ok := extractBalancedJSONObject(raw); ok {
				t.Fatalf("extractBalancedJSONObject 不应静默剥离逗号后第二个对象或截断残串：raw=%q extracted=%q", raw, extracted)
			}
			if call, ok := parseSingleToolCallBody(raw, allowed, nil); ok {
				t.Fatalf("parseSingleToolCallBody 不应静默吞掉第二条调用：raw=%q call=%+v", raw, call)
			}
		}
	})

	t.Run("单标签逗号分隔多条完整调用提取全部调用且保留大整数", func(t *testing.T) {
		body := `{"name":"read","arguments":{"x":1,"id":9007199254740993}}, {"name":"write","arguments":{"y":2}}`
		text := `前置<tool_call>` + body + `</tool_call>后置`
		rem, calls := extractToolCallTagsFromText(text, allowed, nil)
		if rem != "前置后置" {
			t.Fatalf("剩余文本异常：%q", rem)
		}
		if len(calls) != 2 || calls[0].name != "read" || calls[0].args != `{"id":9007199254740993,"x":1}` && calls[0].args != `{"x":1,"id":9007199254740993}` ||
			calls[1].name != "write" || calls[1].args != `{"y":2}` {
			t.Fatalf("逗号分隔多条调用提取异常：calls=%+v", calls)
		}
	})

	t.Run("单标签逗号分隔后半截断整体拒绝不吞掉第二条", func(t *testing.T) {
		trunc := `说明<tool_call>{"name":"read","arguments":{"x":1}}, {"name":"write","arguments":{"y":</tool_call>`
		rem, calls := extractToolCallTagsFromText(trunc, allowed, nil)
		if len(calls) != 0 || rem != trunc {
			t.Fatalf("逗号后半截断必须整体拒绝并保留原文：rem=%q calls=%+v", rem, calls)
		}
	})

	t.Run("开放接口与克劳德双协议流式完整提取单标签逗号分隔双调用", func(t *testing.T) {
		policy := chatToolPolicy{
			hasTools:               true,
			allowFallbackTextParse: true,
			allowedNames:           allowed,
		}
		names, args, _, fr := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{
				"content": `<tool_call>{"name":"read","arguments":{"x":1}}, {"name":"write","arguments":{"y":2}}</tool_call>`,
			}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}},
		})
		if len(names) != 2 || names[0] != "read" || args[0] != `{"x":1}` || names[1] != "write" || args[1] != `{"y":2}` || fr != "tool_calls" {
			t.Fatalf("开放接口流式逗号分隔双调用提取失败：names=%v args=%v fr=%q", names, args, fr)
		}

		toolsJSON := `[
			{"name":"read","input_schema":{"type":"object","properties":{"x":{"type":"integer"}}}},
			{"name":"write","input_schema":{"type":"object","properties":{"y":{"type":"integer"}}}}
		]`
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"content":"<tool_call>{\"name\":\"read\",\"arguments\":{\"x\":1}}, {\"name\":\"write\",\"arguments\":{\"y\":2}}</tool_call>"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		})
		if got.stopReason != "tool_use" || len(got.blocks) != 2 ||
			got.blocks[0].name != "read" || got.blocks[0].jsonArgs.String() != `{"x":1}` ||
			got.blocks[1].name != "write" || got.blocks[1].jsonArgs.String() != `{"y":2}` {
			t.Fatalf("克劳德流式逗号分隔双调用提取失败：stop=%q blocks=%+v", got.stopReason, got.blocks)
		}
	})
}
