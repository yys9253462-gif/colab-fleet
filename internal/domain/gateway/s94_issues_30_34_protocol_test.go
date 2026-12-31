// 本文件为议题 #30、#31、#32、#33、#34 的真实 Gateway 路由、协议与限流回归测试（全合成上游，零真实 GPU 消耗）：
// - #30：双协议（/v1/chat/completions 与 /v1/messages）中途上报正值 completion_tokens 后继续输出且无末帧 usage 时，
//        绝不把陈旧中途正值当最终用量；同时保留末帧精确正值/精确 0/下界保护契约；
// - #31：Anthropic 流式与非流式在 length 截断遇非法 JSON（如 {"city":}、尾逗号、未闭数组、多工具单项残缺）均返回 max_tokens，
//        绝不误标 tool_use，并保持合法大参数 O(深度) 状态机正确性；
// - #32：OpenAI 历史归一化中 assistant.tool_calls=[call-a, call-b, call-c] 仅提供 C、B 回执时，
//        严格按原声明顺序输出 [call-a(占位), call-b, call-c]；
// - #33：ModeSimulation 下 Anthropic 具名/any/none 与 OpenAI 现代 tools/旧版 functions/function_call（流式+非流式）协议回显一致且 0 provider 调用；
// - #34：同一可控时钟与合成请求历史下，本地环形滑动窗口与 Redis 共享滑动窗口（经真实网关 allowRPM）准入、跨窗与 Retry-After 严格一致，含配额变更与故障降级恢复。
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS94Issue30StalePositiveUsageRouterAndUnit 覆盖议题 #30（含评论 1 的真实双协议路由 + SQLite 日志复现场景）。
func TestS94Issue30StalePositiveUsageRouterAndUnit(t *testing.T) {
	t.Run("状态机单测覆盖中途正值与末帧精确值与下界保护", func(t *testing.T) {
		// 1. 中途正值 1 后继续在 frame 3 吐出 300 字符 -> 按字符估算 100，保留下界 1 与来源标记
		tr := newStreamUsageTracker(20)
		tr.observe(map[string]any{"prompt_tokens": 20, "completion_tokens": 1}, 1)
		tr.markOutput(3)
		p, c, src, lb := tr.resolveDetailed(nil, 300)
		if p != 20 || c != 100 || src != "estimated_after_stale_midstream" || lb != 1 {
			t.Fatalf("中途正值陈旧未重估: p=%d c=%d src=%q lb=%d", p, c, src, lb)
		}

		// 2. 中途正值大于估算值时保留已观测下界不倒退
		trLB := newStreamUsageTracker(10)
		trLB.observe(map[string]any{"prompt_tokens": 10, "completion_tokens": 50}, 1)
		trLB.markOutput(2)
		_, cLB, srcLB, lb2 := trLB.resolveDetailed(nil, 9)
		if cLB != 50 || srcLB != "estimated_after_stale_midstream" || lb2 != 50 {
			t.Fatalf("下界保护失效: c=%d src=%q lb=%d", cLB, srcLB, lb2)
		}

		// 3. 末帧精确正值（之后无输出）绝不被估算覆盖
		trFinal := newStreamUsageTracker(10)
		trFinal.markOutput(1)
		trFinal.markOutput(2)
		trFinal.observe(map[string]any{"prompt_tokens": 10, "completion_tokens": 7}, 3)
		_, cFinal, srcFinal, _ := trFinal.resolveDetailed(nil, 300)
		if cFinal != 7 || srcFinal != "provider_final" {
			t.Fatalf("末帧精确正值不应被估算覆盖: c=%d src=%q", cFinal, srcFinal)
		}

		// 4. 末帧精确 0（之后无输出）保持 0
		trZero := newStreamUsageTracker(10)
		trZero.observe(map[string]any{"prompt_tokens": 10, "completion_tokens": 0}, 2)
		_, cZero, srcZero, _ := trZero.resolveDetailed(nil, 0)
		if cZero != 0 || srcZero != "provider_final" {
			t.Fatalf("末帧精确 0 应保持 0: c=%d src=%q", cZero, srcZero)
		}
	})

	t.Run("真实双协议路由中途报1后续吐12中文字符按估算4落库且Anthropic流尾一致", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		var mode atomic.Value
		mode.Store("stale_pos")
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			switch mode.Load().(string) {
			case "stale_pos":
				// 帧 1 上报 completion_tokens=1，后续帧继续输出总计 12 个中文 rune，再无新 usage。
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好\"}}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":1}}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"星穹算力台二代真棒啊\"}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			case "final_exact":
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好星穹算力台二代真棒啊\"}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":19}}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			}
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-usage-30", upstream.URL, "org/usage-30", "openai-chat", "live", "", "", false)

		// 1. OpenAI /v1/chat/completions
		reqOAI := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/usage-30","stream":true,"messages":[{"role":"user","content":"测用量"}]}`))
		reqOAI.Header.Set("Authorization", "Bearer "+apiKey)
		recOAI := httptest.NewRecorder()
		router.ServeHTTP(recOAI, reqOAI)
		if recOAI.Code != http.StatusOK {
			t.Fatalf("OpenAI 流式请求失败: %d %s", recOAI.Code, recOAI.Body.String())
		}

		// 2. Anthropic /v1/messages
		reqAnt := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/usage-30","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"测用量"}]}`))
		reqAnt.Header.Set("Authorization", "Bearer "+apiKey)
		recAnt := httptest.NewRecorder()
		router.ServeHTTP(recAnt, reqAnt)
		if recAnt.Code != http.StatusOK {
			t.Fatalf("Anthropic 流式请求失败: %d %s", recAnt.Code, recAnt.Body.String())
		}
		if !strings.Contains(recAnt.Body.String(), `"output_tokens":4`) {
			t.Fatalf("Anthropic message_delta 应输出修正后的估算 output_tokens=4，实际 body=%s", recAnt.Body.String())
		}

		svc.FlushRequestLogs(0)
		logs, err := svc.ListRequests(context.Background(), 10)
		if err != nil || len(logs) < 2 {
			t.Fatalf("查询请求日志失败: err=%v len=%d", err, len(logs))
		}
		for i := 0; i < 2; i++ {
			if logs[i].CompletionTokens != 4 {
				t.Fatalf("日志[%d](%s) 不应保留陈旧中途值 1，期望估算 4，实际 %d", i, logs[i].Protocol, logs[i].CompletionTokens)
			}
		}

		// 3. 末帧精确正值 19 在双协议均原样保留
		mode.Store("final_exact")
		reqAnt2 := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/usage-30","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"精确末帧"}]}`))
		reqAnt2.Header.Set("Authorization", "Bearer "+apiKey)
		recAnt2 := httptest.NewRecorder()
		router.ServeHTTP(recAnt2, reqAnt2)
		if recAnt2.Code != http.StatusOK || !strings.Contains(recAnt2.Body.String(), `"output_tokens":19`) {
			t.Fatalf("末帧精确正值 19 不应被估算覆盖: code=%d body=%s", recAnt2.Code, recAnt2.Body.String())
		}
	})
}

