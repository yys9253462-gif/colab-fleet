// 包 gateway S97 综合回归测试：覆盖 #96（流式工具参数 UTF-16 代理对）、#99（上下文溢出结构化分类与纯输出上限隔离）、
// #100（Qwen XML 省略 type 的字符串 enum/const）、#110（视频 size 别名客户端优先）、
// #112（内嵌 502/503/504 即时切备）与 #118（模型列表 created 元数据稳定）。
package gateway

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestS97ToolsTuningRouting_Issue96_SurrogatePairStreamToolArgs(t *testing.T) {
	t.Run("流式状态机与单次JSON解析在代理对和边界场景下键集合完全一致", func(t *testing.T) {
		cases := []struct {
			name string
			arg  string
		}{
			{name: "非BMP代理对键", arg: `{"\ud83d\udcda":"笔记"}`},
			{name: "连续双代理对键", arg: `{"\ud83d\udcda\ud83d\udcdd":"双标签"}`},
			{name: "非BMP字面UTF8键", arg: `{"📚":"笔记"}`},
			{name: "BMP中文转义键", arg: `{"\u6807\u7b7e":"笔记"}`},
			{name: "普通ASCII键", arg: `{"label":"笔记"}`},
			{name: "含转义引号键", arg: `{"a\"b":"笔记"}`},
			{name: "孤立高代理后跟普通字母", arg: `{"\ud83da":"笔记"}`},
			{name: "孤立高代理后跟普通转义", arg: `{"\ud83d\n":"笔记"}`},
			{name: "孤立高代理位于键末尾", arg: `{"\ud83d":"笔记"}`},
			{name: "连续高代理紧接低代理", arg: `{"\ud83d\ud83d\udcda":"笔记"}`},
			{name: "孤立低代理键", arg: `{"\udcda":"笔记"}`},
			{name: "孤立高代理后接BMP转义", arg: `{"\ud83d\u0041":"笔记"}`},
			{name: "值中含代理对不干扰键校验", arg: `{"\ud83d\udcda":"\ud83d\udcdd"}`},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				obj, ok := parseStrictAnthropicToolInputObject(tc.arg)
				if !ok {
					t.Fatalf("单次解析意外拒绝合法 JSON: %s", tc.arg)
				}
				wantKeys := make(map[string]struct{}, len(obj))
				for k := range obj {
					wantKeys[k] = struct{}{}
				}

				// 1. 整段一次输入
				var whole toolArgumentState
				whole.add(tc.arg)
				if !whole.complete() || !reflect.DeepEqual(whole.topLevelKeys, wantKeys) {
					t.Fatalf("整段输入不一致: complete=%v got=%q want=%q", whole.complete(), whole.topLevelKeys, wantKeys)
				}

				// 2. 逐字节分片输入
				var byByte toolArgumentState
				for i := 0; i < len(tc.arg); i++ {
					byByte.add(tc.arg[i : i+1])
				}
				if !byByte.complete() || !reflect.DeepEqual(byByte.topLevelKeys, wantKeys) {
					t.Fatalf("逐字节输入不一致: complete=%v got=%q want=%q", byByte.complete(), byByte.topLevelKeys, wantKeys)
				}

				// 3. 在每一个可能的位置一分为二（覆盖高/低代理项跨 chunk 边界）
				for cut := 1; cut < len(tc.arg); cut++ {
					var split toolArgumentState
					split.add(tc.arg[:cut])
					split.add(tc.arg[cut:])
					if !split.complete() || !reflect.DeepEqual(split.topLevelKeys, wantKeys) {
						t.Fatalf("切分点 %d 不一致: complete=%v got=%q want=%q", cut, split.complete(), split.topLevelKeys, wantKeys)
					}
				}
			})
		}
	})

	t.Run("必填字段缺失与非法JSON和键长资源上限保持严格护栏", func(t *testing.T) {
		schema := map[string]any{"type": "object", "required": []any{"📚"}}
		required := collectSchemaRequiredFields(schema, 0)

		// 正对照：代理对转义满足必填 📚
		var okState toolArgumentState
		okState.add(`{"\ud83d`)
		okState.add(`\udcda":"笔记"}`)
		if !okState.complete() || len(okState.missingRequiredKeys(required)) != 0 {
			t.Fatalf("合法代理对跨分片不应报缺失: complete=%v missing=%q", okState.complete(), okState.missingRequiredKeys(required))
		}

		// 反对照 1：真的缺少 📚
		var missState toolArgumentState
		missState.add(`{"other":"笔记"}`)
		if !missState.complete() || !reflect.DeepEqual(missState.missingRequiredKeys(required), []string{"📚"}) {
			t.Fatalf("真实缺失必填字段必须被检出: complete=%v missing=%q", missState.complete(), missState.missingRequiredKeys(required))
		}

		// 反对照 2：非法 JSON（缺值、尾逗号、非法十六进制转义）仍必须拒绝
		for _, bad := range []string{`{"📚":}`, `{"📚":"笔记",}`, `{"\ud83g\udcda":"笔记"}`} {
			var badState toolArgumentState
			badState.add(bad)
			if badState.complete() {
				t.Fatalf("非法 JSON %q 不得判为完整", bad)
			}
		}

		// 边界：按实际 UTF-8 字节长度执行 256 字节上限（252 + 4 == 256 保留，253 + 4 == 257 超限丢弃）
		exactKey := strings.Repeat("a", 252) + "📚"
		var exactState toolArgumentState
		exactState.add(`{"` + strings.Repeat("a", 252) + `\ud83d\udcda":1}`)
		if !exactState.complete() || !exactState.hasTopLevelKey(exactKey) {
			t.Fatalf("恰好 256 字节的代理对键应被精确记录: complete=%v keys=%d", exactState.complete(), len(exactState.topLevelKeys))
		}
		var overState toolArgumentState
		overState.add(`{"` + strings.Repeat("a", 253) + `\ud83d\udcda":1}`)
		if !overState.complete() || len(overState.topLevelKeys) != 0 {
			t.Fatalf("超过 256 字节的代理对键不得突破内存上限: complete=%v keys=%q", overState.complete(), overState.topLevelKeys)
		}
	})

	t.Run("Anthropic流式与非流式端到端代理对工具调用均正常结束为tool_use", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		var streamMode atomic.Bool
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if streamMode.Load() {
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				frames := []string{
					`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-i96-1","type":"function","function":{"name":"add_note_label","arguments":"{\"\\ud83d"}}]}}]}`,
					`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\\udcda\":\"笔记\"}"}}]}}]}`,
					`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
					`data: [DONE]`,
				}
				for _, f := range frames {
					_, _ = w.Write([]byte(f + "\n\n"))
					if fl != nil {
						fl.Flush()
					}
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-i96-1","type":"function","function":{"name":"add_note_label","arguments":"{\"\\ud83d\\udcda\":\"笔记\"}"}}]},"finish_reason":"tool_calls"}]}`))
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-i96", upstream.URL, "org/i96-model", "openai-chat", "live", "", "", false)

		toolDef := `[{"name":"add_note_label","input_schema":{"type":"object","properties":{"📚":{"type":"string"}},"required":["📚"],"additionalProperties":false}}]`

		// 1. 非流式
		reqUnary := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
			`{"model":"org/i96-model","max_tokens":64,"messages":[{"role":"user","content":"添加标签"}],"tools":`+toolDef+`}`,
		))
		reqUnary.Header.Set("x-api-key", apiKey)
		recUnary := httptest.NewRecorder()
		router.ServeHTTP(recUnary, reqUnary)
		if recUnary.Code != http.StatusOK || !strings.Contains(recUnary.Body.String(), `"stop_reason":"tool_use"`) {
			t.Fatalf("非流式代理对工具调用应成功返回 tool_use: code=%d body=%s", recUnary.Code, recUnary.Body.String())
		}

		// 2. 流式（高低代理项跨 SSE 分片）
		streamMode.Store(true)
		reqStream := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
			`{"model":"org/i96-model","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"添加标签"}],"tools":`+toolDef+`}`,
		))
		reqStream.Header.Set("x-api-key", apiKey)
		recStream := httptest.NewRecorder()
		router.ServeHTTP(recStream, reqStream)
		if recStream.Code != http.StatusOK || !strings.Contains(recStream.Body.String(), `"stop_reason":"tool_use"`) {
			t.Fatalf("流式跨分片代理对工具调用应正常收尾为 tool_use: code=%d body=%s", recStream.Code, recStream.Body.String())
		}
		if strings.Contains(recStream.Body.String(), "invalid_upstream_tool_call") {
			t.Fatalf("流式合法代理对工具调用不应误报 malformed: %s", recStream.Body.String())
		}
	})
}

