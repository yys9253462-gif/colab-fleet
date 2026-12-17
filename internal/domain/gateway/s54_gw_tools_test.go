package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P135DecodeJSONUseNumberRejectsTrailingAndMultiToolTag 验证 P1-35：
// 1）decodeJSONUseNumber 拒绝任何含尾随非空白字节的双对象粘连或截断串；
// 2）非流式 tool_calls 与旧版 function_call 策略规范化不会把双对象粘连参数洗白为仅首对象；
// 3）单 <tool_call> 标签内相邻多对象调用在提取器中按多条解析，后半截断时拒绝静默吞掉。
func TestS54P135DecodeJSONUseNumberRejectsTrailingAndMultiToolTag(t *testing.T) {
	t.Run("精确解码拒绝双对象粘连与尾随截断", func(t *testing.T) {
		for _, raw := range []string{
			`{"a":1}{"b":2}`,
			`{"a":1}{"b":`,
			`{"a":1} trailing`,
		} {
			var parsed map[string]any
			if err := decodeJSONUseNumber(raw, &parsed); err == nil {
				t.Fatalf("期望拒绝含尾随内容的 JSON %q，但实际解码成功：%v", raw, parsed)
			}
		}
		// 正常单个顶层对象（允许前后空白）须正常通过并保留大整数精度。
		var okObj map[string]any
		if err := decodeJSONUseNumber("  {\"id\":9007199254740993}\n", &okObj); err != nil {
			t.Fatalf("合法单对象解码不应失败：%v", err)
		}
	})

	t.Run("非流式策略规范化不洗白粘连参数", func(t *testing.T) {
		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"a": map[string]any{"type": "integer"},
				"b": map[string]any{"type": "integer"},
			},
		}
		policy := chatToolPolicy{
			hasTools:     true,
			allowedNames: map[string]struct{}{"act": {}},
			toolSchemas:  map[string]map[string]any{"act": schema},
		}

		// 标准 tool_calls 分支
		rawSticky := `{"a":1}{"b":2}`
		comp := map[string]any{
			"choices": []any{
				map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{
							map[string]any{
								"id":   "call_sticky",
								"type": "function",
								"function": map[string]any{
									"name":      "act",
									"arguments": rawSticky,
								},
							},
						},
					},
				},
			},
		}
		applyPolicyToChatCompletion(comp, policy)
		gotArgs := comp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
		if gotArgs != rawSticky {
			t.Fatalf("tool_calls 粘连参数被静默篡改为 %q，期望原样保留 %q", gotArgs, rawSticky)
		}

		// 旧版 function_call 分支
		compLegacy := map[string]any{
			"choices": []any{
				map[string]any{
					"finish_reason": "function_call",
					"message": map[string]any{
						"role": "assistant",
						"function_call": map[string]any{
							"name":      "act",
							"arguments": rawSticky,
						},
					},
				},
			},
		}
		applyPolicyToChatCompletion(compLegacy, policy)
		gotLegacyArgs := compLegacy["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["function_call"].(map[string]any)["arguments"].(string)
		if gotLegacyArgs != rawSticky {
			t.Fatalf("旧版 function_call 粘连参数被静默篡改为 %q，期望原样保留 %q", gotLegacyArgs, rawSticky)
		}
	})

	t.Run("单标签多调用按多条解析且拒绝吞掉截断尾段", func(t *testing.T) {
		allowed := map[string]struct{}{"read": {}, "write": {}}
		multiBody := `{"name":"read","arguments":{"x":1}}{"name":"write","arguments":{"y":2}}`
		if call, ok := parseSingleToolCallBody(multiBody, allowed, nil); ok {
			t.Fatalf("parseSingleToolCallBody 不得静默吞掉第二个对象并返回单条调用：%#v", call)
		}

		// 非流式文本提取应产出两条调用
		text := `先处理一下<tool_call>` + multiBody + `</tool_call>完成`
		rem, calls := extractToolCallTagsFromText(text, allowed, nil)
		if len(calls) != 2 || calls[0].name != "read" || calls[0].args != `{"x":1}` || calls[1].name != "write" || calls[1].args != `{"y":2}` {
			t.Fatalf("非流式单标签双调用提取异常：rem=%q calls=%+v", rem, calls)
		}
		if rem != "先处理一下完成" {
			t.Fatalf("非流式剩余文本异常：%q", rem)
		}

		// 流式兜底提取应产出两条调用
		norm := newOpenAIStreamToolNormalizer(chatToolPolicy{
			hasTools:               true,
			allowFallbackTextParse: true,
			allowedNames:           allowed,
		})
		st := norm.choiceState(0)
		emitText, streamCalls, _ := norm.feedFallbackContent(st, text)
		if len(streamCalls) != 2 || streamCalls[0].name != "read" || streamCalls[1].name != "write" {
			t.Fatalf("流式单标签双调用提取异常：emitText=%q calls=%+v", emitText, streamCalls)
		}

		// 后半截断的双对象标签不得吞掉任何内容
		truncText := `<tool_call>{"name":"read","arguments":{"x":1}}{"name":"write","arguments":{"y":</tool_call>`
		remTrunc, truncCalls := extractToolCallTagsFromText(truncText, allowed, nil)
		if len(truncCalls) != 0 || remTrunc != truncText {
			t.Fatalf("后半截断的双对象标签不应被吞掉：rem=%q calls=%+v", remTrunc, truncCalls)
		}
	})
}

