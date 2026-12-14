package mcp

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestR33WriteContracts(t *testing.T) {
	calls := 0
	s := NewService(nil, WithRecipeDeployer(func(context.Context, string, *string, map[string]any, bool) (map[string]any, error) {
		calls++
		return nil, nil
	}),
		WithGPUClaimer(func(context.Context, float64, []string, string) (map[string]any, error) { calls++; return nil, nil }), WithCodeRunner(func(context.Context, string, string, string, int) (map[string]any, error) { calls++; return nil, nil }))
	for _, args := range []string{`{"name":"deploy_recipe","arguments":{"recipe_id":"x","node_id":42}}`, `{"name":"deploy_recipe","arguments":{"recipe_id":"x","force_override":"false"}}`, `{"name":"deploy_recipe","arguments":{"recipe_id":"x","extra":false}}`, `{"name":"claim_or_race_gpu","arguments":{"gpu_priority":[1]}}`, `{"name":"exec_code","arguments":{"node_id":"x","code":"test","timeout_seconds":2.5}}`} {
		s.handleToolCall(t.Context(), 1, []byte(args))
	}
	if calls != 0 {
		t.Errorf("非法入参仍调用了 %d 次写入替身", calls)
	}
	for _, tool := range ToolsSchema() {
		if tool.Name == "list_recipes" {
			offset := tool.InputSchema["properties"].(map[string]any)["offset"].(map[string]any)
			if offset["maximum"] != maxListPageOffset {
				t.Error("分页上限缺失")
			}
		}
	}
}
func TestR33ReadAllowlistAndRejectedKeys(t *testing.T) {
	if !IsWriteTool("future-tool") {
		t.Error("未知工具默认可读")
	}
	store, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "mcp.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, status := range []int{401, 403} {
		calls := 0
		s := NewService(store, WithAnonAuthRateLimit(1), WithScopedKeyVerifier(func(context.Context, string) (string, bool, int, error) {
			calls++
			return "synthetic-id", false, status, errors.New("演练拒绝")
		}))
		r := chi.NewRouter()
		MountMCP(r, s)
		for i := 0; i < 2; i++ {
			req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			req.Header.Set("Authorization", "Bearer dummy")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if i == 1 && (rec.Code != 429 || calls != 1) {
				t.Error("未在鉴权前限制", status, calls, rec.Code)
			}
		}
	}
}
