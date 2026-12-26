package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestS82OpenAIChatImageFallbackRetry(t *testing.T) {
	for _, stream := range []bool{false, true} {
		label := "非流式"
		if stream {
			label = "流式"
		}
		t.Run(label+"_纯文本引擎拒图400自动剥图降级保住长会话且不熔断", func(t *testing.T) {
			svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
			attempts := 0
			var firstBody, secondBody string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts++
				raw, _ := io.ReadAll(r.Body)
				bodyStr := string(raw)
				if attempts == 1 {
					firstBody = bodyStr
				} else {
					secondBody = bodyStr
				}
				if strings.Contains(bodyStr, `"image_url"`) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"At most 0 image(s) may be provided in one prompt. (parameter=image)","type":"BadRequestError","code":400}}`))
					return
				}
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+`{"id":"s82-s","choices":[{"index":0,"delta":{"role":"assistant","content":"已按纯文本降级续聊成功"},"finish_reason":null}]}`+"\n\n")
					_, _ = io.WriteString(w, "data: "+`{"id":"s82-s","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"s82-u","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"已按纯文本降级续聊成功"}}]}`))
			}))
			defer upstream.Close()
			seedR29NodeAndDep(t, svc, "node-s82-oai", upstream.URL, "OpenUncensored/Qwen4-35B-A3B-Uncensored", "openai-chat", "live", "", "", false)

			reqPayload := map[string]any{
				"model":  "OpenUncensored/Qwen4-35B-A3B-Uncensored",
				"stream": stream,
				"messages": []any{
					map[string]any{
						"role": "user",
						"content": []any{
							map[string]any{"type": "text", "text": "前面贴过一张截图"},
							map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,iVBORw0KGgo="}},
						},
					},
					map[string]any{
						"role":    "assistant",
						"content": "",
						"tool_calls": []any{
							map[string]any{"id": "call_cap", "type": "function", "function": map[string]any{"name": "capture", "arguments": "{}"}},
						},
					},
					map[string]any{
						"role":         "tool",
						"tool_call_id": "call_cap",
						"content": []any{
							map[string]any{"type": "text", "text": "已截屏"},
							map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AQID"}},
						},
					},
					map[string]any{"role": "user", "content": "继续帮我分析日志"},
				},
			}
			rawReq, _ := json.Marshal(reqPayload)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(rawReq)))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK || attempts != 2 {
				t.Fatalf("预期自动剥图重试 1 次后返回 200，实际 code=%d attempts=%d body=%s", rec.Code, attempts, rec.Body.String())
			}
			if got := rec.Header().Get("X-Nexus-Media-Fallback"); got != "image-stripped" {
				t.Fatalf("预期响应头携带 X-Nexus-Media-Fallback=image-stripped，实际 %q", got)
			}
			if !strings.Contains(firstBody, `"image_url"`) {
				t.Fatalf("首次请求应保留原图给多模态优先尝试，实际: %s", firstBody)
			}
			if strings.Contains(secondBody, `"image_url"`) || strings.Contains(secondBody, "iVBORw0KGgo=") {
				t.Fatalf("降级重试载荷仍残留图片内容: %s", secondBody)
			}
			if !strings.Contains(secondBody, "该消息附带的图片已由网关自动剥离") || !strings.Contains(secondBody, "工具返回了图片内容，但当前在线模型以纯文本模式运行") {
				t.Fatalf("降级重试载荷缺少用户图或工具图中文占位说明: %s", secondBody)
			}
			if !strings.Contains(rec.Body.String(), "已按纯文本降级续聊成功") {
				t.Fatalf("客户端未收到降级重试后的正常正文: %s", rec.Body.String())
			}
			if svc.IsCircuitOpen("node-s82-oai") {
				t.Fatal("纯文本拒图自动降级成功后严禁触发节点熔断")
			}
		})
	}

	t.Run("降级重试仍被上游拒绝400时不得残留降级成功响应头", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"At most 0 image(s) may be provided in one prompt. (parameter=image)","type":"BadRequestError","code":400}}`))
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-s82-hard400", upstream.URL, "org/text-only", "openai-chat", "live", "", "", false)

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/text-only","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AQID"}}]}]}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("预期透传 400，实际 %d: %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Nexus-Media-Fallback"); got != "" {
			t.Fatalf("降级失败时不得残留 X-Nexus-Media-Fallback，实际 %q", got)
		}
		if !strings.Contains(rec.Body.String(), `"code":"image_not_supported"`) {
			t.Fatalf("缺少 image_not_supported 错误码: %s", rec.Body.String())
		}
	})
}

func TestS82AnthropicUserImageFallbackRetry(t *testing.T) {
	for _, stream := range []bool{false, true} {
		label := "非流式"
		if stream {
			label = "流式"
		}
		t.Run(label+"_用户直接贴图撞纯文本上游自动降级文本占位重试", func(t *testing.T) {
			svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
			attempts := 0
			var secondBody string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts++
				raw, _ := io.ReadAll(r.Body)
				bodyStr := string(raw)
				if strings.Contains(bodyStr, `"image_url"`) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"At most 0 image(s) may be provided in one prompt. (parameter=image)"}}`))
					return
				}
				secondBody = bodyStr
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+`{"choices":[{"delta":{"content":"克劳德用户图已降级续聊"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"s82-anth","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"克劳德用户图已降级续聊"}}]}`))
			}))
			defer upstream.Close()
			seedR29NodeAndDep(t, svc, "node-s82-anth", upstream.URL, "OpenUncensored/Qwen4-35B-A3B-Uncensored", "openai-chat", "live", "", "", false)

			reqPayload := map[string]any{
				"model":  "OpenUncensored/Qwen4-35B-A3B-Uncensored",
				"stream": stream,
				"messages": []any{
					map[string]any{
						"role": "user",
						"content": []any{
							map[string]any{"type": "text", "text": "帮我看看这张图"},
							map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "AQID"}},
						},
					},
				},
			}
			rawReq, _ := json.Marshal(reqPayload)
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(rawReq)))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK || attempts != 2 {
				t.Fatalf("预期 Anthropic 用户贴图自动降级重试 1 次返 200，实际 code=%d attempts=%d body=%s", rec.Code, attempts, rec.Body.String())
			}
			if got := rec.Header().Get("X-Nexus-Media-Fallback"); got != "image-stripped" {
				t.Fatalf("预期携带 X-Nexus-Media-Fallback=image-stripped，实际 %q", got)
			}
			if strings.Contains(secondBody, `"image_url"`) || !strings.Contains(secondBody, "该消息附带的图片已由网关自动剥离") {
				t.Fatalf("Anthropic 用户图降级载荷异常: %s", secondBody)
			}
			if !strings.Contains(rec.Body.String(), "克劳德用户图已降级续聊") {
				t.Fatalf("未返回预期正文: %s", rec.Body.String())
			}
		})
	}
}
