// 统一网关协议层波次 2A（18 项：9 P1 + 9 P2）红变绿行为回归测试。
package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestF45P1AnthropicDisableParallelCleanupZeroParamAnd16KiB 验证 #1639-1：
// 1）禁用并行开块后立即清理其余未开块槽位，不阻断后续正文流式输出；
// 2）零参队首收齐参数后切到次槽立即闭合，防止次级大参数撑爆 8MiB 触发 502；
// 3）零参工具超过 16KiB 缓冲时不再被 !isZeroParamTool 锁死，能够实时推进避免 502。
func TestF45P1AnthropicDisableParallelCleanupZeroParamAnd16KiB(t *testing.T) {
	t.Run("禁用并行延迟开块清理残留次槽不阻塞超1MiB正文", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			// 首工具先发空参头帧（未开块），次工具交错带未闭合参数滞留队列；
			// 随后首工具补齐参数开块完成，再续发总计超 1.1MiB 的正文分片。
			frames := []string{
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"t1","function":{"name":"read","arguments":""}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"t2","function":{"name":"read","arguments":"{\"n\":"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"n\":1}"}}]}}]}`,
			}
			for _, f := range frames {
				fmt.Fprintf(w, "data: %s\n\n", f)
			}
			bigPiece := strings.Repeat("甲", 32*1024) // 约 96 KiB
			for range 13 {
				chunk, _ := json.Marshal(map[string]any{
					"choices": []any{map[string]any{"delta": map[string]any{"content": bigPiece}}},
				})
				fmt.Fprintf(w, "data: %s\n\n", chunk)
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-f45-dp1", upstream.URL, "org/dp-model", "openai-chat", "live", "", "", false)

		body := `{"model":"org/dp-model","stream":true,"messages":[{"role":"user","content":"测试"}],"tools":[{"name":"read","input_schema":{"type":"object","properties":{"n":{"type":"integer"}}}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		res := parseAndVerifyAnthropicSSE(t, rec.Body.String())
		toolCount := 0
		textLen := 0
		for _, blk := range res.blocks {
			if blk.kind == "tool_use" {
				toolCount++
				if blk.id != "t1" || blk.jsonArgs.String() != `{"n":1}` {
					t.Fatalf("首工具块异常: id=%s args=%s", blk.id, blk.jsonArgs.String())
				}
			}
			if blk.kind == "text" {
				textLen += blk.text.Len()
			}
		}
		if toolCount != 1 || textLen <= 1<<20 {
			t.Fatalf("禁用并行延迟开块后应仅产出 1 个工具并流式输出全部正文，实际 toolCount=%d textLen=%d", toolCount, textLen)
		}
	})

	t.Run("零参队首收齐后切到超大次槽立即闭合不触发502", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			// 队首为严格零参工具且已收齐完整 {}，随后并发涌入超 8.5MiB 次级工具参数。
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tz\",\"function\":{\"name\":\"get_time\",\"arguments\":\"{}\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"tb\",\"function\":{\"name\":\"write_file\",\"arguments\":\"{\\\"body\\\":\\\"\"}}]}}]}\n\n")
			pad := strings.Repeat("x", 512*1024)
			for range 18 {
				chunk, _ := json.Marshal(map[string]any{
					"choices": []any{map[string]any{"delta": map[string]any{
						"tool_calls": []any{map[string]any{"index": 1, "function": map[string]any{"arguments": pad}}},
					}}},
				})
				fmt.Fprintf(w, "data: %s\n\n", chunk)
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":1,\"function\":{\"arguments\":\"\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-f45-dp2", upstream.URL, "org/dp-zero", "openai-chat", "live", "", "", false)

		body := `{"model":"org/dp-zero","stream":true,"messages":[{"role":"user","content":"测试"}],"tools":[{"name":"get_time","input_schema":{"type":"object","properties":{},"additionalProperties":false}},{"name":"write_file","input_schema":{"type":"object","properties":{"body":{"type":"string"}}}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		res := parseAndVerifyAnthropicSSE(t, rec.Body.String())
		if len(res.blocks) != 1 || res.blocks[0].kind != "tool_use" || res.blocks[0].name != "get_time" || res.blocks[0].jsonArgs.String() != "{}" {
			t.Fatalf("应仅输出已闭合的零参首工具并丢弃超大次槽，实际 blocks=%+v", res.blocks)
		}
	})

	t.Run("零参动态对象工具超16KiB后正常开块直推不被锁死到8MiB502", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"td\",\"function\":{\"name\":\"dynamic_obj\",\"arguments\":\"{\\\"blob\\\":\\\"\"}}]}}]}\n\n")
			pad := strings.Repeat("a", 512*1024)
			for range 17 {
				chunk, _ := json.Marshal(map[string]any{
					"choices": []any{map[string]any{"delta": map[string]any{
						"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": pad}}},
					}}},
				})
				fmt.Fprintf(w, "data: %s\n\n", chunk)
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-f45-16k", upstream.URL, "org/dp-16k", "openai-chat", "live", "", "", false)

		body := `{"model":"org/dp-16k","stream":true,"messages":[{"role":"user","content":"测试"}],"tools":[{"name":"dynamic_obj","input_schema":{"type":"object","properties":{}}}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		res := parseAndVerifyAnthropicSSE(t, rec.Body.String())
		if len(res.blocks) != 1 || res.blocks[0].kind != "tool_use" || res.blocks[0].name != "dynamic_obj" || res.blocks[0].jsonArgs.Len() <= 8<<20 {
			t.Fatalf("超 16KiB 动态对象工具应实时直推不触发 8MiB 502，实际 blocks=%d len=%d", len(res.blocks), func() int {
				if len(res.blocks) == 0 {
					return 0
				}
				return res.blocks[0].jsonArgs.Len()
			}())
		}
	})
}