// TestS94Issue31MalformedAnthropicLengthRouterAndParser 覆盖议题 #31：
// 严格增量 JSON 状态机 + 真实 Anthropic 流式/非流式双路径 length 截断对照。
func TestS94Issue31MalformedAnthropicLengthRouterAndParser(t *testing.T) {
	t.Run("严格增量JSON对象状态机正反例", func(t *testing.T) {
		validCases := []string{
			`{}`,
			`{"city":"Tokyo"}`,
			`{"nested":{"arr":[1,-2.5,0,1e+3,true,false,null,"a\"b\\c\u4e2d"]}}`,
			` { "a" : [ { "k" : "v" } ] } `,
		}
		for _, s := range validCases {
			var st toolArgumentState
			// 逐字节喂入验证任意分片边界稳定性
			for i := 0; i < len(s); i++ {
				st.add(s[i : i+1])
			}
			if !st.complete() || !json.Valid([]byte(s)) {
				t.Fatalf("合法 JSON 对象应判定 complete=true: %s", s)
			}
		}

		invalidCases := []struct {
			name string
			raw  string
		}{
			{"缺值", `{"city":}`},
			{"尾逗号对象", `{"city":"Tokyo",}`},
			{"尾逗号数组", `{"arr":[1,]}`},
			{"未闭数组但花括号闭合", `{"arr":[1,2}`},
			{"缺冒号", `{"city" "Tokyo"}`},
			{"未引号键", `{city:"Tokyo"}`},
			{"非法字面量", `{"ok":tru}`},
			{"非法前导零数字", `{"n":01}`},
			{"非法转义", `{"s":"\x41"}`},
			{"截断unicode转义", `{"s":"\u12"}`},
			{"未转义控制字符", "{\"s\":\"a\nb\"}"},
			{"非法前缀数组", `[1,2]`},
			{"尾随多余对象", `{"a":1}{"b":2}`},
		}
		for _, tc := range invalidCases {
			var st toolArgumentState
			for i := 0; i < len(tc.raw); i++ {
				st.add(tc.raw[i : i+1])
			}
			if st.complete() {
				t.Fatalf("非法 JSON(%s) %q 绝不可误判为 complete=true", tc.name, tc.raw)
			}
		}
	})

	t.Run("真实Anthropic路由流式与非流式length截断遇非法JSON均返回max_tokens", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		var scenario atomic.Value
		scenario.Store("malformed_missing_val")
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			isStream, _ := body["stream"].(bool)
			sc := scenario.Load().(string)
			if !isStream {
				w.Header().Set("Content-Type", "application/json")
				args := `{"city":}`
				if sc == "valid_complete" {
					args = `{"city":"Tokyo"}`
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "chatcmpl-31", "object": "chat.completion", "model": "org/t31",
					"choices": []any{map[string]any{
						"index": 0,
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []any{map[string]any{
								"id": "call_1", "type": "function",
								"function": map[string]any{"name": "lookup", "arguments": args},
							}},
						},
						"finish_reason": "length",
					}},
				})
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			switch sc {
			case "malformed_missing_val":
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"city\\\":\"}}]}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"}\"}}]},\"finish_reason\":\"length\"}]}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			case "malformed_unclosed_arr":
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"tags\\\":[\\\"a\\\"\"}}]}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"}\"}}]},\"finish_reason\":\"length\"}]}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			case "multi_tool_one_malformed":
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"city\\\":\\\"Tokyo\\\"}\"}}]}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"call_2\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"city\\\":}\"}}]},\"finish_reason\":\"length\"}]}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			case "valid_complete":
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"city\\\":\"}}]}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"Tokyo\\\"}\"}}]},\"finish_reason\":\"length\"}]}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			}
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-t31", upstream.URL, "org/t31", "openai-chat", "live", "", "", false)

		callAnthropic := func(stream bool) (int, string, string) {
			body := fmt.Sprintf(`{"model":"org/t31","max_tokens":64,"stream":%v,"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}],"messages":[{"role":"user","content":"查东京"}]}`, stream)
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			raw := rec.Body.String()
			if !stream {
				var doc map[string]any
				_ = json.Unmarshal(rec.Body.Bytes(), &doc)
				sr, _ := doc["stop_reason"].(string)
				return rec.Code, sr, raw
			}
			stopReason := ""
			for _, line := range strings.Split(raw, "\n") {
				if d, ok := strings.CutPrefix(strings.TrimSpace(line), "data: "); ok {
					var ev map[string]any
					if json.Unmarshal([]byte(d), &ev) == nil && ev["type"] == "message_delta" {
						delta, _ := ev["delta"].(map[string]any)
						stopReason, _ = delta["stop_reason"].(string)
					}
				}
			}
			return rec.Code, stopReason, raw
		}

		// 非流式与流式在 {"city":} + finish_reason=length 下都必须返回 max_tokens
		scenario.Store("malformed_missing_val")
		if code, sr, raw := callAnthropic(false); code != http.StatusOK || sr != "max_tokens" {
			t.Fatalf("非流式非法 JSON 截断期望 max_tokens: code=%d sr=%q body=%s", code, sr, raw)
		}
		if code, sr, raw := callAnthropic(true); code != http.StatusOK || sr != "max_tokens" {
			t.Fatalf("流式非法 JSON 截断绝不可误标 tool_use，期望 max_tokens: code=%d sr=%q body=%s", code, sr, raw)
		}

		// 未闭数组 + 花括号闭合
		scenario.Store("malformed_unclosed_arr")
		if code, sr, raw := callAnthropic(true); code != http.StatusOK || sr != "max_tokens" {
			t.Fatalf("流式未闭数组截断期望 max_tokens: code=%d sr=%q body=%s", code, sr, raw)
		}

		// 多工具调用中一项合法、一项非法 JSON 截断 -> 仍应返回 max_tokens
		scenario.Store("multi_tool_one_malformed")
		if code, sr, raw := callAnthropic(true); code != http.StatusOK || sr != "max_tokens" {
			t.Fatalf("多工具单项非法截断期望 max_tokens: code=%d sr=%q body=%s", code, sr, raw)
		}

		// 正向对照：合法完整 JSON 参数在流式与非流式均返回 tool_use
		scenario.Store("valid_complete")
		if code, sr, raw := callAnthropic(false); code != http.StatusOK || sr != "tool_use" {
			t.Fatalf("非流式合法参数应返回 tool_use: code=%d sr=%q body=%s", code, sr, raw)
		}
		if code, sr, raw := callAnthropic(true); code != http.StatusOK || sr != "tool_use" {
			t.Fatalf("流式合法参数应返回 tool_use: code=%d sr=%q body=%s", code, sr, raw)
		}
	})
}