// TestS54P134PreserveLargeIntPrecisionInToolNormalization 验证 P1-34：
// 流式 <tool_call> 标签兜底、嵌套对象/数组自动解包以及克劳德非流式入参解码均使用精确数值解码，
// 超过 53 位的 64 位整数（如雪花订单号）绝不被 float64 静默舍入篡改。
func TestS54P134PreserveLargeIntPrecisionInToolNormalization(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"order_id": map[string]any{"type": "integer"},
			"filter": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"order_id": map[string]any{"type": "integer"},
				},
			},
			"ids": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "integer"},
			},
		},
	}

	t.Run("嵌套对象与数组字符串化自动解包保留64位整数精度", func(t *testing.T) {
		raw := `{"filter":"{\"order_id\":9007199254740993}","ids":"[9007199254740995]"}`
		var parsed map[string]any
		if err := decodeJSONUseNumber(raw, &parsed); err != nil {
			t.Fatalf("解码失败：%v", err)
		}
		unwrapped := unwrapStringifiedSchemaFields(parsed, schema)
		encoded, err := marshalJSONNoEscape(unwrapped)
		if err != nil {
			t.Fatalf("重编码失败：%v", err)
		}
		got := string(encoded)
		if !strings.Contains(got, "9007199254740993") || !strings.Contains(got, "9007199254740995") {
			t.Fatalf("64 位大整数解包精度丢失：%s", got)
		}
	})

	t.Run("流式tool_call标签兜底保留64位整数精度", func(t *testing.T) {
		policy := chatToolPolicy{
			hasTools:               true,
			allowFallbackTextParse: true,
			allowedNames:           map[string]struct{}{"query_order": {}},
			toolSchemas:            map[string]map[string]any{"query_order": schema},
		}
		norm := newOpenAIStreamToolNormalizer(policy)
		chunk := map[string]any{
			"choices": []any{
				map[string]any{
					"index": 0,
					"delta": map[string]any{
						"content": `<tool_call>{"name":"query_order","arguments":{"order_id":9007199254740993}}</tool_call>`,
					},
				},
			},
		}
		_, _, _ = norm.processChunk(chunk)
		delta := chunk["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
		tcs, _ := delta["tool_calls"].([]any)
		if len(tcs) != 1 {
			t.Fatalf("期望提取 1 条工具调用，实际 %v", tcs)
		}
		gotArgs := tcs[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
		if !strings.Contains(gotArgs, "9007199254740993") {
			t.Fatalf("流式兜底参数 64 位整数精度丢失：%s", gotArgs)
		}
	})

	t.Run("克劳德非流式工具入参保留64位整数精度", func(t *testing.T) {
		resp := map[string]any{
			"choices": []any{
				map[string]any{
					"finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{
							map[string]any{
								"id":   "call_big",
								"type": "function",
								"function": map[string]any{
									"name":      "query_order",
									"arguments": `{"order_id":9007199254740993}`,
								},
							},
						},
					},
				},
			},
		}
		_, _, tools, _ := extractOpenAIAssistantPartsWithMeta(resp, anthropicTranslationResult{
			allowedToolNames: map[string]struct{}{"query_order": {}},
			toolSchemas:      map[string]map[string]any{"query_order": schema},
		})
		if len(tools) != 1 {
			t.Fatalf("期望 1 条工具，实际 %v", tools)
		}
		rawOut, err := json.Marshal(tools[0]["input"])
		if err != nil {
			t.Fatalf("序列化失败：%v", err)
		}
		if !strings.Contains(string(rawOut), "9007199254740993") {
			t.Fatalf("克劳德非流式大整数精度丢失：%s", string(rawOut))
		}
	})
}

// TestS54P242LengthTruncatedWrapperArgsNeverFabricateEmptyObject 验证 P2-42：
// 非流式与流式在 finish_reason="length" 截断时，工具参数仅含代码围栏或尾标记残串绝不伪造 "{}"，
// 克劳德非流式须拒发空参 tool_use 并保持 stop_reason="max_tokens"。
func TestS54P242LengthTruncatedWrapperArgsNeverFabricateEmptyObject(t *testing.T) {
	t.Run("截断态纯围栏与尾标记绝不伪造空对象", func(t *testing.T) {
		for _, raw := range []string{
			"```json\n",
			"</tool_call>",
			"```json\nnull\n```",
			"```json\n</tool_call>",
			"<|im_end|>",
		} {
			got := normalizeToolArgumentsJSONForFinish(raw, true)
			if got == "{}" {
				t.Fatalf("length 截断输入 %q 不得伪造空对象 \"{}\"，实际返回 %q", raw, got)
			}
		}
		if got := normalizeToolArgumentsJSONForFinish("```json\n{\"a\":1}\n```", true); got != `{"a":1}` {
			t.Fatalf("length 截断下完整围栏对象应正常还原，实际 %q", got)
		}
	})

	t.Run("克劳德非流式decodeChatCompletion链路不误返tool_use", func(t *testing.T) {
		for _, argRaw := range []string{"```json\n", "</tool_call>"} {
			body, _ := json.Marshal(map[string]any{
				"choices": []any{
					map[string]any{
						"finish_reason": "length",
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []any{
								map[string]any{
									"id":   "call_trunc",
									"type": "function",
									"function": map[string]any{
										"name":      "get_weather",
										"arguments": argRaw,
									},
								},
							},
						},
					},
				},
			})
			comp, err := decodeChatCompletion(body)
			if err != nil {
				t.Fatalf("decodeChatCompletion 失败：%v", err)
			}
			_, _, tools, stopReason := extractOpenAIAssistantPartsWithMeta(comp, anthropicTranslationResult{
				allowedToolNames: map[string]struct{}{"get_weather": {}},
			})
			if len(tools) != 0 || stopReason != "max_tokens" {
				t.Fatalf("arg=%q 期望丢弃截断工具并保留 max_tokens，实际 tools=%+v stop_reason=%q", argRaw, tools, stopReason)
			}
		}
	})

	t.Run("开放接口流式零参工具遇length截断纯围栏不伪造空对象", func(t *testing.T) {
		policy := chatToolPolicy{
			hasTools:       true,
			allowedNames:   map[string]struct{}{"ping": {}},
			zeroParamTools: map[string]struct{}{"ping": {}},
			toolSchemas: map[string]map[string]any{
				"ping": {"type": "object", "properties": map[string]any{}, "additionalProperties": false},
			},
		}
		norm := newOpenAIStreamToolNormalizer(policy)
		c1 := map[string]any{
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]any{
					"tool_calls": []any{map[string]any{
						"index": 0, "id": "call_z", "type": "function",
						"function": map[string]any{"name": "ping", "arguments": "```json\n"},
					}},
				},
			}},
		}
		_, _, _ = norm.processChunk(c1)
		c2 := map[string]any{
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": "length",
			}},
		}
		pre, _, _ := norm.processChunk(c2)
		if len(pre) != 0 {
			t.Fatalf("流式零参工具遇 length 截断纯围栏不应补发空对象帧，实际 pre=%+v", pre)
		}
	})
}