// TestF45P1AnthropicStreamReusedIndexSameNameSplit 验证 #1639-2：
// 无编号复用 index:0 连续调用同名工具时拆分新槽位，防止拼接出非法双对象参数或击穿禁用并行。
func TestF45P1AnthropicStreamReusedIndexSameNameSplit(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read","arguments":"{\"n\":1}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read","arguments":"{\"n\":2}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read","arguments":""}}]},"finish_reason":"tool_calls"}]}`,
			"[DONE]",
		} {
			fmt.Fprintf(w, "data: %s\n\n", f)
		}
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-f45-same", upstream.URL, "org/same-idx", "openai-chat", "live", "", "", false)

	for _, disable := range []bool{false, true} {
		t.Run(fmt.Sprintf("disableParallel=%t", disable), func(t *testing.T) {
			body := fmt.Sprintf(`{"model":"org/same-idx","stream":true,"messages":[{"role":"user","content":"测试"}],"tools":[{"name":"read","input_schema":{"type":"object","properties":{"n":{"type":"integer"}}}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":%t}}`, disable)
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			res := parseAndVerifyAnthropicSSE(t, rec.Body.String())
			if disable {
				if len(res.blocks) != 1 || res.blocks[0].jsonArgs.String() != `{"n":1}` {
					t.Fatalf("禁用并行时应拦截同名续调且不拼接参数，实际 blocks=%+v", res.blocks)
				}
			} else {
				if len(res.blocks) != 2 || res.blocks[0].jsonArgs.String() != `{"n":1}` || res.blocks[1].jsonArgs.String() != `{"n":2}` {
					t.Fatalf("允许并行时同名复用索引应拆成 2 个合法块（空参尾帧不误拆），实际 blocks=%+v", res.blocks)
				}
			}
		})
	}
}

// TestF45P1AnthropicStreamLengthMultiToolTruncatedKeepMaxTokens 验证 #1639-3：
// 流式多工具场景下只要存在任意因 length 截断的残缺工具块，stop_reason 必须保持 max_tokens。
func TestF45P1AnthropicStreamLengthMultiToolTruncatedKeepMaxTokens(t *testing.T) {
	cases := []struct {
		name   string
		frames []string
	}{
		{
			name: "首工具完整次工具开块残缺",
			frames: []string{
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read","arguments":"{\"path\":\"a.go\"}"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":"read","arguments":"{\"path\":\"b.go"}}]},"finish_reason":"length"}]}`,
			},
		},
		{
			name: "交错到达首工具开块残缺次工具队列完整",
			frames: []string{
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read","arguments":"{\"path\":\"a.go"}}]}}]}`,
				`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":"read","arguments":"{\"path\":\"b.go\"}"}}]},"finish_reason":"length"}]}`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				for _, f := range tc.frames {
					fmt.Fprintf(w, "data: %s\n\n", f)
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer upstream.Close()
			seedR29NodeAndDep(t, svc, "node-f45-len", upstream.URL, "org/len-multi", "openai-chat", "live", "", "", false)

			body := `{"model":"org/len-multi","stream":true,"messages":[{"role":"user","content":"测试"}],"tools":[{"name":"read","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			res := parseAndVerifyAnthropicSSE(t, rec.Body.String())
			if res.stopReason != "max_tokens" {
				t.Fatalf("含残缺截断工具块时必须返回 max_tokens，实际 %s", res.stopReason)
			}
		})
	}
}

// TestF45P1AnthropicStreamWhitespaceOnlyNoPrematureStart 验证 #1639-4：
// 纯空白参数分片不得触发延迟开块：正常结束须补 "{}"，length 截断须静默丢弃不开空壳块。
func TestF45P1AnthropicStreamWhitespaceOnlyNoPrematureStart(t *testing.T) {
	t.Run("纯空白分片正常结束补齐合法空对象", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"cw1\",\"function\":{\"name\":\"read\",\"arguments\":\"  \\n \"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-f45-ws1", upstream.URL, "org/ws-stop", "openai-chat", "live", "", "", false)

		body := `{"model":"org/ws-stop","stream":true,"messages":[{"role":"user","content":"测试"}],"tools":[{"name":"read","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		res := parseAndVerifyAnthropicSSE(t, rec.Body.String())
		if len(res.blocks) != 1 || res.blocks[0].jsonArgs.String() != "{}" || res.stopReason != "tool_use" {
			t.Fatalf("纯空白正常结束应补齐 {} 且 stop_reason=tool_use，实际 blocks=%+v stop=%s", res.blocks, res.stopReason)
		}
	})

	t.Run("纯空白分片遇length截断不开空壳工具块", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"cw2\",\"function\":{\"name\":\"read\",\"arguments\":\"   \"}}]},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-f45-ws2", upstream.URL, "org/ws-len", "openai-chat", "live", "", "", false)

		body := `{"model":"org/ws-len","stream":true,"messages":[{"role":"user","content":"测试"}],"tools":[{"name":"read","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		res := parseAndVerifyAnthropicSSE(t, rec.Body.String())
		if len(res.blocks) != 0 || res.stopReason != "max_tokens" {
			t.Fatalf("纯空白遇 length 截断不得开空壳工具块，实际 blocks=%d stop=%s", len(res.blocks), res.stopReason)
		}
	})
}

// TestF45P2AnthropicUnaryLengthTruncationProtection 验证 #1639-5：
// 非流式 finish_reason="length" 下残缺参数绝不伪造为 {}，不覆写 max_tokens 为 tool_use，禁用并行不抢名额。
func TestF45P2AnthropicUnaryLengthTruncationProtection(t *testing.T) {
	t.Run("唯一残缺工具不伪造空对象且保持max_tokens", func(t *testing.T) {
		resp := map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "length",
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []any{
						map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "write", "arguments": `{"path":"main.go","content":"half`}},
					},
				},
			}},
		}
		_, _, tools, stopReason := extractOpenAIAssistantPartsWithMeta(resp, anthropicTranslationResult{})
		if len(tools) != 0 || stopReason != "max_tokens" {
			t.Fatalf("非流式 length 截断残缺工具不应伪造 {} 或标 tool_use：tools=%+v stop=%s", tools, stopReason)
		}
	})

	t.Run("禁用并行下首位残缺不抢占唯一名额且保留max_tokens", func(t *testing.T) {
		resp := map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "length",
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []any{
						map[string]any{"id": "c_bad", "type": "function", "function": map[string]any{"name": "read", "arguments": "{broken"}},
						map[string]any{"id": "c_ok", "type": "function", "function": map[string]any{"name": "read", "arguments": `{"n":1}`}},
					},
				},
			}},
		}
		_, _, tools, stopReason := extractOpenAIAssistantPartsWithMeta(resp, anthropicTranslationResult{disableParallel: true})
		if len(tools) != 1 || tools[0]["id"] != "c_ok" || stopReason != "max_tokens" {
			t.Fatalf("禁用并行下残缺首工具不应伪造 {} 抢占名额，且应保持 max_tokens：tools=%+v stop=%s", tools, stopReason)
		}
	})
}

