package gateway_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

type streamOrderChoice struct {
	Delta struct {
		Content string
		Tools   []struct {
			ID       string
			Index    int
			Function struct{ Name, Arguments string }
		} `json:"tool_calls"`
	}
	Finish string `json:"finish_reason"`
}

// 按客户端收到的 SSE 帧顺序解码，保留增量边界，避免聚合后掩盖补参早于工具头的问题。
func openAIStreamChoices(t *testing.T, frames ...string) []streamOrderChoice {
	t.Helper()
	h := newGatewayHarness(t, core.ModeLive)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range frames {
			fmt.Fprintf(w, "data: {\"choices\":[%s]}\n\n", frame)
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	h.seedDeployment(t, "order", "G4", up.URL, "fixture", "openai-chat", "live", "{}", 10, 500)
	rec := postOpenAIChat(t, h.router, createTestAPIKey(t, h), `{
		"model":"fixture","stream":true,"messages":[{"role":"user","content":"测试"}],
		"tools":[{"type":"function","function":{"name":"now"}},
			{"type":"function","function":{"name":"a","parameters":{"type":"object","properties":{"x":{"type":"integer"}}}}},
			{"type":"function","function":{"name":"b","parameters":{"type":"object","properties":{"y":{"type":"integer"}}}}}]
	}`)
	body, done := strings.CutSuffix(strings.TrimSpace(rec.Body.String()), "data: [DONE]")
	if rec.Code != http.StatusOK || !done {
		t.Fatalf("流未正常结束，状态码 %d", rec.Code)
	}
	var choices []streamOrderChoice
	for _, frame := range strings.Split(strings.TrimSpace(body), "\n\n") {
		var chunk struct{ Choices []streamOrderChoice }
		if err := json.Unmarshal([]byte(strings.TrimPrefix(frame, "data: ")), &chunk); err != nil || len(chunk.Choices) != 1 {
			t.Fatalf("SSE 帧异常 %q，%v", frame, err)
		}
		if len(choices) > 0 && choices[len(choices)-1].Finish != "" {
			t.Fatal("结束原因后仍输出增量")
		}
		choices = append(choices, chunk.Choices[0])
	}
	return choices
}

func TestOpenAIStreamToolHeaderBeforeClosingArgs(t *testing.T) {
	choices := openAIStreamChoices(t, `{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"now"}}]},"finish_reason":"tool_calls"}`)
	var args string
	seen := false
	for _, ch := range choices {
		for _, tool := range ch.Delta.Tools {
			if !seen && (tool.ID != "c1" || tool.Function.Name != "now") {
				t.Fatalf("工具头之前出现补参，首帧 id=%q name=%q arguments=%q", tool.ID, tool.Function.Name, tool.Function.Arguments)
			}
			seen = true
			args += tool.Function.Arguments
		}
	}
	if args != "{}" || choices[len(choices)-1].Finish != "tool_calls" {
		t.Fatalf("补参或结束原因错误 %+v", choices)
	}
}

func TestOpenAIStreamReusedIndexNewName(t *testing.T) {
	choices := openAIStreamChoices(t,
		`{"delta":{"tool_calls":[{"index":0,"function":{"name":"a","arguments":"{\"x\":1}"}}]}}`,
		`{"delta":{"tool_calls":[{"index":0,"function":{"name":"b","arguments":"{\"y\":2}"}}]},"finish_reason":"tool_calls"}`)
	type call struct{ id, name, args string }
	calls := make(map[int]call)
	for _, ch := range choices {
		for _, tool := range ch.Delta.Tools {
			c := calls[tool.Index]
			c.id += tool.ID
			c.name += tool.Function.Name
			c.args += tool.Function.Arguments
			calls[tool.Index] = c
		}
	}
	if len(calls) != 2 || calls[0].id == "" || calls[1].id == "" || calls[0].id == calls[1].id {
		t.Fatalf("期望两次独立调用，收到 %d 次，首槽参数 %s", len(calls), calls[0].args)
	}
	for idx, want := range []call{{name: "a", args: `{"x":1}`}, {name: "b", args: `{"y":2}`}} {
		got := calls[idx]
		if got.name != want.name || got.args != want.args || !json.Valid([]byte(got.args)) {
			t.Errorf("槽位 %d 的函数名或参数错误 %s %s", idx, got.name, got.args)
		}
	}
}

func TestOpenAIStreamFinalTextOrder(t *testing.T) {
	for _, text := range []string{"结果 a<", "正文<tool_call>未闭合"} {
		t.Run(text, func(t *testing.T) {
			choices := openAIStreamChoices(t, fmt.Sprintf(`{"delta":{"content":%q},"finish_reason":"stop"}`, text))
			var got string
			for _, ch := range choices {
				got += ch.Delta.Content
			}
			if got != text || choices[len(choices)-1].Finish != "stop" {
				t.Errorf("正文顺序错误，收到 %q，期望 %q", got, text)
			}
		})
	}
}