// TestS94Issue32PartialToolHistoryOrderRouter 覆盖议题 #32（含评论 1 的真实 Gateway 路由拦截复现）：
// assistant.tool_calls=[call-a, call-b, call-c]，客户端仅提供 C、B 回执时，
// 上游收到的 tool 回执顺序必须严格为 [call-a(缺失占位), call-b(真实), call-c(真实)]。
func TestS94Issue32PartialToolHistoryOrderRouter(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	var capturedMu sync.Mutex
	var capturedMsgs []map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		rawMsgs, _ := req["messages"].([]any)
		var list []map[string]any
		for _, item := range rawMsgs {
			if m, ok := item.(map[string]any); ok {
				list = append(list, m)
			}
		}
		capturedMu.Lock()
		capturedMsgs = list
		capturedMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-32", "object": "chat.completion", "model": "org/t32",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "已收到"}, "finish_reason": "stop"}},
		})
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-t32", upstream.URL, "org/t32", "openai-chat", "live", "", "", false)

	// 场景 1：原路由复现 A/B/C 缺 A、且客户端乱序仅传 C、B（附加重复 C 与孤儿 D 校验不回归）
	payload := map[string]any{
		"model": "org/t32",
		"messages": []any{
			map[string]any{"role": "user", "content": "并发调三个工具"},
			map[string]any{
				"role":    "assistant",
				"content": "",
				"tool_calls": []any{
					map[string]any{"id": "call-a", "type": "function", "function": map[string]any{"name": "fn_a", "arguments": "{}"}},
					map[string]any{"id": "call-b", "type": "function", "function": map[string]any{"name": "fn_b", "arguments": "{}"}},
					map[string]any{"id": "call-c", "type": "function", "function": map[string]any{"name": "fn_c", "arguments": "{}"}},
				},
			},
			map[string]any{"role": "tool", "tool_call_id": "call-c", "content": "real-c"},
			map[string]any{"role": "tool", "tool_call_id": "call-b", "content": "real-b"},
			map[string]any{"role": "tool", "tool_call_id": "call-c", "content": "dup-c-extra"},
			map[string]any{"role": "tool", "tool_call_id": "call-orphan", "content": "orphan-d"},
			map[string]any{"role": "user", "content": "继续"},
		},
	}
	rawBody, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(rawBody)))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("历史工具归一化请求失败: %d %s", rec.Code, rec.Body.String())
	}

	capturedMu.Lock()
	msgs := capturedMsgs
	capturedMu.Unlock()

	var toolIDs []string
	var toolContents []string
	var orphanCount int
	for _, m := range msgs {
		role, _ := m["role"].(string)
		if role == "tool" {
			id, _ := m["tool_call_id"].(string)
			ct, _ := m["content"].(string)
			toolIDs = append(toolIDs, id)
			toolContents = append(toolContents, ct)
		} else if role == "user" {
			ct, _ := m["content"].(string)
			if strings.Contains(ct, "[历史工具回执") {
				orphanCount++
			}
		}
	}
	wantIDs := []string{"call-a", "call-b", "call-c"}
	if strings.Join(toolIDs, ",") != strings.Join(wantIDs, ",") {
		t.Fatalf("上游捕获的 tool 回执顺序错乱：actual=%v expected=%v", toolIDs, wantIDs)
	}
	if !strings.Contains(toolContents[0], "取消或未返回结果") || toolContents[1] != "real-b" || toolContents[2] != "real-c" {
		t.Fatalf("工具回执内容不匹配或错位: contents=%v", toolContents)
	}
	if orphanCount != 2 {
		t.Fatalf("重复回执与孤儿回执应在闭环后降级，实际降级条数=%d msgs=%+v", orphanCount, msgs)
	}

	// 场景 2：缺中间项 B（提供 C、A）与缺末项 C（提供 A、B）均严格保持 A/B/C 原序
	for _, tc := range []struct {
		name         string
		provided     []map[string]any
		wantContents []string
	}{
		{
			name: "缺中间项B",
			provided: []map[string]any{
				{"role": "tool", "tool_call_id": "call-c", "content": "rc"},
				{"role": "tool", "tool_call_id": "call-a", "content": "ra"},
			},
			wantContents: []string{"ra", "[工具调用已取消或未返回结果]", "rc"},
		},
		{
			name: "缺末项C",
			provided: []map[string]any{
				{"role": "tool", "tool_call_id": "call-b", "content": "rb"},
				{"role": "tool", "tool_call_id": "call-a", "content": "ra"},
			},
			wantContents: []string{"ra", "rb", "[工具调用已取消或未返回结果]"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inMsgs := []any{
				map[string]any{"role": "user", "content": "测"},
				map[string]any{
					"role": "assistant",
					"tool_calls": []any{
						map[string]any{"id": "call-a", "type": "function", "function": map[string]any{"name": "fn_a", "arguments": "{}"}},
						map[string]any{"id": "call-b", "type": "function", "function": map[string]any{"name": "fn_b", "arguments": "{}"}},
						map[string]any{"id": "call-c", "type": "function", "function": map[string]any{"name": "fn_c", "arguments": "{}"}},
					},
				},
			}
			for _, pm := range tc.provided {
				inMsgs = append(inMsgs, pm)
			}
			norm, _, code, msg := prepareChatRequestPayload(map[string]any{"model": "m", "messages": inMsgs})
			if msg != "" {
				t.Fatalf("归一化失败: %s %s", code, msg)
			}
			var ids, cts []string
			for _, item := range norm["messages"].([]any) {
				mm := item.(map[string]any)
				if mm["role"] == "tool" {
					ids = append(ids, asString(mm["tool_call_id"]))
					cts = append(cts, asString(mm["content"]))
				}
			}
			if strings.Join(ids, ",") != "call-a,call-b,call-c" || strings.Join(cts, "|") != strings.Join(tc.wantContents, "|") {
				t.Fatalf("顺序或内容不符: ids=%v cts=%v want=%v", ids, cts, tc.wantContents)
			}
		})
	}
}