// TestF45P2AnthropicNoToolsDisableParallelMeta 验证 #1639-6：
// 无有效本地工具但显式禁并行时，不向上游发 parallel_tool_calls，但响应侧 res.disableParallel 必须为真。
func TestF45P2AnthropicNoToolsDisableParallelMeta(t *testing.T) {
	res, err := translateAnthropicRequest(map[string]any{
		"model":       "org/m",
		"tools":       []any{map[string]any{"type": "web_search_20250305", "name": "web_search"}},
		"tool_choice": map[string]any{"type": "auto", "disable_parallel_tool_use": true},
		"messages":    []any{map[string]any{"role": "user", "content": "hi"}},
	}, false, false)
	if err != nil {
		t.Fatalf("转译失败: %v", err)
	}
	if _, sent := res.payload["parallel_tool_calls"]; sent {
		t.Fatalf("无有效工具时不应下发 parallel_tool_calls: %+v", res.payload)
	}
	if !res.disableParallel {
		t.Fatalf("无有效工具但显式禁并行时，res.disableParallel 必须为真")
	}
}

// TestF45P2AnthropicForbidAllToolsEmptyHeaderAndTotalUsageRefresh 验证 #1639-7：
// 1）forbidAllTools=true 时入口即丢弃空参工具头帧，不阻塞后续超 1MiB 正文；
// 2）流式多帧仅报 prompt_tokens + total_tokens 时，output_tokens 随后续尾帧更新。
func TestF45P2AnthropicForbidAllToolsEmptyHeaderAndTotalUsageRefresh(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		// 违规先发空参工具头帧，再发大段正文，最后连发两帧仅含 prompt_tokens + total_tokens 的用量帧。
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"bad\",\"function\":{\"name\":\"read\",\"arguments\":\"\"}}]}}]}\n\n")
		bigPiece := strings.Repeat("乙", 32*1024)
		for range 13 {
			chunk, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{"content": bigPiece}}},
			})
			fmt.Fprintf(w, "data: %s\n\n", chunk)
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"total_tokens\":15}}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"total_tokens\":42}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-f45-forbid", upstream.URL, "org/forbid-m", "openai-chat", "live", "", "", false)

	body := `{
		"model":"org/forbid-m","stream":true,
		"tools":[{"name":"read","input_schema":{"type":"object","properties":{"p":{"type":"string"}}}}],
		"tool_choice":{"type":"none"},
		"messages":[
			{"role":"user","content":"读文件"},
			{"role":"assistant","content":[{"type":"tool_use","id":"h1","name":"read","input":{"p":"a"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"h1","content":"ok"}]}
		]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("x-api-key", apiKey)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	res := parseAndVerifyAnthropicSSE(t, rec.Body.String())
	if len(res.blocks) != 1 || res.blocks[0].kind != "text" || res.blocks[0].text.Len() <= 1<<20 || res.stopReason != "end_turn" {
		t.Fatalf("forbidAllTools 下应直接丢弃空参工具头帧并真流式输出正文，实际 blocks=%d stop=%s", len(res.blocks), res.stopReason)
	}
	if res.inTokens != 10 || res.outTokens != 32 {
		t.Fatalf("流式纯总用量未随尾帧刷新：in=%d out=%d，期望 10/32", res.inTokens, res.outTokens)
	}
}

// TestF45P1OpenAIStreamReusedIndexSameNameAndEmptyOldSlot 验证 #1641-1：
// 1）无 id 复用 index:0 连续调用同名函数两次，拆成两个独立合法槽位；
// 2）无 id 复用 index:0 在零参/未吐参旧槽后换新函数，拆成两个独立槽位且不丢新函数。
func TestF45P1OpenAIStreamReusedIndexSameNameAndEmptyOldSlot(t *testing.T) {
	runNorm := func(frames []map[string]any) map[int]struct{ id, name, args string } {
		policy := chatToolPolicy{
			hasTools:       true,
			allowedNames:   map[string]struct{}{"now": {}, "a": {}},
			zeroParamTools: map[string]struct{}{"now": {}},
			toolSchemas: map[string]map[string]any{
				"now": {"type": "object", "properties": map[string]any{}, "additionalProperties": false},
				"a":   {"type": "object", "properties": map[string]any{"x": map[string]any{"type": "integer"}}},
			},
		}
		norm := newOpenAIStreamToolNormalizer(policy)
		var out []map[string]any
		for _, f := range frames {
			pre, _, sup := norm.processChunk(f)
			out = append(out, pre...)
			if !sup {
				out = append(out, f)
			}
		}
		out = append(out, norm.flushBeforeDone()...)
		calls := make(map[int]struct{ id, name, args string })
		for _, ch := range out {
			choices, _ := ch["choices"].([]any)
			for _, item := range choices {
				delta, _ := item.(map[string]any)["delta"].(map[string]any)
				tcs, _ := delta["tool_calls"].([]any)
				for _, tcItem := range tcs {
					tc := tcItem.(map[string]any)
					idx, _ := toIntIndex(tc["index"])
					cur := calls[idx]
					cur.id += asString(tc["id"])
					if fn, ok := tc["function"].(map[string]any); ok {
						cur.name += asString(fn["name"])
						cur.args += asString(fn["arguments"])
					}
					calls[idx] = cur
				}
			}
		}
		return calls
	}

	t.Run("路径甲_同名连续复用索引自动拆槽", func(t *testing.T) {
		calls := runNorm([]map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"name": "a", "arguments": `{"x":1}`}}}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"name": "a", "arguments": `{"x":2}`}}}}, "finish_reason": "tool_calls"}}},
		})
		if len(calls) != 2 || calls[0].name != "a" || calls[0].args != `{"x":1}` || calls[1].name != "a" || calls[1].args != `{"x":2}` || calls[0].id == calls[1].id {
			t.Fatalf("同名连续复用索引应拆成 2 个独立合法槽位，实际 %+v", calls)
		}
	})

	t.Run("路径乙_零参未吐参旧槽后换新函数自动拆槽", func(t *testing.T) {
		calls := runNorm([]map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"name": "now"}}}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"name": "a", "arguments": `{"x":9}`}}}}, "finish_reason": "tool_calls"}}},
		})
		if len(calls) != 2 || calls[0].name != "now" || calls[0].args != `{}` || calls[1].name != "a" || calls[1].args != `{"x":9}` {
			t.Fatalf("未吐参旧槽后换新函数应拆成 2 个独立槽位，实际 %+v", calls)
		}
	})
}

// TestF45P1OpenAISchemaRefBudgetAndAuthBeforeNormalize 验证 #1641-2：
// 1）无环多叉 $defs 展开受总展开次数与节点预算上限约束，防指数级内存爆炸；
// 2）模型权限校验前置到高开销 prepareChatRequestPayload 之前，未授权模型立即 403。
func TestF45P1OpenAISchemaRefBudgetAndAuthBeforeNormalize(t *testing.T) {
	t.Run("多叉无环局部引用受预算上限保护且保留defs", func(t *testing.T) {
		defs := make(map[string]any)
		// 构造 10 层三叉无环 DAG（无上限时展开 3^10 = 59049 份子树且删除 $defs）。
		for i := 0; i < 10; i++ {
			nextRef := fmt.Sprintf("#/$defs/L%d", i+1)
			defs[fmt.Sprintf("L%d", i)] = map[string]any{
				"type": "object",
				"properties": map[string]any{
					"a": map[string]any{"$ref": nextRef},
					"b": map[string]any{"$ref": nextRef},
					"c": map[string]any{"$ref": nextRef},
				},
			}
		}
		defs["L10"] = map[string]any{"type": "string"}
		root := map[string]any{
			"type":       "object",
			"$defs":      defs,
			"properties": map[string]any{"root": map[string]any{"$ref": "#/$defs/L0"}},
		}

		start := time.Now()
		got := inlineLocalSchemaRefs(root)
		elapsed := time.Since(start)
		if elapsed > 2*time.Second {
			t.Fatalf("inlineLocalSchemaRefs 耗时过长（%v），疑似未启用展开预算保护", elapsed)
		}
		if _, hasDefs := got["$defs"]; !hasDefs {
			t.Fatalf("触发预算上限停止展开时必须保留顶层 $defs 防指针失效")
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("结果无法序列化: %v", err)
		}
		if len(raw) > 2*1024*1024 {
			t.Fatalf("展开后体积异常膨胀：%d 字节", len(raw))
		}
	})

	t.Run("未授权模型在工具归一化前即返回403", func(t *testing.T) {
		svc, _, router, _, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
		created, err := svc.CreateKey(context.Background(), GatewayKeyCreateInput{
			Name:          "单模型受限密钥",
			Scopes:        []string{"chat"},
			AllowedModels: []string{"allowed/model"},
		})
		if err != nil {
			t.Fatalf("创建受限密钥失败: %v", err)
		}
		// 故意传非法 tools 载荷配未授权模型：模型权限校验前置后应直接返回 403，而非先跑 prepareChatRequestPayload 返回 400。
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"forbidden/model","messages":[{"role":"user","content":"hi"}],"tools":"not-an-array"}`))
		req.Header.Set("Authorization", "Bearer "+created.RawKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("未授权模型应在工具归一化前直接返回 403，实际 %d body=%s", rec.Code, rec.Body.String())
		}
	})
}