// TestS54P244AnthropicTopLevelThinkingSwitchAndTuningPrecedence 验证 P2-44：
// 克劳德顶层 thinking 开关在转译时透传为 chat_template_kwargs.enable_thinking / reasoning_effort，
// 兼容 gpt-oss 模型族与强制工具调用冲突保护，并严格尊重部署热调的 OverrideClient 优先级。
func TestS54P244AnthropicTopLevelThinkingSwitchAndTuningPrecedence(t *testing.T) {
	t.Run("disabled透传并按模型族兼容gpt-oss", func(t *testing.T) {
		out := translateAnthropicToOpenAI(map[string]any{
			"model":    "Qwen/Qwen3-32B",
			"messages": []any{map[string]any{"role": "user", "content": "直接答"}},
			"thinking": map[string]any{"type": "disabled"},
		}, false)
		ctk, ok := out["chat_template_kwargs"].(map[string]any)
		if !ok || ctk["enable_thinking"] != false || ctk["reasoning_effort"] != "none" {
			t.Fatalf("thinking.disabled 未正确透传 chat_template_kwargs：%+v", out)
		}

		// 若客户端用短名/别名而实际部署为 gpt-oss，经过热调层须自动矫正 reasoning_effort=low
		gptPayload := cloneShallowMap(out)
		gptPayload["model"] = "openai/gpt-oss-120b"
		ApplyTuningToChatPayload(gptPayload, &RuntimeTuning{ThinkingMode: "auto"})
		gptCTK := gptPayload["chat_template_kwargs"].(map[string]any)
		if gptCTK["enable_thinking"] != false || gptCTK["reasoning_effort"] != "low" {
			t.Fatalf("gpt-oss 关闭思考须使用 reasoning_effort=low，实际 %+v", gptCTK)
		}
	})

	t.Run("enabled透传且强制工具调用时避免冲突", func(t *testing.T) {
		out := translateAnthropicToOpenAI(map[string]any{
			"model":    "Qwen/Qwen3-32B",
			"messages": []any{map[string]any{"role": "user", "content": "认真思考"}},
			"thinking": map[string]any{"type": "enabled", "budget_tokens": 2048},
		}, true)
		ctk, ok := out["chat_template_kwargs"].(map[string]any)
		if !ok || ctk["enable_thinking"] != true {
			t.Fatalf("thinking.enabled 未写入 enable_thinking=true：%+v", out)
		}

		forcedOut := translateAnthropicToOpenAI(map[string]any{
			"model":       "Qwen/Qwen3-32B",
			"messages":    []any{map[string]any{"role": "user", "content": "查天气"}},
			"thinking":    map[string]any{"type": "enabled", "budget_tokens": 2048},
			"tools":       []any{map[string]any{"name": "get_weather", "input_schema": map[string]any{"type": "object"}}},
			"tool_choice": map[string]any{"type": "any"},
		}, false)
		if ctkForced, has := forcedOut["chat_template_kwargs"].(map[string]any); has && ctkForced["enable_thinking"] == true {
			t.Fatalf("强制工具调用冲突时不应写入 enable_thinking=true：%+v", forcedOut)
		}
	})

	t.Run("部署热调优先级联动", func(t *testing.T) {
		disabledReq := translateAnthropicToOpenAI(map[string]any{
			"model":    "Qwen/Qwen3-32B",
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
			"thinking": map[string]any{"type": "disabled"},
		}, false)

		// 非强制覆盖：尊重客户端 disabled
		keepClient := cloneShallowMap(disabledReq)
		ApplyTuningToChatPayload(keepClient, &RuntimeTuning{ThinkingMode: "on", OverrideClient: false})
		if keepClient["chat_template_kwargs"].(map[string]any)["enable_thinking"] != false {
			t.Fatalf("OverrideClient=false 时应尊重客户端 disabled：%+v", keepClient)
		}

		// 强制覆盖：热调 on 覆写客户端 disabled
		forceTuning := cloneShallowMap(disabledReq)
		ApplyTuningToChatPayload(forceTuning, &RuntimeTuning{ThinkingMode: "on", OverrideClient: true})
		if forceTuning["chat_template_kwargs"].(map[string]any)["enable_thinking"] != true {
			t.Fatalf("OverrideClient=true 时热调应覆写客户端 disabled：%+v", forceTuning)
		}
	})
}

type cancelAfterMarkerRecorder struct {
	*httptest.ResponseRecorder
	marker   string
	cancel   context.CancelFunc
	canceled bool
}

func (r *cancelAfterMarkerRecorder) Flush() {
	r.ResponseRecorder.Flush()
	if !r.canceled && r.cancel != nil && strings.Contains(r.Body.String(), r.marker) {
		r.canceled = true
		r.cancel()
	}
}

