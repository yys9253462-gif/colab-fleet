package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// parseAnthropicSSEEvents 解析 Anthropic 事件流中的全部 event/data 帧，供流式路由回归精确断言。
type parsedAnthropicSSEEvent struct {
	Event string
	Data  map[string]any
}

func parseAnthropicSSEEvents(t *testing.T, body string) []parsedAnthropicSSEEvent {
	t.Helper()
	var events []parsedAnthropicSSEEvent
	var curEvent string
	for _, rawLine := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			curEvent = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			var m map[string]any
			if err := json.Unmarshal([]byte(payload), &m); err != nil {
				t.Fatalf("解析 Anthropic SSE data JSON 失败: %v, raw=%q", err, payload)
			}
			events = append(events, parsedAnthropicSSEEvent{Event: curEvent, Data: m})
		}
	}
	return events
}

func findAnthropicSSEEvent(events []parsedAnthropicSSEEvent, eventName string) (parsedAnthropicSSEEvent, bool) {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Event == eventName {
			return events[i], true
		}
	}
	return parsedAnthropicSSEEvent{}, false
}

func collectAnthropicSSEText(events []parsedAnthropicSSEEvent) string {
	var sb strings.Builder
	for _, ev := range events {
		if ev.Event != "content_block_delta" {
			continue
		}
		delta, _ := ev.Data["delta"].(map[string]any)
		if delta != nil && delta["type"] == "text_delta" {
			if txt, ok := delta["text"].(string); ok {
				sb.WriteString(txt)
			}
		}
	}
	return sb.String()
}

// TestS97AnthropicChat_Issue92_CompactionRejectedNotSilentlyDropped 验证 #92：
// 携带服务端 compaction 参数或 type=compaction 摘要块时显式返 400 且不派发上游，普通 text 摘要正对照正常保留。
func TestS97AnthropicChat_Issue92_CompactionRejectedNotSilentlyDropped(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	var upstreamHits atomic.Int32
	var mu sync.Mutex
	var capturedPayloads []map[string]any

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var reqObj map[string]any
		_ = json.Unmarshal(raw, &reqObj)
		mu.Lock()
		capturedPayloads = append(capturedPayloads, reqObj)
		mu.Unlock()
		if isStream, _ := reqObj["stream"].(bool); isStream {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			for _, l := range []string{
				`data: {"id":"c92","choices":[{"index":0,"delta":{"role":"assistant","content":"继续回答"},"finish_reason":null}]}`,
				`data: {"id":"c92","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":4}}`,
				`data: [DONE]`,
			} {
				_, _ = io.WriteString(w, l+"\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c92","choices":[{"index":0,"message":{"role":"assistant","content":"继续回答"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":4}}`)
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-i92", upstream.URL, "org/i92-model", "openai-chat", "live", "", "", false)

	rejectCases := []struct {
		name string
		body string
	}{
		{
			name: "非流式_context_management与compaction块",
			body: `{"model":"org/i92-model","max_tokens":32000,"context_management":{"edits":[{"type":"compact_20260112"}]},"messages":[{"role":"assistant","content":[{"type":"compaction","content":"synthetic summary: blue"}]},{"role":"user","content":"Continue from summary"}],"stream":false}`,
		},
		{
			name: "流式_context_management与compaction块",
			body: `{"model":"org/i92-model","max_tokens":32000,"context_management":{"edits":[{"type":"compact_20260112"}]},"messages":[{"role":"assistant","content":[{"type":"compaction","content":"synthetic summary: blue"}]},{"role":"user","content":"Continue from summary"}],"stream":true}`,
		},
		{
			name: "仅含compaction历史摘要块",
			body: `{"model":"org/i92-model","max_tokens":1024,"messages":[{"role":"assistant","content":[{"type":"compaction","content":"summary only"}]},{"role":"user","content":"next"}],"stream":false}`,
		},
		{
			name: "仅含context_management_edits",
			body: `{"model":"org/i92-model","max_tokens":1024,"context_management":{"edits":[{"type":"compact_20260112"}]},"messages":[{"role":"user","content":"hello"}],"stream":true}`,
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(tc.body))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("期望 HTTP 400，实际 %d body=%s", rec.Code, rec.Body.String())
			}
			var errResp struct {
				Type  string `json:"type"`
				Error struct {
					Type string `json:"type"`
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("解析错误响应失败: %v body=%s", err, rec.Body.String())
			}
			if errResp.Error.Type != "invalid_request_error" || errResp.Error.Code != "unsupported_compaction" {
				t.Fatalf("错误分类不符: %+v", errResp)
			}
		})
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("不支持的 compaction 请求绝不能派发上游，实际命中 %d 次", upstreamHits.Load())
	}

	// 正对照：普通 text 摘要块、max_tokens=32000 与固定思考预算 31999 正常保留
	for _, stream := range []bool{false, true} {
		body := fmt.Sprintf(`{"model":"org/i92-model","max_tokens":32000,"thinking":{"type":"enabled","budget_tokens":31999},"messages":[{"role":"assistant","content":[{"type":"text","text":"synthetic summary: blue"}]},{"role":"user","content":"Continue"}],"stream":%v}`, stream)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("普通 text 摘要对照(stream=%v)应返 200，实际 %d body=%s", stream, rec.Code, rec.Body.String())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(capturedPayloads) != 2 {
		t.Fatalf("正对照应命中上游 2 次，实际 %d", len(capturedPayloads))
	}
	for i, p := range capturedPayloads {
		if int(p["max_tokens"].(float64)) != 32000 || int(p["reasoning_budget"].(float64)) != 31999 {
			t.Fatalf("第 %d 次正对照预算被篡改: max_tokens=%v budget=%v", i, p["max_tokens"], p["reasoning_budget"])
		}
		msgs := p["messages"].([]any)
		first := msgs[0].(map[string]any)
		if first["content"] != "synthetic summary: blue" {
			t.Fatalf("第 %d 次正对照普通 text 摘要未完整保留: %+v", i, first)
		}
	}
}

// TestS97AnthropicChat_Issue95_StopSequencePreserved 验证 #95：
// 流式与非流式路径中，精确命中声明 stop_sequences 时输出 stop_reason="stop_sequence" 与精确 stop_sequence，
// 且绝不把数值 token ID、自然 EOS、未声明串、length 或工具调用误判为命中停止序列。
func TestS97AnthropicChat_Issue95_StopSequencePreserved(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	var mu sync.Mutex
	var finishReason string
	var choiceStopReason any
	var withToolCall bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var reqObj map[string]any
		_ = json.Unmarshal(raw, &reqObj)
		mu.Lock()
		fr, sr, tc := finishReason, choiceStopReason, withToolCall
		mu.Unlock()

		if isStream, _ := reqObj["stream"].(bool); isStream {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			if tc {
				lines := []string{
					`data: {"id":"s95","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_95","type":"function","function":{"name":"ping","arguments":"{}"}}]}}]}`,
					`data: {"id":"s95","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls","stop_reason":"END_MARKER"}]}`,
					`data: [DONE]`,
				}
				for _, l := range lines {
					_, _ = io.WriteString(w, l+"\n\n")
					if fl != nil {
						fl.Flush()
					}
				}
				return
			}
			finalChoice := map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": fr}
			if sr != nil {
				finalChoice["stop_reason"] = sr
			}
			finalChunk, _ := json.Marshal(map[string]any{"id": "s95", "choices": []any{finalChoice}})
			lines := []string{
				`data: {"id":"s95","choices":[{"index":0,"delta":{"role":"assistant","content":"answer"}}]}`,
				"data: " + string(finalChunk),
				`data: [DONE]`,
			}
			for _, l := range lines {
				_, _ = io.WriteString(w, l+"\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		choice := map[string]any{
			"index":         0,
			"finish_reason": fr,
			"message":       map[string]any{"role": "assistant", "content": "answer"},
		}
		if sr != nil {
			choice["stop_reason"] = sr
		}
		if tc {
			choice["finish_reason"] = "tool_calls"
			choice["message"] = map[string]any{
				"role":    "assistant",
				"content": nil,
				"tool_calls": []any{map[string]any{
					"id": "call_95", "type": "function",
					"function": map[string]any{"name": "ping", "arguments": "{}"},
				}},
			}
		}
		b, _ := json.Marshal(map[string]any{
			"id":      "u95",
			"choices": []any{choice},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5},
		})
		_, _ = w.Write(b)
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-i95", upstream.URL, "org/i95-model", "openai-chat", "live", "", "", false)

	cases := []struct {
		name         string
		fr           string
		sr           any
		tc           bool
		wantReason   string
		wantSequence any
	}{
		{"命中首个停止序列", "stop", "END_MARKER", false, "stop_sequence", "END_MARKER"},
		{"命中次候选停止序列且带显式finish_reason", "stop_sequence", "SECOND_STOP", false, "stop_sequence", "SECOND_STOP"},
		{"自然EOS_stop_reason为空", "stop", nil, false, "end_turn", nil},
		{"数值tokenID绝不伪造匹配", "stop", 151645, false, "end_turn", nil},
		{"未声明字符串绝不伪造匹配", "stop", "OTHER_MARKER", false, "end_turn", nil},
		{"length上限优先于stop_reason", "length", "END_MARKER", false, "max_tokens", nil},
		{"工具调用优先于stop_reason", "tool_calls", "END_MARKER", true, "tool_use", nil},
	}

	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_stream=%v", tc.name, stream), func(t *testing.T) {
				mu.Lock()
				finishReason, choiceStopReason, withToolCall = tc.fr, tc.sr, tc.tc
				mu.Unlock()

				body := fmt.Sprintf(`{"model":"org/i95-model","max_tokens":64,"stop_sequences":["END_MARKER","SECOND_STOP","151645"],"tools":[{"name":"ping","input_schema":{"type":"object","properties":{}}}],"messages":[{"role":"user","content":"go"}],"stream":%v}`, stream)
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				req.Header.Set("x-api-key", apiKey)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("期望 HTTP 200，实际 %d body=%s", rec.Code, rec.Body.String())
				}
				var gotReason string
				var gotSeq any
				if !stream {
					var obj map[string]any
					if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
						t.Fatal(err)
					}
					gotReason, _ = obj["stop_reason"].(string)
					gotSeq = obj["stop_sequence"]
				} else {
					events := parseAnthropicSSEEvents(t, rec.Body.String())
					ev, ok := findAnthropicSSEEvent(events, "message_delta")
					if !ok {
						t.Fatalf("缺少 message_delta 事件: %s", rec.Body.String())
					}
					delta := ev.Data["delta"].(map[string]any)
					gotReason, _ = delta["stop_reason"].(string)
					gotSeq = delta["stop_sequence"]
				}
				if gotReason != tc.wantReason || !reflect.DeepEqual(gotSeq, tc.wantSequence) {
					t.Fatalf("stop 终态不符: got=(%q, %#v) want=(%q, %#v)", gotReason, gotSeq, tc.wantReason, tc.wantSequence)
				}
			})
		}
	}
}