// TestF45P1OpenAIToolChoiceNoneBlocksResponseTools 验证 #1641-3：
// tool_choice="none"（含 tools:[] 与含工具历史两种形态）在非流式与流式响应侧强制拦截上游违规工具调用。
func TestF45P1OpenAIToolChoiceNoneBlocksResponseTools(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if stream, _ := in["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"纯文本回答\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"bad1\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"{}\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"u-none","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"纯文本回答","tool_calls":[{"id":"bad1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]}}]}`)
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-f45-none", upstream.URL, "org/none-model", "openai-chat", "live", "", "", false)

	payloads := []struct {
		name string
		body string
	}{
		{
			name: "含工具历史",
			body: `{"model":"org/none-model","stream":%t,"tools":[{"type":"function","function":{"name":"get_weather"}}],"tool_choice":"none","messages":[{"role":"user","content":"查天气"},{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"晴"}]}`,
		},
		{
			name: "空tools数组配none",
			body: `{"model":"org/none-model","stream":%t,"tools":[],"tool_choice":"none","messages":[{"role":"user","content":"总结"}]}`,
		},
		{
			name: "旧版function_call为none",
			body: `{"model":"org/none-model","stream":%t,"functions":[{"name":"get_weather","parameters":{"type":"object"}}],"function_call":"none","messages":[{"role":"user","content":"查天气"},{"role":"assistant","function_call":{"name":"get_weather","arguments":"{}"}},{"role":"function","name":"get_weather","content":"晴"}]}`,
		},
	}
	for _, tc := range payloads {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(fmt.Sprintf(tc.body, stream)))
				req.Header.Set("Authorization", "Bearer "+apiKey)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("状态码异常 %d: %s", rec.Code, rec.Body.String())
				}
				raw := rec.Body.String()
				if strings.Contains(raw, `"tool_calls"`) || strings.Contains(raw, `"function_call"`) {
					t.Fatalf("tool_choice=none 响应侧未拦截上游违规工具调用: %s", raw)
				}
				if !strings.Contains(raw, `"finish_reason":"stop"`) {
					t.Fatalf("拦截工具后 finish_reason 应归一为 stop: %s", raw)
				}
			})
		}
	}
}

// TestF45P1OpenAIStreamZeroParamOverflowPreservesDynamicArgs 验证 #1641-4：
// 1）未声明 additionalProperties:false 的动态对象工具流式超 4KiB 时刷出缓存并直通透传，不销毁为 {}；
// 2）显式声明 additionalProperties:false 的严格零参工具超 4KiB 仍清洗为 {}；
// 3）带代码围栏的零参垃圾参数先规范化再清洗为 {}。
func TestF45P1OpenAIStreamZeroParamOverflowPreservesDynamicArgs(t *testing.T) {
	policy := chatToolPolicy{
		hasTools:       true,
		allowedNames:   map[string]struct{}{"dyn_tool": {}, "strict_zero": {}},
		zeroParamTools: map[string]struct{}{"dyn_tool": {}, "strict_zero": {}},
		toolSchemas: map[string]map[string]any{
			"dyn_tool":    {"type": "object", "properties": map[string]any{}},
			"strict_zero": {"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		},
	}
	collectArgs := func(toolName string, chunks []string) string {
		norm := newOpenAIStreamToolNormalizer(policy)
		var out []map[string]any
		for i, c := range chunks {
			fn := map[string]any{"arguments": c}
			tc := map[string]any{"index": 0, "function": fn}
			if i == 0 {
				tc["id"] = "call_zp"
				fn["name"] = toolName
			}
			frame := map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{tc}}}}}
			pre, _, sup := norm.processChunk(frame)
			out = append(out, pre...)
			if !sup {
				out = append(out, frame)
			}
		}
		end := map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}}
		pre, _, sup := norm.processChunk(end)
		out = append(out, pre...)
		if !sup {
			out = append(out, end)
		}
		var sb strings.Builder
		for _, ch := range out {
			for _, item := range ch["choices"].([]any) {
				delta, _ := item.(map[string]any)["delta"].(map[string]any)
				for _, tcItem := range func() []any { v, _ := delta["tool_calls"].([]any); return v }() {
					fn, _ := tcItem.(map[string]any)["function"].(map[string]any)
					sb.WriteString(asString(fn["arguments"]))
				}
			}
		}
		return sb.String()
	}

	bigVal := strings.Repeat("k", 5000)
	gotDyn := collectArgs("dyn_tool", []string{`{"payload":"`, bigVal, `"}`})
	wantDyn := `{"payload":"` + bigVal + `"}`
	if gotDyn != wantDyn {
		t.Fatalf("自由动态对象工具超 4KiB 不得销毁合法参数：len(got)=%d len(want)=%d", len(gotDyn), len(wantDyn))
	}

	gotStrict := collectArgs("strict_zero", []string{`{"junk":"`, bigVal, `"}`})
	if gotStrict != "{}" {
		t.Fatalf("严格 additionalProperties=false 工具超 4KiB 应清洗为 {}，实际 %q", gotStrict)
	}

	gotFenced := collectArgs("dyn_tool", []string{"```json\n{\"dyn_tool\":\"garbage\"}\n```"})
	if gotFenced != "{}" {
		t.Fatalf("带代码围栏的同名垃圾键应先规范化再清洗为 {}，实际 %q", gotFenced)
	}
}