func TestS97ToolsTuningRouting_Issue99_ContextOverflowClassification(t *testing.T) {
	t.Run("结构化上下文溢出解析与HTTP分类矩阵", func(t *testing.T) {
		cases := []struct {
			name             string
			status           int
			body             string
			wantErrCode      string
			wantKind         UpstreamContextOverflowKind
			wantInput        int
			wantMaxTokens    int
			wantContextLimit int
			wantOutputLimit  int
			wantRecoveryHint string
		}{
			{
				name:             "Strata纯输入超窗无输出空间",
				status:           400,
				body:             `{"error":{"message":"request exceeds the context window: prompt has 150722 tokens, context window is 131072 tokens (no room for output)","type":"invalid_request_error"}}`,
				wantErrCode:      "context_length_exceeded",
				wantKind:         ContextOverflowInput,
				wantInput:        150722,
				wantContextLimit: 131072,
				wantRecoveryHint: "prompt is too long: 150722 tokens > 131072 maximum",
			},
			{
				name:             "Strata输入加输出预算超窗",
				status:           400,
				body:             `{"error":{"message":"request exceeds the context window: prompt (1024) + max_tokens (131072) > 131072","type":"invalid_request_error"}}`,
				wantErrCode:      "context_length_exceeded",
				wantKind:         ContextOverflowInputPlusOutput,
				wantInput:        1024,
				wantMaxTokens:    131072,
				wantContextLimit: 131072,
				wantRecoveryHint: "input length and `max_tokens` exceed context limit: 1024 + 131072 > 131072",
			},
			{
				name:             "Strata官方原文空格max_tokens含建议130040不得误抓建议值",
				status:           400,
				body:             `{"error":{"message":"request exceeds the context window: prompt (1024 tokens) + max tokens (131072) exceeds the context (131072); requests are never truncated. Send a smaller max_tokens (at most 130040 here), or add \"fit_max_tokens\": true to the model's strata-<model>.json to shorten it to the room left (#545)","type":"invalid_request_error"}}`,
				wantErrCode:      "context_length_exceeded",
				wantKind:         ContextOverflowInputPlusOutput,
				wantInput:        1024,
				wantMaxTokens:    131072,
				wantContextLimit: 131072,
				wantRecoveryHint: "input length and `max_tokens` exceed context limit: 1024 + 131072 > 131072",
			},
			{
				name:             "Strata官方原文空格max_tokens替换建议130048仍取原请求131072",
				status:           400,
				body:             `{"error":{"message":"request exceeds the context window: prompt (1024 tokens) + max tokens (131072) exceeds the context (131072); requests are never truncated. Send a smaller max_tokens (at most 130048 here), or add \"fit_max_tokens\": true to the model's strata-<model>.json to shorten it to the room left (#545)","type":"invalid_request_error"}}`,
				wantErrCode:      "context_length_exceeded",
				wantKind:         ContextOverflowInputPlusOutput,
				wantInput:        1024,
				wantMaxTokens:    131072,
				wantContextLimit: 131072,
				wantRecoveryHint: "input length and `max_tokens` exceed context limit: 1024 + 131072 > 131072",
			},
			{
				name:             "Strata精简空格max_tokens无后续建议句",
				status:           400,
				body:             `{"error":{"message":"request exceeds the context window: prompt (1024 tokens) + max tokens (131072) exceeds the context (131072)","type":"invalid_request_error"}}`,
				wantErrCode:      "context_length_exceeded",
				wantKind:         ContextOverflowInputPlusOutput,
				wantInput:        1024,
				wantMaxTokens:    131072,
				wantContextLimit: 131072,
				wantRecoveryHint: "input length and `max_tokens` exceed context limit: 1024 + 131072 > 131072",
			},
			{
				name:             "仅含建议at_most数字且缺原请求预算不得误填MaxTokens",
				status:           400,
				body:             `{"error":{"message":"request exceeds the context window: prompt (1024 tokens) exceeds budget for context (131072); Send a smaller max_tokens (at most 130048 here)","type":"invalid_request_error"}}`,
				wantErrCode:      "context_length_exceeded",
				wantKind:         ContextOverflowInputPlusOutput,
				wantInput:        1024,
				wantMaxTokens:    0,
				wantContextLimit: 131072,
				wantRecoveryHint: "",
			},
			{
				name:             "llamaCpp结构化类型加字段",
				status:           400,
				body:             `{"error":{"type":"exceed_context_size_error","code":"context_length_exceeded","message":"request (518 tokens) exceeds the available context size (512 tokens), try increasing it","n_prompt_tokens":518,"n_ctx":512}}`,
				wantErrCode:      "context_length_exceeded",
				wantKind:         ContextOverflowInput,
				wantInput:        518,
				wantContextLimit: 512,
				wantRecoveryHint: "prompt is too long: 518 tokens > 512 maximum",
			},
			{
				name:             "llamaCpp纯结构化无数字不伪造计数",
				status:           400,
				body:             `{"error":{"type":"exceed_context_size_error","code":"context_length_exceeded","message":"request rejected due to size"}}`,
				wantErrCode:      "context_length_exceeded",
				wantKind:         ContextOverflowGeneric,
				wantRecoveryHint: "",
			},
			{
				name:             "vLLM经典纯输入超窗正对照",
				status:           400,
				body:             `{"error":{"message":"This model's maximum context length is 32768 tokens. However, your request has 35000 input tokens."}}`,
				wantErrCode:      "context_length_exceeded",
				wantKind:         ContextOverflowInput,
				wantInput:        35000,
				wantContextLimit: 32768,
				wantRecoveryHint: "prompt is too long: 35000 tokens > 32768 maximum",
			},
			{
				name:             "vLLM经典输入加输出超窗",
				status:           400,
				body:             `{"error":{"message":"This model's maximum context length is 32768 tokens. However, you requested 40000 tokens (1000 in the messages, 39000 in the completion)."}}`,
				wantErrCode:      "context_length_exceeded",
				wantKind:         ContextOverflowInputPlusOutput,
				wantInput:        1000,
				wantMaxTokens:    39000,
				wantContextLimit: 32768,
				wantRecoveryHint: "input length and `max_tokens` exceed context limit: 1000 + 39000 > 32768",
			},
			{
				name:             "vLLM新版max_tokens加输入超上下文窗口",
				status:           400,
				body:             `{"error":{"message":"'max_tokens' or 'max_completion_tokens' is too large: 40000. This model's maximum context length is 32768 tokens and your request has 1000 input tokens (40000 > 32768 - 1000)."}}`,
				wantErrCode:      "context_length_exceeded",
				wantKind:         ContextOverflowInputPlusOutput,
				wantInput:        1000,
				wantMaxTokens:    40000,
				wantContextLimit: 32768,
				wantRecoveryHint: "input length and `max_tokens` exceed context limit: 1000 + 40000 > 32768",
			},
			{
				name:             "纯输出上限超限严禁误判为上下文溢出",
				status:           400,
				body:             `{"error":{"message":"max_tokens exceeds the maximum allowed output tokens (32768)"}}`,
				wantErrCode:      "invalid_request",
				wantKind:         ContextOverflowOutputLimitOnly,
				wantOutputLimit:  32768,
				wantRecoveryHint: "",
			},
			{
				name:             "纯输出上限带请求值与限额",
				status:           400,
				body:             `{"error":{"message":"max_tokens: 65536 > 32768, which is the maximum allowed number of output tokens for this model"}}`,
				wantErrCode:      "invalid_request",
				wantKind:         ContextOverflowOutputLimitOnly,
				wantMaxTokens:    65536,
				wantOutputLimit:  32768,
				wantRecoveryHint: "",
			},
			{
				name:             "普通temperature超范围错误严禁误判",
				status:           400,
				body:             `{"error":{"message":"temperature exceeds the maximum allowed value (2.0)"}}`,
				wantErrCode:      "invalid_request",
				wantKind:         ContextOverflowNone,
				wantRecoveryHint: "",
			},
			{
				name:             "max_tokens下界校验错误不误判为输出上限超限",
				status:           400,
				body:             `{"error":{"message":"max_tokens must be greater than or equal to 1"}}`,
				wantErrCode:      "invalid_request",
				wantKind:         ContextOverflowNone,
				wantRecoveryHint: "",
			},
			{
				name:             "422包装的Strata上下文溢出",
				status:           422,
				body:             `{"detail":"request exceeds the context window: prompt 150722 / context 131072, no room for output"}`,
				wantErrCode:      "context_length_exceeded",
				wantKind:         ContextOverflowInput,
				wantInput:        150722,
				wantContextLimit: 131072,
				wantRecoveryHint: "prompt is too long: 150722 tokens > 131072 maximum",
			},
			{
				name:             "422包装的纯输出上限超限保持unprocessable_entity",
				status:           422,
				body:             `{"detail":"max_completion_tokens exceeds the maximum output length of 16384"}`,
				wantErrCode:      "unprocessable_entity",
				wantKind:         ContextOverflowOutputLimitOnly,
				wantOutputLimit:  16384,
				wantRecoveryHint: "",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				info := InspectUpstreamContextOverflow([]byte(tc.body))
				if info.Kind != tc.wantKind {
					t.Fatalf("Kind 不符: got=%q want=%q info=%+v", info.Kind, tc.wantKind, info)
				}
				if info.InputTokens != tc.wantInput || info.MaxTokens != tc.wantMaxTokens ||
					info.ContextLimit != tc.wantContextLimit || info.OutputLimit != tc.wantOutputLimit {
					t.Fatalf("提取数值不符: got=%+v want=(in=%d max=%d ctx=%d out=%d)",
						info, tc.wantInput, tc.wantMaxTokens, tc.wantContextLimit, tc.wantOutputLimit)
				}
				if gotHint := info.AnthropicRecoveryHint(); gotHint != tc.wantRecoveryHint {
					t.Fatalf("AnthropicRecoveryHint 不符: got=%q want=%q", gotHint, tc.wantRecoveryHint)
				}

				upErr := ClassifyUpstreamHTTPStatus("对话推理引擎", tc.status, []byte(tc.body))
				if upErr.StatusCode != tc.status {
					t.Fatalf("StatusCode 不符: got=%d want=%d", upErr.StatusCode, tc.status)
				}
				if upErr.ErrorCode != tc.wantErrCode {
					t.Fatalf("ErrorCode 不符: got=%q want=%q msg=%q", upErr.ErrorCode, tc.wantErrCode, upErr.Message)
				}
				if upErr.ShouldTripCircuit || upErr.ShouldFailover || upErr.ShouldTripDeployment {
					t.Fatalf("4xx 错误绝不能触发熔断或故障转移: %+v", upErr)
				}
				if upErr.ContextOverflow != info {
					t.Fatalf("UpstreamStatusError.ContextOverflow 未同步填充: got=%+v want=%+v", upErr.ContextOverflow, info)
				}
				if tc.wantKind == ContextOverflowOutputLimitOnly && strings.Contains(upErr.Message, "精简对话历史") {
					t.Fatalf("纯输出上限错误不得误导用户精简对话历史: %s", upErr.Message)
				}
			})
		}
	})

	t.Run("本地Router端到端验证4xx分类无熔断", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		var scenario atomic.Value
		scenario.Store("strata_input")
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			switch scenario.Load().(string) {
			case "strata_input":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"request exceeds the context window: prompt has 150722 tokens, context window is 131072 tokens (no room for output)"}}`))
			case "strata_input_plus_output":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"request exceeds the context window: prompt (1024) + max_tokens (131072) > 131072"}}`))
			case "strata_official_space_130040":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"request exceeds the context window: prompt (1024 tokens) + max tokens (131072) exceeds the context (131072); requests are never truncated. Send a smaller max_tokens (at most 130040 here), or add \"fit_max_tokens\": true to the model's strata-<model>.json to shorten it to the room left (#545)"}}`))
			case "strata_official_space_130048":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"request exceeds the context window: prompt (1024 tokens) + max tokens (131072) exceeds the context (131072); requests are never truncated. Send a smaller max_tokens (at most 130048 here), or add \"fit_max_tokens\": true to the model's strata-<model>.json to shorten it to the room left (#545)"}}`))
			case "llama_structured":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"type":"exceed_context_size_error","code":"context_length_exceeded","message":"request rejected due to context size"}}`))
			case "vllm_control":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"This model's maximum context length is 32768 tokens. However, your request has 35000 input tokens."}}`))
			case "output_only":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"max_tokens exceeds the maximum allowed output tokens (32768)"}}`))
			case "plain_param_err":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"temperature must be between 0 and 2"}}`))
			case "normal_length_stop":
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"截断短答"},"finish_reason":"length"}]}`))
			default:
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
			}
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-i99", upstream.URL, "org/i99-model", "openai-chat", "live", "", "", false)

		callChat := func(stream bool) *httptest.ResponseRecorder {
			body := `{"model":"org/i99-model","messages":[{"role":"user","content":"hi"}]}`
			if stream {
				body = `{"model":"org/i99-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}
		callAnthropic := func(stream bool) *httptest.ResponseRecorder {
			body := `{"model":"org/i99-model","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
			if stream {
				body = `{"model":"org/i99-model","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}

		// 1. Strata 纯输入超窗：OpenAI 与 Anthropic 流式/非流式均判 context_length_exceeded，Anthropic 保留可恢复语义与原诊断
		for _, stream := range []bool{false, true} {
			rec := callChat(stream)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"context_length_exceeded"`) {
				t.Fatalf("OpenAI Strata 输入超窗 stream=%v 分类失败: code=%d body=%s", stream, rec.Code, rec.Body.String())
			}
			aRec := callAnthropic(stream)
			aBody := aRec.Body.String()
			if aRec.Code != http.StatusBadRequest ||
				!strings.Contains(aBody, `"type":"invalid_request_error"`) ||
				!strings.Contains(aBody, `"code":"context_length_exceeded"`) ||
				!strings.Contains(aBody, `prompt is too long: 150722 tokens > 131072 maximum`) {
				t.Fatalf("Anthropic Strata 输入超窗 stream=%v 失去可恢复语义: code=%d body=%s", stream, aRec.Code, aBody)
			}
		}

		// 2. Strata 输入加输出预算超窗（含官方真实空格 max tokens 原文及不同建议值反对照）：Anthropic 保留可恢复语义且不误用建议数字
		for _, sc := range []string{"strata_input_plus_output", "strata_official_space_130040", "strata_official_space_130048"} {
			scenario.Store(sc)
			for _, stream := range []bool{false, true} {
				aRec := callAnthropic(stream)
				aBody := aRec.Body.String()
				if aRec.Code != http.StatusBadRequest ||
					!strings.Contains(aBody, `"type":"invalid_request_error"`) ||
					!strings.Contains(aBody, `"code":"context_length_exceeded"`) ||
					!strings.Contains(aBody, "input length and `max_tokens` exceed context limit: 1024 + 131072 > 131072") {
					t.Fatalf("Anthropic Strata 合计超窗[%s] stream=%v 语义不符: code=%d body=%s", sc, stream, aRec.Code, aBody)
				}
				if strings.Contains(aBody, "exceed context limit: 1024 + 130040") || strings.Contains(aBody, "exceed context limit: 1024 + 130048") {
					t.Fatalf("Anthropic Strata 合计超窗[%s] stream=%v 不得把建议较小预算误当作原请求预算: %s", sc, stream, aBody)
				}
			}
		}

		// 3. llama.cpp 纯结构化无数字：保持 context_length_exceeded 且绝不伪造数字前缀
		scenario.Store("llama_structured")
		for _, stream := range []bool{false, true} {
			aRec := callAnthropic(stream)
			aBody := aRec.Body.String()
			if aRec.Code != http.StatusBadRequest ||
				!strings.Contains(aBody, `"code":"context_length_exceeded"`) ||
				strings.Contains(aBody, "prompt is too long:") ||
				strings.Contains(aBody, "exceed context limit:") {
				t.Fatalf("Anthropic llama.cpp 无数字结构化错误 stream=%v 不应伪造数字语义: code=%d body=%s", stream, aRec.Code, aBody)
			}
		}

		// 4. vLLM 正对照：保留 prompt is too long 语义
		scenario.Store("vllm_control")
		if aRec := callAnthropic(false); aRec.Code != http.StatusBadRequest || !strings.Contains(aRec.Body.String(), "prompt is too long: 35000 tokens > 32768 maximum") {
			t.Fatalf("Anthropic vLLM 正对照语义不符: code=%d body=%s", aRec.Code, aRec.Body.String())
		}

		// 5. 纯输出上限在 OpenAI 与 Anthropic 流式/非流式均判 invalid_request，绝不误判为上下文溢出
		scenario.Store("output_only")
		for _, stream := range []bool{false, true} {
			rec := callChat(stream)
			if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), `"code":"context_length_exceeded"`) || !strings.Contains(rec.Body.String(), `"code":"invalid_request"`) {
				t.Fatalf("OpenAI 纯输出上限 stream=%v 不得判为 context_length_exceeded: code=%d body=%s", stream, rec.Code, rec.Body.String())
			}
			aRec := callAnthropic(stream)
			aBody := aRec.Body.String()
			if aRec.Code != http.StatusBadRequest ||
				!strings.Contains(aBody, `"code":"invalid_request"`) ||
				strings.Contains(aBody, `"code":"context_length_exceeded"`) ||
				strings.Contains(aBody, "prompt is too long") ||
				strings.Contains(aBody, "exceed context limit") ||
				strings.Contains(aBody, "精简对话历史") {
				t.Fatalf("Anthropic 纯输出上限 stream=%v 不得误标为上下文溢出: code=%d body=%s", stream, aRec.Code, aBody)
			}
		}

		// 6. 普通参数错误保持 invalid_request；正常短输出 length 保持 stop_reason=max_tokens 契约
		scenario.Store("plain_param_err")
		if aRec := callAnthropic(false); aRec.Code != http.StatusBadRequest || !strings.Contains(aRec.Body.String(), `"code":"invalid_request"`) {
			t.Fatalf("普通参数错误应保持 invalid_request: code=%d body=%s", aRec.Code, aRec.Body.String())
		}
		scenario.Store("normal_length_stop")
		if aRec := callAnthropic(false); aRec.Code != http.StatusOK || !strings.Contains(aRec.Body.String(), `"stop_reason":"max_tokens"`) {
			t.Fatalf("正常短输出 length 应保持 stop_reason=max_tokens 契约: code=%d body=%s", aRec.Code, aRec.Body.String())
		}
		if svc.IsCircuitOpen("node-i99") {
			t.Fatalf("4xx 上下文或输出上限错误不得触发节点熔断")
		}
	})
}

func TestS97ToolsTuningRouting_Issue100_QwenXMLStringEnumConst(t *testing.T) {
	t.Run("XML标量类型矩阵含8组标准用例与混合类型反对照", func(t *testing.T) {
		cases := []struct {
			name      string
			prop      map[string]any
			xmlVal    string
			checkFunc func(t *testing.T, v any)
		}{
			{
				name:   "省略type的字符串enum_true",
				prop:   map[string]any{"enum": []any{"true", "false"}},
				xmlVal: "true",
				checkFunc: func(t *testing.T, v any) {
					if s, ok := v.(string); !ok || s != "true" {
						t.Fatalf("预期字符串 \"true\"，实际 %#v (%T)", v, v)
					}
				},
			},
			{
				name:   "省略type的字符串const_42",
				prop:   map[string]any{"const": "42"},
				xmlVal: "42",
				checkFunc: func(t *testing.T, v any) {
					if s, ok := v.(string); !ok || s != "42" {
						t.Fatalf("预期字符串 \"42\"，实际 %#v (%T)", v, v)
					}
				},
			},
			{
				name:   "省略type的字符串enum_null",
				prop:   map[string]any{"enum": []any{"null", "unset"}},
				xmlVal: "null",
				checkFunc: func(t *testing.T, v any) {
					if s, ok := v.(string); !ok || s != "null" {
						t.Fatalf("预期字符串 \"null\"，实际 %#v (%T)", v, v)
					}
				},
			},
			{
				name:   "省略type的普通单词enum",
				prop:   map[string]any{"enum": []any{"book", "paper"}},
				xmlVal: "book",
				checkFunc: func(t *testing.T, v any) {
					if s, ok := v.(string); !ok || s != "book" {
						t.Fatalf("预期字符串 \"book\"，实际 %#v (%T)", v, v)
					}
				},
			},
			{
				name:   "显式type_string搭配enum",
				prop:   map[string]any{"type": "string", "enum": []any{"true", "false"}},
				xmlVal: "true",
				checkFunc: func(t *testing.T, v any) {
					if s, ok := v.(string); !ok || s != "true" {
						t.Fatalf("预期字符串 \"true\"，实际 %#v (%T)", v, v)
					}
				},
			},
			{
				name:   "显式type_boolean转布尔",
				prop:   map[string]any{"type": "boolean"},
				xmlVal: "true",
				checkFunc: func(t *testing.T, v any) {
					if b, ok := v.(bool); !ok || !b {
						t.Fatalf("预期布尔 true，实际 %#v (%T)", v, v)
					}
				},
			},
			{
				name:   "显式type_integer转数字",
				prop:   map[string]any{"type": "integer"},
				xmlVal: "42",
				checkFunc: func(t *testing.T, v any) {
					if f, ok := v.(float64); !ok || f != 42 {
						t.Fatalf("预期数字 42，实际 %#v (%T)", v, v)
					}
				},
			},
			{
				name:   "联合type_string_null保留普通字符串",
				prop:   map[string]any{"type": []any{"string", "null"}},
				xmlVal: "paper",
				checkFunc: func(t *testing.T, v any) {
					if s, ok := v.(string); !ok || s != "paper" {
						t.Fatalf("预期字符串 \"paper\"，实际 %#v (%T)", v, v)
					}
				},
			},
			{
				name:   "联合type_string_null允许真实null",
				prop:   map[string]any{"type": []any{"string", "null"}},
				xmlVal: "null",
				checkFunc: func(t *testing.T, v any) {
					if v != nil {
						t.Fatalf("预期 nil，实际 %#v (%T)", v, v)
					}
				},
			},
			{
				name:   "混合类型enum保持原通用解码不回归",
				prop:   map[string]any{"enum": []any{"1", 2}},
				xmlVal: "1",
				checkFunc: func(t *testing.T, v any) {
					if f, ok := v.(float64); !ok || f != 1 {
						t.Fatalf("混合类型 enum 应维持原通用 JSON 解码得到数字 1，实际 %#v (%T)", v, v)
					}
				},
			},
			{
				name:   "anyOf包含字符串const与const_null",
				prop:   map[string]any{"anyOf": []any{map[string]any{"const": "42"}, map[string]any{"const": nil}}},
				xmlVal: "42",
				checkFunc: func(t *testing.T, v any) {
					if s, ok := v.(string); !ok || s != "42" {
						t.Fatalf("预期字符串 \"42\"，实际 %#v (%T)", v, v)
					}
				},
			},
			{
				name:   "纯字符串enum保留非边界缩进空格",
				prop:   map[string]any{"enum": []any{"  true  ", "false"}},
				xmlVal: "\n  true  \n",
				checkFunc: func(t *testing.T, v any) {
					if s, ok := v.(string); !ok || s != "  true  " {
						t.Fatalf("应仅剥离单个首尾换行并保留缩进空格，实际 %#v", v)
					}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				schema := map[string]any{
					"type":       "object",
					"properties": map[string]any{"label": tc.prop},
				}
				calls, ok := parseToolCallBodyXML(
					"<function=add_note_label><parameter=label>"+tc.xmlVal+"</parameter></function>",
					map[string]struct{}{"add_note_label": {}},
					map[string]map[string]any{"add_note_label": schema},
				)
				if !ok || len(calls) != 1 {
					t.Fatalf("合法 XML 工具调用未被解析: ok=%v len=%d", ok, len(calls))
				}
				var out map[string]any
				if err := json.Unmarshal([]byte(calls[0].args), &out); err != nil {
					t.Fatalf("解码工具参数失败: %v raw=%s", err, calls[0].args)
				}
				tc.checkFunc(t, out["label"])
			})
		}
	})

	t.Run("OpenAI与Anthropic流式非流式端到端QwenXML字符串enum一致", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var reqObj map[string]any
			_ = json.Unmarshal(raw, &reqObj)
			xmlText := "<tool_call>\n<function=add_note_label><parameter=label>true</parameter></function>\n</tool_call>"
			if isStream, _ := reqObj["stream"].(bool); isStream {
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				c1, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": xmlText[:28]}}}})
				c2, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": xmlText[28:]}, "finish_reason": "stop"}}})
				_, _ = w.Write([]byte("data: " + string(c1) + "\n\n"))
				if fl != nil {
					fl.Flush()
				}
				_, _ = w.Write([]byte("data: " + string(c2) + "\n\ndata: [DONE]\n\n"))
				if fl != nil {
					fl.Flush()
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": xmlText},
					"finish_reason": "stop",
				}},
			})
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-i100", upstream.URL, "org/i100-qwen", "openai-chat", "live", "", "", false)

		// 1. OpenAI 非流式与流式
		for _, stream := range []bool{false, true} {
			oaiBody := `{"model":"org/i100-qwen","stream":` + map[bool]string{false: "false", true: "true"}[stream] + `,"messages":[{"role":"user","content":"贴标签"}],"tools":[{"type":"function","function":{"name":"add_note_label","parameters":{"type":"object","properties":{"label":{"enum":["true","false"]}}}}}]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(oaiBody))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `\"label\":\"true\"`) {
				t.Fatalf("OpenAI stream=%v 应保留字符串 label=\"true\": code=%d body=%s", stream, rec.Code, rec.Body.String())
			}
		}

		// 2. Anthropic 非流式与流式
		for _, stream := range []bool{false, true} {
			anthBody := `{"model":"org/i100-qwen","stream":` + map[bool]string{false: "false", true: "true"}[stream] + `,"max_tokens":64,"messages":[{"role":"user","content":"贴标签"}],"tools":[{"name":"add_note_label","input_schema":{"type":"object","properties":{"label":{"enum":["true","false"]}}}}]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(anthBody))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("Anthropic stream=%v 失败: code=%d body=%s", stream, rec.Code, rec.Body.String())
			}
			bodyStr := rec.Body.String()
			if stream {
				if !strings.Contains(bodyStr, `\"label\":\"true\"`) {
					t.Fatalf("Anthropic 流式应产出字符串 label=\"true\": %s", bodyStr)
				}
			} else {
				if !strings.Contains(bodyStr, `"label":"true"`) {
					t.Fatalf("Anthropic 非流式应产出字符串 label=\"true\": %s", bodyStr)
				}
			}
		}
	})
}

