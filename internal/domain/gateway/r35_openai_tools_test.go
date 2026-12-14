// 包 gateway 的 OpenAI 兼容协议工具与函数调用全链路端到端单元测试。
package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

func postOpenAIChat(t *testing.T, router http.Handler, apiKey, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestR35OpenAIRequestToolsAndFunctionsNormalization(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)

	var hits atomic.Int32
	var lastReq map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		lastReq = nil
		_ = json.Unmarshal(raw, &lastReq)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","choices":[{"index":0,"message":{"role":"assistant","content":"已收到"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`)
	}))
	defer up.Close()

	h.seedDeployment(t, "node-req-norm", "G4", up.URL, "org/qwen-tool", "openai-chat", "live", "{}", 10, 500)

	t.Run("空工具列表自动清理孤立选择策略与并发开关", func(t *testing.T) {
		rec := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-tool",
			"messages":[{"role":"user","content":"你好"}],
			"tools":[],
			"tool_choice":"auto",
			"parallel_tool_calls":true,
			"stream":null
		}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
		}
		for _, k := range []string{"tools", "tool_choice", "parallel_tool_calls", "stream"} {
			if _, exists := lastReq[k]; exists {
				t.Errorf("发往上游不应残留空/孤立字段 %s: %+v", k, lastReq)
			}
		}
	})

	t.Run("空工具列表搭配必填或具名选择策略前置拦截400", func(t *testing.T) {
		before := hits.Load()
		for _, tc := range []string{`"required"`, `{"type":"function","function":{"name":"get_weather"}}`} {
			rec := postOpenAIChat(t, h.router, apiKey, `{
				"model":"org/qwen-tool",
				"messages":[{"role":"user","content":"查天气"}],
				"tools":[],
				"tool_choice":`+tc+`
			}`)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_tool_choice") {
				t.Fatalf("tc=%s 期望 400 invalid_tool_choice，实际 %d: %s", tc, rec.Code, rec.Body.String())
			}
		}
		if hits.Load() != before {
			t.Fatalf("前置拦截失败，请求误穿透到上游 %d 次", hits.Load()-before)
		}
	})

	t.Run("旧版函数定义升级为标准工具并补齐空参数与对象选择归一化", func(t *testing.T) {
		rec := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-tool",
			"messages":[{"role":"user","content":"查北京天气"}],
			"functions":[{"name":"get_weather","description":"查天气"}],
			"function_call":{"name":"get_weather"}
		}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
		}
		if _, exists := lastReq["functions"]; exists {
			t.Errorf("旧版 functions 字段未清理: %+v", lastReq)
		}
		if _, exists := lastReq["function_call"]; exists {
			t.Errorf("旧版 function_call 字段未清理: %+v", lastReq)
		}
		tools, ok := lastReq["tools"].([]any)
		if !ok || len(tools) != 1 {
			t.Fatalf("未转换为标准 tools: %+v", lastReq["tools"])
		}
		t0 := tools[0].(map[string]any)
		fn := t0["function"].(map[string]any)
		params := fn["parameters"].(map[string]any)
		if t0["type"] != "function" || fn["name"] != "get_weather" || params["type"] != "object" {
			t.Fatalf("工具定义补齐异常: %+v", t0)
		}
		tcMap, ok := lastReq["tool_choice"].(map[string]any)
		if !ok || tcMap["type"] != "function" || tcMap["function"].(map[string]any)["name"] != "get_weather" {
			t.Fatalf("function_call 未转为标准 tool_choice: %+v", lastReq["tool_choice"])
		}
	})

	t.Run("扁平工具选择与缺失type和空parameters规范化", func(t *testing.T) {
		rec := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-tool",
			"messages":[{"role":"user","content":"执行巡检"}],
			"tools":[{"function":{"name":"health_check","parameters":{},"strict":null}},{"name":"ping_host"}],
			"tool_choice":{"type":"function","name":"ping_host"}
		}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
		}
		tools := lastReq["tools"].([]any)
		for i, item := range tools {
			tm := item.(map[string]any)
			fn := tm["function"].(map[string]any)
			params := fn["parameters"].(map[string]any)
			if tm["type"] != "function" || params["type"] != "object" || params["properties"] == nil {
				t.Fatalf("tools[%d] 规范化失败: %+v", i, tm)
			}
			if _, hasStrict := fn["strict"]; hasStrict {
				t.Fatalf("tools[%d] 显式 null strict 未删除: %+v", i, fn)
			}
		}
		tcMap := lastReq["tool_choice"].(map[string]any)
		if tcMap["type"] != "function" || tcMap["function"].(map[string]any)["name"] != "ping_host" {
			t.Fatalf("扁平 tool_choice 归一化失败: %+v", tcMap)
		}
	})

	t.Run("非法流标记空消息未声明具名工具与非法严格类型前置400", func(t *testing.T) {
		before := hits.Load()
		cases := []struct {
			name, body, wantCode string
		}{
			{"缺少消息", `{"model":"org/qwen-tool","messages":[]}`, "missing_messages"},
			{"非布尔流参数", `{"model":"org/qwen-tool","stream":"true","messages":[{"role":"user","content":"hi"}]}`, "invalid_stream"},
			{"未声明具名工具", `{"model":"org/qwen-tool","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"a"}}],"tool_choice":{"type":"function","function":{"name":"b"}}}`, "invalid_tool_choice"},
			{"非法严格标志类型", `{"model":"org/qwen-tool","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"a","strict":"yes"}}]}`, "invalid_tools"},
		}
		for _, tc := range cases {
			rec := postOpenAIChat(t, h.router, apiKey, tc.body)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.wantCode) {
				t.Errorf("%s 期望 400 %s，实际 %d: %s", tc.name, tc.wantCode, rec.Code, rec.Body.String())
			}
		}
		if hits.Load() != before {
			t.Fatalf("前置校验未拦截非法请求，穿透上游 %d 次", hits.Load()-before)
		}
	})
}

