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
	// [5] tool（缺失的 c_first 严格在原 0 号槽位自动补齐取消占位回执，符合议题 #32 原序对齐契约）
	// [6] tool（补齐的 tool_b 回执，原位匹配第 2 个调用）
	// [7] tool（c_null_str 回执，原位匹配第 3 个调用）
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
	// 确认回执严格按前序 assistant.tool_calls 原序对齐：c_first 原位补齐取消占位、tool_b 配对 tc4b.id 并展平、c_null_str 配对。
	m5 := msgs[5].(map[string]any)
	m6 := msgs[6].(map[string]any)
	m7 := msgs[7].(map[string]any)
	if m5["role"] != "tool" || m5["tool_call_id"] != "c_first" || !strings.Contains(m5["content"].(string), "已取消") {
		t.Fatalf("悬空 tool_call 未在原 0 号槽位自动补齐取消占位回执: %+v", m5)
	}
	if m6["role"] != "tool" || m6["tool_call_id"] != tc4b["id"] || m6["content"] != "结果B" {
		t.Fatalf("缺失 tool_call_id 的 tool 回执未按 name 回填并展平: %+v", m6)
	}
	if m7["role"] != "tool" || m7["tool_call_id"] != "c_null_str" || m7["content"] != "结果C" {
		t.Fatalf("c_null_str 回执配对异常: %+v", m7)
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

func TestR35OpenAILiveAuditL2ToL9Fixes(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)

	var lastReq map[string]any
	var replyMode string
	var replyUnary string
	var replyFrames []string
	var replyStatus int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lastReq = nil
		_ = json.Unmarshal(raw, &lastReq)
		if replyStatus >= 400 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(replyStatus)
			_, _ = io.WriteString(w, replyUnary)
			return
		}
		if replyMode == "stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			for _, f := range replyFrames {
				_, _ = io.WriteString(w, "data: "+f+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, replyUnary)
	}))
	defer up.Close()
	h.seedDeployment(t, "node-l2-l9", "G4", up.URL, "org/qwen-audit", "openai-chat", "live", "{}", 10, 500)

	t.Run("L2_禁止工具调用无工具历史直接剥离工具且有历史保留并附加文本约束", func(t *testing.T) {
		replyStatus = 200
		replyMode = "unary"
		replyUnary = `{"id":"l2","choices":[{"index":0,"message":{"role":"assistant","content":"直接回答"},"finish_reason":"stop"}]}`

		// 无工具交互历史：直接剥离 tools、tool_choice、parallel_tool_calls。
		rec1 := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-audit",
			"messages":[{"role":"user","content":"北京是哪国首都"}],
			"tools":[{"type":"function","function":{"name":"get_weather"}}],
			"tool_choice":"none",
			"parallel_tool_calls":true
		}`)
		if rec1.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec1.Code, rec1.Body.String())
		}
		for _, k := range []string{"tools", "tool_choice", "parallel_tool_calls"} {
			if _, exists := lastReq[k]; exists {
				t.Errorf("无工具历史下 tool_choice=none 应剥离 %s，实际残留: %+v", k, lastReq)
			}
		}

		// 旧版 function_call="none" 且无历史同样直接剥离。
		rec1b := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-audit",
			"messages":[{"role":"user","content":"你好"}],
			"functions":[{"name":"get_weather"}],
			"function_call":"none"
		}`)
		if rec1b.Code != http.StatusOK || lastReq["tools"] != nil || lastReq["tool_choice"] != nil {
			t.Fatalf("旧版 function_call=none 未剥离工具: code=%d req=%+v", rec1b.Code, lastReq)
		}

		// 历史含工具调用：保留 tools 与 tool_choice="none"，并向系统消息末尾附加自然语言回复约束。
		rec2 := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-audit",
			"messages":[
				{"role":"system","content":"你是助手。"},
				{"role":"user","content":"查上海天气"},
				{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"上海\"}"}}]},
				{"role":"tool","tool_call_id":"c1","content":"晴 25度"},
				{"role":"user","content":"用一句话总结"}
			],
			"tools":[{"type":"function","function":{"name":"get_weather"}}],
			"tool_choice":"none"
		}`)
		if rec2.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec2.Code, rec2.Body.String())
		}
		if lastReq["tool_choice"] != "none" || lastReq["tools"] == nil {
			t.Fatalf("含工具历史时应保留 tools 与 tool_choice=none: %+v", lastReq)
		}
		sysMsg := lastReq["messages"].([]any)[0].(map[string]any)["content"].(string)
		if !strings.Contains(sysMsg, "你是助手。") || !strings.Contains(sysMsg, "tool_choice=none") {
			t.Fatalf("含工具历史未向 system 附加禁止调工具约束: %q", sysMsg)
		}
	})

	t.Run("L3_旧版functions与function_call在非流式与流式完整回写function_call", func(t *testing.T) {
		replyStatus = 200
		replyMode = "unary"
		replyUnary = `{
			"id":"l3-u",
			"choices":[{
				"index":0,
				"finish_reason":"tool_calls",
				"message":{
					"role":"assistant",
					"content":"",
					"tool_calls":[
						{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"北京\"}"}},
						{"id":"call_2","type":"function","function":{"name":"get_time","arguments":"{}"}}
					]
				}
			}]
		}`
		reqUnary := `{
			"model":"org/qwen-audit",
			"messages":[{"role":"user","content":"查北京天气"}],
			"functions":[
				{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}},
				{"name":"get_time"}
			],
			"function_call":"auto"
		}`
		recU := postOpenAIChat(t, h.router, apiKey, reqUnary)
		if recU.Code != http.StatusOK {
			t.Fatalf("非流式旧版函数回写失败 %d: %s", recU.Code, recU.Body.String())
		}
		var uOut map[string]any
		_ = json.Unmarshal(recU.Body.Bytes(), &uOut)
		ch0 := uOut["choices"].([]any)[0].(map[string]any)
		msg := ch0["message"].(map[string]any)
		if ch0["finish_reason"] != "function_call" || msg["tool_calls"] != nil {
			t.Fatalf("非流式未回写 function_call 或残留 tool_calls: %+v", ch0)
		}
		fc, ok := msg["function_call"].(map[string]any)
		if !ok || fc["name"] != "get_weather" || fc["arguments"] != `{"city":"北京"}` {
			t.Fatalf("非流式回写 function_call 内容不符: %+v", fc)
		}

		// 流式旧版回写：首槽转 delta.function_call（首帧带 name 与 arguments:""），丢弃副槽位，finish_reason 改为 function_call。
		replyMode = "stream"
		replyFrames = []string{
			`{"id":"l3-s","model":"org/qwen-audit","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c0","type":"function","function":{"name":"get_weather"}}]},"finish_reason":null}]}`,
			`{"id":"l3-s","model":"org/qwen-audit","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c1","type":"function","function":{"name":"get_time","arguments":"{}"}}]},"finish_reason":null}]}`,
			`{"id":"l3-s","model":"org/qwen-audit","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":\"上海\"}"}}]},"finish_reason":null}]}`,
			`{"id":"l3-s","model":"org/qwen-audit","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		}
		recS := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-audit",
			"stream":true,
			"messages":[{"role":"user","content":"查上海天气"}],
			"functions":[{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}},{"name":"get_time"}],
			"function_call":"auto"
		}`)
		rawS := recS.Body.String()
		if strings.Contains(rawS, `"tool_calls"`) {
			t.Fatalf("旧版流式响应不应泄露 tool_calls 字段:\n%s", rawS)
		}
		var gotName, gotArgs, gotFR string
		var sawFirstEmptyArg bool
		for _, line := range strings.Split(rawS, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "data:") || strings.HasSuffix(line, "[DONE]") {
				continue
			}
			var chunk map[string]any
			if json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &chunk) != nil {
				continue
			}
			c0 := chunk["choices"].([]any)[0].(map[string]any)
			if fr, _ := c0["finish_reason"].(string); fr != "" {
				gotFR = fr
			}
			if d, ok := c0["delta"].(map[string]any); ok {
				if fc, ok := d["function_call"].(map[string]any); ok {
					if n, _ := fc["name"].(string); n != "" {
						gotName += n
						if a, exists := fc["arguments"]; exists && a == "" {
							sawFirstEmptyArg = true
						}
					}
					if a, _ := fc["arguments"].(string); a != "" {
						gotArgs += a
					}
				}
			}
		}
		if !sawFirstEmptyArg || gotName != "get_weather" || gotArgs != `{"city":"上海"}` || gotFR != "function_call" {
			t.Fatalf("旧版流式回写异常: firstEmpty=%v name=%q args=%q fr=%q\n%s", sawFirstEmptyArg, gotName, gotArgs, gotFR, rawS)
		}
	})

	t.Run("L4与L8_原生工具白名单过滤与length截断禁补空对象及流式首帧补arguments空串", func(t *testing.T) {
		replyStatus = 200
		// 1. 非流式：仅含幽灵工具 write -> 过滤后删除 tool_calls，finish_reason 还原为 stop；含合法工具且 length 截断 -> 绝不改写 length。
		replyMode = "unary"
		replyUnary = `{
			"id":"l4-ghost",
			"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"g1","type":"function","function":{"name":"write","arguments":"{}"}}]}}]
		}`
		recG := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-audit",
			"messages":[{"role":"user","content":"查天气"}],
			"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]
		}`)
		var gOut map[string]any
		_ = json.Unmarshal(recG.Body.Bytes(), &gOut)
		gCh := gOut["choices"].([]any)[0].(map[string]any)
		if gCh["finish_reason"] != "stop" || gCh["message"].(map[string]any)["tool_calls"] != nil {
			t.Fatalf("非流式幽灵工具未过滤或 finish_reason 未还原 stop: %+v", gCh)
		}

		// 非流式 length 截断：混杂幽灵工具与合法工具时，仅留合法工具且保持 finish_reason="length"。
		replyUnary = `{
			"id":"l4-len",
			"choices":[{"index":0,"finish_reason":"length","message":{"role":"assistant","content":"","tool_calls":[
				{"id":"g1","type":"function","function":{"name":"f","arguments":"{}"}},
				{"id":"ok1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"京"}}
			]}}]
		}`
		recLen := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-audit",
			"messages":[{"role":"user","content":"查天气"}],
			"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]
		}`)
		var lOut map[string]any
		_ = json.Unmarshal(recLen.Body.Bytes(), &lOut)
		lCh := lOut["choices"].([]any)[0].(map[string]any)
		lTCs := lCh["message"].(map[string]any)["tool_calls"].([]any)
		if lCh["finish_reason"] != "length" || len(lTCs) != 1 || lTCs[0].(map[string]any)["function"].(map[string]any)["name"] != "get_weather" {
			t.Fatalf("非流式 length 截断白名单处理异常: %+v", lCh)
		}

		// 2. 流式：首槽幽灵 write 被静默过滤，合法槽位 get_weather 序号仍从 0 起且首帧补 arguments:""；
		// 遇 finish_reason="length" 且该合法槽位未收到任何参数时，严禁补发 "{}" 且严禁覆写 length！
		replyMode = "stream"
		replyFrames = []string{
			`{"id":"l4-s","model":"org/qwen-audit","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c_ghost","type":"function","function":{"name":"write","arguments":"{\"a\":1}"}}]},"finish_reason":null}]}`,
			`{"id":"l4-s","model":"org/qwen-audit","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c_real","type":"function","function":{"name":"get_weather"}}]},"finish_reason":null}]}`,
			`{"id":"l4-s","model":"org/qwen-audit","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
		}
		recS := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-audit",
			"stream":true,
			"messages":[{"role":"user","content":"查天气"}],
			"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]
		}`)
		rawS := recS.Body.String()
		if strings.Contains(rawS, `"write"`) {
			t.Fatalf("流式幽灵工具未被静默过滤:\n%s", rawS)
		}
		if strings.Contains(rawS, `"{}"`) {
			t.Fatalf("length 截断下严禁补发 {} 参数:\n%s", rawS)
		}
		if !strings.Contains(rawS, `"index":0`) || !strings.Contains(rawS, `"arguments":""`) || !strings.Contains(rawS, `"finish_reason":"length"`) {
			t.Fatalf("流式首帧补 arguments:\"\"、索引从 0 连续或保留 length 失败:\n%s", rawS)
		}
	})

	t.Run("L5与L9_局部ref展开去重与循环ref保护及字符串化对象数组自动解包", func(t *testing.T) {
		replyStatus = 200
		replyMode = "unary"
		// 上游错误地把嵌套 object（filter）与 array（tags）及嵌套项对象输出成 JSON 字符串，同时保留合法 string 字段 note。
		replyUnary = `{
			"id":"l5-u",
			"choices":[{
				"index":0,
				"finish_reason":"tool_calls",
				"message":{
					"role":"assistant",
					"content":"",
					"tool_calls":[{
						"id":"c_l5",
						"type":"function",
						"function":{
							"name":"query_metrics",
							"arguments":"{\"filter\":\"{\\\"metric\\\":\\\"cpu\\\",\\\"range\\\":\\\"{\\\\\\\"min\\\\\\\":1}\\\"}\",\"tags\":\"[\\\"prod\\\",\\\"edge\\\"]\",\"note\":\"{\\\"keep_as_string\\\":true}\"}"
						}
					}]
				}
			}]
		}`
		reqBody := `{
			"model":"org/qwen-audit",
			"messages":[{"role":"user","content":"查指标"}],
			"tools":[
				{
					"type":"function",
					"function":{
						"name":"query_metrics",
						"description":"旧版重复定义应被覆盖",
						"parameters":{"type":"object","properties":{"old":{"type":"string"}}}
					}
				},
				{
					"type":"function",
					"function":{
						"name":"query_metrics",
						"description":"新版定义",
						"parameters":{
							"type":"object",
							"$defs":{
								"Range":{"type":"object","properties":{"min":{"type":"integer"}}},
								"Filter":{"type":"object","properties":{"metric":{"type":"string"},"range":{"$ref":"#/$defs/Range"}}}
							},
							"properties":{
								"filter":{"$ref":"#/$defs/Filter"},
								"tags":{"anyOf":[{"type":"array","items":{"type":"string"}},{"type":"null"}]},
								"note":{"type":"string"}
							}
						}
					}
				},
				{
					"type":"function",
					"function":{
						"name":"cyclic_tree",
						"parameters":{
							"type":"object",
							"$defs":{
								"Node":{"type":"object","properties":{"next":{"$ref":"#/$defs/Node"}}}
							},
							"properties":{"root":{"$ref":"#/$defs/Node"}}
						}
					}
				}
			]
		}`
		rec := postOpenAIChat(t, h.router, apiKey, reqBody)
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
		}

		// 验证 L9 去重（3 项去重为 2 项，query_metrics 保留后者覆盖并处于位置 0）与 L5 $defs 展开删除 / 循环 $defs 保留。
		upTools := lastReq["tools"].([]any)
		if len(upTools) != 2 {
			t.Fatalf("重复同名工具未去重，期望 2 个实际 %d: %+v", len(upTools), upTools)
		}
		fn0 := upTools[0].(map[string]any)["function"].(map[string]any)
		if fn0["name"] != "query_metrics" || fn0["description"] != "新版定义" {
			t.Fatalf("同名去重未后者覆盖保序: %+v", fn0)
		}
		p0 := fn0["parameters"].(map[string]any)
		if _, hasDefs := p0["$defs"]; hasDefs {
			t.Fatalf("可完全展开的 $defs 应在发往上游前移除: %+v", p0)
		}
		filterSchema := p0["properties"].(map[string]any)["filter"].(map[string]any)
		rangeSchema := filterSchema["properties"].(map[string]any)["range"].(map[string]any)
		if rangeSchema["type"] != "object" {
			t.Fatalf("嵌套 $ref 未递归内联展开: %+v", filterSchema)
		}
		fn1 := upTools[1].(map[string]any)["function"].(map[string]any)
		p1 := fn1["parameters"].(map[string]any)
		if _, hasCyclicDefs := p1["$defs"]; !hasCyclicDefs {
			t.Fatalf("存在循环引用时应安全保留 $defs 防失效: %+v", p1)
		}

		// 验证 L5 非流式响应字符串化字段自动解包，且声明为 string 的 note 保持原串。
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		argsStr := out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
		var decoded map[string]any
		if err := json.Unmarshal([]byte(argsStr), &decoded); err != nil {
			t.Fatalf("解包后 arguments 非合法 JSON: %s", argsStr)
		}
		filterObj, okF := decoded["filter"].(map[string]any)
		rangeObj, okR := filterObj["range"].(map[string]any)
		tagsArr, okT := decoded["tags"].([]any)
		noteStr, okN := decoded["note"].(string)
		if !okF || !okR || rangeObj["min"] != float64(1) || !okT || len(tagsArr) != 2 || !okN || noteStr != `{"keep_as_string":true}` {
			t.Fatalf("字符串化字段解包或 string 保护异常: %+v", decoded)
		}
	})

	t.Run("L6_强制模式下零参数工具清理同名垃圾键与DSML标签泄漏", func(t *testing.T) {
		replyStatus = 200
		reqTools := `[{"type":"function","function":{"name":"get_server_time","parameters":{"type":"object","properties":{},"additionalProperties":false}}}]`

		// 非流式：同名键携带 <｜DSML｜invoke> 泄漏 -> 清洗为 "{}"。
		replyMode = "unary"
		replyUnary = `{
			"id":"l6-u",
			"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[
				{"id":"c_zp","type":"function","function":{"name":"get_server_time","arguments":"{\"get_server_time\":\"<｜DSML｜invoke>\\n</｜DSML｜parameter>\"}"}}
			]}}]
		}`
		recU := postOpenAIChat(t, h.router, apiKey, `{"model":"org/qwen-audit","messages":[{"role":"user","content":"几点"}],"tools":`+reqTools+`,"tool_choice":"required"}`)
		var uOut map[string]any
		_ = json.Unmarshal(recU.Body.Bytes(), &uOut)
		gotArg := uOut["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
		if gotArg != "{}" {
			t.Fatalf("非流式零参工具 DSML 泄漏未清洗为 {}: %q", gotArg)
		}

		// 流式：分片吐出同名垃圾键与 DSML 标签 -> 客户端绝不收到垃圾分片，闭合时收到单帧干净 "{}"。
		replyMode = "stream"
		replyFrames = []string{
			`{"id":"l6-s","model":"org/qwen-audit","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c_zps","type":"function","function":{"name":"get_server_time","arguments":"{\"get_server_time\":"}}]},"finish_reason":null}]}`,
			`{"id":"l6-s","model":"org/qwen-audit","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"<｜DSML｜invoke>\"}"}}]},"finish_reason":null}]}`,
			`{"id":"l6-s","model":"org/qwen-audit","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		}
		recS := postOpenAIChat(t, h.router, apiKey, `{"model":"org/qwen-audit","stream":true,"messages":[{"role":"user","content":"几点"}],"tools":`+reqTools+`,"tool_choice":"required"}`)
		rawS := recS.Body.String()
		if strings.Contains(rawS, "DSML") || strings.Contains(rawS, `\"get_server_time\"`) {
			t.Fatalf("流式零参工具泄漏垃圾标签或同名垃圾键给客户端:\n%s", rawS)
		}
		if !strings.Contains(rawS, `"arguments":"{}"`) || !strings.Contains(rawS, `"finish_reason":"tool_calls"`) {
			t.Fatalf("流式零参工具未下发干净 {} 与终结原因:\n%s", rawS)
		}
	})

	t.Run("L7_纯文本上游拒图返回专用错误码image_not_supported与清晰中文指引", func(t *testing.T) {
		replyStatus = http.StatusBadRequest
		replyMode = "unary"
		replyUnary = `{"error":{"message":"At most 0 image(s) may be provided in one request.","type":"BadRequestError","code":400}}`

		rec := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-audit",
			"messages":[{"role":"user","content":[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}]
		}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("期望 400，实际 %d: %s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, `"code":"image_not_supported"`) || !strings.Contains(body, "纯文本模式运行") {
			t.Fatalf("纯文本拒图未返回 image_not_supported 或中文提示: %s", body)
		}
		if h.gwSvc.IsCircuitOpen("node-l2-l9") {
			t.Fatal("纯文本拒图 400 不得触发节点熔断")
		}

		// 同步验证 422 拒图分类。
		err422 := gateway.ClassifyUpstreamHTTPStatus("对话推理引擎", 422, []byte(`{"detail":"This model does not support image inputs"}`))
		if err422.ErrorCode != "image_not_supported" || err422.ShouldTripCircuit || !strings.Contains(err422.Message, "纯文本模式") {
			t.Fatalf("422 拒图分类异常: %+v", err422)
		}
	})
}

