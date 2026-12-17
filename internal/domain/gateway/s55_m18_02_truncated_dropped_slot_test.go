package gateway

import "testing"

// TestS55M1802AnthropicStreamEarlyDroppedWhitelistSlotLengthTruncation 验证 S55-P1-27（M18-02）：
// 克劳德流式多工具在后续工具处于非白名单/半截函数名阶段被提前丢弃时，
// 若其参数未闭合为完整合法对象且流尾遭遇 finish_reason="length"，必须置截断标记保留 stop_reason="max_tokens"；
// 若非白名单幻觉工具参数完整闭合或禁用并行已占满名额，则不得误标截断。
func TestS55M1802AnthropicStreamEarlyDroppedWhitelistSlotLengthTruncation(t *testing.T) {
	toolsJSON := `[
		{"name":"read_file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}},
		{"name":"write_file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}
	]`

	t.Run("半截前缀携带空白或残缺参数遇length保留max_tokens", func(t *testing.T) {
		for _, arg := range []string{` `, `{\"path\":`} {
			got := runAnthropicStreamFixture(t, toolsJSON, []string{
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":"write_","arguments":"` + arg + `"}}]}}]}`,
				`{"choices":[{"delta":{},"finish_reason":"length"}]}`,
			})
			if len(got.blocks) != 1 || got.stopReason != "max_tokens" {
				t.Fatalf("arg=%q 期望保留 max_tokens，实际 blocks=%d stop_reason=%q", arg, len(got.blocks), got.stopReason)
			}
		}
	})

	t.Run("非任何白名单前缀名称遇length保留max_tokens", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":"unknown_half","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"length"}]}`,
		})
		if len(got.blocks) != 1 || got.stopReason != "max_tokens" {
			t.Fatalf("非白名单前缀无参截断期望保留 max_tokens，实际 blocks=%d stop_reason=%q", len(got.blocks), got.stopReason)
		}
	})

	t.Run("空参半截前缀后夹杂文本触发提前清理遇length仍保留max_tokens", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":"write_","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"content":"补充说明"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"length"}]}`,
		})
		if got.stopReason != "max_tokens" {
			t.Fatalf("空参半截前缀夹杂文本提前清理后遇 length 必须保留 max_tokens，实际 %q", got.stopReason)
		}
	})

	t.Run("提前丢弃的非白名单工具若后续补齐完整合法对象遇length不误标截断", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":"ghost_tool","arguments":"{\"x\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"arguments":"1}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"length"}]}`,
		})
		if len(got.blocks) != 1 || got.stopReason != "tool_use" {
			t.Fatalf("参数完整闭合的非白名单工具不应导致合法首工具误退化为 max_tokens：blocks=%d stop_reason=%q", len(got.blocks), got.stopReason)
		}
	})

	t.Run("禁用并行首工具已占位时后续半截非白名单不误标截断", func(t *testing.T) {
		got := runAnthropicStreamFixtureWithBodyExtra(t, toolsJSON, `"tool_choice":{"type":"auto","disable_parallel_tool_use":true}`, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":"unknown_half","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"length"}]}`,
		})
		if len(got.blocks) != 1 || got.stopReason != "tool_use" {
			t.Fatalf("禁用并行首工具已完整占位时后续丢弃槽位不应改写为 max_tokens：blocks=%d stop_reason=%q", len(got.blocks), got.stopReason)
		}
	})
}