func TestR35OpenAIHistoryMessagesRepair(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)

	var lastReq map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lastReq = nil
		_ = json.Unmarshal(raw, &lastReq)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c-hist","choices":[{"index":0,"message":{"role":"assistant","content":"完成"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":4}}`)
	}))
	defer up.Close()
	h.seedDeployment(t, "node-hist", "G4", up.URL, "org/qwen-hist", "openai-chat", "live", "{}", 10, 500)

	// 构造涵盖多轮异常的复杂历史：
	// 1. 开头孤儿 role:tool -> 降级为 user 上下文
	// 2. 旧版 assistant.function_call + role:function -> 升级为 tool_calls + role:tool 并配对
	// 3. 多工具调用缺 id/type、arguments 为对象和空串、content:null，且回执乱序、数组/对象 content、缺失一个回执
	body := `{
		"model":"org/qwen-hist",
		"messages":[
			{"role":"tool","tool_call_id":"orphan_0","content":"意外残留回执"},
			{"role":"user","content":"先查旧版函数"},
			{"role":"assistant","content":null,"function_call":{"name":"legacy_fn","arguments":{"k":1}}},
			{"role":"function","name":"legacy_fn","content":{"ok":true}},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":"c_first","function":{"name":"tool_a","arguments":{"city":"上海"}}},
				{"function":{"name":"tool_b","arguments":""}},
				{"id":"c_null_str","function":{"name":"tool_c","arguments":"null"}}
			]},
			{"role":"tool","name":"tool_b","content":[{"type":"text","text":"结果B"}]},
			{"role":"tool","tool_call_id":"c_null_str","content":"结果C"},
			{"role":"user","content":"继续下一步"}
		]
	}`
	rec := postOpenAIChat(t, h.router, apiKey, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
	}

	msgs, ok := lastReq["messages"].([]any)
	if !ok {
		t.Fatalf("上游未收到 messages: %+v", lastReq)
	}
	// 预期顺序：
	// [0] user（孤儿 tool 降级）
	// [1] user（先查旧版函数）
	// [2] assistant（旧版 function_call 升级为 tool_calls，content=""）
	// [3] tool（legacy_fn，tool_call_id 与 [2] 一致，content 为 JSON 字符串）
	// [4] assistant（3 个 tool_calls：c_first、自动补的 id、c_null_str，arguments 均规范为合法 JSON 对象串）
	// [5] tool（补齐的 tool_b 回执，匹配第 2 个调用且在 [6] 前按序对齐）
	// [6] tool（c_null_str 回执，匹配第 3 个调用）
	// [7] tool（缺失的 c_first 自动补齐取消占位回执）
	// [8] user（继续下一步）
	if len(msgs) != 9 {
		t.Fatalf("期望修复后 9 条消息，实际 %d 条: %+v", len(msgs), msgs)
	}
	m0 := msgs[0].(map[string]any)
	if m0["role"] != "user" || !strings.Contains(m0["content"].(string), "意外残留回执") {
		t.Fatalf("孤儿 tool 未降级为 user 上下文: %+v", m0)
	}
	m2 := msgs[2].(map[string]any)
	legacyTCs := m2["tool_calls"].([]any)
	legacyID := legacyTCs[0].(map[string]any)["id"].(string)
	if m2["content"] != "" || legacyID == "" || m2["function_call"] != nil {
		t.Fatalf("旧版 assistant.function_call 升级异常: %+v", m2)
	}
	m3 := msgs[3].(map[string]any)
	if m3["role"] != "tool" || m3["tool_call_id"] != legacyID || m3["content"] != `{"ok":true}` {
		t.Fatalf("旧版 role:function 升级或对象化 content 序列化异常: %+v", m3)
	}
	m4 := msgs[4].(map[string]any)
	tcs4 := m4["tool_calls"].([]any)
	tc4a := tcs4[0].(map[string]any)
	tc4b := tcs4[1].(map[string]any)
	tc4c := tcs4[2].(map[string]any)
	if m4["content"] != "" || tc4a["type"] != "function" || tc4a["function"].(map[string]any)["arguments"] != `{"city":"上海"}` {
		t.Fatalf("assistant 第 1 个 tool_call 规范化异常: %+v", tc4a)
	}
	if tc4b["id"].(string) == "" || tc4b["type"] != "function" || tc4b["function"].(map[string]any)["arguments"] != "{}" {
		t.Fatalf("assistant 第 2 个 tool_call 规范化异常: %+v", tc4b)
	}
	if tc4c["id"] != "c_null_str" || tc4c["type"] != "function" || tc4c["function"].(map[string]any)["arguments"] != "{}" {
		t.Fatalf("历史字面量 null 字符串参数未归一为空对象: %+v", tc4c)
	}
	// 确认回执按序对齐：tool_b 配对 tc4b.id 并展平、c_null_str 配对、悬空的 c_first 自动补齐取消占位。
	m5 := msgs[5].(map[string]any)
	m6 := msgs[6].(map[string]any)
	m7 := msgs[7].(map[string]any)
	if m5["role"] != "tool" || m5["tool_call_id"] != tc4b["id"] || m5["content"] != "结果B" {
		t.Fatalf("缺失 tool_call_id 的 tool 回执未按 name 回填并展平: %+v", m5)
	}
	if m6["role"] != "tool" || m6["tool_call_id"] != "c_null_str" || m6["content"] != "结果C" {
		t.Fatalf("c_null_str 回执配对异常: %+v", m6)
	}
	if m7["role"] != "tool" || m7["tool_call_id"] != "c_first" || !strings.Contains(m7["content"].(string), "已取消") {
		t.Fatalf("悬空 tool_call 未自动补齐取消占位回执: %+v", m7)
	}
}

func TestR35InlineMediaOnlyNoFalsePositive(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	apiKey := createTestAPIKey(t, h)
	h.seedDeployment(t, "node-media-guard", "G4", "http://example.test", "demo", "openai-chat", "simulation", "{}", 10, 500)

	// 合法结构化输出定义、元数据及对象化工具回执不得被误杀。
	allowBodies := []string{
		`{"model":"demo","messages":[{"role":"user","content":"提取商品"}],"response_format":{"type":"json_schema","json_schema":{"name":"item","schema":{"type":"object","properties":{"image_url":{"type":"string"},"audio_url":{"type":"string"},"video_url":{"type":"string"}}}}}}`,
		`{"model":"demo","messages":[{"role":"user","content":"结构化"}],"guided_json":{"type":"object","properties":{"image_url":{"type":"string"}}}}`,
		`{"model":"demo","messages":[{"role":"user","content":"带元数据"}],"metadata":{"source":{"type":"url","url":"https://docs.example.test/spec"}}}`,
		`{"model":"demo","messages":[{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"fetch","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":{"image_url":"https://cdn.example.test/a.png","title":"图"}}]}`,
	}
	for i, body := range allowBodies {
		rec := postOpenAIChat(t, h.router, apiKey, body)
		if rec.Code != http.StatusOK {
			t.Errorf("合法用例 %d 被误拦截 %d: %s", i, rec.Code, rec.Body.String())
		}
	}

	// 真实外部媒体 URL 仍必须严格拦截 400。
	denyBodies := []string{
		`{"model":"demo","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://evil.example.test/a.png"}}]}]}`,
		`{"model":"demo","messages":[{"role":"user","content":[{"type":"tool_result","content":[{"image_url":"https://evil.example.test/b.png"}]}]}]}`,
		`{"model":"demo","messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://evil.example.test/c.png"}}]}]}`,
	}
	for i, body := range denyBodies {
		rec := postOpenAIChat(t, h.router, apiKey, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("非法外部媒体用例 %d 未被拦截 400，实际 %d: %s", i, rec.Code, rec.Body.String())
		}
	}
}

func TestR35OpenAIUnaryToolCallsNormalizeAndFallback(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)

	var replyJSON string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, replyJSON)
	}))
	defer up.Close()
	h.seedDeployment(t, "node-unary-tc", "G4", up.URL, "org/qwen-unary", "openai-chat", "live", "{}", 10, 500)

	t.Run("畸形tool_calls补齐id与type并修复双层转义和尾噪及finish_reason", func(t *testing.T) {
		replyJSON = `{
			"id":"cmpl-malformed",
			"choices":[{
				"index":0,
				"finish_reason":"stop",
				"message":{
					"role":"assistant",
					"content":"",
					"tool_calls":[
						{"function":{"name":"get_weather","arguments":"\"{\\\"city\\\":\\\"北京\\\"}\""}},
						{"id":"","function":{"name":"get_time","arguments":""}},
						{"function":{"name":"calc","arguments":"{\"x\":1}</tool_call>"}},
						{"function":{"name":"noop","arguments":"null"}}
					]
				}
			}],
			"usage":{"prompt_tokens":12,"completion_tokens":15}
		}`
		rec := postOpenAIChat(t, h.router, apiKey, `{"model":"org/qwen-unary","messages":[{"role":"user","content":"查信息"}]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		ch0 := out["choices"].([]any)[0].(map[string]any)
		if ch0["finish_reason"] != "tool_calls" {
			t.Fatalf("finish_reason 应修正为 tool_calls，实际 %v", ch0["finish_reason"])
		}
		tcs := ch0["message"].(map[string]any)["tool_calls"].([]any)
		wantArgs := []string{`{"city":"北京"}`, `{}`, `{"x":1}`, `{}`}
		for i, want := range wantArgs {
			tc := tcs[i].(map[string]any)
			if strings.TrimSpace(tc["id"].(string)) == "" || tc["type"] != "function" {
				t.Errorf("tool_calls[%d] 缺 id 或 type: %+v", i, tc)
			}
			gotArg := tc["function"].(map[string]any)["arguments"].(string)
			if gotArg != want {
				t.Errorf("tool_calls[%d] arguments=%q，期望 %q", i, gotArg, want)
			}
		}
	})

	t.Run("正文与思考泄露tool_call标签按白名单兜底提取", func(t *testing.T) {
		replyJSON = `{
			"id":"cmpl-tag",
			"choices":[{
				"index":0,
				"finish_reason":"stop",
				"message":{
					"role":"assistant",
					"content":"我先查询一下\n<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"上海\"}}</tool_call>\n<tool_call><function=get_time><parameter=tz>UTC+8</parameter></function></tool_call>"
				}
			}]
		}`
		reqBody := `{
			"model":"org/qwen-unary",
			"messages":[{"role":"user","content":"上海天气和时间"}],
			"tools":[
				{"type":"function","function":{"name":"get_weather"}},
				{"type":"function","function":{"name":"get_time"}}
			]
		}`
		rec := postOpenAIChat(t, h.router, apiKey, reqBody)
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		ch0 := out["choices"].([]any)[0].(map[string]any)
		msg := ch0["message"].(map[string]any)
		if ch0["finish_reason"] != "tool_calls" {
			t.Fatalf("兜底提取后 finish_reason 应为 tool_calls，实际 %v", ch0["finish_reason"])
		}
		if strings.Contains(msg["content"].(string), "<tool_call>") {
			t.Fatalf("正文残留未剥离的 <tool_call> 标签: %q", msg["content"])
		}
		tcs := msg["tool_calls"].([]any)
		if len(tcs) != 2 {
			t.Fatalf("期望提取 2 个工具调用，实际 %d: %+v", len(tcs), tcs)
		}
		if tcs[0].(map[string]any)["function"].(map[string]any)["name"] != "get_weather" ||
			tcs[1].(map[string]any)["function"].(map[string]any)["name"] != "get_time" {
			t.Fatalf("提取工具名称不符: %+v", tcs)
		}

		// 反向用例：未传 tools 时，正文中的 <tool_call> 示例绝不得被改写。
		recPlain := postOpenAIChat(t, h.router, apiKey, `{"model":"org/qwen-unary","messages":[{"role":"user","content":"举例说明标签格式"}]}`)
		var plainOut map[string]any
		_ = json.Unmarshal(recPlain.Body.Bytes(), &plainOut)
		plainCh := plainOut["choices"].([]any)[0].(map[string]any)
		if plainCh["finish_reason"] != "stop" || plainCh["message"].(map[string]any)["tool_calls"] != nil {
			t.Fatalf("未传 tools 时误改写了普通正文中的标签: %+v", plainCh)
		}
	})

	t.Run("正文为空且思考字段尾部泄露tool_call可兜底提取", func(t *testing.T) {
		replyJSON = `{
			"id":"cmpl-reason-tag",
			"choices":[{
				"index":0,
				"finish_reason":"stop",
				"message":{
					"role":"assistant",
					"content":"",
					"reasoning_content":"先查天气\n<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"深圳\"}}</tool_call>"
				}
			}]
		}`
		rec := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-unary",
			"messages":[{"role":"user","content":"深圳天气"}],
			"tools":[{"type":"function","function":{"name":"get_weather"}}]
		}`)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		ch0 := out["choices"].([]any)[0].(map[string]any)
		msg := ch0["message"].(map[string]any)
		tcs, ok := msg["tool_calls"].([]any)
		if !ok || len(tcs) != 1 || ch0["finish_reason"] != "tool_calls" {
			t.Fatalf("思考字段泄露标签未兜底提取: %+v", ch0)
		}
		if strings.Contains(msg["reasoning_content"].(string), "<tool_call>") || strings.Contains(msg["reasoning"].(string), "<tool_call>") {
			t.Fatalf("思考字段未同步剥离标签: %+v", msg)
		}
	})
}

func TestR35OpenAIStreamToolCallsNormalizeAndFallback(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)

	var streamFrames []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for _, f := range streamFrames {
			_, _ = io.WriteString(w, "data: "+f+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer up.Close()
	h.seedDeployment(t, "node-stream-tc", "G4", up.URL, "org/qwen-stream", "openai-chat", "live", "{}", 10, 500)

	// 辅助聚合器：按标准 OpenAI SDK 增量 += 规则重组流式 tool_calls。
	parseOpenAISSE := func(raw string) (text string, calls map[int]map[string]string, finishReason string) {
		calls = make(map[int]map[string]string)
		var textBuf strings.Builder
		for _, line := range strings.Split(raw, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "" || payload == "[DONE]" {
				continue
			}
			var chunk map[string]any
			if json.Unmarshal([]byte(payload), &chunk) != nil {
				continue
			}
			choices, _ := chunk["choices"].([]any)
			for _, ci := range choices {
				ch := ci.(map[string]any)
				if fr, _ := ch["finish_reason"].(string); fr != "" {
					finishReason = fr
				}
				delta, _ := ch["delta"].(map[string]any)
				if c, _ := delta["content"].(string); c != "" {
					textBuf.WriteString(c)
				}
				if tcs, ok := delta["tool_calls"].([]any); ok {
					for _, ti := range tcs {
						tc := ti.(map[string]any)
						idx := int(tc["index"].(float64))
						acc, exists := calls[idx]
						if !exists {
							acc = map[string]string{}
							calls[idx] = acc
						}
						if id, _ := tc["id"].(string); id != "" {
							acc["id"] += id
						}
						if typ, _ := tc["type"].(string); typ != "" {
							acc["type"] += typ
						}
						if fn, ok := tc["function"].(map[string]any); ok {
							if n, _ := fn["name"].(string); n != "" {
								acc["name"] += n
							}
							if a, _ := fn["arguments"].(string); a != "" {
								acc["arguments"] += a
							}
						}
					}
				}
			}
		}
		return textBuf.String(), calls, finishReason
	}

	t.Run("流式缺type与重复name防拼接与同index换新id拆槽与无参补空对象及纯工具词元计数", func(t *testing.T) {
		streamFrames = []string{
			// 槽 0：缺 type，首帧 arguments 为 null
			`{"id":"s1","model":"org/qwen-stream","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_w","function":{"name":"get_weather","arguments":null}}]},"finish_reason":null}]}`,
			// 槽 0 续传：上游重复发了 id 和相同 name（不得拼成 get_weatherget_weather！）
			`{"id":"s1","model":"org/qwen-stream","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_w","function":{"name":"get_weather","arguments":"{\"city\":\"东京\"}"}}]},"finish_reason":null}]}`,
			// 槽 1：上游复用 index:0 但换了新 id，且无参未吐 arguments
			`{"id":"s1","model":"org/qwen-stream","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_ping","function":{"name":"ping","arguments":""}}]},"finish_reason":null}]}`,
			// 上游误标 finish_reason:"stop" 且未返回 usage
			`{"id":"s1","model":"org/qwen-stream","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		}
		rec := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-stream",
			"stream":true,
			"messages":[{"role":"user","content":"查东京天气并探活"}],
			"tools":[{"type":"function","function":{"name":"get_weather"}},{"type":"function","function":{"name":"ping"}}]
		}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
		}
		_, calls, fr := parseOpenAISSE(rec.Body.String())
		if fr != "tool_calls" {
			t.Fatalf("流式 finish_reason 应修正为 tool_calls，实际 %q\n%s", fr, rec.Body.String())
		}
		if len(calls) != 2 {
			t.Fatalf("期望拆分出 2 个工具槽位，实际 %d: %+v", len(calls), calls)
		}
		if calls[0]["id"] != "call_w" || calls[0]["type"] != "function" || calls[0]["name"] != "get_weather" || calls[0]["arguments"] != `{"city":"东京"}` {
			t.Fatalf("槽位 0 拼接结果异常（疑重复拼接或缺失字段）: %+v", calls[0])
		}
		if calls[1]["id"] != "call_ping" || calls[1]["type"] != "function" || calls[1]["name"] != "ping" || calls[1]["arguments"] != `{}` {
			t.Fatalf("槽位 1 拆槽或无参补 {} 异常: %+v", calls[1])
		}
		// 校验纯工具调用流无上游 usage 时，网关日志不再记 0 输出词元，且输入词元包含 tools。
		logs, err := h.gwSvc.ListRequests(context.Background(), 5)
		if err != nil || len(logs) == 0 {
			t.Fatalf("读取日志失败: %v", err)
		}
		if logs[0].CompletionTokens <= 0 || logs[0].PromptTokens <= 5 {
			t.Fatalf("纯工具流词元估算异常: prompt=%d completion=%d", logs[0].PromptTokens, logs[0].CompletionTokens)
		}
	})

	t.Run("流式缺少finish_reason时在DONE前自动补发tool_calls终结帧", func(t *testing.T) {
		streamFrames = []string{
			`{"id":"s2","model":"org/qwen-stream","choices":[{"index":0,"delta":{"tool_calls":[{"function":{"name":"ping","arguments":"{}"}}]},"finish_reason":null}]}`,
		}
		rec := postOpenAIChat(t, h.router, apiKey, `{"model":"org/qwen-stream","stream":true,"messages":[{"role":"user","content":"ping"}]}`)
		_, calls, fr := parseOpenAISSE(rec.Body.String())
		if fr != "tool_calls" || len(calls) != 1 || calls[0]["id"] == "" || calls[0]["type"] != "function" {
			t.Fatalf("缺少 index/id/finish_reason 时流式补齐失败: fr=%q calls=%+v\n%s", fr, calls, rec.Body.String())
		}
	})

	t.Run("流式跨帧拆分的双tool_call标签实时转结构化工具调用且未闭合标签不丢字", func(t *testing.T) {
		streamFrames = []string{
			`{"id":"s3","model":"org/qwen-stream","choices":[{"index":0,"delta":{"content":"准备调用<tool"},"finish_reason":null}]}`,
			`{"id":"s3","model":"org/qwen-stream","choices":[{"index":0,"delta":{"content":"_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"杭州\"}}</tool_call>"},"finish_reason":null}]}`,
			`{"id":"s3","model":"org/qwen-stream","choices":[{"index":0,"delta":{"content":"<tool_call>{\"name\":\"ping\",\"arguments\":{}}</tool_call>尾注<tool_call>未完"},"finish_reason":null}]}`,
			`{"id":"s3","model":"org/qwen-stream","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		}
		rec := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-stream",
			"stream":true,
			"messages":[{"role":"user","content":"查杭州并探活"}],
			"tools":[{"type":"function","function":{"name":"get_weather"}},{"type":"function","function":{"name":"ping"}}]
		}`)
		text, calls, fr := parseOpenAISSE(rec.Body.String())
		if fr != "tool_calls" || len(calls) != 2 {
			t.Fatalf("流式标签兜底解析失败: fr=%q calls=%+v text=%q\n%s", fr, calls, text, rec.Body.String())
		}
		if calls[0]["name"] != "get_weather" || calls[0]["arguments"] != `{"city":"杭州"}` ||
			calls[1]["name"] != "ping" || calls[1]["arguments"] != `{}` {
			t.Fatalf("流式提取工具内容不符: %+v", calls)
		}
		if !strings.Contains(text, "准备调用") || !strings.Contains(text, "尾注<tool_call>未完") {
			t.Fatalf("正常文本或未闭合尾段丢失: %q", text)
		}
	})
}