// TestF45P1InlineMediaOnlyPathContextAndNonImageSourceURL 验证 #1641-5 与 #1657-7：
// 1）顶层伪造 type:tool_use 不得绕过 /v1/embeddings 等顶层 input 校验；
// 2）非根层级伪造 metadata/tools 不得绕过外链校验；
// 3）messages 内容块中合法 tool_use（含空白大小写）的 input 正常放行；
// 4）#1657-7 非图像块 source.url 存在非内联外链时强制拦截。
func TestF45P1InlineMediaOnlyPathContextAndNonImageSourceURL(t *testing.T) {
	denyPayloads := []struct {
		name string
		raw  string
	}{
		{
			name: "顶层伪造tool_use绕过embeddings顶层input",
			raw:  `{"model":"emb","type":"tool_use","input":[{"type":"image_url","image_url":{"url":"https://evil.example.test/ssrf.png"}}]}`,
		},
		{
			name: "消息内容内伪造metadata跳过外链校验",
			raw:  `{"model":"m","messages":[{"role":"user","content":[{"type":"text","metadata":{"image_url":"https://evil.example.test/x.png"}}]}]}`,
		},
		{
			name: "tool_result内部伪造tool_use跳过input校验",
			raw:  `{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","content":[{"type":"tool_use","input":{"image_url":"https://evil.example.test/y.png"}}]}]}]}`,
		},
		{
			name: "非图像document块携带非内联source.url(#1657-7)",
			raw:  `{"model":"m","messages":[{"role":"user","content":[{"type":"document","source":{"type":"external","url":"https://evil.example.test/secret.pdf"}}]}]}`,
		},
		{
			name: "非图像audio块无source.type仅带外链source.url(#1657-7)",
			raw:  `{"model":"m","messages":[{"role":"user","content":[{"type":"audio","source":{"url":"http://169.254.169.254/latest/meta-data/"}}]}]}`,
		},
	}
	for _, tc := range denyPayloads {
		t.Run("拦截_"+tc.name, func(t *testing.T) {
			var obj map[string]any
			if err := json.Unmarshal([]byte(tc.raw), &obj); err != nil {
				t.Fatal(err)
			}
			if inlineMediaOnly(obj) {
				t.Fatalf("应拦截非法载荷「%s」，却放行了", tc.name)
			}
		})
	}

	allowPayloads := []struct {
		name string
		raw  string
	}{
		{
			name: "合法messages内容块中tool_use的input含外链",
			raw:  `{"model":"m","messages":[{"role":"assistant","content":[{"type":" Tool_Use ","id":"t1","name":"fetch","input":{"image_url":"https://cdn.example.test/pic.png"}}]}]}`,
		},
		{
			name: "非图像document块使用base64无外链url",
			raw:  `{"model":"m","messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0x"}}]}]}`,
		},
		{
			name: "非图像document块使用data内联source.url",
			raw:  `{"model":"m","messages":[{"role":"user","content":[{"type":"document","source":{"type":"custom","url":"data:application/pdf;base64,JVBERi0x"}}]}]}`,
		},
	}
	for _, tc := range allowPayloads {
		t.Run("放行_"+tc.name, func(t *testing.T) {
			var obj map[string]any
			if err := json.Unmarshal([]byte(tc.raw), &obj); err != nil {
				t.Fatal(err)
			}
			if !inlineMediaOnly(obj) {
				t.Fatalf("合法载荷「%s」被误拦截", tc.name)
			}
		})
	}

	// 端到端核验：/v1/embeddings 顶层伪造 type:tool_use 企图绕过 input 外链校验必须返回 400。
	t.Run("端到端_embeddings顶层伪造tool_use必须返回400", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeSimulation)
		seedR29NodeAndDep(t, svc, "node-f45-emb", "http://example.test", "org/emb-model", "openai-chat", "simulation", "", "", false)
		req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"org/emb-model","type":"tool_use","input":[{"type":"image_url","image_url":{"url":"https://evil.example.test/ssrf.png"}}]}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("/v1/embeddings 顶层伪造 tool_use 绕过外链必须返 400，实际 %d body=%s", rec.Code, rec.Body.String())
		}
	})
}