// TestS97AnthropicChat_Issue97_RefusalPreservedUnaryAndStream 验证 #97：
// 非流式与流式均忠实保留上游 refusal 文本，且正文、纯 refusal 与双字段并存均不丢不重。
func TestS97AnthropicChat_Issue97_RefusalPreservedUnaryAndStream(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	var mu sync.Mutex
	var mode string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var reqObj map[string]any
		_ = json.Unmarshal(raw, &reqObj)
		mu.Lock()
		cur := mode
		mu.Unlock()
		isStream, _ := reqObj["stream"].(bool)

		if isStream {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			var delta map[string]any
			switch cur {
			case "refusal_only":
				delta = map[string]any{"role": "assistant", "content": nil, "refusal": "Unavailable for this account"}
			case "content_only":
				delta = map[string]any{"role": "assistant", "content": "Normal reply"}
			case "both":
				delta = map[string]any{"role": "assistant", "content": "Partial answer.", "refusal": "Unavailable for this account"}
			}
			c1, _ := json.Marshal(map[string]any{"id": "s97", "choices": []any{map[string]any{"index": 0, "delta": delta}}})
			for _, l := range []string{
				"data: " + string(c1),
				`data: {"id":"s97","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			} {
				_, _ = io.WriteString(w, l+"\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		var msg map[string]any
		switch cur {
		case "refusal_only":
			msg = map[string]any{"role": "assistant", "content": nil, "refusal": "Unavailable for this account"}
		case "content_only":
			msg = map[string]any{"role": "assistant", "content": "Normal reply"}
		case "both":
			msg = map[string]any{"role": "assistant", "content": "Partial answer.", "refusal": "Unavailable for this account"}
		}
		b, _ := json.Marshal(map[string]any{
			"id":      "u97",
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": msg}},
			"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 4},
		})
		_, _ = w.Write(b)
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-i97", upstream.URL, "org/i97-model", "openai-chat", "live", "", "", false)

	for _, tc := range []struct {
		mode     string
		wantText string
	}{
		{"refusal_only", "Unavailable for this account"},
		{"content_only", "Normal reply"},
		{"both", "Partial answer.\nUnavailable for this account"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_stream=%v", tc.mode, stream), func(t *testing.T) {
				mu.Lock()
				mode = tc.mode
				mu.Unlock()
				body := fmt.Sprintf(`{"model":"org/i97-model","max_tokens":64,"messages":[{"role":"user","content":"check"}],"stream":%v}`, stream)
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				req.Header.Set("x-api-key", apiKey)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("期望 200，实际 %d body=%s", rec.Code, rec.Body.String())
				}
				var gotText string
				if !stream {
					var obj map[string]any
					_ = json.Unmarshal(rec.Body.Bytes(), &obj)
					blocks := obj["content"].([]any)
					gotText = blocks[0].(map[string]any)["text"].(string)
				} else {
					events := parseAnthropicSSEEvents(t, rec.Body.String())
					gotText = collectAnthropicSSEText(events)
				}
				if gotText != tc.wantText {
					t.Fatalf("输出文本不符: got=%q want=%q", gotText, tc.wantText)
				}
			})
		}
	}
}

// TestS97AnthropicChat_Issue98_CacheUsageBreakdownPreserved 验证 #98：
// 上游报告 prompt_tokens_details.cached_tokens（含可选写入分项）时，Anthropic 流/非流按协议细分输出，
// 同时网关内部请求日志与统计总量仍保持完整 prompt_tokens=1000，且冷缓存/缺失/矛盾值/流式更新与取消全部正确。
func TestS97AnthropicChat_Issue98_CacheUsageBreakdownPreserved(t *testing.T) {
	t.Run("流式与非流式缓存细分与内部日志总量对齐", func(t *testing.T) {
		cases := []struct {
			name             string
			usageJSON        string
			midStreamUsage   string
			wantInput        int
			wantCacheRead    int
			wantCacheCreate  int
			wantOutput       int
			wantLogPrompt    int
			wantHasReadField bool
		}{
			{
				name:             "暖缓存800_1000",
				usageJSON:        `{"prompt_tokens":1000,"completion_tokens":20,"total_tokens":1020,"prompt_tokens_details":{"cached_tokens":800}}`,
				wantInput:        200,
				wantCacheRead:    800,
				wantOutput:       20,
				wantLogPrompt:    1000,
				wantHasReadField: true,
			},
			{
				name:             "含写入与读取双分项",
				usageJSON:        `{"prompt_tokens":1000,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":600,"cache_creation_tokens":150}}`,
				wantInput:        250,
				wantCacheRead:    600,
				wantCacheCreate:  150,
				wantOutput:       20,
				wantLogPrompt:    1000,
				wantHasReadField: true,
			},
			{
				name:             "冷缓存cached_tokens为0",
				usageJSON:        `{"prompt_tokens":1000,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":0}}`,
				wantInput:        1000,
				wantCacheRead:    0,
				wantOutput:       20,
				wantLogPrompt:    1000,
				wantHasReadField: false,
			},
			{
				name:             "未报告缓存分项",
				usageJSON:        `{"prompt_tokens":1000,"completion_tokens":20}`,
				wantInput:        1000,
				wantCacheRead:    0,
				wantOutput:       20,
				wantLogPrompt:    1000,
				wantHasReadField: false,
			},
			{
				name:             "矛盾脏缓存分项大于总输入不拆分",
				usageJSON:        `{"prompt_tokens":1000,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":1200}}`,
				wantInput:        1000,
				wantCacheRead:    0,
				wantOutput:       20,
				wantLogPrompt:    1000,
				wantHasReadField: false,
			},
			{
				name:             "流式终态更新缓存分项300到800",
				midStreamUsage:   `{"prompt_tokens":1000,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":300}}`,
				usageJSON:        `{"prompt_tokens":1000,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":800}}`,
				wantInput:        200,
				wantCacheRead:    800,
				wantOutput:       20,
				wantLogPrompt:    1000,
				wantHasReadField: true,
			},
		}

		for _, tc := range cases {
			for _, stream := range []bool{false, true} {
				if tc.midStreamUsage != "" && !stream {
					continue
				}
				t.Run(fmt.Sprintf("%s_stream=%v", tc.name, stream), func(t *testing.T) {
					svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.Copy(io.Discard, r.Body)
						if stream {
							w.Header().Set("Content-Type", "text/event-stream")
							fl, _ := w.(http.Flusher)
							var lines []string
							if tc.midStreamUsage != "" {
								lines = append(lines, `data: {"id":"s98","choices":[{"index":0,"delta":{"role":"assistant","content":"weather "}}],"usage":`+tc.midStreamUsage+`}`)
								lines = append(lines, `data: {"id":"s98","choices":[{"index":0,"delta":{"content":"report"},"finish_reason":"stop"}]}`)
							} else {
								lines = append(lines, `data: {"id":"s98","choices":[{"index":0,"delta":{"role":"assistant","content":"weather report"},"finish_reason":"stop"}]}`)
							}
							lines = append(lines, `data: {"id":"s98","choices":[],"usage":`+tc.usageJSON+`}`)
							lines = append(lines, `data: [DONE]`)
							for _, l := range lines {
								_, _ = io.WriteString(w, l+"\n\n")
								if fl != nil {
									fl.Flush()
								}
							}
							return
						}
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"id":"u98","choices":[{"index":0,"message":{"role":"assistant","content":"weather report"},"finish_reason":"stop"}],"usage":`+tc.usageJSON+`}`)
					}))
					defer upstream.Close()
					seedR29NodeAndDep(t, svc, "node-i98", upstream.URL, "org/i98-model", "openai-chat", "live", "", "", false)

					body := fmt.Sprintf(`{"model":"org/i98-model","max_tokens":64,"messages":[{"role":"user","content":"weather"}],"stream":%v}`, stream)
					req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
					req.Header.Set("x-api-key", apiKey)
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						t.Fatalf("期望 200，实际 %d body=%s", rec.Code, rec.Body.String())
					}

					var usageMap map[string]any
					if !stream {
						var obj map[string]any
						_ = json.Unmarshal(rec.Body.Bytes(), &obj)
						usageMap = obj["usage"].(map[string]any)
					} else {
						events := parseAnthropicSSEEvents(t, rec.Body.String())
						ev, ok := findAnthropicSSEEvent(events, "message_delta")
						if !ok {
							t.Fatalf("缺少 message_delta: %s", rec.Body.String())
						}
						usageMap = ev.Data["usage"].(map[string]any)
					}

					gotIn := int(usageMap["input_tokens"].(float64))
					gotOut := int(usageMap["output_tokens"].(float64))
					var gotRead, gotCreate int
					_, hasRead := usageMap["cache_read_input_tokens"]
					if hasRead {
						gotRead = int(usageMap["cache_read_input_tokens"].(float64))
					}
					if _, hasCreate := usageMap["cache_creation_input_tokens"]; hasCreate {
						gotCreate = int(usageMap["cache_creation_input_tokens"].(float64))
					}
					if gotIn != tc.wantInput || gotOut != tc.wantOutput || gotRead != tc.wantCacheRead || gotCreate != tc.wantCacheCreate || hasRead != tc.wantHasReadField {
						t.Fatalf("Anthropic usage 不符: got=%+v want=(in=%d read=%d create=%d out=%d hasRead=%v)", usageMap, tc.wantInput, tc.wantCacheRead, tc.wantCacheCreate, tc.wantOutput, tc.wantHasReadField)
					}
					if gotIn+gotRead+gotCreate != tc.wantLogPrompt {
						t.Fatalf("Anthropic 总输入分项之和不等于总提示词数: %d + %d + %d != %d", gotIn, gotRead, gotCreate, tc.wantLogPrompt)
					}

					// 校验内部请求日志仍记录完整总输入 1000（未错记为扣减后的 200）
					logs, err := svc.ListRequests(context.Background(), 5)
					if err != nil || len(logs) != 1 {
						t.Fatalf("查询请求日志失败: len=%d err=%v", len(logs), err)
					}
					if logs[0].PromptTokens != tc.wantLogPrompt || logs[0].CompletionTokens != tc.wantOutput {
						t.Fatalf("内部日志总量错误: got=%d/%d want=%d/%d", logs[0].PromptTokens, logs[0].CompletionTokens, tc.wantLogPrompt, tc.wantOutput)
					}
				})
			}
		}
	})

	t.Run("流式观测缓存用量后客户端取消日志仍保留总输入", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		firstFrameSent := make(chan struct{})
		releaseUpstream := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, `data: {"id":"c98","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":1000,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":800}}}`+"\n\n")
			if fl != nil {
				fl.Flush()
			}
			close(firstFrameSent)
			select {
			case <-r.Context().Done():
			case <-releaseUpstream:
			}
		}))
		defer func() {
			close(releaseUpstream)
			upstream.Close()
		}()
		seedR29NodeAndDep(t, svc, "node-i98-cancel", upstream.URL, "org/i98-cancel", "openai-chat", "live", "", "", false)

		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/i98-cancel","max_tokens":64,"messages":[{"role":"user","content":"weather"}],"stream":true}`)).WithContext(ctx)
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			router.ServeHTTP(rec, req)
			close(done)
		}()
		<-firstFrameSent
		time.Sleep(30 * time.Millisecond)
		cancel()
		<-done

		logs, err := svc.ListRequests(context.Background(), 5)
		if err != nil || len(logs) != 1 {
			t.Fatalf("期望 1 条取消日志，实际 len=%d err=%v", len(logs), err)
		}
		if logs[0].StatusCode != 499 || logs[0].PromptTokens != 1000 {
			t.Fatalf("取消日志应为 499 且总输入保留 1000，实际 status=%d prompt=%d comp=%d", logs[0].StatusCode, logs[0].PromptTokens, logs[0].CompletionTokens)
		}
	})
}