func TestS97ToolsTuningRouting_Issue110_VideoSizeAliasClientPriority(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	floatPtr := func(v float64) *float64 { return &v }

	t.Run("客户端优先与强制覆写及对照矩阵", func(t *testing.T) {
		// 1. 客户端传 size 且 override_client=false：绝不注入默认 width/height/resolution，非尺寸参数照常生效
		p1 := map[string]any{"model": "fixture", "prompt": "静物画", "size": "512x768"}
		got1 := prepareVideoForward(p1, RouteTarget{
			ModelName: "fixture",
			Tuning: &RuntimeTuning{
				Resolution:     "768x512",
				Steps:          intPtr(20),
				GuidanceScale:  floatPtr(6.5),
				Frames:         intPtr(33),
				OverrideClient: false,
			},
		})
		if got1["size"] != "512x768" || got1["width"] != nil || got1["height"] != nil || got1["resolution"] != nil {
			t.Fatalf("客户端 size 被默认分辨率覆写: %#v", got1)
		}
		if got1["steps"] != 20 || got1["guidance_scale"] != 6.5 || got1["frames"] != 33 {
			t.Fatalf("非尺寸热调参数未正常生效: %#v", got1)
		}

		// 2. 无热调时原样保留 size
		p2 := map[string]any{"model": "fixture", "prompt": "静物画", "size": "512x768"}
		got2 := prepareVideoForward(p2, RouteTarget{ModelName: "fixture"})
		if got2["size"] != "512x768" || got2["width"] != nil || got2["height"] != nil || got2["resolution"] != nil {
			t.Fatalf("无热调时不应改动尺寸: %#v", got2)
		}

		// 3. 客户端传 resolution 且 override_client=false
		p3 := map[string]any{"model": "fixture", "prompt": "静物画", "resolution": "512x768"}
		got3 := prepareVideoForward(p3, RouteTarget{
			ModelName: "fixture",
			Tuning:    &RuntimeTuning{Resolution: "768x512", OverrideClient: false},
		})
		if got3["resolution"] != "512x768" || got3["width"] != nil || got3["height"] != nil {
			t.Fatalf("客户端 resolution 应被保留: %#v", got3)
		}

		// 4. 客户端传 width/height 且 override_client=false
		p4 := map[string]any{"model": "fixture", "prompt": "静物画", "width": 512, "height": 768}
		got4 := prepareVideoForward(p4, RouteTarget{
			ModelName: "fixture",
			Tuning:    &RuntimeTuning{Resolution: "768x512", OverrideClient: false},
		})
		if got4["width"] != 512 || got4["height"] != 768 || got4["resolution"] != nil {
			t.Fatalf("客户端 width/height 应被保留: %#v", got4)
		}

		// 5. override_client=true 时强制覆写并清理冲突 size
		p5 := map[string]any{"model": "fixture", "prompt": "静物画", "size": "512x768"}
		got5 := prepareVideoForward(p5, RouteTarget{
			ModelName: "fixture",
			Tuning:    &RuntimeTuning{Resolution: "768x512", OverrideClient: true},
		})
		if got5["width"] != 768 || got5["height"] != 512 || got5["resolution"] != "768x512" {
			t.Fatalf("override_client=true 应强制写入调优尺寸: %#v", got5)
		}
		if _, exists := got5["size"]; exists {
			t.Fatalf("override_client=true 覆写尺寸后应清理冲突的 size 别名: %#v", got5)
		}

		// 6. 省略尺寸或空白 size 时使用默认热调分辨率
		for _, emptyPayload := range []map[string]any{
			{"model": "fixture", "prompt": "静物画"},
			{"model": "fixture", "prompt": "静物画", "size": "   "},
		} {
			got := prepareVideoForward(emptyPayload, RouteTarget{
				ModelName: "fixture",
				Tuning:    &RuntimeTuning{Resolution: "768x512", OverrideClient: false},
			})
			if got["width"] != 768 || got["height"] != 512 || got["resolution"] != "768x512" {
				t.Fatalf("无有效客户端尺寸时应注入默认分辨率: %#v", got)
			}
			if _, exists := got["size"]; exists {
				t.Fatalf("注入默认尺寸时应清理空白 size 字段: %#v", got)
			}
		}

		// 7. 图像热调保护 size 不退化
		imgPayload := map[string]any{"model": "img-fixture", "prompt": "静物画", "size": "512x768"}
		ApplyTuningToImagePayload(imgPayload, &RuntimeTuning{Resolution: "768x512", OverrideClient: false})
		if imgPayload["size"] != "512x768" || imgPayload["width"] != nil || imgPayload["height"] != nil {
			t.Fatalf("图像热调保护客户端 size 出现退化: %#v", imgPayload)
		}
	})

	t.Run("同步视频接口端到端校验转发载荷", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		mp4B64 := base64.StdEncoding.EncodeToString(simulationVideo)
		var captured map[string]any
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			captured = nil
			_ = json.Unmarshal(raw, &captured)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"created": 1775046896,
				"data": []any{
					map[string]any{
						"b64_json":  mp4B64,
						"mime_type": "video/mp4",
						"frames":    24,
						"fps":       16,
					},
				},
			})
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-i110", upstream.URL, "org/i110-video", "openai-video", "live",
			`{"resolution":"768x512","steps":18,"override_client":false}`, "", false)

		req := httptest.NewRequest(http.MethodPost, "/v1/videos/generations", strings.NewReader(
			`{"model":"org/i110-video","prompt":"海边日落","size":"1280x720"}`,
		))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("同步视频请求失败: code=%d body=%s", rec.Code, rec.Body.String())
		}
		if captured["size"] != "1280x720" || captured["width"] != nil || captured["height"] != nil || captured["resolution"] != nil {
			t.Fatalf("端到端转发视频载荷不应覆盖客户端 size: %#v", captured)
		}
		if captured["steps"] != float64(18) {
			t.Fatalf("非尺寸热调 steps 未注入: %#v", captured)
		}
	})
}