// TestF45P2OpenAIStreamDeferredNameOrderOnFinishChunk 验证 #1641-6：
// 已开槽但延迟至终结帧补函数名时，先发原函数名增量帧，再发补参帧 "{}"，最后发结束原因。
func TestF45P2OpenAIStreamDeferredNameOrderOnFinishChunk(t *testing.T) {
	norm := newOpenAIStreamToolNormalizer(chatToolPolicy{})
	var seq []map[string]any
	f1 := map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "c_late", "function": map[string]any{"arguments": ""}}}}}}}
	pre1, _, sup1 := norm.processChunk(f1)
	seq = append(seq, pre1...)
	if !sup1 {
		seq = append(seq, f1)
	}
	f2 := map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"name": "ping"}}}}, "finish_reason": "tool_calls"}}}
	pre2, _, sup2 := norm.processChunk(f2)
	seq = append(seq, pre2...)
	if !sup2 {
		seq = append(seq, f2)
	}

	namePos, argPos, finPos := -1, -1, -1
	for i, ch := range seq {
		c0 := ch["choices"].([]any)[0].(map[string]any)
		if asString(c0["finish_reason"]) == "tool_calls" {
			finPos = i
		}
		if d, ok := c0["delta"].(map[string]any); ok {
			if tcs, ok := d["tool_calls"].([]any); ok {
				for _, item := range tcs {
					fn, _ := item.(map[string]any)["function"].(map[string]any)
					if asString(fn["name"]) == "ping" && namePos < 0 {
						namePos = i
					}
					if asString(fn["arguments"]) == "{}" && argPos < 0 {
						argPos = i
					}
				}
			}
		}
	}
	if namePos < 0 || argPos < 0 || finPos < 0 || !(namePos < argPos && argPos < finPos) {
		t.Fatalf("终结帧延迟补函数名顺序错误：namePos=%d argPos=%d finPos=%d seq=%+v", namePos, argPos, finPos, seq)
	}
}

// TestF45P2OpenAIHistoryNonObjectArgsNullFieldsAndDuplicateIDs 验证 #1641-7：
// 1）非对象合法 JSON 历史参数按 {"_raw":...} 封装；
// 2）助手历史显式 null 的 tool_calls 与共存 function_call 被彻底清理；
// 3）单条助手消息重复 tool_call.id 顺序对齐两条回执，不降级孤儿、不伪造取消回执。
func TestF45P2OpenAIHistoryNonObjectArgsNullFieldsAndDuplicateIDs(t *testing.T) {
	for _, nonObj := range []string{"[1,2,3]", "123", `"plain_str"`} {
		got := normalizeHistoryToolArguments(nonObj)
		var parsed map[string]any
		if err := json.Unmarshal([]byte(got), &parsed); err != nil || parsed["_raw"] != nonObj {
			t.Fatalf("非对象历史参数 %s 应封装为 _raw 对象，实际 %s", nonObj, got)
		}
	}

	rawMsgs := []any{
		map[string]any{"role": "assistant", "content": "普通回复", "tool_calls": nil, "function_call": nil},
		map[string]any{
			"role":          "assistant",
			"content":       "",
			"function_call": nil,
			"tool_calls": []any{
				map[string]any{"id": "dup_id", "type": "function", "function": map[string]any{"name": "f1", "arguments": `{"a":1}`}},
				map[string]any{"id": "dup_id", "type": "function", "function": map[string]any{"name": "f2", "arguments": `{"b":2}`}},
			},
		},
		map[string]any{"role": "tool", "tool_call_id": "dup_id", "content": "结果1"},
		map[string]any{"role": "tool", "tool_call_id": "dup_id", "content": "结果2"},
	}
	norm, code, msg := normalizeChatHistoryMessages(rawMsgs)
	if msg != "" {
		t.Fatalf("历史归一化报错: %s %s", code, msg)
	}
	m0 := norm[0].(map[string]any)
	if _, exists := m0["tool_calls"]; exists {
		t.Fatalf("显式 null 的 tool_calls 未删除: %+v", m0)
	}
	if _, exists := m0["function_call"]; exists {
		t.Fatalf("显式 null 的 function_call 未删除: %+v", m0)
	}
	m1 := norm[1].(map[string]any)
	if _, exists := m1["function_call"]; exists {
		t.Fatalf("与 tool_calls 共存的 null function_call 未删除: %+v", m1)
	}
	if len(norm) != 4 {
		t.Fatalf("重复 id 两条回执应精确配对为 4 条消息，实际 %d: %+v", len(norm), norm)
	}
	r1, r2 := norm[2].(map[string]any), norm[3].(map[string]any)
	if r1["role"] != "tool" || r1["content"] != "结果1" || r2["role"] != "tool" || r2["content"] != "结果2" {
		t.Fatalf("重复 id 回执错槽或被误降级: r1=%+v r2=%+v", r1, r2)
	}
}

