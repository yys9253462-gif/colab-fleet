package mcp

import (
	"context"
	"testing"
)

func TestR35OptionalClientValues(t *testing.T) {
	calls := 0
	s := NewService(nil, WithCodeRunner(func(_ context.Context, _, lang, _ string, seconds int) (map[string]any, error) {
		if lang != "bash" || seconds != 30 {
			t.Fatal(lang, seconds)
		}
		calls++
		return map[string]any{}, nil
	}))
	for _, v := range []string{`null`, `"Bash"`, `""`, `"bash"`} {
		s.handleToolCall(t.Context(), 1, []byte(`{"name":"exec_code","arguments":{"node_id":"fixture","code":"placeholder","timeout_seconds":null,"language":`+v+`}}`))
	}
	if calls != 4 {
		t.Errorf("可选值未按约定传给替身，收到 %d 次", calls)
	}
	for _, v := range []string{`null`, `"other"`, `42`} {
		s.handleToolCall(t.Context(), 1, []byte(`{"name":"exec_code","arguments":{"node_id":null,"code":"placeholder","language":`+v+`}}`))
	}
	if calls > 4 {
		t.Error("无效必填字段不应调用")
	}
	for _, v := range []any{nil, "", "Unlock"} {
		if err := validateWriteArguments("release_node", map[string]any{"node_id": "test", "action": v}); err != nil {
			t.Error("旧版可选操作值不兼容", v)
		}
	}
}