// TestS97AnthropicChat_Issue101_502InvalidToolPreservesReportedUsage 验证 #101：
// 合法 502 invalid_upstream_tool_call 保持严格拦截，但保留上游已明确上报的词元用量至日志与聚合统计，
// 且上游未报告用量时不伪造精确数字；流式首包前拒绝与取消均不丢失已观测实报用量。
func TestS97AnthropicChat_Issue101_502InvalidToolPreservesReportedUsage(t *testing.T) {
	t.Run("非流式_200与有/无上游用量的502统计聚合", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		var mode atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			switch mode.Load() {
			case 0: // 正常 200（123/17）
				_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"sunny"},"finish_reason":"stop"}],"usage":{"prompt_tokens":123,"completion_tokens":17,"total_tokens":140}}`)
			case 1: // 损坏工具参数 + 已知上游用量（123/17）
				_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"label","arguments":"{\"text\":"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":123,"completion_tokens":17,"total_tokens":140}}`)
			case 2: // 损坏工具参数 + 无上游用量
				_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_2","type":"function","function":{"name":"label","arguments":"{\"text\":"}}]},"finish_reason":"tool_calls"}]}`)
			}
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-i101", upstream.URL, "org/i101-model", "openai-chat", "live", "", "", false)

		send := func(m int32) *httptest.ResponseRecorder {
			mode.Store(m)
			body := `{"model":"org/i101-model","max_tokens":64,"messages":[{"role":"user","content":"label"}],"tools":[{"name":"label","input_schema":{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}}]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}

		r0 := send(0)
		if r0.Code != http.StatusOK {
			t.Fatalf("正常请求应返回 200，实际 %d", r0.Code)
		}
		r1 := send(1)
		if r1.Code != http.StatusBadGateway || !strings.Contains(r1.Body.String(), "invalid_upstream_tool_call") {
			t.Fatalf("非法工具调用应严格返回 502 invalid_upstream_tool_call，实际 %d body=%s", r1.Code, r1.Body.String())
		}
		r2 := send(2)
		if r2.Code != http.StatusBadGateway || !strings.Contains(r2.Body.String(), "invalid_upstream_tool_call") {
			t.Fatalf("无用量非法工具调用应返回 502，实际 %d body=%s", r2.Code, r2.Body.String())
		}

		logs, err := svc.ListRequests(context.Background(), 10)
		if err != nil || len(logs) != 3 {
			t.Fatalf("期望 3 条请求日志，实际 len=%d err=%v", len(logs), err)
		}
		var ok200Count, err502KnownCount, err502ZeroCount int
		for _, entry := range logs {
			switch {
			case entry.StatusCode == 200 && entry.PromptTokens == 123 && entry.CompletionTokens == 17:
				ok200Count++
			case entry.StatusCode == 502 && entry.PromptTokens == 123 && entry.CompletionTokens == 17:
				err502KnownCount++
			case entry.StatusCode == 502 && entry.PromptTokens == 0 && entry.CompletionTokens == 0:
				err502ZeroCount++
			default:
				t.Fatalf("出现非预期日志项: %+v", entry)
			}
		}
		if ok200Count != 1 || err502KnownCount != 1 || err502ZeroCount != 1 {
			t.Fatalf("日志分布不符: 200(123/17)=%d 502(123/17)=%d 502(0/0)=%d", ok200Count, err502KnownCount, err502ZeroCount)
		}
		stats, err := svc.GetUsageStats(context.Background(), 24)
		if err != nil {
			t.Fatal(err)
		}
		if stats.TotalRequests != 3 || stats.SuccessRequests != 1 || stats.ErrorRequests != 2 || stats.TotalPromptTokens != 246 || stats.TotalCompletionTokens != 34 {
			t.Fatalf("聚合统计异常: %+v", stats)
		}
	})

	t.Run("流式_首包前502保留上游实报用量且不重复写日志", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		var withUsage atomic.Bool
		withUsage.Store(true)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			// 仅给出函数名但缺必填字段且无非空参数，在流尾闭合时触发首包前 502（headerSent=false）
			lines := []string{
				`data: {"id":"s101","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_s1","type":"function","function":{"name":"label","arguments":""}}]}}]}`,
				`data: {"id":"s101","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			}
			if withUsage.Load() {
				lines = append(lines, `data: {"id":"s101","choices":[],"usage":{"prompt_tokens":123,"completion_tokens":17}}`)
			}
			lines = append(lines, `data: [DONE]`)
			for _, l := range lines {
				_, _ = io.WriteString(w, l+"\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-i101-s", upstream.URL, "org/i101-stream", "openai-chat", "live", "", "", false)

		sendStream := func(hasUsage bool) *httptest.ResponseRecorder {
			withUsage.Store(hasUsage)
			body := `{"model":"org/i101-stream","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"label"}],"tools":[{"name":"label","input_schema":{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}}]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}

		rWith := sendStream(true)
		if rWith.Code != http.StatusBadGateway || !strings.Contains(rWith.Body.String(), "invalid_upstream_tool_call") {
			t.Fatalf("流式首包前非法工具应返 502，实际 %d body=%s", rWith.Code, rWith.Body.String())
		}
		rNo := sendStream(false)
		if rNo.Code != http.StatusBadGateway {
			t.Fatalf("无用量流式首包前非法工具应返 502，实际 %d", rNo.Code)
		}

		logs, err := svc.ListRequests(context.Background(), 10)
		if err != nil || len(logs) != 2 {
			t.Fatalf("流式两次请求应严格落盘 2 条日志，实际 len=%d err=%v", len(logs), err)
		}
		var known502, zero502 int
		for _, entry := range logs {
			switch {
			case entry.StatusCode == 502 && entry.PromptTokens == 123 && entry.CompletionTokens == 17:
				known502++
			case entry.StatusCode == 502 && entry.PromptTokens == 0 && entry.CompletionTokens == 0:
				zero502++
			default:
				t.Fatalf("出现非预期流式 502 日志项: %+v", entry)
			}
		}
		if known502 != 1 || zero502 != 1 {
			t.Fatalf("流式 502 用量日志分布不符: known=%d zero=%d logs=%+v", known502, zero502, logs)
		}
	})

	t.Run("流式_首包前已观测用量后取消保留499日志实报用量", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		usageSent := make(chan struct{})
		release := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			// 仅发送纯 role 与 usage（未触发向客户端提交 200 头），随后等待取消
			_, _ = io.WriteString(w, `data: {"id":"c101","choices":[{"index":0,"delta":{"role":"assistant"}}],"usage":{"prompt_tokens":88,"completion_tokens":0}}`+"\n\n")
			if fl != nil {
				fl.Flush()
			}
			close(usageSent)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer func() {
			close(release)
			upstream.Close()
		}()
		seedR29NodeAndDep(t, svc, "node-i101-c", upstream.URL, "org/i101-cancel", "openai-chat", "live", "", "", false)

		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/i101-cancel","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			router.ServeHTTP(rec, req)
			close(done)
		}()
		<-usageSent
		time.Sleep(30 * time.Millisecond)
		cancel()
		<-done

		logs, err := svc.ListRequests(context.Background(), 5)
		if err != nil || len(logs) != 1 {
			t.Fatalf("期望仅 1 条 499 取消日志，实际 len=%d err=%v", len(logs), err)
		}
		if logs[0].StatusCode != 499 || logs[0].PromptTokens != 88 {
			t.Fatalf("首包前取消日志应为 499 且保留已观测实报输入 88，实际 %+v", logs[0])
		}
	})
}