func TestR35ToolingErrorDiagnosticsAndTuning(t *testing.T) {
	t.Run("上游422校验数组提取与工具未启用和模板错误中文指引", func(t *testing.T) {
		vllmAutoErr := gateway.ClassifyUpstreamHTTPStatus("对话推理引擎", 400, []byte(`{"error":{"message":"\"auto\" tool choice requires --enable-auto-tool-choice and --tool-call-parser to be set"}}`))
		if vllmAutoErr.ErrorCode != "tool_calling_not_enabled" || vllmAutoErr.ShouldTripCircuit || !strings.Contains(vllmAutoErr.Message, "--enable-auto-tool-choice") {
			t.Fatalf("vLLM 缺工具解析器分类失败: %+v", vllmAutoErr)
		}

		llamaJinjaErr := gateway.ClassifyUpstreamHTTPStatus("对话推理引擎", 500, []byte(`{"error":{"message":"tools param requires --jinja flag"}}`))
		if llamaJinjaErr.ErrorCode != "tool_calling_not_enabled" || llamaJinjaErr.ShouldTripCircuit || !strings.Contains(llamaJinjaErr.Message, "--jinja") {
			t.Fatalf("llama-server 缺 --jinja 分类失败: %+v", llamaJinjaErr)
		}

		tmplErr := gateway.ClassifyUpstreamHTTPStatus("对话推理引擎", 400, []byte(`{"error":{"message":"Error applying chat template: Conversation roles must alternate"}}`))
		if tmplErr.ErrorCode != "chat_template_error" || !strings.Contains(tmplErr.Message, "聊天模板") {
			t.Fatalf("模板渲染错误分类失败: %+v", tmplErr)
		}

		longInput := strings.Repeat("填充数据", 200)
		pydantic422 := `{"detail":[{"type":"string_type","loc":["body","messages",1,"tool_calls",0,"function","arguments"],"msg":"Input should be a valid string","input":"` + longInput + `"}]}`
		err422 := gateway.ClassifyUpstreamHTTPStatus("对话推理引擎", 422, []byte(pydantic422))
		if !strings.Contains(err422.Message, "body.messages.1.tool_calls.0.function.arguments") || !strings.Contains(err422.Message, "Input should be a valid string") {
			t.Fatalf("422 detail 数组未能提取精确字段路径与原因: %+v", err422)
		}
		if err422.ErrorCode != "invalid_tool_request" {
			t.Fatalf("422 工具参数错误码期望 invalid_tool_request，实际 %s", err422.ErrorCode)
		}
	})

	t.Run("流式内嵌BadRequestError保留精确错误码且绝不误熔断健康节点", func(t *testing.T) {
		h := newGatewayHarness(t, core.ModeLive)
		apiKey := createTestAPIKey(t, h)
		thr := 1
		_, _ = h.gwSvc.UpdateConfig(context.Background(), gateway.GatewayConfigPatchInput{CircuitBreakerThreshold: &thr})

		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"error":{"type":"BadRequestError","message":"\"auto\" tool choice requires --enable-auto-tool-choice and --tool-call-parser"}}`+"\n\n")
		}))
		defer up.Close()
		h.seedDeployment(t, "node-stream-badreq", "G4", up.URL, "org/no-parser", "openai-chat", "live", "{}", 10, 500)

		rec := postOpenAIChat(t, h.router, apiKey, `{"model":"org/no-parser","stream":true,"messages":[{"role":"user","content":"查天气"}]}`)
		body := rec.Body.String()
		if !strings.Contains(body, `"code":"tool_calling_not_enabled"`) || !strings.Contains(body, "--enable-auto-tool-choice") {
			t.Fatalf("流式错误未透传精确错误码或中文指引: %s", body)
		}
		if h.gwSvc.IsCircuitOpen("node-stream-badreq") {
			t.Fatal("流式内嵌 BadRequestError 误触发了节点熔断")
		}
	})

	t.Run("热调参数兼容gpt-oss禁思考枚举与强制工具调用防冲突且不误删工具字段", func(t *testing.T) {
		gptPayload := map[string]any{"model": "unsloth/gpt-oss-20b-GGUF", "messages": []any{}}
		gateway.ApplyTuningToChatPayload(gptPayload, &gateway.RuntimeTuning{ThinkingMode: "off"})
		ctk := gptPayload["chat_template_kwargs"].(map[string]any)
		if ctk["reasoning_effort"] != "low" || ctk["enable_thinking"] != false {
			t.Fatalf("gpt-oss 禁思考应映射为 low 与 false，实际 %+v", ctk)
		}

		qwenPayload := map[string]any{"model": "Qwen/Qwen4-35B", "messages": []any{}}
		gateway.ApplyTuningToChatPayload(qwenPayload, &gateway.RuntimeTuning{ThinkingMode: "off"})
		qctk := qwenPayload["chat_template_kwargs"].(map[string]any)
		if qctk["reasoning_effort"] != "none" || qctk["enable_thinking"] != false {
			t.Fatalf("常规模型禁思考应映射为 none 与 false，实际 %+v", qctk)
		}

		forcedPayload := map[string]any{
			"model":       "Qwen/Qwen4-35B",
			"tools":       []any{map[string]any{"type": "function", "function": map[string]any{"name": "run"}}},
			"tool_choice": "required",
		}
		gateway.ApplyTuningToChatPayload(forcedPayload, &gateway.RuntimeTuning{ThinkingMode: "on"})
		if _, hasCTK := forcedPayload["chat_template_kwargs"]; hasCTK {
			t.Fatalf("强制工具调用且未强覆写时不应注入 enable_thinking=true: %+v", forcedPayload)
		}
		if forcedPayload["tools"] == nil || forcedPayload["tool_choice"] != "required" {
			t.Fatalf("热调参数误改了工具字段: %+v", forcedPayload)
		}
	})

	t.Run("演练模式对强制tool_choice返回合规工具调用回显", func(t *testing.T) {
		h := newGatewayHarness(t, core.ModeSimulation)
		apiKey := createTestAPIKey(t, h)
		h.seedDeployment(t, "node-sim-tool", "G4", "http://example.test", "sim/qwen", "openai-chat", "simulation", "{}", 10, 500)

		reqBody := `{"model":"sim/qwen","messages":[{"role":"user","content":"测工具"}],"tools":[{"type":"function","function":{"name":"lookup"}}],"tool_choice":"required"}`
		recUnary := postOpenAIChat(t, h.router, apiKey, reqBody)
		if recUnary.Code != http.StatusOK || !strings.Contains(recUnary.Body.String(), `"finish_reason":"tool_calls"`) || !strings.Contains(recUnary.Body.String(), `"name":"lookup"`) {
			t.Fatalf("演练非流式强制工具回显异常: %d %s", recUnary.Code, recUnary.Body.String())
		}

		streamBody := bytes.NewBufferString(`{"model":"sim/qwen","stream":true,"messages":[{"role":"user","content":"测流式工具"}],"tools":[{"type":"function","function":{"name":"lookup"}}],"tool_choice":{"type":"function","function":{"name":"lookup"}}}`)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", streamBody)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		recStream := httptest.NewRecorder()
		h.router.ServeHTTP(recStream, req)
		if recStream.Code != http.StatusOK || !strings.Contains(recStream.Body.String(), `"finish_reason":"tool_calls"`) || !strings.Contains(recStream.Body.String(), `"name":"lookup"`) {
			t.Fatalf("演练流式强制工具回显异常: %d %s", recStream.Code, recStream.Body.String())
		}
	})
}
