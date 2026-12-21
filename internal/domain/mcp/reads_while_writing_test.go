package mcp_test

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
)

func TestMCPReadToolsWithWriterOccupied(t *testing.T) {
	store, _, _, _, _ := setupMCPTest(t)
	svc := mcp.NewService(store, mcp.WithDefaultMode(core.ModeSimulation))
	if _, err := store.SQL.Exec(`INSERT INTO system_settings (key,value_json,updated_at)
		VALUES ('runtime_mode','"live"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
		t.Fatal(err)
	}

	// 直接使用服务的 JSON-RPC 入口；HTTP 适配层另有鉴权、限流与审计写入。
	call := func(t *testing.T, ctx context.Context, tool string) map[string]any {
		t.Helper()
		request := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":{}}}`)
		raw, notification := svc.HandleJSONRPC(mcp.WithReadOnlyScope(ctx, true), request)
		var reply struct {
			Result struct {
				IsError bool           `json:"isError"`
				Data    map[string]any `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &reply); err != nil {
			t.Fatal(err)
		}
		if notification || reply.Result.IsError || reply.Result.Data == nil {
			t.Fatalf("%s 未返回完整只读结果，调用期限状态 %v", tool, ctx.Err())
		}
		delete(reply.Result.Data, "checked_at")
		if tool == "list_nodes" {
			items, ok := reply.Result.Data["items"].([]any)
			if !ok || len(items) == 0 {
				t.Fatalf("list_nodes 未返回非空节点列表: %#v", reply.Result.Data["items"])
			}
			for i, rawItem := range items {
				item, ok := rawItem.(map[string]any)
				if !ok {
					t.Fatalf("list_nodes 第 %d 项结构非法: %T", i, rawItem)
				}
				serverNow, ok := item["server_now"].(string)
				if !ok || serverNow == "" {
					t.Fatalf("list_nodes 第 %d 项缺少非空 server_now: %#v", i, item["server_now"])
				}
				if _, err := time.Parse(time.RFC3339, serverNow); err != nil {
					t.Fatalf("list_nodes 第 %d 项 server_now 非合法 RFC3339 时间戳 %q: %v", i, serverNow, err)
				}
				delete(item, "server_now")
			}
		}
		return reply.Result.Data
	}

	tools := []string{"pool_overview", "list_accounts", "list_nodes", "list_models", "list_recipes", "get_billing_summary"}
	committed := make(map[string]map[string]any)
	for _, tool := range tools {
		committed[tool] = call(t, t.Context(), tool)
	}

	tx, err := store.SQL.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`UPDATE system_settings SET value_json='"simulation"' WHERE key='runtime_mode'`,
		`UPDATE accounts SET alias='未提交的别名' WHERE id='acc-a2'`,
		`INSERT INTO recipes (id, name, category, description, created_at, updated_at) VALUES ('uncommitted','未提交配方','custom','','','')`,
	} {
		if _, err := tx.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("运行模式", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if got := svc.RuntimeMode(ctx); got != core.ModeLive {
			t.Fatalf("应读取已提交的真实模式，实际为 %v，调用期限状态 %v", got, ctx.Err())
		}
	})
	for _, tool := range tools {
		t.Run(tool, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if got := call(t, ctx, tool); !reflect.DeepEqual(got, committed[tool]) {
				t.Fatalf("%s 的只读结果与已提交数据不一致", tool)
			}
		})
	}
}
