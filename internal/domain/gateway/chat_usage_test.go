package gateway_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestChatUnaryRecordsMissingAndReportedUsage(t *testing.T) {
	const content = `[{"message":{"content":"一二三四五六"}}]`
	const tools = `[{"message":{"content":null,"tool_calls":[{"id":"call_identifier_excluded","type":"function","function":{"name":"sum","arguments":"{\"n\":1}"}}]}}]`
	for _, tc := range []struct {
		name, choices, usage string
		prompt, output       int
	}{
		{"普通中文正文", content, "", 1, 2},
		{"只有推理且有镜像", `[{"message":{"reasoning":"一二三四五六"}}]`, "", 1, 2},
		{"多个候选与文本块", `[{"message":{"content":[{"type":"text","text":"甲乙丙"},{"type":"text","text":"丁戊己"}]}},{"message":{"content":"一二三"}}]`, "", 1, 3},
		{"只有工具调用", tools, "", 1, 4},
		{"旧格式函数调用", `[{"message":{"function_call":{"name":"sum","arguments":"{\"n\":1}"}}}]`, "", 1, 4},
		{"仅含拒答文本", `[{"message":{"content":null,"refusal":"请求无法处理"}}]`, "", 1, 2},
		{"确实没有输出", `[{"message":{"content":null}}]`, "", 1, 0},
		{"精确计数", content, `{"prompt_tokens":42,"completion_tokens":17}`, 42, 17},
		{"精确零", content, `{"prompt_tokens":0,"completion_tokens":0}`, 0, 0},
		{"部分计数保留精确输入", content, `{"input_tokens":9}`, 9, 2},
		{"由总量还原缺失输出", content, `{"prompt_tokens":7,"total_tokens":20}`, 7, 13},
		{"由总量还原缺失输入", content, `{"output_tokens":7,"total_tokens":20}`, 13, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGatewayHarness(t, core.ModeLive)
			apiKey := createTestAPIKey(t, h)
			response := `{"choices":` + tc.choices
			if tc.usage != "" {
				response += `,"usage":` + tc.usage
			}
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, response+"}")
			}))
			defer up.Close()
			h.seedDeployment(t, "node-usage", "T4", up.URL, "usage-model", "openai-chat", "live", "{}", 1, 100)
			ctx := context.Background()
			for i, path := range []string{"/v1/chat/completions", "/v1/messages"} {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"usage-model","max_tokens":100,"messages":[{"role":"user","content":"你好"}]}`))
				req.Header.Set("Authorization", "Bearer "+apiKey)
				rec := httptest.NewRecorder()
				h.router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s 返回 HTTP %d", path, rec.Code)
				}
				var reply struct {
					Usage json.RawMessage `json:"usage"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
					t.Fatal(err)
				}
				if i == 0 && (len(reply.Usage) == 0) != (tc.usage == "") {
					t.Errorf("OpenAI 透传响应改变了上游 usage 字段")
				}
				if i == 1 {
					var reported struct {
						Input  int `json:"input_tokens"`
						Output int `json:"output_tokens"`
					}
					if err := json.Unmarshal(reply.Usage, &reported); err != nil || reported.Input != tc.prompt || reported.Output != tc.output {
						t.Errorf("%s 客户端用量 %d/%d，期望 %d/%d：%v", path, reported.Input, reported.Output, tc.prompt, tc.output, err)
					}
				}
				stats, err := h.gwSvc.GetUsageStats(ctx, 24)
				if err != nil || stats.TotalRequests != int64(i+1) || stats.TotalPromptTokens != int64((i+1)*tc.prompt) || stats.TotalCompletionTokens != int64((i+1)*tc.output) {
					t.Errorf("%s 累积 %d 次，输入/输出 %d/%d，期望 %d/%d：%v", path, stats.TotalRequests, stats.TotalPromptTokens, stats.TotalCompletionTokens, (i+1)*tc.prompt, (i+1)*tc.output, err)
				}
			}
			logs, err := h.gwSvc.ListRequests(ctx, 5)
			if err != nil || len(logs) != 2 {
				t.Fatalf("查询请求日志：共 %d 条，错误 %v", len(logs), err)
			}
			for _, entry := range logs {
				if entry.PromptTokens != tc.prompt || entry.CompletionTokens != tc.output {
					t.Errorf("%s 请求日志输入/输出 %d/%d，期望 %d/%d", entry.Protocol, entry.PromptTokens, entry.CompletionTokens, tc.prompt, tc.output)
				}
			}
		})
	}
}