// TestF45P2OpenAIQwenXMLSchemaStringUseNumberAndNestedToolCallTag 验证 #1641-8：
// 1）Qwen XML 依据 Schema 保留 string 类型且结构化数值启用 UseNumber() 保住 64 位大整数精度；
// 2）正文前置未闭合字面 <tool_call> 说明后跟真实 <tool_call>...</tool_call> 时，非流式与流式均能恢复提取。
func TestF45P2OpenAIQwenXMLSchemaStringUseNumberAndNestedToolCallTag(t *testing.T) {
	policy := chatToolPolicy{
		hasTools:               true,
		allowFallbackTextParse: true,
		allowedNames:           map[string]struct{}{"lookup": {}},
		toolSchemas: map[string]map[string]any{
			"lookup": {
				"type": "object",
				"properties": map[string]any{
					"code":      map[string]any{"type": "string"},
					"flag":      map[string]any{"type": "string"},
					"snowflake": map[string]any{"type": "integer"},
				},
			},
		},
	}

	t.Run("QwenXML按Schema保字符串并用UseNumber保雪花大整数精度", func(t *testing.T) {
		xmlText := `<tool_call><function=lookup><parameter=code>007</parameter><parameter=flag>true</parameter><parameter=snowflake>1234567890123456789</parameter></function></tool_call>`
		comp := map[string]any{
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": xmlText}}},
		}
		applyPolicyToChatCompletion(comp, policy)
		tcs, ok := comp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)
		if !ok || len(tcs) != 1 {
			t.Fatalf("未能提取 Qwen XML 工具调用: %+v", comp)
		}
		args := tcs[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
		if !strings.Contains(args, `"code":"007"`) || !strings.Contains(args, `"flag":"true"`) || !strings.Contains(args, `"snowflake":1234567890123456789`) {
			t.Fatalf("Qwen XML 类型保真或大整数精度丢失: %s", args)
		}
	})

	t.Run("非流式与流式前置字面tool_call不吞后续真实调用", func(t *testing.T) {
		text := `说明：协议采用 <tool_call> 标签包裹。` + "\n" + `<tool_call>{"name":"lookup","arguments":{"code":"42"}}</tool_call>`
		// 非流式
		comp := map[string]any{
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": text}}},
		}
		applyPolicyToChatCompletion(comp, policy)
		msg := comp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
		tcs, _ := msg["tool_calls"].([]any)
		if len(tcs) != 1 || !strings.Contains(asString(msg["content"]), "协议采用 <tool_call> 标签包裹") {
			t.Fatalf("非流式前置字面标签吞掉了真实调用: msg=%+v", msg)
		}

		// 流式
		norm := newOpenAIStreamToolNormalizer(policy)
		st := norm.choiceState(0)
		var outText strings.Builder
		var allCalls []parsedFallbackCall
		for _, part := range []string{`说明：协议采用 <tool_`, `call> 标签包裹。` + "\n" + `<tool_call>{"name":"lookup",`, `"arguments":{"code":"42"}}</tool_call>`} {
			txt, calls, _ := norm.feedFallbackContent(st, part)
			outText.WriteString(txt)
			allCalls = append(allCalls, calls...)
		}
		outText.WriteString(st.drainPendingTagText())
		if len(allCalls) != 1 || allCalls[0].name != "lookup" || !strings.Contains(outText.String(), "协议采用 <tool_call> 标签包裹") {
			t.Fatalf("流式前置字面标签吞掉了真实调用: text=%q calls=%+v", outText.String(), allCalls)
		}
	})
}

// TestF45P2OpenAINativeFunctionCallPolicyAndNoDoubleExtract 验证 #1641-9：
// 上游原生返回 message.function_call / delta.function_call 必须走策略层（白名单、零参清洗、禁工具）并置 sawNativeToolCalls 防混出 tool_calls。
func TestF45P2OpenAINativeFunctionCallPolicyAndNoDoubleExtract(t *testing.T) {
	policy := chatToolPolicy{
		hasTools:               true,
		allowFallbackTextParse: true,
		allowedNames:           map[string]struct{}{"now": {}, "lookup": {}},
		zeroParamTools:         map[string]struct{}{"now": {}},
		toolSchemas: map[string]map[string]any{
			"now":    {"type": "object", "properties": map[string]any{}, "additionalProperties": false},
			"lookup": {"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}},
		},
	}

	t.Run("非流式原生function_call过滤幽灵并清洗零参", func(t *testing.T) {
		ghostComp := map[string]any{
			"choices": []any{map[string]any{"index": 0, "finish_reason": "function_call", "message": map[string]any{
				"role":          "assistant",
				"function_call": map[string]any{"name": "ghost_fn", "arguments": `{}`},
			}}},
		}
		applyPolicyToChatCompletion(ghostComp, policy)
		ch0 := ghostComp["choices"].([]any)[0].(map[string]any)
		if ch0["message"].(map[string]any)["function_call"] != nil || ch0["finish_reason"] != "stop" {
			t.Fatalf("非流式原生 function_call 未按白名单过滤: %+v", ch0)
		}

		zeroComp := map[string]any{
			"choices": []any{map[string]any{"index": 0, "finish_reason": "function_call", "message": map[string]any{
				"role":          "assistant",
				"function_call": map[string]any{"name": "now", "arguments": `{"now":"junk"}`},
			}}},
		}
		applyPolicyToChatCompletion(zeroComp, policy)
		fc := zeroComp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["function_call"].(map[string]any)
		if fc["arguments"] != "{}" {
			t.Fatalf("非流式原生零参 function_call 未清洗垃圾键: %+v", fc)
		}
	})

	t.Run("流式原生function_call过滤幽灵且置sawNativeToolCalls防混出tool_calls", func(t *testing.T) {
		normGhost := newOpenAIStreamToolNormalizer(policy)
		fGhost := map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"function_call": map[string]any{"name": "ghost_fn", "arguments": "{}"}}, "finish_reason": "function_call"}}}
		_, _, _ = normGhost.processChunk(fGhost)
		chG := fGhost["choices"].([]any)[0].(map[string]any)
		if chG["delta"].(map[string]any)["function_call"] != nil || chG["finish_reason"] != "stop" {
			t.Fatalf("流式原生幽灵 function_call 未被过滤: %+v", chG)
		}

		normMix := newOpenAIStreamToolNormalizer(policy)
		f1 := map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"function_call": map[string]any{"name": "lookup", "arguments": `{"q":"a"}`}}}}}
		_, _, _ = normMix.processChunk(f1)
		f2 := map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": `<tool_call>{"name":"lookup","arguments":{"q":"b"}}</tool_call>`}, "finish_reason": "function_call"}}}
		_, _, _ = normMix.processChunk(f2)
		if f2["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["tool_calls"] != nil {
			t.Fatalf("流式已有原生 delta.function_call 时不应再从正文提取 tool_calls: %+v", f2)
		}
	})
}

