package gateway

import "testing"

// TestS55M1804OpenAIStreamPrefixSlotFollowedByNewToolSplitsSlot 验证 S55-P1-29（M18-04）：
// 开放接口流式在同索引或同静态编号下，残缺前缀空参旧槽后紧跟合法异名新工具空参头帧时，
// 必须命中冲突检测拆出新槽并保留合法工具与后续参数，绝不绕过前缀检查误拼接后整槽丢弃；
// 同时保持合法前缀分片（含尾片带参）正常合并。
func TestS55M1804OpenAIStreamPrefixSlotFollowedByNewToolSplitsSlot(t *testing.T) {
	policy := chatToolPolicy{
		hasTools:     true,
		allowedNames: map[string]struct{}{"get_weather": {}, "list_files": {}},
	}

	t.Run("同索引残缺前缀空参旧槽后接合法异名空参头帧须拆槽保留新工具", func(t *testing.T) {
		names, args, _, fr := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"name": "get_", "arguments": ""}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"name": "list_files", "arguments": ""}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"arguments": `{"dir":"/tmp"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if len(names) != 1 || names[0] != "list_files" || args[0] != `{"dir":"/tmp"}` || fr != "tool_calls" {
			t.Fatalf("同索引残缺前缀旧槽误吞合法新工具 list_files：names=%v args=%v fr=%q", names, args, fr)
		}
	})

	t.Run("同静态编号残缺前缀空参旧槽后接合法异名空参头帧须拆槽保留新工具", func(t *testing.T) {
		names, args, _, fr := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "call_dup", "function": map[string]any{"name": "get_", "arguments": ""}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "call_dup", "function": map[string]any{"name": "list_files", "arguments": ""}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "call_dup", "function": map[string]any{"arguments": `{"dir":"/var"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if len(names) != 1 || names[0] != "list_files" || args[0] != `{"dir":"/var"}` || fr != "tool_calls" {
			t.Fatalf("同静态编号残缺前缀旧槽误吞合法新工具 list_files：names=%v args=%v fr=%q", names, args, fr)
		}
	})

	t.Run("同索引合法前缀分片空参与尾片带参仍正常拼接", func(t *testing.T) {
		names, args, _, fr := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"name": "get_", "arguments": ""}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"name": "weather", "arguments": `{"city":"杭州"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if len(names) != 1 || names[0] != "get_weather" || args[0] != `{"city":"杭州"}` || fr != "tool_calls" {
			t.Fatalf("同索引合法分片拼接回归失败：names=%v args=%v fr=%q", names, args, fr)
		}
	})
}
