package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestS55M1807ZeroParamDSMLMultiChunkAcrossThresholdGrace 验证 S55-P2-46（M18-07）：
// 双协议非严格零参工具在 4 KiB（开放接口）与 16 KiB（克劳德）阈值处遭遇三帧及以上小词元拆分 DSML 内部标记时，
// 只要拼接尾部命中任一 DSML 标记真前缀即宽限最多 16 字节等待后续小词元确认，凑齐完整标记后锁定清洗为 "{}"，
// 绝不提前切直通泄漏标记；若后续证实并非 DSML，则正常切换直通完整保留动态参数。
func TestS55M1807ZeroParamDSMLMultiChunkAcrossThresholdGrace(t *testing.T) {
	openAIPolicy := chatToolPolicy{
		hasTools:       true,
		allowedNames:   map[string]struct{}{"ping": {}},
		zeroParamTools: map[string]struct{}{"ping": {}},
		toolSchemas: map[string]map[string]any{
			"ping": {"type": "object", "properties": map[string]any{}},
		},
	}
	anthropicToolsJSON := `[{"name":"ping","input_schema":{"type":"object","properties":{}}}]`

	t.Run("开放接口四帧小词元跨4KiB拆断全角DSML标记仍锁定清洗", func(t *testing.T) {
		// 帧 1 精确停在 4096 字节边界并以 "<｜" 结尾；帧 2 "DS" 越过 4096；帧 3 "ML"；帧 4 "｜invoke>..."
		prefix := `{"x":"` + strings.Repeat("a", maxZeroParamArgBufferBytes-len(`{"x":"`)-len("<｜")) + "<｜"
		if len(prefix) != maxZeroParamArgBufferBytes {
			t.Fatalf("前置长度应精确等于 4KiB，实际 %d", len(prefix))
		}
		_, args, _, _ := collectOpenAINormalizerSlots(t, openAIPolicy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "c_m1807_1", "type": "function", "function": map[string]any{"name": "ping", "arguments": prefix}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"arguments": "DS"}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"arguments": "ML"}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"arguments": `｜invoke>` + strings.Repeat("z", 64) + `"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if args[0] != "{}" {
			t.Fatalf("开放接口四帧小词元跨 4KiB 拆断 DSML 标记泄漏：got=%.80q", args[0])
		}
	})

	t.Run("开放接口三帧小词元跨4KiB拆断ASCII形式DSML标记仍锁定清洗", func(t *testing.T) {
		prefix := `{"x":"` + strings.Repeat("a", maxZeroParamArgBufferBytes-len(`{"x":"`)-len("</|")) + "</|"
		_, args, _, _ := collectOpenAINormalizerSlots(t, openAIPolicy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "c_m1807_2", "type": "function", "function": map[string]any{"name": "ping", "arguments": prefix}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"arguments": "DS"}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"arguments": `ML|call>"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if args[0] != "{}" {
			t.Fatalf("开放接口三帧小词元跨 4KiB 拆断 ASCII DSML 标记泄漏：got=%.80q", args[0])
		}
	})

	t.Run("克劳德四帧小词元跨16KiB拆断DSML标记仍锁定清洗", func(t *testing.T) {
		prefix := `{"x":"` + strings.Repeat("a", maxZeroParamToolBufferBytes-len(`{"x":"`)-len("<｜")) + "<｜"
		if len(prefix) != maxZeroParamToolBufferBytes {
			t.Fatalf("前置长度应精确等于 16KiB，实际 %d", len(prefix))
		}
		p1, _ := json.Marshal(prefix)
		p2, _ := json.Marshal("DS")
		p3, _ := json.Marshal("ML")
		p4, _ := json.Marshal(`｜invoke>` + strings.Repeat("z", 64) + `"}`)
		got := runAnthropicStreamFixture(t, anthropicToolsJSON, []string{
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_m1807_3","function":{"name":"ping","arguments":%s}}]}}]}`, string(p1)),
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":%s}}]}}]}`, string(p2)),
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":%s}}]}}]}`, string(p3)),
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":%s}}]}}]}`, string(p4)),
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(got.blocks) != 1 || got.blocks[0].jsonArgs.String() != "{}" {
			t.Fatalf("克劳德四帧小词元跨 16KiB 拆断 DSML 标记泄漏：got=%.80q", got.blocks[0].jsonArgs.String())
		}
	})

	t.Run("双协议非DSML普通动态大参数在宽限后正常切直通完整保留", func(t *testing.T) {
		prefixOAI := `{"x":"` + strings.Repeat("a", maxZeroParamArgBufferBytes-len(`{"x":"`)-len("<｜")) + "<｜"
		tailOAI := `normal_payload_end"}`
		wantOAI := prefixOAI + "DS" + tailOAI
		_, argsOAI, _, _ := collectOpenAINormalizerSlots(t, openAIPolicy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "c_m1807_4", "type": "function", "function": map[string]any{"name": "ping", "arguments": prefixOAI}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"arguments": "DS"}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"arguments": tailOAI}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if argsOAI[0] != wantOAI {
			t.Fatalf("开放接口普通大参数宽限后应完整直通：gotLen=%d wantLen=%d", len(argsOAI[0]), len(wantOAI))
		}

		prefixAnth := `{"x":"` + strings.Repeat("a", maxZeroParamToolBufferBytes-len(`{"x":"`)-len("<｜")) + "<｜"
		tailAnth := `normal_payload_end"}`
		wantAnth := prefixAnth + "DS" + tailAnth
		p1, _ := json.Marshal(prefixAnth)
		p2, _ := json.Marshal("DS")
		p3, _ := json.Marshal(tailAnth)
		gotAnth := runAnthropicStreamFixture(t, anthropicToolsJSON, []string{
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_m1807_5","function":{"name":"ping","arguments":%s}}]}}]}`, string(p1)),
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":%s}}]}}]}`, string(p2)),
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":%s}}]}}]}`, string(p3)),
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(gotAnth.blocks) != 1 || gotAnth.blocks[0].jsonArgs.String() != wantAnth {
			t.Fatalf("克劳德普通大参数宽限后应完整直通：gotLen=%d wantLen=%d", gotAnth.blocks[0].jsonArgs.Len(), len(wantAnth))
		}
	})
}