// TestF45P2TuningNullFieldsAndStreamUsageParity 验证 #1641-10：
// 1）客户端显式传 null 字段且 OverrideClient=false 时，热调参仍可正常注入；
// 2）流式用量以 -1 初值保留上游精确 0，并支持由 total_tokens 推算并随尾帧更新。
func TestF45P2TuningNullFieldsAndStreamUsageParity(t *testing.T) {
	t.Run("热调参遇到客户端显式null正常生效", func(t *testing.T) {
		f64 := func(v float64) *float64 { return &v }
		i32 := func(v int) *int { return &v }
		i64 := func(v int64) *int64 { return &v }

		chat := map[string]any{
			"model":                 "Qwen/Qwen3",
			"temperature":           nil,
			"top_p":                 nil,
			"top_k":                 nil,
			"max_tokens":            nil,
			"max_completion_tokens": nil,
			"chat_template_kwargs":  map[string]any{"reasoning_effort": nil, "enable_thinking": nil},
		}
		ApplyTuningToChatPayload(chat, &RuntimeTuning{
			Temperature:  f64(0.6),
			TopP:         f64(0.9),
			TopK:         i32(40),
			MaxTokens:    i32(512),
			ThinkingMode: "off",
		})
		if chat["temperature"] != 0.6 || chat["top_p"] != 0.9 || chat["top_k"] != 40 || chat["max_tokens"] != 512 {
			t.Fatalf("对话热调参被显式 null 屏蔽: %+v", chat)
		}
		ctk := chat["chat_template_kwargs"].(map[string]any)
		if ctk["reasoning_effort"] != "none" || ctk["enable_thinking"] != false {
			t.Fatalf("chat_template_kwargs 热调参被显式 null 屏蔽: %+v", ctk)
		}

		img := map[string]any{"steps": nil, "guidance_scale": nil, "seed": nil, "n": nil, "size": nil}
		ApplyTuningToImagePayload(img, &RuntimeTuning{Steps: i32(20), GuidanceScale: f64(7.5), Seed: i64(7), N: i32(2), Resolution: "512x512"})
		if img["steps"] != 20 || img["guidance_scale"] != 7.5 || img["seed"] != int64(7) || img["n"] != 2 || img["size"] != "512x512" {
			t.Fatalf("图像热调参被显式 null 屏蔽: %+v", img)
		}

		vid := map[string]any{"frames": nil, "fps": nil, "steps": nil, "guidance_scale": nil, "seed": nil, "resolution": nil}
		ApplyTuningToVideoPayload(vid, &RuntimeTuning{Frames: i32(24), FPS: i32(16), Steps: i32(15), GuidanceScale: f64(6.0), Seed: i64(9), Resolution: "768x512"})
		if vid["frames"] != 24 || vid["fps"] != 16 || vid["steps"] != 15 || vid["guidance_scale"] != 6.0 || vid["seed"] != int64(9) || vid["resolution"] != "768x512" {
			t.Fatalf("视频热调参被显式 null 屏蔽: %+v", vid)
		}

		aud := map[string]any{"speed": nil, "steps": nil, "seed": nil}
		ApplyTuningToAudioPayload(aud, &RuntimeTuning{Speed: f64(1.1), Steps: i32(12), Seed: i64(5)})
		if aud["speed"] != 1.1 || aud["steps"] != 12 || aud["seed"] != int64(5) {
			t.Fatalf("音频热调参被显式 null 屏蔽: %+v", aud)
		}
	})

	t.Run("流式用量保留精确零并支持由total_tokens推导", func(t *testing.T) {
		cases := []struct {
			name         string
			usageFrames  []string
			wantPrompt   int
			wantComplete int
		}{
			{
				name:         "保留上游精确0",
				usageFrames:  []string{`{"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}`},
				wantPrompt:   0,
				wantComplete: 0,
			},
			{
				name: "由total_tokens推导并随尾帧刷新",
				usageFrames: []string{
					`{"choices":[],"usage":{"prompt_tokens":7,"total_tokens":15}}`,
					`{"choices":[],"usage":{"prompt_tokens":7,"total_tokens":20}}`,
				},
				wantPrompt:   7,
				wantComplete: 13,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"一二三四五六\"},\"finish_reason\":\"stop\"}]}\n\n")
					for _, uf := range tc.usageFrames {
						fmt.Fprintf(w, "data: %s\n\n", uf)
					}
					fmt.Fprint(w, "data: [DONE]\n\n")
				}))
				defer upstream.Close()
				seedR29NodeAndDep(t, svc, "node-f45-u", upstream.URL, "org/stream-usage", "openai-chat", "live", "", "", false)

				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/stream-usage","stream":true,"messages":[{"role":"user","content":"你好世界"}]}`))
				req.Header.Set("Authorization", "Bearer "+apiKey)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("状态码异常 %d", rec.Code)
				}
				logs, err := svc.ListRequests(context.Background(), 5)
				if err != nil || len(logs) == 0 {
					t.Fatalf("读取请求日志失败: len=%d err=%v", len(logs), err)
				}
				if logs[0].PromptTokens != tc.wantPrompt || logs[0].CompletionTokens != tc.wantComplete {
					t.Fatalf("流式用量记录异常：got=%d/%d want=%d/%d", logs[0].PromptTokens, logs[0].CompletionTokens, tc.wantPrompt, tc.wantComplete)
				}
			})
		}
	})
}