// TestS54P243StreamCloseAfterEndMarkerKeeps200AndResetsCircuit 验证 P2-43：
// 开放接口与克劳德双协议在完整写出并刷出最终结束标记（[DONE] / message_stop）后，
// 客户端立即关闭连接触发 r.Context().Err() != nil 时，仍须记为 200 并执行 RecordNodeSuccess 清零历史失败计数。
func TestS54P243StreamCloseAfterEndMarkerKeeps200AndResetsCircuit(t *testing.T) {
	cases := []struct {
		name     string
		path     string
		protocol string
		marker   string
		reqBody  string
	}{
		{
			name:     "开放接口流式刷出DONE后关连",
			path:     "/v1/chat/completions",
			protocol: "openai-chat",
			marker:   "data: [DONE]",
			reqBody:  `{"model":"org/s54-stream","stream":true,"messages":[{"role":"user","content":"你好"}]}`,
		},
		{
			name:     "克劳德流式刷出message_stop后关连",
			path:     "/v1/messages",
			protocol: "anthropic",
			marker:   "event: message_stop",
			reqBody:  `{"model":"org/s54-stream","stream":true,"messages":[{"role":"user","content":"你好"}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
			threshold := 2
			if _, err := svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{
				CircuitBreakerThreshold: &threshold,
			}); err != nil {
				t.Fatalf("设置熔断阈值失败：%v", err)
			}

			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"完成\"},\"finish_reason\":\"stop\"}]}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer upstream.Close()

			const nodeID = "node-p243"
			seedR29NodeAndDep(t, svc, nodeID, upstream.URL, "org/s54-stream", "openai-chat", "live", "", "", false)

			// 先注入 1 次历史失败（距离熔断阈值 2 仅差 1 次）
			svc.RecordNodeFailure(context.Background(), nodeID, "历史瞬时超时")
			if svc.IsCircuitOpen(nodeID) {
				t.Fatal("单次失败不应提前熔断")
			}

			reqCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.reqBody)).WithContext(reqCtx)
			req.Header.Set("Content-Type", "application/json")
			if tc.protocol == "anthropic" {
				req.Header.Set("x-api-key", apiKey)
			} else {
				req.Header.Set("Authorization", "Bearer "+apiKey)
			}
			rec := &cancelAfterMarkerRecorder{
				ResponseRecorder: httptest.NewRecorder(),
				marker:           tc.marker,
				cancel:           cancel,
			}
			router.ServeHTTP(rec, req)

			if !rec.canceled {
				t.Fatalf("测试未按预期在刷出 %q 后触发客户端断连，响应体：%s", tc.marker, rec.Body.String())
			}

			var statusCode int
			var errMsg string
			if err := store.Reader().QueryRow(`SELECT status_code, COALESCE(error_message, '') FROM gateway_requests WHERE protocol=? AND node_id=? ORDER BY id DESC LIMIT 1`, tc.protocol, nodeID).Scan(&statusCode, &errMsg); err != nil {
				t.Fatalf("查询请求日志失败：%v", err)
			}
			if statusCode != http.StatusOK {
				t.Fatalf("已完整刷出 %q 后关连被误记为 %d（%s），期望 200", tc.marker, statusCode, errMsg)
			}

			// 验证历史失败计数已被 RecordNodeSuccess 清零：再记录 1 次失败不应触发阈值为 2 的熔断
			svc.RecordNodeFailure(context.Background(), nodeID, "后续首次瞬时故障")
			if svc.IsCircuitOpen(nodeID) {
				t.Fatalf("成功流式交付后未执行 RecordNodeSuccess 复位失败计数，导致后续单次失败即熔断节点")
			}
		})
	}
}

func runAnthropicStreamFixture(t *testing.T, toolsJSON string, frames []string) verifiedAnthropicStream {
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
	seedR29NodeAndDep(t, svc, "node-s54-anth", upstream.URL, "org/s54-anth", "openai-chat", "live", "", "", false)
	body := fmt.Sprintf(`{"model":"org/s54-anth","stream":true,"messages":[{"role":"user","content":"go"}],"tools":%s}`, toolsJSON)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("x-api-key", apiKey)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	return parseAndVerifyAnthropicSSE(t, rec.Body.String())
}

// TestS54P112AnthropicUnindexedMultiToolAndDroppedIsolation 验证 P1-12：
// 克劳德流式无索引无编号分支须按函数名与闭合态正确拆槽，绝不将多工具参数粘连，
// 也不得在前序幻觉工具被过滤后连坐吞掉后继合法工具。
func TestS54P112AnthropicUnindexedMultiToolAndDroppedIsolation(t *testing.T) {
	toolsJSON := `[
		{"name":"a","input_schema":{"type":"object","properties":{"x":{"type":"integer"}}}},
		{"name":"b","input_schema":{"type":"object","properties":{"y":{"type":"integer"}}}},
		{"name":"get_weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}
	]`

	t.Run("连续无索引无编号异名多工具自动拆槽不粘连", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"a","arguments":"{\"x\":1}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"b","arguments":"{\"y\":2}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(got.blocks) != 2 || got.blocks[0].name != "a" || got.blocks[0].jsonArgs.String() != `{"x":1}` ||
			got.blocks[1].name != "b" || got.blocks[1].jsonArgs.String() != `{"y":2}` {
			t.Fatalf("无索引多工具拆槽失败：blocks=%d", len(got.blocks))
		}
	})

	t.Run("无索引黑名单工具丢弃后不连坐吞掉后继合法工具", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"ghost","arguments":"{\"bad\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"1}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"b","arguments":"{\"y\":2}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(got.blocks) != 1 || got.blocks[0].name != "b" || got.blocks[0].jsonArgs.String() != `{"y":2}` {
			t.Fatalf("黑名单工具连坐吞掉后继合法工具：blocks=%+v", got.blocks)
		}
	})

	t.Run("无索引同名未闭合续帧归同槽且已闭合带新参拆新槽", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"a","arguments":"{\"x\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"a","arguments":"1}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"a","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"a","arguments":"{\"x\":2}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(got.blocks) != 2 || got.blocks[0].jsonArgs.String() != `{"x":1}` || got.blocks[1].jsonArgs.String() != `{"x":2}` {
			t.Fatalf("无索引同名续帧与新调用拆分失败：blocks=%d", len(got.blocks))
		}
	})

	t.Run("无索引分片函数名仅在未命中白名单时拼接", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"get_","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"weather","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{\"city\":\"北京\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(got.blocks) != 1 || got.blocks[0].name != "get_weather" || got.blocks[0].jsonArgs.String() != `{"city":"北京"}` {
			t.Fatalf("无索引分片函数名拼接失败：blocks=%+v", got.blocks)
		}

		// 已完整命中白名单的两个连续空参无索引工具必须拆成两个独立块，不得拼成 ab
		gotPair := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"a","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"function":{"name":"b","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(gotPair.blocks) != 2 || gotPair.blocks[0].name != "a" || gotPair.blocks[0].jsonArgs.String() != "{}" ||
			gotPair.blocks[1].name != "b" || gotPair.blocks[1].jsonArgs.String() != "{}" {
			t.Fatalf("连续无索引空参工具未正确拆槽：blocks=%+v", gotPair.blocks)
		}
	})
}

// TestS54S53P234AnthropicReusedIndexAfterEmptyArgsSplitsSlot 验证 S53-P2-34：
// 克劳德流式在无 id 且复用同一 index:0 连续调用工具时，前序工具参数为空串 "" 也不得导致后续工具撞入旧槽，
// 且仍兼容未命中白名单时的函数名跨帧分片拼接。
func TestS54S53P234AnthropicReusedIndexAfterEmptyArgsSplitsSlot(t *testing.T) {
	toolsJSON := `[
		{"name":"get_time","input_schema":{"type":"object","properties":{},"additionalProperties":false}},
		{"name":"read_file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}
	]`

	t.Run("复用index0前序空参后同帧带参新工具须拆槽", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"get_time","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(got.blocks) != 2 || got.blocks[0].name != "get_time" || got.blocks[0].jsonArgs.String() != "{}" ||
			got.blocks[1].name != "read_file" || got.blocks[1].jsonArgs.String() != `{"path":"a.txt"}` {
			t.Fatalf("复用 index:0 前序空参后撞槽：blocks=%+v", got.blocks)
		}
	})

	t.Run("复用index0前序空参后分帧带参新工具须拆槽", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"get_time","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read_file","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"b.txt\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(got.blocks) != 2 || got.blocks[0].name != "get_time" || got.blocks[0].jsonArgs.String() != "{}" ||
			got.blocks[1].name != "read_file" || got.blocks[1].jsonArgs.String() != `{"path":"b.txt"}` {
			t.Fatalf("复用 index:0 分帧带参新工具撞槽：blocks=%+v", got.blocks)
		}
	})

	t.Run("带索引函数名分片仍正常合并", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read_","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"file","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"c.txt\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(got.blocks) != 1 || got.blocks[0].name != "read_file" || got.blocks[0].jsonArgs.String() != `{"path":"c.txt"}` {
			t.Fatalf("带索引函数名分片被误拆：blocks=%+v", got.blocks)
		}
	})
}

func collectOpenAINormalizerSlots(t *testing.T, policy chatToolPolicy, chunks []map[string]any) (names map[int]string, args map[int]string, ids map[int]string, finishReason string) {
	t.Helper()
	norm := newOpenAIStreamToolNormalizer(policy)
	names, args, ids = map[int]string{}, map[int]string{}, map[int]string{}
	applyChunk := func(ch map[string]any) {
		choices, _ := ch["choices"].([]any)
		for _, item := range choices {
			c, _ := item.(map[string]any)
			if fr, _ := c["finish_reason"].(string); fr != "" {
				finishReason = fr
			}
			delta, _ := c["delta"].(map[string]any)
			tcs, _ := delta["tool_calls"].([]any)
			for _, tcItem := range tcs {
				tc, _ := tcItem.(map[string]any)
				idx, _ := toIntIndex(tc["index"])
				if id, _ := tc["id"].(string); id != "" {
					ids[idx] += id
				}
				if fn, _ := tc["function"].(map[string]any); fn != nil {
					if name, _ := fn["name"].(string); name != "" {
						names[idx] += name
					}
					if a, _ := fn["arguments"].(string); a != "" {
						args[idx] += a
					}
				}
			}
		}
	}
	for _, chunk := range chunks {
		pre, _, suppress := norm.processChunk(chunk)
		if err := norm.streamError(); err != nil {
			t.Fatalf("意外流错误：%v", err)
		}
		for _, p := range pre {
			applyChunk(p)
		}
		if !suppress {
			applyChunk(chunk)
		}
	}
	for _, extra := range norm.flushBeforeDone() {
		applyChunk(extra)
	}
	return names, args, ids, finishReason
}

// TestS54P205OpenAIUnindexedSameNameContinuationAndSplit 验证 P2-05：
// 开放接口无索引无编号流中，参数未闭合重发同名函数名与已闭合重发空参头帧须归入旧槽不误拆，
// 而已闭合带新参或异名调用须拆成新槽。
func TestS54P205OpenAIUnindexedSameNameContinuationAndSplit(t *testing.T) {
	policy := chatToolPolicy{
		hasTools:     true,
		allowedNames: map[string]struct{}{"a": {}, "b": {}},
	}

	t.Run("无索引参数未闭合重发同名须归同槽", func(t *testing.T) {
		names, args, _, _ := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"function": map[string]any{"name": "a", "arguments": `{"x":`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"function": map[string]any{"name": "a", "arguments": `"v"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if len(names) != 1 || names[0] != "a" || args[0] != `{"x":"v"}` {
			t.Fatalf("未闭合重发同名被误拆槽：names=%v args=%v", names, args)
		}
	})

	t.Run("无索引已闭合重发空参同名不造幽灵调用", func(t *testing.T) {
		names, args, _, _ := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"function": map[string]any{"name": "a", "arguments": `{"x":"1"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"function": map[string]any{"name": "a", "arguments": ""}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if len(names) != 1 || names[0] != "a" || args[0] != `{"x":"1"}` {
			t.Fatalf("已闭合重发空参凭空造出幽灵调用：names=%v args=%v", names, args)
		}
	})

	t.Run("无索引无编号已闭合带新参或异名仍正常拆槽", func(t *testing.T) {
		names, args, _, _ := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"function": map[string]any{"name": "a", "arguments": `{"x":"1"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"function": map[string]any{"name": "a", "arguments": `{"x":"2"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"function": map[string]any{"name": "b", "arguments": `{"y":"3"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if len(names) != 3 || names[0] != "a" || args[0] != `{"x":"1"}` ||
			names[1] != "a" || args[1] != `{"x":"2"}` ||
			names[2] != "b" || args[2] != `{"y":"3"}` {
			t.Fatalf("无索引无编号后续调用未正确拆槽：names=%v args=%v", names, args)
		}
	})
}

// TestS54P241OpenAIStreamSplitFunctionNameFragment 验证 P2-41：
// 开放接口流式工具调用支持开启白名单时函数名按词元跨帧拆分（对齐克劳德流式），
// 未完整命中白名单且为合法前缀时不提前整槽丢弃，拼接命中后正常发射；真幽灵工具与半截截断仍被过滤。
func TestS54P241OpenAIStreamSplitFunctionNameFragment(t *testing.T) {
	policy := chatToolPolicy{
		hasTools:     true,
		allowedNames: map[string]struct{}{"get_weather": {}},
	}

	t.Run("带索引函数名两帧与三帧拆分正常拼接发射", func(t *testing.T) {
		names, args, _, fr := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "call_split_1", "type": "function", "function": map[string]any{"name": "get", "arguments": ""}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"name": "_", "arguments": ""}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"name": "weather", "arguments": ""}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"arguments": `{"city":"北京"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if len(names) != 1 || names[0] != "get_weather" || args[0] != `{"city":"北京"}` || fr != "tool_calls" {
			t.Fatalf("带索引分片函数名未被正确拼接：names=%v args=%v fr=%q", names, args, fr)
		}
	})

	t.Run("无索引函数名分片正常拼接发射", func(t *testing.T) {
		names, args, _, fr := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"function": map[string]any{"name": "get_", "arguments": ""}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"function": map[string]any{"name": "weather", "arguments": `{"city":"上海"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if len(names) != 1 || names[0] != "get_weather" || args[0] != `{"city":"上海"}` || fr != "tool_calls" {
			t.Fatalf("无索引分片函数名未被正确拼接：names=%v args=%v fr=%q", names, args, fr)
		}
	})

	t.Run("半截前缀后直接来参数或流结束仍被白名单拦截", func(t *testing.T) {
		names, _, _, fr := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"name": "get_", "arguments": ""}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"arguments": `{"city":"广州"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if len(names) != 0 || fr != "stop" {
			t.Fatalf("半截未命中白名单前缀后直接带参必须被过滤并还原为 stop：names=%v fr=%q", names, fr)
		}
	})
}

// TestS54S53P233DuplicateRawToolIDSplitsSlotAndEnforcesWhitelist 验证 S53-P2-33：
// 开放接口与克劳德双协议在并行或连续流式工具调用遇到上游重复非空原始 id 时，
// 须按索引、函数名或闭合态拆成独立槽位、签发唯一对外 id 并严格走白名单校验，不串写参数、不连坐吞合法工具。
func TestS54S53P233DuplicateRawToolIDSplitsSlotAndEnforcesWhitelist(t *testing.T) {
	t.Run("开放接口流式重复静态ID按索引拆槽防污染并去重ID", func(t *testing.T) {
		policy := chatToolPolicy{
			hasTools:     true,
			allowedNames: map[string]struct{}{"a": {}, "b": {}},
		}
		names, args, ids, _ := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "call_0", "type": "function", "function": map[string]any{"name": "a", "arguments": `{"x":`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 1, "id": "call_0", "type": "function", "function": map[string]any{"name": "b", "arguments": `{"y":`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 2, "id": "call_0", "type": "function", "function": map[string]any{"name": "ghost", "arguments": `{"evil":9}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "call_0", "function": map[string]any{"arguments": `1}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 1, "id": "call_0", "function": map[string]any{"arguments": `2}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if len(names) != 2 || names[0] != "a" || args[0] != `{"x":1}` || names[1] != "b" || args[1] != `{"y":2}` {
			t.Fatalf("开放接口重复 ID 拆槽或白名单异常：names=%v args=%v ids=%v", names, args, ids)
		}
		if ids[0] == "" || ids[1] == "" || ids[0] == ids[1] {
			t.Fatalf("开放接口重复 ID 未签发唯一对外 id：ids=%v", ids)
		}
	})

	t.Run("开放接口流式首槽幽灵被丢弃后同静态ID合法工具不连坐", func(t *testing.T) {
		policy := chatToolPolicy{
			hasTools:     true,
			allowedNames: map[string]struct{}{"b": {}},
		}
		names, args, _, _ := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "call_0", "type": "function", "function": map[string]any{"name": "ghost", "arguments": `{"bad":1}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 1, "id": "call_0", "type": "function", "function": map[string]any{"name": "b", "arguments": `{"y":2}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if len(names) != 1 || names[0] != "b" || args[0] != `{"y":2}` {
			t.Fatalf("首槽幽灵丢弃连坐吞掉了同静态 ID 合法工具：names=%v args=%v", names, args)
		}
	})

	t.Run("克劳德流式重复静态ID拆槽去重且不连坐吞合法工具", func(t *testing.T) {
		toolsJSON := `[
			{"name":"a","input_schema":{"type":"object","properties":{"x":{"type":"integer"}}}},
			{"name":"b","input_schema":{"type":"object","properties":{"y":{"type":"integer"}}}}
		]`
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"a","arguments":"{\"x\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_0","type":"function","function":{"name":"b","arguments":"{\"y\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_0","function":{"arguments":"1}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_0","function":{"arguments":"2}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(got.blocks) != 2 || got.blocks[0].name != "a" || got.blocks[0].jsonArgs.String() != `{"x":1}` ||
			got.blocks[1].name != "b" || got.blocks[1].jsonArgs.String() != `{"y":2}` ||
			got.blocks[0].id == got.blocks[1].id {
			t.Fatalf("克劳德重复 ID 拆槽与去重失败：blocks=%+v", got.blocks)
		}

		// 首槽幽灵丢弃后同静态 ID 合法工具不连坐
		got2 := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_0","type":"function","function":{"name":"ghost","arguments":"{\"bad\":1}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_0","type":"function","function":{"name":"b","arguments":"{\"y\":2}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(got2.blocks) != 1 || got2.blocks[0].name != "b" || got2.blocks[0].jsonArgs.String() != `{"y":2}` {
			t.Fatalf("克劳德首槽幽灵丢弃连坐吞掉了同静态 ID 合法工具：blocks=%+v", got2.blocks)
		}
	})
}

// TestS54S53P236AnthropicEmptyToolHeaderUnblocksTextAndLocalLimitReturns422 验证 S53-P2-36：
// 1）零字节空参的未声明或合法无参工具头帧后紧接超 1MiB 长文本时，立即丢弃未声明槽/闭合无参槽并实时流式刷出正文；
// 2）真正触发本地缓冲超限时返回 422 tool_arguments_too_large 且绝不计入节点熔断。
func TestS54S53P236AnthropicEmptyToolHeaderUnblocksTextAndLocalLimitReturns422(t *testing.T) {
	toolsJSON := `[
		{"name":"get_time","input_schema":{"type":"object","properties":{},"additionalProperties":false}},
		{"name":"write_file","input_schema":{"type":"object","properties":{"content":{"type":"string"}}}}
	]`

	makeLongTextFrames := func(headerFrame string) []string {
		frames := []string{headerFrame}
		chunk := strings.Repeat("正", 16*1024) // 48 KiB
		for i := 0; i < 24; i++ {             // 总计 > 1.1 MiB
			chunkJSON, _ := json.Marshal(chunk)
			frames = append(frames, fmt.Sprintf(`{"choices":[{"delta":{"content":%s}}]}`, string(chunkJSON)))
		}
		frames = append(frames, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		return frames
	}

	t.Run("零字节空参未声明工具头帧后接超1MiB文本不阻塞报错", func(t *testing.T) {
		for _, ghostName := range []string{"web_search", "get_"} {
			header := fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_ghost","function":{"name":%q,"arguments":""}}]}}]}`, ghostName)
			got := runAnthropicStreamFixture(t, toolsJSON, makeLongTextFrames(header))
			if len(got.blocks) != 1 || got.blocks[0].kind != "text" || len(got.blocks[0].text.String()) < 1<<20 {
				t.Fatalf("ghost=%q 未声明空参工具头阻塞了长文本刷出：blocks=%d", ghostName, len(got.blocks))
			}
		}
	})

	t.Run("零字节空参无参工具头帧后接超1MiB文本先闭合补空对象再实时刷出", func(t *testing.T) {
		header := `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_zero","function":{"name":"get_time","arguments":""}}]}}]}`
		got := runAnthropicStreamFixture(t, toolsJSON, makeLongTextFrames(header))
		if len(got.blocks) != 2 || got.blocks[0].kind != "tool_use" || got.blocks[0].name != "get_time" || got.blocks[0].jsonArgs.String() != "{}" {
			t.Fatalf("无参工具未先闭合补发 {}：blocks=%+v", got.blocks)
		}
		if got.blocks[1].kind != "text" || len(got.blocks[1].text.String()) < 1<<20 {
			t.Fatalf("无参工具后超 1MiB 文本未完整刷出：len=%d", len(got.blocks[1].text.String()))
		}
	})

	t.Run("不可闭合工具交错文本超限返回422_tool_arguments_too_large且不熔断节点", func(t *testing.T) {
		svc, store, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		threshold := 1
		if _, err := svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{
			CircuitBreakerThreshold: &threshold,
		}); err != nil {
			t.Fatalf("设置熔断阈值失败：%v", err)
		}
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			// 带参工具参数未闭合，随后持续输出超 1 MiB 交错文本触发 localLimit
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c_open\",\"function\":{\"name\":\"write_file\",\"arguments\":\"{\\\"content\\\":\"}}]}}]}\n\n")
			chunkJSON, _ := json.Marshal(strings.Repeat("x", 64*1024))
			for i := 0; i < 20; i++ {
				_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", string(chunkJSON))
			}
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer upstream.Close()

		const nodeID = "node-p236-limit"
		seedR29NodeAndDep(t, svc, nodeID, upstream.URL, "org/s54-limit", "openai-chat", "live", "", "", false)

		body := fmt.Sprintf(`{"model":"org/s54-limit","stream":true,"messages":[{"role":"user","content":"go"}],"tools":%s}`, toolsJSON)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		sse := rec.Body.String()
		if !strings.Contains(sse, `"invalid_request_error"`) || !strings.Contains(sse, `"tool_arguments_too_large"`) {
			t.Fatalf("超限 SSE 错误事件须为 invalid_request_error + tool_arguments_too_large，实际：%s", sse)
		}
		var statusCode int
		if err := store.Reader().QueryRow(`SELECT status_code FROM gateway_requests WHERE node_id=? ORDER BY id DESC LIMIT 1`, nodeID).Scan(&statusCode); err != nil {
			t.Fatalf("查询请求日志失败：%v", err)
		}
		if statusCode != http.StatusUnprocessableEntity {
			t.Fatalf("localLimit 超限应记为 422，实际 %d", statusCode)
		}
		if svc.IsCircuitOpen(nodeID) {
			t.Fatalf("localLimit 工具参数/交错文本超限不应熔断节点")
		}
	})
}

// TestS54S53P237StrictZeroParamOverflowNeverLeaksRawArgsOrDSML 验证 S53-P2-37：
// 显式声明 additionalProperties:false 的严格零参工具（以及含 DSML 内部标签的零参工具）
// 在克劳德流式超 16KiB 或开放接口流式超 4KiB 时绝不突破缓冲锁直推未清洗内容，最终统一输出 "{}"。
func TestS54S53P237StrictZeroParamOverflowNeverLeaksRawArgsOrDSML(t *testing.T) {
	t.Run("克劳德流式严格零参工具超16KiB仍清洗为空对象", func(t *testing.T) {
		toolsJSON := `[{"name":"get_time","input_schema":{"type":"object","properties":{},"additionalProperties":false}}]`
		hugeGarbage := `{"junk":"` + strings.Repeat("a", 20*1024) + `"}`
		argJSON, _ := json.Marshal(hugeGarbage)
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_strict","function":{"name":"get_time","arguments":%s}}]}}]}`, string(argJSON)),
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(got.blocks) != 1 || got.blocks[0].name != "get_time" || got.blocks[0].jsonArgs.String() != "{}" {
			t.Fatalf("严格零参工具超 16KiB 泄漏了未清洗参数：len=%d got=%.80q", len(got.blocks), got.blocks[0].jsonArgs.String())
		}
	})

	t.Run("克劳德流式零参工具含DSML超16KiB拦截不泄漏", func(t *testing.T) {
		toolsJSON := `[{"name":"ping","input_schema":{"type":"object","properties":{}}}]`
		dsmlPart1, _ := json.Marshal(`{"x":"<｜DSML｜invoke>` + strings.Repeat("z", 10*1024))
		dsmlPart2, _ := json.Marshal(strings.Repeat("z", 10*1024) + `"}`)
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_dsml","function":{"name":"ping","arguments":%s}}]}}]}`, string(dsmlPart1)),
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":%s}}]}}]}`, string(dsmlPart2)),
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(got.blocks) != 1 || got.blocks[0].jsonArgs.String() != "{}" {
			t.Fatalf("含 DSML 的零参工具超 16KiB 泄漏了内部标签：got=%.80q", got.blocks[0].jsonArgs.String())
		}
	})

	t.Run("开放接口流式零参工具含DSML超4KiB同样不直推泄漏", func(t *testing.T) {
		policy := chatToolPolicy{
			hasTools:       true,
			allowedNames:   map[string]struct{}{"ping": {}},
			zeroParamTools: map[string]struct{}{"ping": {}},
			toolSchemas: map[string]map[string]any{
				"ping": {"type": "object", "properties": map[string]any{}},
			},
		}
		_, args, _, _ := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "c_dsml_oai", "type": "function", "function": map[string]any{
					"name":      "ping",
					"arguments": `{"x":"<｜DSML｜` + strings.Repeat("k", 5*1024) + `"}`,
				}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if args[0] != "{}" {
			t.Fatalf("开放接口含 DSML 零参工具超 4KiB 泄漏未清洗内容：%.80q", args[0])
		}
	})
}

// TestS54S53P238AnthropicMultiToolTruncatedAtNameStageKeepsMaxTokens 验证 S53-P2-38：
// 克劳德多工具输出在后续工具的函数名阶段（空名或半截未命中白名单且无完整参数）遭遇 finish_reason="length" 时，
// 非流式与流式均须记录截断标记并保留 stop_reason="max_tokens"，绝不误返 tool_use。
func TestS54S53P238AnthropicMultiToolTruncatedAtNameStageKeepsMaxTokens(t *testing.T) {
	meta := anthropicTranslationResult{
		allowedToolNames: map[string]struct{}{"read_file": {}, "write_file": {}},
	}

	t.Run("非流式后续工具空名或半截名遇length保留max_tokens", func(t *testing.T) {
		for _, secondName := range []string{"", "write_"} {
			resp := map[string]any{
				"choices": []any{map[string]any{
					"finish_reason": "length",
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{
							map[string]any{
								"id":   "c1",
								"type": "function",
								"function": map[string]any{
									"name":      "read_file",
									"arguments": `{"path":"a.txt"}`,
								},
							},
							map[string]any{
								"id":   "c2",
								"type": "function",
								"function": map[string]any{
									"name":      secondName,
									"arguments": "",
								},
							},
						},
					},
				}},
			}
			_, _, tools, stopReason := extractOpenAIAssistantPartsWithMeta(resp, meta)
			if len(tools) != 1 || stopReason != "max_tokens" {
				t.Fatalf("非流式 secondName=%q 期望保留 max_tokens，实际 tools=%d stop_reason=%q", secondName, len(tools), stopReason)
			}
		}
	})

	t.Run("流式后续工具空名或半截名遇length保留max_tokens", func(t *testing.T) {
		toolsJSON := `[
			{"name":"read_file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}},
			{"name":"write_file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}
		]`
		for _, secondName := range []string{"", "write_"} {
			got := runAnthropicStreamFixture(t, toolsJSON, []string{
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read_file","arguments":"{\"path\":\"a.txt\"}"}}]}}]}`,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":%q,"arguments":""}}]}}]}`, secondName),
				`{"choices":[{"delta":{},"finish_reason":"length"}]}`,
			})
			if len(got.blocks) != 1 || got.stopReason != "max_tokens" {
				t.Fatalf("流式 secondName=%q 期望保留 max_tokens，实际 blocks=%d stop_reason=%q", secondName, len(got.blocks), got.stopReason)
			}
		}
	})
}

// TestS54S53P235AnthropicFallbackToolCallTagsInUnaryAndStream 验证 S53-P2-35：
// 克劳德 /v1/messages 非流式与流式均接入正文与思考 <tool_call> 标签兜底提取器（含 JSON 与 Qwen XML 形态），
// 模型逃逸推理引擎原生解析器时依然产出合法 tool_use 与 stop_reason="tool_use"，且 tool_choice=none 与未闭合字面文本安全。
func TestS54S53P235AnthropicFallbackToolCallTagsInUnaryAndStream(t *testing.T) {
	toolsJSON := `[
		{"name":"get_weather","input_schema":{"type":"object","properties":{"city":{"type":"string"},"order_id":{"type":"integer"}}}}
	]`
	meta := anthropicTranslationResult{
		allowedToolNames: map[string]struct{}{"get_weather": {}},
		toolSchemas: map[string]map[string]any{
			"get_weather": {
				"type": "object",
				"properties": map[string]any{
					"city":     map[string]any{"type": "string"},
					"order_id": map[string]any{"type": "integer"},
				},
			},
		},
	}

	t.Run("非流式正文JSON与QwenXML标签兜底提取", func(t *testing.T) {
		resp := map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message": map[string]any{
					"role":    "assistant",
					"content": `马上查询<tool_call>{"name":"get_weather","arguments":{"city":"北京","order_id":9007199254740993}}</tool_call><tool_call><function=get_weather><parameter=city>杭州</parameter></function></tool_call>`,
				},
			}},
		}
		_, text, tools, stopReason := extractOpenAIAssistantPartsWithMeta(resp, meta)
		if text != "马上查询" || len(tools) != 2 || stopReason != "tool_use" {
			t.Fatalf("非流式正文兜底提取失败：text=%q tools=%+v stop=%q", text, tools, stopReason)
		}
		rawInput0, _ := json.Marshal(tools[0]["input"])
		if !strings.Contains(string(rawInput0), "9007199254740993") || tools[1]["input"].(map[string]any)["city"] != "杭州" {
			t.Fatalf("非流式兜底提取入参异常：t0=%s t1=%+v", string(rawInput0), tools[1]["input"])
		}
	})

	t.Run("非流式空正文时思考尾部标签兜底提取且禁工具时不触发", func(t *testing.T) {
		resp := map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message": map[string]any{
					"role":              "assistant",
					"content":           "",
					"reasoning_content": `需要查天气。<tool_call>{"name":"get_weather","arguments":{"city":"上海"}}</tool_call>`,
				},
			}},
		}
		thinking, _, tools, stopReason := extractOpenAIAssistantPartsWithMeta(resp, meta)
		if thinking != "需要查天气。" || len(tools) != 1 || stopReason != "tool_use" {
			t.Fatalf("非流式思考尾部兜底提取失败：thinking=%q tools=%+v stop=%q", thinking, tools, stopReason)
		}

		forbidMeta := meta
		forbidMeta.forbidAllTools = true
		_, _, toolsForbidden, stopForbidden := extractOpenAIAssistantPartsWithMeta(resp, forbidMeta)
		if len(toolsForbidden) != 0 || stopForbidden != "end_turn" {
			t.Fatalf("forbidAllTools 时不应兜底提取工具：tools=%+v stop=%q", toolsForbidden, stopForbidden)
		}
	})

	t.Run("流式跨帧正文与思考标签兜底提取及未闭合字面文本不丢字", func(t *testing.T) {
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"content":"准备查<tool_"}}]}`,
			`{"choices":[{"delta":{"content":"call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"深圳\",\"order_id\":9007199254740993}}</tool_call>"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		})
		if got.stopReason != "tool_use" || len(got.blocks) != 2 ||
			got.blocks[0].kind != "text" || got.blocks[0].text.String() != "准备查" ||
			got.blocks[1].kind != "tool_use" || got.blocks[1].name != "get_weather" ||
			!strings.Contains(got.blocks[1].jsonArgs.String(), "9007199254740993") {
			t.Fatalf("流式正文跨帧兜底提取失败：stop=%q blocks=%+v", got.stopReason, got.blocks)
		}

		// 流式思考尾部泄露 <tool_call>
		gotThink := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"reasoning_content":"先分析<tool_call>"}}]}`,
			`{"choices":[{"delta":{"reasoning_content":"{\"name\":\"get_weather\",\"arguments\":{\"city\":\"成都\"}}</tool_call>"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		})
		if gotThink.stopReason != "tool_use" || len(gotThink.blocks) != 2 ||
			gotThink.blocks[0].kind != "thinking" || gotThink.blocks[0].thinking.String() != "先分析" ||
			gotThink.blocks[1].kind != "tool_use" || gotThink.blocks[1].name != "get_weather" ||
			gotThink.blocks[1].jsonArgs.String() != `{"city":"成都"}` {
			t.Fatalf("流式思考尾部兜底提取失败：stop=%q blocks=%+v", gotThink.stopReason, gotThink.blocks)
		}

		// 未闭合字面 <tool_call> 说明文本绝不丢字
		gotLiteral := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"content":"示例格式为 <tool_call> 开头"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		})
		if gotLiteral.stopReason != "end_turn" || len(gotLiteral.blocks) != 1 || gotLiteral.blocks[0].text.String() != "示例格式为 <tool_call> 开头" {
			t.Fatalf("未闭合字面标签丢字或误触发工具：stop=%q blocks=%+v", gotLiteral.stopReason, gotLiteral.blocks)
		}
	})
}