// TestS94Issue33SimulationFunctionContractRouter 覆盖议题 #33（含评论 1 的四项核心回归 + 现代 tools/none/白名单正反例，且 0 provider 调用）。
func TestS94Issue33SimulationFunctionContractRouter(t *testing.T) {
	var providerHits atomic.Int32
	fakeProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer fakeProvider.Close()

	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeSimulation)
	seedR29NodeAndDep(t, svc, "node-sim-33", fakeProvider.URL, "org/sim-33", "openai-chat", "simulation", "", "", false)

	post := func(path string, body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Anthropic 具名工具（非流式）-> tool_use + stop_reason="tool_use"
	t.Run("Anthropic具名工具非流式", func(t *testing.T) {
		rec := post("/v1/messages", map[string]any{
			"model":       "org/sim-33",
			"max_tokens":  64,
			"tools":       []any{map[string]any{"name": "ping", "input_schema": map[string]any{"type": "object", "properties": map[string]any{}}}},
			"tool_choice": map[string]any{"type": "tool", "name": "ping"},
			"messages":    []any{map[string]any{"role": "user", "content": "调用 ping"}},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d %s", rec.Code, rec.Body.String())
		}
		var doc map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &doc)
		if doc["stop_reason"] != "tool_use" {
			t.Fatalf("期望 stop_reason=tool_use，实际 %v body=%s", doc["stop_reason"], rec.Body.String())
		}
		foundTool := false
		for _, b := range doc["content"].([]any) {
			bm := b.(map[string]any)
			if bm["type"] == "tool_use" && bm["name"] == "ping" {
				foundTool = true
			}
		}
		if !foundTool {
			t.Fatalf("响应缺少 ping 的 tool_use 内容块: %s", rec.Body.String())
		}
	})

	// 2. Anthropic 具名工具（流式）-> tool_use start + input_json_delta + stop_reason="tool_use"
	t.Run("Anthropic具名工具流式", func(t *testing.T) {
		rec := post("/v1/messages", map[string]any{
			"model":       "org/sim-33",
			"max_tokens":  64,
			"stream":      true,
			"tools":       []any{map[string]any{"name": "ping", "input_schema": map[string]any{"type": "object", "properties": map[string]any{}}}},
			"tool_choice": map[string]any{"type": "tool", "name": "ping"},
			"messages":    []any{map[string]any{"role": "user", "content": "流式调用 ping"}},
		})
		raw := rec.Body.String()
		if rec.Code != http.StatusOK ||
			!strings.Contains(raw, `"type":"tool_use"`) ||
			!strings.Contains(raw, `"name":"ping"`) ||
			!strings.Contains(raw, `"type":"input_json_delta"`) ||
			!strings.Contains(raw, `"stop_reason":"tool_use"`) {
			t.Fatalf("Anthropic 流式演练未按契约输出 tool_use: code=%d body=%s", rec.Code, raw)
		}
	})

	// 3. Anthropic any 与 none 以及未声明工具名拒绝
	t.Run("Anthropic_any产生tool_use_none不产生_非法名拒绝", func(t *testing.T) {
		recAny := post("/v1/messages", map[string]any{
			"model":       "org/sim-33",
			"max_tokens":  64,
			"tools":       []any{map[string]any{"name": "ping", "input_schema": map[string]any{"type": "object", "properties": map[string]any{}}}},
			"tool_choice": map[string]any{"type": "any"},
			"messages":    []any{map[string]any{"role": "user", "content": "any"}},
		})
		if recAny.Code != http.StatusOK || !strings.Contains(recAny.Body.String(), `"stop_reason":"tool_use"`) {
			t.Fatalf("Anthropic any 应产生 tool_use: %d %s", recAny.Code, recAny.Body.String())
		}
		recNone := post("/v1/messages", map[string]any{
			"model":       "org/sim-33",
			"max_tokens":  64,
			"tools":       []any{map[string]any{"name": "ping", "input_schema": map[string]any{"type": "object", "properties": map[string]any{}}}},
			"tool_choice": map[string]any{"type": "none"},
			"messages":    []any{map[string]any{"role": "user", "content": "none"}},
		})
		if recNone.Code != http.StatusOK || !strings.Contains(recNone.Body.String(), `"stop_reason":"end_turn"`) || strings.Contains(recNone.Body.String(), `"type":"tool_use"`) {
			t.Fatalf("Anthropic none 不应产生 tool_use: %d %s", recNone.Code, recNone.Body.String())
		}
		recBad := post("/v1/messages", map[string]any{
			"model":       "org/sim-33",
			"max_tokens":  64,
			"tools":       []any{map[string]any{"name": "ping", "input_schema": map[string]any{"type": "object", "properties": map[string]any{}}}},
			"tool_choice": map[string]any{"type": "tool", "name": "undeclared_tool"},
			"messages":    []any{map[string]any{"role": "user", "content": "bad"}},
		})
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("未声明的具名工具必须返回 400，实际 %d %s", recBad.Code, recBad.Body.String())
		}
	})

	// 4. OpenAI legacy functions/function_call（非流式）-> message.function_call + finish_reason="function_call"（无 tool_calls）
	t.Run("OpenAI旧版function_call非流式", func(t *testing.T) {
		rec := post("/v1/chat/completions", map[string]any{
			"model":         "org/sim-33",
			"functions":     []any{map[string]any{"name": "ping", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}}},
			"function_call": map[string]any{"name": "ping"},
			"messages":      []any{map[string]any{"role": "user", "content": "旧版非流式"}},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d %s", rec.Code, rec.Body.String())
		}
		var doc map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &doc)
		ch := doc["choices"].([]any)[0].(map[string]any)
		msg := ch["message"].(map[string]any)
		fc, okFC := msg["function_call"].(map[string]any)
		if ch["finish_reason"] != "function_call" || !okFC || fc["name"] != "ping" || msg["tool_calls"] != nil {
			t.Fatalf("OpenAI legacy 非流式演练契约不符: choice=%+v", ch)
		}
	})

	// 5. OpenAI legacy functions/function_call（流式）-> delta.function_call + finish_reason="function_call"（无 tool_calls）
	t.Run("OpenAI旧版function_call流式", func(t *testing.T) {
		rec := post("/v1/chat/completions", map[string]any{
			"model":         "org/sim-33",
			"stream":        true,
			"functions":     []any{map[string]any{"name": "ping", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}}},
			"function_call": map[string]any{"name": "ping"},
			"messages":      []any{map[string]any{"role": "user", "content": "旧版流式"}},
		})
		raw := rec.Body.String()
		if rec.Code != http.StatusOK ||
			!strings.Contains(raw, `"function_call":{"arguments":"{}","name":"ping"}`) ||
			!strings.Contains(raw, `"finish_reason":"function_call"`) ||
			strings.Contains(raw, `"tool_calls"`) {
			t.Fatalf("OpenAI legacy 流式演练契约不符: code=%d body=%s", rec.Code, raw)
		}
	})

	// 6. OpenAI 现代 tools 具名 / none 与未声明具名工具拒绝
	t.Run("OpenAI现代tools具名与none与白名单反例", func(t *testing.T) {
		recMod := post("/v1/chat/completions", map[string]any{
			"model":       "org/sim-33",
			"tools":       []any{map[string]any{"type": "function", "function": map[string]any{"name": "ping", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}}}},
			"tool_choice": map[string]any{"type": "function", "function": map[string]any{"name": "ping"}},
			"messages":    []any{map[string]any{"role": "user", "content": "现代具名"}},
		})
		if recMod.Code != http.StatusOK || !strings.Contains(recMod.Body.String(), `"tool_calls"`) || !strings.Contains(recMod.Body.String(), `"finish_reason":"tool_calls"`) {
			t.Fatalf("OpenAI 现代 tools 演练应返回 tool_calls: %d %s", recMod.Code, recMod.Body.String())
		}
		recNone := post("/v1/chat/completions", map[string]any{
			"model":       "org/sim-33",
			"tools":       []any{map[string]any{"type": "function", "function": map[string]any{"name": "ping", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}}}},
			"tool_choice": "none",
			"messages":    []any{map[string]any{"role": "user", "content": "现代none"}},
		})
		if recNone.Code != http.StatusOK || !strings.Contains(recNone.Body.String(), `"finish_reason":"stop"`) || strings.Contains(recNone.Body.String(), `"tool_calls"`) {
			t.Fatalf("OpenAI 现代 none 不应输出 tool_calls: %d %s", recNone.Code, recNone.Body.String())
		}
		recBad := post("/v1/chat/completions", map[string]any{
			"model":         "org/sim-33",
			"functions":     []any{map[string]any{"name": "ping", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}}},
			"function_call": map[string]any{"name": "unknown_fn"},
			"messages":      []any{map[string]any{"role": "user", "content": "非法旧版具名"}},
		})
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("未声明旧版具名函数必须返回 400，实际 %d %s", recBad.Code, recBad.Body.String())
		}
	})

	if providerHits.Load() != 0 {
		t.Fatalf("ModeSimulation 演练全程不得调用上游 provider，实际命中 %d 次", providerHits.Load())
	}
}

