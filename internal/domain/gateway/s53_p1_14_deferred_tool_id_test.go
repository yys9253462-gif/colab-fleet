package gateway_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// s53ToolCalls 按对外索引汇总客户端收到的工具调用编号、函数名与参数。
func s53ToolCalls(t *testing.T, body string) (ids, names, args map[int]string, count int) {
	t.Helper()
	ids, names, args = map[int]string{}, map[int]string{}, map[int]string{}
	seen := map[int]bool{}
	for _, frame := range strings.Split(strings.TrimSpace(body), "\n\n") {
		raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(frame), "data:"))
		if raw == "" || raw == "[DONE]" {
			continue
		}
		var chunk struct{ Choices []streamOrderChoice }
		if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
			t.Fatalf("SSE 帧无法解析 %.200q：%v", raw, err)
		}
		for _, ch := range chunk.Choices {
			for _, tool := range ch.Delta.Tools {
				seen[tool.Index] = true
				ids[tool.Index] += tool.ID
				names[tool.Index] += tool.Function.Name
				args[tool.Index] += tool.Function.Arguments
			}
		}
	}
	return ids, names, args, len(seen)
}

// TestS53DeferredToolNameKeepsOpeningID 验证 P1-14：首帧只开槽下发 id（空函数名、空参数）被扣留后，
// 次帧按标准增量语义带函数名与参数且不重发 id，客户端仍须收到上游编号。
func TestS53DeferredToolNameKeepsOpeningID(t *testing.T) {
	for _, tc := range []struct {
		name   string
		frames []string
	}{
		{"首帧开槽仅带编号", []string{
			`{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"","arguments":""}}]}}`,
			`{"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"a","arguments":"{\"x\":\"v\"}"}}]}}`,
			`{"delta":{},"finish_reason":"tool_calls"}`,
		}},
		{"首帧编号次帧缺类型", []string{
			`{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"arguments":""}}]}}`,
			`{"delta":{"tool_calls":[{"index":0,"function":{"name":"a","arguments":"{\"x\":\"v\"}"}}]}}`,
			`{"delta":{},"finish_reason":"tool_calls"}`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, body := g11StreamBody(t, tc.frames...)
			if code != http.StatusOK {
				t.Fatalf("状态码 %d", code)
			}
			ids, names, args, n := s53ToolCalls(t, body)
			if n != 1 || ids[0] != "call_1" || names[0] != "a" || args[0] != `{"x":"v"}` {
				t.Fatalf("工具调用不完整：count=%d id=%q name=%q args=%q\n%s", n, ids[0], names[0], args[0], body)
			}
		})
	}
}

// TestS53UnindexedDeferredToolNameKeepsCachedArgs 验证 P1-14：省略 index 的流，首帧只带 id 与参数前缀，
// 次帧不带 index、id 只带晚到函数名与剩余参数，须归入同一槽位，不丢缓存前缀。
func TestS53UnindexedDeferredToolNameKeepsCachedArgs(t *testing.T) {
	code, body := g11StreamBody(t,
		`{"delta":{"tool_calls":[{"id":"call_2","type":"function","function":{"arguments":"{\"x\":"}}]}}`,
		`{"delta":{"tool_calls":[{"function":{"name":"a","arguments":"\"v\"}"}}]}}`,
		`{"delta":{},"finish_reason":"tool_calls"}`)
	if code != http.StatusOK {
		t.Fatalf("状态码 %d", code)
	}
	ids, names, args, n := s53ToolCalls(t, body)
	if n != 1 || ids[0] != "call_2" || names[0] != "a" || args[0] != `{"x":"v"}` {
		t.Fatalf("无索引流丢失缓存：count=%d id=%q name=%q args=%q\n%s", n, ids[0], names[0], args[0], body)
	}
}

// TestS53UnindexedSecondToolStillSplits 回归：无索引且无 id 流里已定名的旧调用闭合后出现新调用，仍须拆成新调用。
func TestS53UnindexedSecondToolStillSplits(t *testing.T) {
	code, body := g11StreamBody(t,
		`{"delta":{"tool_calls":[{"type":"function","function":{"name":"a","arguments":"{\"x\":\"1\"}"}}]}}`,
		`{"delta":{"tool_calls":[{"type":"function","function":{"name":"a","arguments":"{\"x\":\"2\"}"}}]}}`,
		`{"delta":{},"finish_reason":"tool_calls"}`)
	if code != http.StatusOK {
		t.Fatalf("状态码 %d", code)
	}
	ids, _, args, n := s53ToolCalls(t, body)
	if n != 2 || ids[0] == "" || ids[1] == "" || ids[0] == ids[1] || args[0] != `{"x":"1"}` || args[1] != `{"x":"2"}` {
		t.Fatalf("两个无索引无编号调用被合并：count=%d ids=%v args=%v", n, ids, args)
	}
}