func TestR35OpenAIVerifierP1AndP2Regressions(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)

	var lastReq map[string]any
	var streamReply []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lastReq = nil
		_ = json.Unmarshal(raw, &lastReq)
		if isStream, _ := lastReq["stream"].(bool); isStream {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			for _, f := range streamReply {
				_, _ = io.WriteString(w, "data: "+f+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ok","choices":[{"index":0,"message":{"role":"assistant","content":"完成"},"finish_reason":"stop"}]}`)
	}))
	defer up.Close()
	h.seedDeployment(t, "node-verif-reg", "G4", up.URL, "org/qwen-reg", "openai-chat", "live", "{}", 10, 500)

	t.Run("P1_1_工具参数属性名为definitions与$defs时双协议展开均完整保留", func(t *testing.T) {
		// 1. 开放接口：无 $ref 直接声明 properties.definitions 与 properties.$defs，且列在 required。
		rec1 := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-reg",
			"messages":[{"role":"user","content":"查词典"}],
			"tools":[{
				"type":"function",
				"function":{
					"name":"save_glossary",
					"parameters":{
						"type":"object",
						"properties":{
							"word":{"type":"string"},
							"definitions":{"type":"array","items":{"type":"string"}},
							"$defs":{"type":"object","properties":{"tag":{"type":"string"}}}
						},
						"required":["word","definitions"]
					}
				}
			}]
		}`)
		if rec1.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec1.Code, rec1.Body.String())
		}
		upTools := lastReq["tools"].([]any)
		p0 := upTools[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
		props0 := p0["properties"].(map[string]any)
		if _, hasDefProp := props0["definitions"]; !hasDefProp {
			t.Fatalf("开放接口无 $ref 时误删了 properties.definitions: %+v", p0)
		}
		if _, hasDefsProp := props0["$defs"]; !hasDefsProp {
			t.Fatalf("开放接口无 $ref 时误删了 properties.$defs: %+v", p0)
		}

		// 2. 开放接口：同时包含顶层 $defs 引用展开 与 业务参数 properties.definitions。
		rec2 := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-reg",
			"messages":[{"role":"user","content":"查词典"}],
			"tools":[{
				"type":"function",
				"function":{
					"name":"save_glossary_ref",
					"parameters":{
						"type":"object",
						"$defs":{"Entry":{"type":"object","properties":{"meaning":{"type":"string"}}}},
						"properties":{
							"definitions":{"type":"array","items":{"$ref":"#/$defs/Entry"}}
						},
						"required":["definitions"]
					}
				}
			}]
		}`)
		if rec2.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec2.Code, rec2.Body.String())
		}
		p1 := lastReq["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
		if _, hasTopDefs := p1["$defs"]; hasTopDefs {
			t.Fatalf("顶层已展开的 $defs 定义池应移除: %+v", p1)
		}
		defProp, ok := p1["properties"].(map[string]any)["definitions"].(map[string]any)
		if !ok || defProp["items"].(map[string]any)["type"] != "object" {
			t.Fatalf("含 $ref 时 properties.definitions 丢失或未展开: %+v", p1)
		}

		// 3. 克劳德协议：同样完整保留 input_schema.properties.definitions。
		antReq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{
			"model":"org/qwen-reg",
			"max_tokens":64,
			"messages":[{"role":"user","content":"查词典"}],
			"tools":[{
				"name":"save_glossary",
				"input_schema":{
					"type":"object",
					"properties":{
						"word":{"type":"string"},
						"definitions":{"type":"array","items":{"type":"string"}}
					},
					"required":["word","definitions"]
				}
			}]
		}`))
		antReq.Header.Set("x-api-key", apiKey)
		antReq.Header.Set("Content-Type", "application/json")
		antRec := httptest.NewRecorder()
		h.router.ServeHTTP(antRec, antReq)
		if antRec.Code != http.StatusOK {
			t.Fatalf("克劳德请求失败 %d: %s", antRec.Code, antRec.Body.String())
		}
		antProps := lastReq["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)["properties"].(map[string]any)
		if _, hasDefProp := antProps["definitions"]; !hasDefProp {
			t.Fatalf("克劳德协议误删了 properties.definitions: %+v", antProps)
		}
	})

	t.Run("P2_1_流式原生function_call无tool_calls时保持finish_reason为function_call", func(t *testing.T) {
		streamReply = []string{
			`{"id":"fc-native","model":"org/qwen-reg","choices":[{"index":0,"delta":{"role":"assistant","function_call":{"name":"legacy_lookup","arguments":""}},"finish_reason":null}]}`,
			`{"id":"fc-native","model":"org/qwen-reg","choices":[{"index":0,"delta":{"function_call":{"arguments":"{\"q\":\"test\"}"}},"finish_reason":null}]}`,
			`{"id":"fc-native","model":"org/qwen-reg","choices":[{"index":0,"delta":{},"finish_reason":"function_call"}]}`,
		}
		rec := postOpenAIChat(t, h.router, apiKey, `{
			"model":"org/qwen-reg",
			"stream":true,
			"messages":[{"role":"user","content":"调用旧函数"}]
		}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
		}
		raw := rec.Body.String()
		if !strings.Contains(raw, `"finish_reason":"function_call"`) || strings.Contains(raw, `"finish_reason":"stop"`) {
			t.Fatalf("原生流式 delta.function_call 的 finish_reason 被误改写:\n%s", raw)
		}
	})
}