// TestS97AnthropicChat_Issue102_MaxTokensZeroPrewarmRejected 验证 #102：
// max_tokens=0 缓存预热在中性配置与强制热调下均于入口返回 400 unsupported_cache_prewarm 且零上游调用，正预算正常透传。
func TestS97AnthropicChat_Issue102_MaxTokensZeroPrewarmRejected(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	var hits atomic.Int32
	var lastMaxTokens atomic.Int64

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var reqObj map[string]any
		_ = json.Unmarshal(raw, &reqObj)
		if mt, ok := reqObj["max_tokens"].(float64); ok {
			lastMaxTokens.Store(int64(mt))
		}
		if isStream, _ := reqObj["stream"].(bool); isStream {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			for _, l := range []string{
				`data: {"id":"s102","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			} {
				_, _ = io.WriteString(w, l+"\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"u102","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`)
	}))
	defer upstream.Close()
	// 同时测试中性部署与配置了强制 max_tokens=256 的热调部署
	seedS97NodeAndDep(t, svc, "node-i102-neutral", upstream.URL, "org/i102-neutral", "strata", "", "")
	seedS97NodeAndDep(t, svc, "node-i102-tuned", upstream.URL, "org/i102-tuned", "strata", `{"max_tokens":256,"override_client":true}`, "")

	for _, model := range []string{"org/i102-neutral", "org/i102-tuned"} {
		for _, stream := range []bool{false, true} {
			body := fmt.Sprintf(`{"model":%q,"max_tokens":0,"system":[{"type":"text","text":"shared prompt","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"warmup"}],"stream":%v}`, model, stream)
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("model=%s stream=%v max_tokens=0 应返 400，实际 %d body=%s", model, stream, rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "unsupported_cache_prewarm") {
				t.Fatalf("model=%s stream=%v 应包含错误码 unsupported_cache_prewarm: %s", model, stream, rec.Body.String())
			}
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("max_tokens=0 绝不能派发至上游，实际命中 %d 次", hits.Load())
	}

	// 非法负值与非整数拒绝
	for _, badBody := range []string{
		`{"model":"org/i102-neutral","max_tokens":-1,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"org/i102-neutral","max_tokens":"0","messages":[{"role":"user","content":"hi"}]}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(badBody))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_max_tokens") {
			t.Fatalf("非法 max_tokens 应返 400 invalid_max_tokens: code=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("非法 max_tokens 不应命中上游，实际 %d", hits.Load())
	}

	// 正预算 32 / 64 正常透传
	for _, budget := range []int64{32, 64} {
		body := fmt.Sprintf(`{"model":"org/i102-neutral","max_tokens":%d,"messages":[{"role":"user","content":"hi"}],"stream":false}`, budget)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || lastMaxTokens.Load() != budget {
			t.Fatalf("正预算 %d 应正常转发，code=%d gotMaxTokens=%d", budget, rec.Code, lastMaxTokens.Load())
		}
	}
}

// TestS97AnthropicChat_Issue103_RoleOnlyDoneStreamFailsOverAndNoFake200 验证 #103：
// OpenAI 与 Anthropic 双协议流式路径下，仅 role 前导帧 + [DONE] 不得假 200，单节点返 502、双节点自动切备，
// 同时保持显式 finish_reason:"stop" 合法空回复与兼容正文+[DONE] 成功，以及已提交头后绝不重放。
func TestS97AnthropicChat_Issue103_RoleOnlyDoneStreamFailsOverAndNoFake200(t *testing.T) {
	writeSSE := func(w http.ResponseWriter, lines ...string) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for _, l := range lines {
			_, _ = io.WriteString(w, l+"\n\n")
			if fl != nil {
				fl.Flush()
			}
		}
	}

	t.Run("双协议_单节点五类流式边界契约", func(t *testing.T) {
		cases := []struct {
			name       string
			lines      []string
			wantStatus int
		}{
			{
				name: "仅role加DONE必须502",
				lines: []string{
					`data: {"id":"p1","choices":[{"index":0,"delta":{"role":"assistant","content":null},"finish_reason":null}]}`,
					`data: [DONE]`,
				},
				wantStatus: http.StatusBadGateway,
			},
			{
				name: "仅role后EOF必须502",
				lines: []string{
					`data: {"id":"p2","choices":[{"index":0,"delta":{"role":"assistant","content":null},"finish_reason":null}]}`,
				},
				wantStatus: http.StatusBadGateway,
			},
			{
				name:       "仅DONE必须502",
				lines:      []string{`data: [DONE]`},
				wantStatus: http.StatusBadGateway,
			},
			{
				name: "显式finish_reason_stop合法空回复保留200",
				lines: []string{
					`data: {"id":"p4","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
					`data: {"id":"p4","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
					`data: [DONE]`,
				},
				wantStatus: http.StatusOK,
			},
			{
				name: "正文加DONE缺finish_reason兼容路径保留200",
				lines: []string{
					`data: {"id":"p5","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}`,
					`data: [DONE]`,
				},
				wantStatus: http.StatusOK,
			},
		}

		for _, proto := range []string{"openai", "anthropic"} {
			for _, tc := range cases {
				t.Run(proto+"/"+tc.name, func(t *testing.T) {
					svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
					up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.Copy(io.Discard, r.Body)
						writeSSE(w, tc.lines...)
					}))
					defer up.Close()
					seedR29NodeAndDep(t, svc, "node-i103", up.URL, "org/i103-m", "openai-chat", "live", "", "", false)

					var req *http.Request
					if proto == "openai" {
						req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/i103-m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
						req.Header.Set("Authorization", "Bearer "+apiKey)
					} else {
						req = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/i103-m","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
						req.Header.Set("x-api-key", apiKey)
					}
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req)
					if rec.Code != tc.wantStatus {
						t.Fatalf("%s/%s 状态码不符: got=%d want=%d body=%s", proto, tc.name, rec.Code, tc.wantStatus, rec.Body.String())
					}
					logs, err := svc.ListRequests(context.Background(), 5)
					if err != nil || len(logs) != 1 || logs[0].StatusCode != tc.wantStatus {
						t.Fatalf("%s/%s 请求日志状态不符: logs=%+v err=%v", proto, tc.name, logs, err)
					}
				})
			}
		}
	})

	t.Run("双协议_双节点主节点role_only加DONE无缝切备成功", func(t *testing.T) {
		for _, proto := range []string{"openai", "anthropic"} {
			t.Run(proto, func(t *testing.T) {
				svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
				if _, err := svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{
					RoutingStrategy: ptrStr("failover"),
					MaxRetries:      ptrInt(1),
				}); err != nil {
					t.Fatalf("更新网关配置失败: %v", err)
				}
				var primaryHits, backupHits atomic.Int32
				primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					primaryHits.Add(1)
					writeSSE(w,
						`data: {"id":"primary","choices":[{"index":0,"delta":{"role":"assistant","content":null},"finish_reason":null}]}`,
						`data: [DONE]`,
					)
				}))
				defer primary.Close()
				backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					backupHits.Add(1)
					writeSSE(w,
						`data: {"id":"backup","choices":[{"index":0,"delta":{"role":"assistant","content":"backup-ok"},"finish_reason":null}]}`,
						`data: {"id":"backup","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
						`data: [DONE]`,
					)
				}))
				defer backup.Close()
				// created_at 倒序优先，保证 primary 确定性排在第一位、backup 排在第二位
				seedS97NodeAndDep(t, svc, "node-a-primary", primary.URL, "org/i103-ha", "", "", "2027-01-01T12:00:10Z")
				seedS97NodeAndDep(t, svc, "node-b-backup", backup.URL, "org/i103-ha", "", "", "2027-01-01T12:00:00Z")

				var req *http.Request
				if proto == "openai" {
					req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/i103-ha","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
					req.Header.Set("Authorization", "Bearer "+apiKey)
				} else {
					req = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/i103-ha","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
					req.Header.Set("x-api-key", apiKey)
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "backup-ok") {
					t.Fatalf("%s 应切备返回 200 及 backup-ok，实际 code=%d body=%s", proto, rec.Code, rec.Body.String())
				}
				if primaryHits.Load() != 1 || backupHits.Load() != 1 {
					t.Fatalf("%s 命中次数不符: primary=%d backup=%d", proto, primaryHits.Load(), backupHits.Load())
				}
				logs, err := svc.ListRequests(context.Background(), 5)
				if err != nil || len(logs) != 1 || logs[0].StatusCode != 200 || logs[0].NodeID != "node-b-backup" {
					t.Fatalf("%s 日志应记录备节点 200: %+v err=%v", proto, logs, err)
				}
			})
		}
	})

	t.Run("OpenAI_已提交响应头后再遇无实质DONE仅发中断错误绝不重放切备", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		if _, err := svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{
			RoutingStrategy: ptrStr("failover"),
			MaxRetries:      ptrInt(1),
		}); err != nil {
			t.Fatalf("更新网关配置失败: %v", err)
		}
		var primaryHits, backupHits atomic.Int32
		primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			primaryHits.Add(1)
			// 连续发 35 帧纯 role 空帧，超过 maxPreHeaderSSELines(32) 触发合法提交头，再发 [DONE]
			lines := make([]string, 0, 36)
			for i := 0; i < 35; i++ {
				lines = append(lines, `data: {"id":"many","choices":[{"index":0,"delta":{"role":"assistant","content":null},"finish_reason":null}]}`)
			}
			lines = append(lines, `data: [DONE]`)
			writeSSE(w, lines...)
		}))
		defer primary.Close()
		backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			backupHits.Add(1)
			writeSSE(w, `data: {"id":"b","choices":[{"index":0,"delta":{"content":"should-not-run"},"finish_reason":"stop"}]}`, `data: [DONE]`)
		}))
		defer backup.Close()
		seedS97NodeAndDep(t, svc, "node-a-p", primary.URL, "org/i103-committed", "", "", "2027-01-01T12:00:10Z")
		seedS97NodeAndDep(t, svc, "node-b-s", backup.URL, "org/i103-committed", "", "", "2027-01-01T12:00:00Z")

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/i103-committed","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if backupHits.Load() != 0 {
			t.Fatalf("已提交响应头后绝不允许重试切备，实际 backupHits=%d", backupHits.Load())
		}
		if !strings.Contains(rec.Body.String(), `"error"`) || strings.Contains(rec.Body.String(), "data: [DONE]") {
			t.Fatalf("已提交头后应输出流内错误事件且不发假 DONE: %s", rec.Body.String())
		}
		logs, _ := svc.ListRequests(context.Background(), 5)
		if len(logs) != 1 || logs[0].StatusCode != 502 {
			t.Fatalf("日志应记为 502 失败: %+v", logs)
		}
	})
}

// TestS97AnthropicChat_Issue105_AdjacentSameRoleMessagesMerged 验证 #105：
// 真实路由（流式与非流式）下，相邻同角色 assistant 工具调用与后续 user 回执正确配对无伪造取消、无孤儿文本，
// 同时验证连续纯文本 user、拆分 user 工具回执、真实缺失结果与乱序结果全部符合契约。
func TestS97AnthropicChat_Issue105_AdjacentSameRoleMessagesMerged(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	var mu sync.Mutex
	var captured []map[string]any

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var reqObj map[string]any
		_ = json.Unmarshal(raw, &reqObj)
		mu.Lock()
		captured = append(captured, reqObj)
		mu.Unlock()
		if isStream, _ := reqObj["stream"].(bool); isStream {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			for _, l := range []string{
				`data: {"id":"s105","choices":[{"index":0,"delta":{"role":"assistant","content":"blue and sunny"},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			} {
				_, _ = io.WriteString(w, l+"\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"u105","choices":[{"index":0,"message":{"role":"assistant","content":"blue and sunny"},"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"completion_tokens":5}}`)
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-i105", upstream.URL, "org/i105-model", "openai-chat", "live", "", "", false)

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("完整路由_相邻assistant工具调用等价合并_stream=%v", stream), func(t *testing.T) {
			mu.Lock()
			captured = nil
			mu.Unlock()

			singleAssistant := fmt.Sprintf(`{
				"model":"org/i105-model","max_tokens":64,"stream":%v,
				"system":[{"type":"text","text":"sys1"},{"type":"text","text":"sys2"}],
				"messages":[
					{"role":"user","content":"Find two public facts."},
					{"role":"assistant","content":[
						{"type":"tool_use","id":"toolu_a","name":"lookup_color","input":{"item":"sky"}},
						{"type":"tool_use","id":"toolu_b","name":"lookup_weather","input":{"city":"tokyo"}}
					]},
					{"role":"user","content":[
						{"type":"tool_result","tool_use_id":"toolu_a","content":"blue"},
						{"type":"tool_result","tool_use_id":"toolu_b","content":"sunny"},
						{"type":"text","text":"Summarize the two results."}
					]}
				]
			}`, stream)

			adjacentAssistants := fmt.Sprintf(`{
				"model":"org/i105-model","max_tokens":64,"stream":%v,
				"system":[{"type":"text","text":"sys1"},{"type":"text","text":"sys2"}],
				"messages":[
					{"role":"user","content":"Find two public facts."},
					{"role":"assistant","content":[{"type":"tool_use","id":"toolu_a","name":"lookup_color","input":{"item":"sky"}}]},
					{"role":"assistant","content":[{"type":"tool_use","id":"toolu_b","name":"lookup_weather","input":{"city":"tokyo"}}]},
					{"role":"user","content":[
						{"type":"tool_result","tool_use_id":"toolu_a","content":"blue"},
						{"type":"tool_result","tool_use_id":"toolu_b","content":"sunny"},
						{"type":"text","text":"Summarize the two results."}
					]}
				]
			}`, stream)

			for _, body := range []string{singleAssistant, adjacentAssistants} {
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				req.Header.Set("x-api-key", apiKey)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("期望 200，实际 %d body=%s", rec.Code, rec.Body.String())
				}
			}

			mu.Lock()
			gotSingle := captured[0]["messages"]
			gotAdj := captured[1]["messages"]
			mu.Unlock()
			rawAdj, _ := json.Marshal(gotAdj)
			if strings.Contains(string(rawAdj), "工具调用未返回结果或已取消") || strings.Contains(string(rawAdj), "历史工具结果") {
				t.Fatalf("相邻 assistant 合法回执绝不应出现伪造取消或孤儿文本: %s", string(rawAdj))
			}
			if !reflect.DeepEqual(gotSingle, gotAdj) {
				rawSingle, _ := json.Marshal(gotSingle)
				t.Fatalf("相邻 assistant 合并后应与单 assistant 完全等价:\nsingle=%s\nadj   =%s", rawSingle, rawAdj)
			}
		})
	}

	t.Run("连续纯文本user_拆分user回执_真实缺失与乱序回执", func(t *testing.T) {
		// 1. 连续纯文本 user 合并为一个逻辑轮次 + 拆分两条 user 分别交回工具结果
		res, err := translateAnthropicRequest(map[string]any{
			"model":      "org/i105-model",
			"max_tokens": 64,
			"messages": []any{
				map[string]any{"role": "user", "content": "first line"},
				map[string]any{"role": "user", "content": "second line"},
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "thinking", "thinking": "plan A"},
					map[string]any{"type": "tool_use", "id": "call_a", "name": "f1", "input": map[string]any{}},
				}},
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "tool_use", "id": "call_b", "name": "f2", "input": map[string]any{}},
				}},
				// 乱序且拆在两条连续 user 中返回
				map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "call_b", "content": "res_b"},
				}},
				map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "call_a", "content": "res_a"},
					map[string]any{"type": "text", "text": "done"},
				}},
			},
		}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		msgs := res.payload["messages"].([]any)
		// 预期结构：user("first line\nsecond line") -> assistant(thinking + [call_a, call_b]) -> tool(call_a=res_a) -> tool(call_b=res_b) -> user("done")
		if len(msgs) != 5 {
			b, _ := json.Marshal(msgs)
			t.Fatalf("期望 5 条 OpenAI 消息，实际 %d: %s", len(msgs), b)
		}
		if msgs[0].(map[string]any)["content"] != "first line\nsecond line" {
			t.Fatalf("连续 user 未合并为单逻辑轮: %+v", msgs[0])
		}
		asst := msgs[1].(map[string]any)
		if asst["reasoning_content"] != "plan A" || len(asst["tool_calls"].([]any)) != 2 {
			t.Fatalf("连续 assistant 未保留 thinking 与双 tool_calls: %+v", asst)
		}
		t0 := msgs[2].(map[string]any)
		t1 := msgs[3].(map[string]any)
		if t0["tool_call_id"] != "call_a" || t0["content"] != "res_a" || t1["tool_call_id"] != "call_b" || t1["content"] != "res_b" {
			t.Fatalf("乱序拆分回执未按原序对齐: t0=%+v t1=%+v", t0, t1)
		}

		// 2. 真实缺失回执仍由 repairAnthropicOpenAIToolMessages 补齐取消占位
		resMiss, err := translateAnthropicRequest(map[string]any{
			"model":      "org/i105-model",
			"max_tokens": 64,
			"messages": []any{
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "tool_use", "id": "call_ok", "name": "f1", "input": map[string]any{}},
					map[string]any{"type": "tool_use", "id": "call_missing", "name": "f2", "input": map[string]any{}},
				}},
				map[string]any{"role": "user", "content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "call_ok", "content": "ok"},
				}},
			},
		}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		rawMiss, _ := json.Marshal(resMiss.payload["messages"])
		if !strings.Contains(string(rawMiss), "工具调用未返回结果或已取消") {
			t.Fatalf("真实缺失回执应继续补齐取消占位: %s", rawMiss)
		}
	})
}

// TestS97AnthropicChat_Issue107_StructuredOutputAndStrictTool 验证 #107：
// output_config.format(json_schema) 映射为 OpenAI response_format，tools[*].strict:true 保留，
// 未知 format / 非法 strict 明确返 400 且不静默丢弃。
func TestS97AnthropicChat_Issue107_StructuredOutputAndStrictTool(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	var mu sync.Mutex
	var lastPayload map[string]any
	var hits atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var reqObj map[string]any
		_ = json.Unmarshal(raw, &reqObj)
		mu.Lock()
		lastPayload = reqObj
		mu.Unlock()
		if isStream, _ := reqObj["stream"].(bool); isStream {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			for _, l := range []string{
				`data: {"id":"s107","choices":[{"index":0,"delta":{"role":"assistant","content":"{\"label\":\"work\"}"},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			} {
				_, _ = io.WriteString(w, l+"\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"u107","choices":[{"index":0,"message":{"role":"assistant","content":"{\"label\":\"work\"}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":4}}`)
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-i107", upstream.URL, "org/i107-model", "openai-chat", "live", "", "", false)

	// 1. JSON Schema + strict:true 工具同时存在，流式与非流式均正确映射（含 schema 属性名为 image_url 不被媒体检查误拦）
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("结构化输出与strict工具组合_stream=%v", stream), func(t *testing.T) {
			body := fmt.Sprintf(`{
				"model":"org/i107-model","max_tokens":128,"stream":%v,
				"messages":[{"role":"user","content":"Return a note label."}],
				"output_config":{"format":{"type":"json_schema","schema":{"type":"object","properties":{"label":{"type":"string"},"image_url":{"type":"string"}},"required":["label"],"additionalProperties":false}}},
				"tools":[
					{"name":"save_note","description":"Save note","strict":true,"input_schema":{"type":"object","properties":{"label":{"type":"string"}},"required":["label"],"additionalProperties":false}},
					{"name":"loose_tool","description":"Loose","strict":false,"input_schema":{"type":"object","properties":{"x":{"type":"string"}}}},
					{"name":"plain_tool","description":"Plain","input_schema":{"type":"object","properties":{"y":{"type":"string"}}}}
				]
			}`, stream)
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("期望 200，实际 %d body=%s", rec.Code, rec.Body.String())
			}
			mu.Lock()
			got := lastPayload
			mu.Unlock()

			rf, ok := got["response_format"].(map[string]any)
			if !ok || rf["type"] != "json_schema" {
				t.Fatalf("response_format 映射缺失: %+v", got["response_format"])
			}
			jsObj, _ := rf["json_schema"].(map[string]any)
			if jsObj["strict"] != true || jsObj["name"] == "" {
				t.Fatalf("json_schema 字段异常: %+v", jsObj)
			}
			schema, _ := jsObj["schema"].(map[string]any)
			if schema["additionalProperties"] != false {
				t.Fatalf("schema 约束未保真: %+v", schema)
			}

			tools := got["tools"].([]any)
			fn0 := tools[0].(map[string]any)["function"].(map[string]any)
			fn1 := tools[1].(map[string]any)["function"].(map[string]any)
			fn2 := tools[2].(map[string]any)["function"].(map[string]any)
			if fn0["strict"] != true {
				t.Fatalf("strict:true 工具未透传 strict 字段: %+v", fn0)
			}
			if fn1["strict"] != false {
				t.Fatalf("strict:false 工具字段不符: %+v", fn1)
			}
			if _, exists := fn2["strict"]; exists {
				t.Fatalf("未声明 strict 的普通工具不应多出 strict 字段: %+v", fn2)
			}
		})
	}

	// 2. 未知 output_config.format 类型、缺失 schema、非布尔 strict 均返 400 且不派发上游
	hitsBefore := hits.Load()
	for _, tc := range []struct {
		name     string
		body     string
		wantCode string
	}{
		{"未知format类型", `{"model":"org/i107-model","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"output_config":{"format":{"type":"xml"}}}`, "unsupported_output_format"},
		{"缺失schema", `{"model":"org/i107-model","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"output_config":{"format":{"type":"json_schema"}}}`, "invalid_output_format"},
		{"非布尔strict", `{"model":"org/i107-model","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"bad","strict":"yes","input_schema":{"type":"object"}}]}`, "invalid_tools"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(tc.body))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.wantCode) {
				t.Fatalf("%s 应返 400 %s，实际 %d body=%s", tc.name, tc.wantCode, rec.Code, rec.Body.String())
			}
		})
	}
	if hits.Load() != hitsBefore {
		t.Fatalf("非法 output_config/strict 不应派发上游")
	}
}

// TestS97AnthropicChat_Issue108_EffortAndAdaptiveThinking 验证 #108：
// output_config.effort 与 thinking:{type:"adaptive"} 准确映射为 reasoning_effort（含 Strata、gpt-oss 与管理员 OverrideClient），
// 保持 disabled 优先、固定 budget+effort 保留、强制工具调用保护及非法档位显式返 400。
func TestS97AnthropicChat_Issue108_EffortAndAdaptiveThinking(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	var mu sync.Mutex
	var lastPayload map[string]any
	var hits atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var reqObj map[string]any
		_ = json.Unmarshal(raw, &reqObj)
		mu.Lock()
		lastPayload = reqObj
		mu.Unlock()
		if isStream, _ := reqObj["stream"].(bool); isStream {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			for _, l := range []string{
				`data: {"id":"s108","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			} {
				_, _ = io.WriteString(w, l+"\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"u108","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":6,"completion_tokens":2}}`)
	}))
	defer upstream.Close()

	// 1. Strata Qwen4 部署（中性热调）
	seedS97NodeAndDep(t, svc, "node-i108-strata", upstream.URL, "synthetic/qwen4", "strata", "", "")
	// 2. 管理员客户端优先热调（OverrideClient=false, ReasoningEffort=high）
	seedS97NodeAndDep(t, svc, "node-i108-client-first", upstream.URL, "synthetic/qwen4-cf", "strata", `{"reasoning_effort":"high","override_client":false}`, "")
	// 3. 管理员强制覆盖热调（OverrideClient=true, ReasoningEffort=high）
	seedS97NodeAndDep(t, svc, "node-i108-override", upstream.URL, "synthetic/qwen4-ov", "strata", `{"reasoning_effort":"high","override_client":true}`, "")
	// 4. gpt-oss 模型族（xhigh/max 须安全归一化为 high）
	seedS97NodeAndDep(t, svc, "node-i108-gptoss", upstream.URL, "openai/gpt-oss-20b", "vllm", "", "")

	callAndCapture := func(t *testing.T, body string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("期望 200，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		mu.Lock()
		defer mu.Unlock()
		return lastPayload
	}

	// adaptive + low/high/xhigh/max，流与非流
	for _, tc := range []struct {
		effort string
		want   string
	}{
		{"low", "low"},
		{"medium", "medium"},
		{"high", "high"},
		{"xhigh", "xhigh"},
		{"max", "xhigh"},
	} {
		for _, stream := range []bool{false, true} {
			got := callAndCapture(t, fmt.Sprintf(`{"model":"synthetic/qwen4","max_tokens":128,"messages":[{"role":"user","content":"sum"}],"thinking":{"type":"adaptive"},"output_config":{"effort":%q},"stream":%v}`, tc.effort, stream))
			if got["reasoning_effort"] != tc.want {
				t.Fatalf("adaptive+%s(stream=%v) 期望 reasoning_effort=%q，实际 %+v", tc.effort, stream, tc.want, got)
			}
		}
	}

	// 单独 effort low（无 thinking）
	gotSolo := callAndCapture(t, `{"model":"synthetic/qwen4","max_tokens":128,"messages":[{"role":"user","content":"sum"}],"output_config":{"effort":"low"}}`)
	if gotSolo["reasoning_effort"] != "low" {
		t.Fatalf("单独 effort=low 应保留 reasoning_effort=low，实际 %+v", gotSolo)
	}

	// 仅 adaptive（无 effort）不静默退回无参数
	gotAdaptiveOnly := callAndCapture(t, `{"model":"synthetic/qwen4","max_tokens":128,"messages":[{"role":"user","content":"sum"}],"thinking":{"type":"adaptive"}}`)
	if gotAdaptiveOnly["reasoning_effort"] != "high" {
		t.Fatalf("单独 adaptive 应映射为默认档位 high，实际 %+v", gotAdaptiveOnly)
	}

	// 固定 budget 1024 + effort low 同时保留
	gotFixed := callAndCapture(t, `{"model":"synthetic/qwen4","max_tokens":2048,"messages":[{"role":"user","content":"sum"}],"thinking":{"type":"enabled","budget_tokens":1024},"output_config":{"effort":"low"}}`)
	if gotFixed["reasoning_effort"] != "low" || int(gotFixed["reasoning_budget_tokens"].(float64)) != 1024 {
		t.Fatalf("fixed budget1024+low 应同时保留预算与档位，实际 %+v", gotFixed)
	}

	// disabled 优先级高于 effort low（Strata 下转为 reasoning_effort=none）
	gotDisabled := callAndCapture(t, `{"model":"synthetic/qwen4","max_tokens":128,"messages":[{"role":"user","content":"sum"}],"thinking":{"type":"disabled"},"output_config":{"effort":"low"}}`)
	if gotDisabled["reasoning_effort"] != "none" {
		t.Fatalf("disabled+low 在 Strata 下应保持关闭思考(reasoning_effort=none)，实际 %+v", gotDisabled)
	}

	// 无参数对照：不额外注入 reasoning_effort
	gotPlain := callAndCapture(t, `{"model":"synthetic/qwen4","max_tokens":128,"messages":[{"role":"user","content":"sum"}]}`)
	if _, exists := gotPlain["reasoning_effort"]; exists {
		t.Fatalf("无思考/effort 参数不应注入 reasoning_effort: %+v", gotPlain)
	}

	// 强制工具选择保护（tool_choice=any 时不注入开启思考）
	gotForcedTool := callAndCapture(t, `{"model":"synthetic/qwen4","max_tokens":128,"messages":[{"role":"user","content":"sum"}],"tools":[{"name":"t1","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"},"thinking":{"type":"adaptive"},"output_config":{"effort":"low"}}`)
	if _, exists := gotForcedTool["reasoning_effort"]; exists {
		t.Fatalf("强制工具选择保护生效时不应注入 reasoning_effort: %+v", gotForcedTool)
	}

	// 管理员热调：客户端优先尊重 low；强制覆盖覆写为 high
	gotCF := callAndCapture(t, `{"model":"synthetic/qwen4-cf","max_tokens":128,"messages":[{"role":"user","content":"sum"}],"thinking":{"type":"adaptive"},"output_config":{"effort":"low"}}`)
	if gotCF["reasoning_effort"] != "low" {
		t.Fatalf("OverrideClient=false 应尊重客户端 effort=low，实际 %+v", gotCF)
	}
	gotOV := callAndCapture(t, `{"model":"synthetic/qwen4-ov","max_tokens":128,"messages":[{"role":"user","content":"sum"}],"thinking":{"type":"adaptive"},"output_config":{"effort":"low"}}`)
	if gotOV["reasoning_effort"] != "high" {
		t.Fatalf("OverrideClient=true 应按管理员热调覆写为 high，实际 %+v", gotOV)
	}

	// gpt-oss 模型族将 xhigh 安全归一化为 high
	gotOSS := callAndCapture(t, `{"model":"openai/gpt-oss-20b","max_tokens":128,"messages":[{"role":"user","content":"sum"}],"output_config":{"effort":"xhigh"}}`)
	if gotOSS["reasoning_effort"] != "high" {
		t.Fatalf("gpt-oss 不支持 xhigh，应归一化为 high，实际 %+v", gotOSS)
	}

	// 非法/不支持档位与非法 thinking 明确返 400 且不派发上游
	hitsBefore := hits.Load()
	for _, tc := range []struct {
		name     string
		body     string
		wantCode string
	}{
		{"不支持的effort档位", `{"model":"synthetic/qwen4","max_tokens":128,"messages":[{"role":"user","content":"sum"}],"output_config":{"effort":"turbo"}}`, "invalid_effort"},
		{"空字符串effort", `{"model":"synthetic/qwen4","max_tokens":128,"messages":[{"role":"user","content":"sum"}],"output_config":{"effort":""}}`, "invalid_effort"},
		{"非字符串effort", `{"model":"synthetic/qwen4","max_tokens":128,"messages":[{"role":"user","content":"sum"}],"output_config":{"effort":99}}`, "invalid_effort"},
		{"未知thinking类型", `{"model":"synthetic/qwen4","max_tokens":128,"messages":[{"role":"user","content":"sum"}],"thinking":{"type":"magic"}}`, "invalid_thinking"},
		{"adaptive混传budget_tokens", `{"model":"synthetic/qwen4","max_tokens":128,"messages":[{"role":"user","content":"sum"}],"thinking":{"type":"adaptive","budget_tokens":512}}`, "invalid_thinking"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(tc.body))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.wantCode) {
				t.Fatalf("%s 应返 400 %s，实际 %d body=%s", tc.name, tc.wantCode, rec.Code, rec.Body.String())
			}
		})
	}
	if hits.Load() != hitsBefore {
		t.Fatalf("非法 effort/thinking 不应命中上游")
	}
}