// syntheticSlidingSharedLimiter 模拟严格遵循 bus.SharedSlidingRateLimiter 的共享限流器，
// 与可控时钟共享时间轴，用于与本地环形滑动窗口做逐事件对照并注入故障降级/恢复。
type syntheticSlidingSharedLimiter struct {
	mu      sync.Mutex
	nowFn   func() time.Time
	failErr error
	samples map[string][]int64
}

func (l *syntheticSlidingSharedLimiter) IncrWindow(_ context.Context, _ string, _ time.Duration) (int64, time.Duration, error) {
	return 0, 0, errors.New("应优先走 AllowSlidingWindow")
}

func (l *syntheticSlidingSharedLimiter) AllowSlidingWindow(_ context.Context, key string, limit int, window time.Duration) (bool, time.Duration, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failErr != nil {
		return false, 0, l.failErr
	}
	nowMs := l.nowFn().UnixMilli()
	winMs := window.Milliseconds()
	arr := l.samples[key]
	if len(arr) > 0 && arr[len(arr)-1] > nowMs {
		nowMs = arr[len(arr)-1]
	}
	cutoff := nowMs - winMs
	kept := arr[:0]
	for _, ts := range arr {
		if ts >= cutoff {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= limit {
		oldest := kept[len(kept)-limit]
		waitMs := (oldest + winMs) - nowMs
		if waitMs < 1 {
			waitMs = 1
		}
		if waitMs > winMs {
			waitMs = winMs
		}
		l.samples[key] = kept
		return false, time.Duration(waitMs) * time.Millisecond, nil
	}
	kept = append(kept, nowMs)
	l.samples[key] = kept
	return true, 0, nil
}

// TestS94Issue34LocalVsSharedSlidingWindowParity 覆盖议题 #34：
// 在完全相同的合成请求时间序列、跨分钟边界、配额变更与 Redis 抖动降级恢复场景下，
// 验证网关本地模式与共享滑动窗口模式的准入与 Retry-After 行为严格一致。
func TestS94Issue34LocalVsSharedSlidingWindowParity(t *testing.T) {
	var clkMu sync.Mutex
	base := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	curNow := base
	getNow := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return curNow
	}
	setOffset := func(d time.Duration) {
		clkMu.Lock()
		curNow = base.Add(d)
		clkMu.Unlock()
	}

	localStore := openGatewayInternalTestStore(t, "gw_s94_rpm_local.db")
	localSvc := NewService(localStore, WithDefaultMode(core.ModeSimulation))
	localSvc.rpmNowFn = getNow

	sharedStore := openGatewayInternalTestStore(t, "gw_s94_rpm_shared.db")
	sharedLimiter := &syntheticSlidingSharedLimiter{nowFn: getNow, samples: make(map[string][]int64)}
	sharedSvc := NewService(sharedStore, WithDefaultMode(core.ModeSimulation), WithSharedRateCounter(sharedLimiter))
	sharedSvc.rpmNowFn = getNow

	type step struct {
		offset time.Duration
		limit  int
		wantOK bool
		wantRA int
	}
	// 覆盖窗口起点、跨固定分钟边界（61s 仍受 10s+50s 约束）、最早样本滑出（70.5s）、配额动态下调（limit 2->1）
	steps := []step{
		{offset: 10 * time.Second, limit: 2, wantOK: true, wantRA: 0},
		{offset: 50 * time.Second, limit: 2, wantOK: true, wantRA: 0},
		{offset: 61 * time.Second, limit: 2, wantOK: false, wantRA: 9},
		{offset: 65 * time.Second, limit: 2, wantOK: false, wantRA: 5},
		{offset: 70*time.Second + 500*time.Millisecond, limit: 2, wantOK: true, wantRA: 0},
		{offset: 75 * time.Second, limit: 1, wantOK: false, wantRA: 56}, // 需等 70.5s+60s-75s=55.5s -> ceil=56s
		{offset: 111 * time.Second, limit: 2, wantOK: true, wantRA: 0},  // 50s 已滑出，仅剩 70.5s，放行 1 次
	}

	for idx, st := range steps {
		setOffset(st.offset)
		lok, lra := localSvc.allowRPM("k-parity", st.limit)
		sok, sra := sharedSvc.allowRPM("k-parity", st.limit)
		if lok != st.wantOK || lra != st.wantRA {
			t.Fatalf("步骤 %d 本地滑动窗口不符: got=(%v,%d) want=(%v,%d)", idx, lok, lra, st.wantOK, st.wantRA)
		}
		if sok != lok || sra != lra {
			t.Fatalf("步骤 %d 共享滑动窗口与本地语义分裂: local=(%v,%d) shared=(%v,%d)", idx, lok, lra, sok, sra)
		}
	}

	// 验证共享限流抖动自动回退本地窗口，且冷却到期后单飞探活自动恢复共享路径。
	sharedLimiter.mu.Lock()
	sharedLimiter.failErr = errors.New("redis connection reset")
	sharedLimiter.mu.Unlock()
	setOffset(200 * time.Second)
	okDegraded, _ := sharedSvc.allowRPM("k-fallback", 2)
	if !okDegraded {
		t.Fatal("共享限流故障时必须优雅回退进程内滑动窗口放行")
	}
	sharedLimiter.mu.Lock()
	sharedLimiter.failErr = nil
	sharedLimiter.mu.Unlock()
	// 推进超过 20 秒冷却期，触发恢复并走共享计数
	setOffset(225 * time.Second)
	okRecovered, _ := sharedSvc.allowRPM("k-fallback", 1)
	if !okRecovered {
		t.Fatal("共享限流恢复后首次应放行")
	}
	okSecond, raSecond := sharedSvc.allowRPM("k-fallback", 1)
	if okSecond || raSecond != 60 {
		t.Fatalf("恢复走共享路径后超限应拒绝且 Retry-After=60，实际 ok=%v ra=%d", okSecond, raSecond)
	}
}

var (
	_ chi.Router
	_ = io.EOF
)
