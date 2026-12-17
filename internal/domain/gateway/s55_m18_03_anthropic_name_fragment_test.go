package gateway

import "testing"

// TestS55M1803AnthropicStreamSplitFunctionNameWithArgsAndSameID 验证 S55-P1-28（M18-03）：
// 克劳德流式函数名分片拼接在尾片同帧携带首段参数或重复附带相同工具编号 id 时，
// 须正常拼接完整函数名并发射工具，绝不误拆槽导致整条合法工具蒸发；
// 同时保持白名单前缀守卫，非前缀异名仍须正确拆出新槽。
func TestS55M1803AnthropicStreamSplitFunctionNameWithArgsAndSameID(t *testing.T) {
	toolsJSON := `[
		{"name":"get_weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}},
		{"name":"list_files","input_schema":{"type":"object","properties":{"dir":{"type":"string"}}}}
	]`

	t.Run("带索引函数名分片尾片同帧带参正常拼接发射", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"weather","arguments":"{\"city\":\"北京\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if got.stopReason != "tool_use" || len(got.blocks) != 1 || got.blocks[0].name != "get_weather" || got.blocks[0].jsonArgs.String() != `{"city":"北京"}` {
			t.Fatalf("带索引尾片带参分片拼接失败：stop=%q blocks=%+v", got.stopReason, got.blocks)
		}
	})

	t.Run("无索引函数名分片尾片同帧带参正常拼接发射", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"get_","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"weather","arguments":"{\"city\":\"上海\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if got.stopReason != "tool_use" || len(got.blocks) != 1 || got.blocks[0].name != "get_weather" || got.blocks[0].jsonArgs.String() != `{"city":"上海"}` {
			t.Fatalf("无索引尾片带参分片拼接失败：stop=%q blocks=%+v", got.stopReason, got.blocks)
		}
	})

	t.Run("带索引且每帧重复附带相同ID的函数名分片正常拼接发射", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_same_1","type":"function","function":{"name":"get","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_same_1","function":{"name":"_","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_same_1","function":{"name":"weather","arguments":"{\"city\":\"广州\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if got.stopReason != "tool_use" || len(got.blocks) != 1 || got.blocks[0].name != "get_weather" || got.blocks[0].jsonArgs.String() != `{"city":"广州"}` {
			t.Fatalf("带索引重复相同 ID 分片拼接失败：stop=%q blocks=%+v", got.stopReason, got.blocks)
		}
	})

	t.Run("无索引且每帧重复附带相同ID的函数名分片正常拼接发射", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"id":"call_same_2","type":"function","function":{"name":"get_","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"id":"call_same_2","function":{"name":"weather","arguments":"{\"city\":\"深圳\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if got.stopReason != "tool_use" || len(got.blocks) != 1 || got.blocks[0].name != "get_weather" || got.blocks[0].jsonArgs.String() != `{"city":"深圳"}` {
			t.Fatalf("无索引重复相同 ID 分片拼接失败：stop=%q blocks=%+v", got.stopReason, got.blocks)
		}
	})

	t.Run("前缀守卫拦截非前缀异名误拼并正常拆槽发射新工具", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"get_","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"list_files","arguments":"{\"dir\":\"/tmp\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if got.stopReason != "tool_use" || len(got.blocks) != 1 || got.blocks[0].name != "list_files" || got.blocks[0].jsonArgs.String() != `{"dir":"/tmp"}` {
			t.Fatalf("非前缀异名新工具应拆槽正常发射：stop=%q blocks=%+v", got.stopReason, got.blocks)
		}
	})
}