func TestS97ToolsTuningRouting_Issue112_Embedded502503504Failover(t *testing.T) {
	t.Run("内嵌错误状态码分类与非HTTP业务码隔离", func(t *testing.T) {
		cases := []struct {
			name         string
			payload      string
			wantNil      bool
			wantStatus   int
			wantTripNode bool
			wantFailover bool
			wantTripDep  bool
		}{
			{
				name:         "整数code502搭配server_error",
				payload:      `{"error":{"code":502,"type":"server_error","message":"bad gateway"}}`,
				wantStatus:   502,
				wantTripNode: true,
				wantFailover: true,
			},
			{
				name:         "整数code503搭配server_error",
				payload:      `{"error":{"code":503,"type":"server_error","message":"temporarily unavailable"}}`,
				wantStatus:   503,
				wantTripNode: true,
				wantFailover: true,
			},
			{
				name:         "整数code504搭配server_error",
				payload:      `{"error":{"code":504,"type":"server_error","message":"gateway timeout"}}`,
				wantStatus:   504,
				wantTripNode: true,
				wantFailover: true,
			},
			{
				name:         "status503搭配文本code和server_error",
				payload:      `{"error":{"status":503,"code":"service_unavailable","type":"server_error","message":"temporarily unavailable"}}`,
				wantStatus:   503,
				wantTripNode: true,
				wantFailover: true,
			},
			{
				name:         "精确数字字符串code504搭配server_error",
				payload:      `{"error":{"code":"504","type":"server_error","message":"timeout"}}`,
				wantStatus:   504,
				wantTripNode: true,
				wantFailover: true,
			},
			{
				name:         "业务code50001配合明确status503",
				payload:      `{"error":{"code":50001,"status":503,"type":"server_error","message":"backend busy"}}`,
				wantStatus:   503,
				wantTripNode: true,
				wantFailover: true,
			},
			{
				name:         "非HTTP业务码50001仅按server_error降级通用500不立刻熔断",
				payload:      `{"error":{"code":50001,"type":"server_error","message":"internal queue error"}}`,
				wantStatus:   500,
				wantTripNode: false,
				wantFailover: false,
			},
			{
				name:    "纯业务码1001无HTTP或已知类型不误判",
				payload: `{"error":{"code":1001,"message":"custom business notice"}}`,
				wantNil: true,
			},
			{
				name:         "通用500对照不触发节点熔断",
				payload:      `{"error":{"code":500,"type":"server_error","message":"unexpected error"}}`,
				wantStatus:   500,
				wantTripNode: false,
				wantFailover: false,
			},
			{
				name:         "引擎致命500仅触发部署隔离与切备",
				payload:      `{"error":{"code":500,"type":"server_error","message":"CUDA error: illegal memory access"}}`,
				wantStatus:   500,
				wantTripNode: false,
				wantFailover: true,
				wantTripDep:  true,
			},
			{
				name:         "普通400对照",
				payload:      `{"error":{"code":400,"type":"invalid_request_error","message":"bad param"}}`,
				wantStatus:   400,
				wantTripNode: false,
				wantFailover: false,
			},
			{
				name:         "普通422对照",
				payload:      `{"error":{"code":422,"type":"unprocessable_entity","message":"invalid field"}}`,
				wantStatus:   422,
				wantTripNode: false,
				wantFailover: false,
			},
			{
				name:         "普通429对照",
				payload:      `{"error":{"code":429,"type":"rate_limit_error","message":"too many requests"}}`,
				wantStatus:   429,
				wantTripNode: false,
				wantFailover: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				// 1. 直接测 decodeChatCompletion（非流式）与 decodeChatChunk（流式）两条解码器路径
				var obj map[string]any
				if err := decodeJSONBytesUseNumber([]byte(tc.payload), &obj); err != nil {
					t.Fatalf("测试夹具 JSON 无效: %v", err)
				}
				got := classifyEmbeddedUpstreamClientError("对话推理引擎", obj["error"])
				if tc.wantNil {
					if got != nil {
						t.Fatalf("预期返回 nil，实际 %+v", got)
					}
					return
				}
				if got == nil {
					t.Fatalf("预期得到 *UpstreamStatusError，实际 nil")
				}
				if got.StatusCode != tc.wantStatus ||
					got.ShouldTripCircuit != tc.wantTripNode ||
					got.ShouldFailover != tc.wantFailover ||
					got.ShouldTripDeployment != tc.wantTripDep {
					t.Fatalf("分类结果不符: got=(%d trip=%v failover=%v dep=%v) want=(%d trip=%v failover=%v dep=%v)",
						got.StatusCode, got.ShouldTripCircuit, got.ShouldFailover, got.ShouldTripDeployment,
						tc.wantStatus, tc.wantTripNode, tc.wantFailover, tc.wantTripDep)
				}

				// 验证 decodeChatCompletion 与 decodeChatChunk 返回完全一致的 *UpstreamStatusError
				_, compErr := decodeChatCompletion([]byte(tc.payload))
				_, chunkErr := decodeChatChunk(tc.payload)
				compUp, ok1 := compErr.(*UpstreamStatusError)
				chunkUp, ok2 := chunkErr.(*UpstreamStatusError)
				if !ok1 || !ok2 || compUp.StatusCode != tc.wantStatus || chunkUp.StatusCode != tc.wantStatus ||
					compUp.ShouldTripCircuit != tc.wantTripNode || chunkUp.ShouldTripCircuit != tc.wantTripNode {
					t.Fatalf("双 decoder 结果不一致: comp=%#v chunk=%#v", compErr, chunkErr)
				}
			})
		}
	})

	t.Run("双节点Router端到端内嵌503与504立即切备且已吐内容绝不重放", func(t *testing.T) {
		runDualNodeCase := func(t *testing.T, behavior string, stream bool, prompt string) (rec *httptest.ResponseRecorder, primaryHits, backupHits int32) {
			t.Helper()
			svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
			var pHits, bHits atomic.Int32
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				pHits.Add(1)
				switch behavior {
				case "embedded_503_unary":
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"error":{"status":503,"type":"server_error","message":"temporarily unavailable"}}`))
				case "embedded_504_pre_header_sse":
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("data: {\"error\":{\"code\":\"504\",\"type\":\"server_error\",\"message\":\"gateway timeout\"}}\n\n"))
				case "embedded_503_mid_stream":
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					fl, _ := w.(http.Flusher)
					_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"先输出一半\"}}]}\n\n"))
					if fl != nil {
						fl.Flush()
					}
					_, _ = w.Write([]byte("data: {\"error\":{\"code\":503,\"type\":\"server_error\",\"message\":\"mid-stream overloaded\"}}\n\n"))
					if fl != nil {
						fl.Flush()
					}
				}
			}))
			defer primary.Close()

			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				bHits.Add(1)
				var p map[string]any
				_ = json.Unmarshal(raw, &p)
				if isStream, _ := p["stream"].(bool); isStream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"备节点流式接管\"}}]}\n\ndata: [DONE]\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"备节点非流式接管"},"finish_reason":"stop"}]}`))
			}))
			defer backup.Close()

			// 配置确定性最低成本路由，保证主节点（1.0 CU/h）稳定排在备节点（9.0 CU/h）之前优先命中
			strategy := "lowest_cost"
			if _, err := svc.UpdateConfig(t.Context(), GatewayConfigPatchInput{RoutingStrategy: &strategy}); err != nil {
				t.Fatalf("设置测试路由策略失败: %v", err)
			}
			seedR29NodeAndDep(t, svc, "node-i112-backup", backup.URL, "org/i112-model", "openai-chat", "live", "", "2026-04-01T00:00:00Z", false)
			seedR29NodeAndDep(t, svc, "node-i112-primary", primary.URL, "org/i112-model", "openai-chat", "live", "", "2026-04-02T00:00:00Z", false)
			if _, err := svc.store.SQL.Exec(`UPDATE pool_nodes SET cu_per_hour = 1.0 WHERE id = 'node-i112-primary'`); err != nil {
				t.Fatalf("更新主节点成本失败: %v", err)
			}
			if _, err := svc.store.SQL.Exec(`UPDATE pool_nodes SET cu_per_hour = 9.0 WHERE id = 'node-i112-backup'`); err != nil {
				t.Fatalf("更新备节点成本失败: %v", err)
			}

			streamFlag := "false"
			if stream {
				streamFlag = "true"
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
				`{"model":"org/i112-model","stream":`+streamFlag+`,"messages":[{"role":"user","content":"`+prompt+`"}]}`,
			))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			rec = httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec, pHits.Load(), bHits.Load()
		}

		// 1. 非流式内嵌 503：首次请求必须立刻故障转移至备节点成功
		rec1, p1, b1 := runDualNodeCase(t, "embedded_503_unary", false, "非流切备")
		if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), "备节点非流式接管") {
			t.Fatalf("非流式内嵌 503 应立即切备成功: code=%d body=%s", rec1.Code, rec1.Body.String())
		}
		if p1 != 1 || b1 != 1 {
			t.Fatalf("非流式切备命中计数不符: primary=%d backup=%d", p1, b1)
		}

		// 2. 流式首帧前内嵌 504：首次请求必须立刻故障转移至备节点成功
		rec2, p2, b2 := runDualNodeCase(t, "embedded_504_pre_header_sse", true, "流式首帧前切备")
		if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "备节点流式接管") {
			t.Fatalf("流式首帧前内嵌 504 应立即切备成功: code=%d body=%s", rec2.Code, rec2.Body.String())
		}
		if p2 != 1 || b2 != 1 {
			t.Fatalf("流式首帧前切备命中计数不符: primary=%d backup=%d", p2, b2)
		}

		// 3. 流式已吐有效内容后遇内嵌 503：绝不重放备节点
		rec3, p3, b3 := runDualNodeCase(t, "embedded_503_mid_stream", true, "中途出错不重放")
		if !strings.Contains(rec3.Body.String(), "先输出一半") {
			t.Fatalf("流式已输出内容丢失: %s", rec3.Body.String())
		}
		if p3 != 1 || b3 != 0 {
			t.Fatalf("流式已向客户端吐出有效内容后严禁重放备节点: primary=%d backup=%d", p3, b3)
		}
	})

	t.Run("单节点内嵌503按全候选不可用返回HTTP502与直接503一致", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"error":{"message":"temporarily unavailable","status":503,"type":"server_error"}}`))
		}))
		defer up.Close()
		seedR29NodeAndDep(t, svc, "node-i112-single", up.URL, "org/i112-single", "openai-chat", "live", "", "", false)

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/i112-single","messages":[{"role":"user","content":"单节点测试"}]}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("单节点内嵌 503 应与真实 HTTP 503 一致返回网关 502，实际 code=%d body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestS97ToolsTuningRouting_Issue118_ModelCreatedMetadataStable(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)

	var upstreamHits atomic.Int32
	deadUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer deadUpstream.Close()

	const (
		tsStable = "2026-04-01T12:34:56Z"
		tsLater  = "2026-06-01T00:00:00Z"
		tsSecond = "2026-05-02T08:00:00Z"
	)
	wantStableUnix := mustParseRFC3339Unix(t, tsStable)
	wantSecondUnix := mustParseRFC3339Unix(t, tsSecond)

	seedR29NodeAndDep(t, svc, "node-i118-a", deadUpstream.URL, "fixture-org/stable-meta", "openai-chat", "live", "", tsStable, false)
	seedR29NodeAndDep(t, svc, "node-i118-b", deadUpstream.URL, "other-org/second-model", "openai-chat", "live", "", tsSecond, false)

	queryCreated := func(path string) int64 {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s 失败: code=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var obj OpenAIModelObject
		if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
			t.Fatalf("解析 %s 响应失败: %v", path, err)
		}
		return obj.Created
	}

	queryListCreatedMap := func() map[string]int64 {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/models 失败: code=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Data []OpenAIModelObject `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析 /v1/models 失败: %v", err)
		}
		m := make(map[string]int64, len(resp.Data))
		for _, item := range resp.Data {
			m[item.ID] = item.Created
		}
		return m
	}

	// 第一次全路径查询
	list1 := queryListCreatedMap()
	full1 := queryCreated("/v1/models/fixture-org/stable-meta")
	enc1 := queryCreated("/v1/models/fixture-org%2Fstable-meta")
	short1 := queryCreated("/v1/models/stable-meta")
	second1 := queryCreated("/v1/models/other-org/second-model")

	if list1["fixture-org/stable-meta"] != wantStableUnix || full1 != wantStableUnix || enc1 != wantStableUnix || short1 != wantStableUnix {
		t.Fatalf("首次查询 created 与部署落库时间不符: list=%d full=%d enc=%d short=%d want=%d",
			list1["fixture-org/stable-meta"], full1, enc1, short1, wantStableUnix)
	}
	if list1["other-org/second-model"] != wantSecondUnix || second1 != wantSecondUnix {
		t.Fatalf("第二模型 created 应反映各自真实落库时间: list=%d single=%d want=%d",
			list1["other-org/second-model"], second1, wantSecondUnix)
	}

	// 跨越整秒边界后再次查询，确认 created 完全静止不变
	time.Sleep(1100 * time.Millisecond)

	list2 := queryListCreatedMap()
	full2 := queryCreated("/v1/models/fixture-org/stable-meta")
	enc2 := queryCreated("/v1/models/fixture-org%2Fstable-meta")
	short2 := queryCreated("/v1/models/stable-meta")
	if list2["fixture-org/stable-meta"] != wantStableUnix || full2 != wantStableUnix || enc2 != wantStableUnix || short2 != wantStableUnix {
		t.Fatalf("跨秒复查 created 发生漂移: list=%d full=%d enc=%d short=%d want=%d",
			list2["fixture-org/stable-meta"], full2, enc2, short2, wantStableUnix)
	}

	// 扩容新增一个同模型较晚副本，去重后的 created 仍应稳定保留最早有效部署落库时间
	seedR29NodeAndDep(t, svc, "node-i118-a2", deadUpstream.URL, "fixture-org/stable-meta", "openai-chat", "live", "", tsLater, false)
	if afterScale := queryCreated("/v1/models/fixture-org/stable-meta"); afterScale != wantStableUnix {
		t.Fatalf("多副本扩容后 created 应稳定取最早有效部署时间 %d，实际 %d", wantStableUnix, afterScale)
	}

	// 不存在模型仍返回 404
	req404 := httptest.NewRequest(http.MethodGet, "/v1/models/missing-org/not-found", nil)
	req404.Header.Set("Authorization", "Bearer "+apiKey)
	rec404 := httptest.NewRecorder()
	router.ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("不存在的模型应返回 404，实际 %d", rec404.Code)
	}

	// 模型发现全程不应访问上游推理服务
	if upstreamHits.Load() != 0 {
		t.Fatalf("模型查询不应发起上游推理请求，实际命中 %d 次", upstreamHits.Load())
	}

	// 验证 buildAvailableModelsFromTargets 在乱序、缺失或不可解析时间下的确定性与 0 值兜底
	t.Run("多副本乱序去重与空时间稳定兜底为0", func(t *testing.T) {
		m1 := buildAvailableModelsFromTargets([]RouteTarget{
			{ModelName: "org/m", Modality: "chat", NodeID: "n2", CreatedAtUnix: 1780000000},
			{ModelName: "org/m", Modality: "chat", NodeID: "n1", CreatedAtUnix: 1770000000},
			{ModelName: "org/m", Modality: "chat", NodeID: "n3", CreatedAtUnix: 0},
		})
		m2 := buildAvailableModelsFromTargets([]RouteTarget{
			{ModelName: "org/m", Modality: "chat", NodeID: "n3", CreatedAtUnix: 0},
			{ModelName: "org/m", Modality: "chat", NodeID: "n1", CreatedAtUnix: 1770000000},
			{ModelName: "org/m", Modality: "chat", NodeID: "n2", CreatedAtUnix: 1780000000},
		})
		if len(m1) != 1 || len(m2) != 1 || m1[0].Created != 1770000000 || m2[0].Created != 1770000000 {
			t.Fatalf("多副本乱序去重 created 不一致: m1=%+v m2=%+v", m1, m2)
		}

		unknown := buildAvailableModelsFromTargets([]RouteTarget{
			{ModelName: "org/unknown-ts", Modality: "chat", NodeID: "n4", CreatedAtUnix: parseDeploymentCreatedUnix("")},
			{ModelName: "org/bad-ts", Modality: "chat", NodeID: "n5", CreatedAtUnix: parseDeploymentCreatedUnix("not-a-timestamp")},
		})
		if len(unknown) != 2 || unknown[0].Created != 0 || unknown[1].Created != 0 {
			t.Fatalf("缺少有效时间时必须稳定回退为 0，绝不使用当前请求时间: %+v", unknown)
		}
	})
}

func mustParseRFC3339Unix(t *testing.T, raw string) int64 {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatalf("解析固定测试时间 %q 失败: %v", raw, err)
	}
	return ts.UTC().Unix()
}