// TestS54REV3F02ZeroParamDSMLOverflowLockAndCrossFrameBoundary 验证 REV3-F02：
// 1）开放接口流式非严格零参工具含 DSML 超 4KiB 锁定后，后续不含 DSML 的普通尾部帧绝不得击穿锁定转直通泄漏残缺参数；
// 2）开放接口（4KiB 边界）与克劳德（16KiB 边界）在溢出瞬间若 DSML 内部标记被跨帧拆断，拼接边界窗口仍须准确检出并锁定清洗为 "{}"。
func TestS54REV3F02ZeroParamDSMLOverflowLockAndCrossFrameBoundary(t *testing.T) {
	openAIPolicy := chatToolPolicy{
		hasTools:       true,
		allowedNames:   map[string]struct{}{"ping": {}},
		zeroParamTools: map[string]struct{}{"ping": {}},
		toolSchemas: map[string]map[string]any{
			"ping": {"type": "object", "properties": map[string]any{}},
		},
	}

	t.Run("开放接口非严格零参含DSML超限锁定后普通尾帧不击穿直通", func(t *testing.T) {
		_, args, _, _ := collectOpenAINormalizerSlots(t, openAIPolicy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "c_rev3_1", "type": "function", "function": map[string]any{
					"name":      "ping",
					"arguments": `{"x":"<｜DSML｜` + strings.Repeat("k", 5*1024),
				}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{
					"arguments": `","tail":"must_not_leak"}`,
				}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if args[0] != "{}" {
			t.Fatalf("超限锁定后普通尾帧击穿转直通并泄漏残缺参数：got=%q", args[0])
		}
	})

	t.Run("开放接口4KiB溢出边界跨帧拆分DSML标记仍检出并锁定", func(t *testing.T) {
		// 首帧长度精确接近 4KiB 且尾部半截 "<｜DS"，次帧头部补齐 "ML｜invoke>" 跨过 4KiB 阈值
		prefix := `{"x":"` + strings.Repeat("a", maxZeroParamArgBufferBytes-20) + "<｜DS"
		_, args, _, _ := collectOpenAINormalizerSlots(t, openAIPolicy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "c_rev3_2", "type": "function", "function": map[string]any{
					"name":      "ping",
					"arguments": prefix,
				}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{
					"arguments": `ML｜invoke>` + strings.Repeat("b", 64) + `"}`,
				}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{
					"arguments": `,"tail":"ignored"}`,
				}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if args[0] != "{}" {
			t.Fatalf("开放接口 4KiB 边界跨帧拆分 DSML 未检出并泄漏参数：got=%.80q", args[0])
		}
	})

	t.Run("克劳德16KiB溢出边界跨帧拆分DSML标记仍检出并锁定", func(t *testing.T) {
		toolsJSON := `[{"name":"ping","input_schema":{"type":"object","properties":{}}}]`
		part1, _ := json.Marshal(`{"x":"` + strings.Repeat("a", maxZeroParamToolBufferBytes-20) + "<｜DS")
		part2, _ := json.Marshal(`ML｜invoke>` + strings.Repeat("b", 128) + `"}`)
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_rev3_3","function":{"name":"ping","arguments":%s}}]}}]}`, string(part1)),
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":%s}}]}}]}`, string(part2)),
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		if len(got.blocks) != 1 || got.blocks[0].jsonArgs.String() != "{}" {
			t.Fatalf("克劳德 16KiB 边界跨帧拆分 DSML 未检出并泄漏参数：got=%.80q", got.blocks[0].jsonArgs.String())
		}
	})
}