// TestS97AnthropicChat_Issue115_Upstream429RetryAfter 验证 #115：
// Anthropic 流式与非流式在同源上游 429 时保留规范校验后的 Retry-After（整数秒与未来 HTTP-date），
// 丢弃非法/过期值与任意上游头，且发生切备成功或终态来源变更时绝不泄漏陈旧 Retry-After。
func TestS97AnthropicChat_Issue115_Upstream429RetryAfter(t *testing.T) {
	t.Run("单节点同源429_合法整数与日期透传_非法过期无头与非429拒绝泄漏", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		futureDate := time.Now().UTC().Add(90 * time.Second).Truncate(time.Second)
		pastDate := time.Now().UTC().Add(-60 * time.Second).Truncate(time.Second)

		var mu sync.Mutex
		var statusCode int
		var retryAfterHeader string

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			mu.Lock()
			sc, ra := statusCode, retryAfterHeader
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Upstream-Secret", "do-not-copy")
			if ra != "" {
				w.Header().Set("Retry-After", ra)
			}
			w.WriteHeader(sc)
			_, _ = io.WriteString(w, `{"error":{"message":"Synthetic provider failure for this sample."}}`)
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-i115", upstream.URL, "org/i115-model", "openai-chat", "live", "", "", false)

		cases := []struct {
			name            string
			status          int
			upstreamRA      string
			wantRA          string
			wantErrorType   string
			wantErrorCode   string
		}{
			{"429合法整数秒", 429, "3", "3", "rate_limit_error", "upstream_rate_limited"},
			{"429合法未来HTTP日期", 429, futureDate.Format(http.TimeFormat), futureDate.Format(http.TimeFormat), "rate_limit_error", "upstream_rate_limited"},
			{"429已过期HTTP日期丢弃", 429, pastDate.Format(http.TimeFormat), "", "rate_limit_error", "upstream_rate_limited"},
			{"429非法字符串丢弃", 429, "not-a-number", "", "rate_limit_error", "upstream_rate_limited"},
			{"429负数丢弃", 429, "-5", "", "rate_limit_error", "upstream_rate_limited"},
			{"429无头不伪造", 429, "", "", "rate_limit_error", "upstream_rate_limited"},
			{"400带RetryAfter不透传", 400, "9", "", "invalid_request_error", "invalid_request"},
		}

		for _, tc := range cases {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s_stream=%v", tc.name, stream), func(t *testing.T) {
					mu.Lock()
					statusCode, retryAfterHeader = tc.status, tc.upstreamRA
					mu.Unlock()
					body := fmt.Sprintf(`{"model":"org/i115-model","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":%v}`, stream)
					req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
					req.Header.Set("x-api-key", apiKey)
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req)

					if rec.Code != tc.status {
						t.Fatalf("状态码不符: got=%d want=%d body=%s", rec.Code, tc.status, rec.Body.String())
					}
					if gotRA := rec.Header().Get("Retry-After"); gotRA != tc.wantRA {
						t.Fatalf("Retry-After 不符: got=%q want=%q", gotRA, tc.wantRA)
					}
					if rec.Header().Get("X-Upstream-Secret") != "" {
						t.Fatalf("绝不能复制任意上游自定义头")
					}
					var errResp struct {
						Error struct {
							Type string `json:"type"`
							Code string `json:"code"`
						} `json:"error"`
					}
					_ = json.Unmarshal(rec.Body.Bytes(), &errResp)
					if errResp.Error.Type != tc.wantErrorType || errResp.Error.Code != tc.wantErrorCode {
						t.Fatalf("错误分类回归: got=%+v want=(%s,%s)", errResp.Error, tc.wantErrorType, tc.wantErrorCode)
					}
				})
			}
		}
	})

	t.Run("切备成功或终态来源变更时绝不泄漏前序节点Retry_After", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		if _, err := svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{
			RoutingStrategy: ptrStr("failover"),
			MaxRetries:      ptrInt(1),
		}); err != nil {
			t.Fatalf("更新网关配置失败: %v", err)
		}
		// 主节点返回 503（带 Retry-After: 45，触发切备），备节点返回无 Retry-After 的 429
		var primaryHits, backupHits atomic.Int32
		primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			primaryHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"message":"primary overloaded"}}`)
		}))
		defer primary.Close()
		var backupMode atomic.Int32
		backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			backupHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if backupMode.Load() == 0 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"message":"backup rate limited without header"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"id":"ok","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
		}))
		defer backup.Close()
		seedS97NodeAndDep(t, svc, "node-a-115", primary.URL, "org/i115-ha", "", "", "2027-01-01T12:00:10Z")
		seedS97NodeAndDep(t, svc, "node-b-115", backup.URL, "org/i115-ha", "", "", "2027-01-01T12:00:00Z")

		// 场景 A：切备后备节点返回无头 429，绝不能携带主节点的 45
		reqA := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/i115-ha","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`))
		reqA.Header.Set("x-api-key", apiKey)
		recA := httptest.NewRecorder()
		router.ServeHTTP(recA, reqA)
		if recA.Code != http.StatusTooManyRequests || recA.Header().Get("Retry-After") != "" || primaryHits.Load() != 1 || backupHits.Load() != 1 {
			t.Fatalf("来源变更后不应携带前节点 Retry-After: code=%d ra=%q pHits=%d bHits=%d", recA.Code, recA.Header().Get("Retry-After"), primaryHits.Load(), backupHits.Load())
		}

		// 场景 B：切备后备节点成功返回 200，绝不能有 Retry-After
		backupMode.Store(1)
		reqB := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/i115-ha","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`))
		reqB.Header.Set("x-api-key", apiKey)
		recB := httptest.NewRecorder()
		router.ServeHTTP(recB, reqB)
		if recB.Code != http.StatusOK || recB.Header().Get("Retry-After") != "" {
			t.Fatalf("切备成功响应不应带 Retry-After: code=%d ra=%q", recB.Code, recB.Header().Get("Retry-After"))
		}
	})

	t.Run("OpenAI透传响应usage不受Anthropic缓存细分影响且网关自身限流头不回归", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"oai-98","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":20,"total_tokens":1020,"prompt_tokens_details":{"cached_tokens":800}}}`)
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-oai-98", upstream.URL, "org/oai-98", "openai-chat", "live", "", "", false)

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/oai-98","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("OpenAI 对话应返 200，实际 %d", rec.Code)
		}
		var obj map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &obj)
		u := obj["usage"].(map[string]any)
		if int(u["prompt_tokens"].(float64)) != 1000 {
			t.Fatalf("OpenAI 原响应 usage 不应被改写: %+v", u)
		}
		details := u["prompt_tokens_details"].(map[string]any)
		if int(details["cached_tokens"].(float64)) != 800 {
			t.Fatalf("OpenAI 原响应 cached_tokens 丢失: %+v", details)
		}

		// 验证已过期的 Retry-After 元数据在回写阶段不会写出陈旧头
		expiredErr := &upstreamResponseMetaError{
			err:              &UpstreamStatusError{StatusCode: http.StatusTooManyRequests, Message: "429"},
			retryAfter:       "1",
			retryAfterExpiry: time.Now().Add(-time.Second),
			hasRetryAfter:    true,
		}
		recExp := httptest.NewRecorder()
		applyUpstreamRetryAfterHeader(recExp, http.StatusTooManyRequests, expiredErr)
		if recExp.Header().Get("Retry-After") != "" {
			t.Fatalf("已过期的 Retry-After 不应回写: %q", recExp.Header().Get("Retry-After"))
		}
	})
}

func ptrStr(s string) *string { return &s }
func ptrInt(n int) *int       { return &n }

// seedS97NodeAndDep 写入测试节点、配方（可指定 engine 如 strata）与部署实例，参数语义清晰不混淆。
func seedS97NodeAndDep(t *testing.T, svc *Service, nodeID, endpointURL, modelName, engineType, tuningJSON, createdAt string) {
	t.Helper()
	seedR29NodeAndDep(t, svc, nodeID, endpointURL, modelName, "openai-chat", "live", tuningJSON, createdAt, false)
	if strings.TrimSpace(engineType) != "" {
		now := createdAt
		if now == "" {
			now = core.UTCNowISO()
		}
		wfJSON := fmt.Sprintf(`{"engine":%q}`, engineType)
		if _, err := svc.store.SQL.Exec(`INSERT OR REPLACE INTO recipes (
			id, name, category, description, builtin, workflow_json, extracted_params_json, created_at, updated_at
		) VALUES (?, ?, 'llm', '', 1, ?, '[]', ?, ?)`, "rcp-r29-"+nodeID, modelName, wfJSON, now, now); err != nil {
			t.Fatalf("写入测试配方 engine=%s 失败: %v", engineType, err)
		}
	}
}
