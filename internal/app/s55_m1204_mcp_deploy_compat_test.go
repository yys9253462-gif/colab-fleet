package app

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
)

// TestS55M1204MCPDeployServerBridgeCompat 验证 S55-P2-31（M12-04/M25-01）应用层 server.go:605 配合边界：
// 冲突参数（confirm_locked_node=false + force_override=true）与上下文清零由 s55-ledger-wb-mcp 在 mcp/tools.go 入口拦截；
// 本测试确认 server.go:605 保持对省略 confirm_locked_node 时旧版 force_override=true 的兼容，
// 并在上下文显式清零（WithConfirmLockedNode(ctx, false)）且未传 force_override 时严格拦截独占节点。
func TestS55M1204MCPDeployServerBridgeCompat(t *testing.T) {
	ctx := t.Context()
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	now := core.UTCNowISO()
	if _, err := a.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, source_type, gpu_type, vram_total_gb, disk_total_gb,
			cu_per_hour, status, mode, lock_holder, last_heartbeat_at, created_at, updated_at
		) VALUES (
			'node-m1204-locked', '独占卡G4', 'colab', 'G4-Blackwell-96GB', 96.0, 200.0,
			12.35, 'running', 'simulation', 'owner-m1204', ?, ?, ?
		)`, now, now, now); err != nil {
		t.Fatal(err)
	}
	recs, err := a.Recipes.ListRecipes(ctx, "")
	if err != nil || len(recs) == 0 {
		t.Fatalf("读取内置配方失败：%v", err)
	}
	recipeID := recs[0].ID
	for _, r := range recs {
		if r.EstimatedVRAMGB > 0 && r.EstimatedVRAMGB <= 24 {
			recipeID = r.ID
			break
		}
	}

	call := func(callCtx *struct {
		withFalse bool
	}, args map[string]any) map[string]any {
		t.Helper()
		runCtx := ctx
		if callCtx != nil && callCtx.withFalse {
			runCtx = mcp.WithConfirmLockedNode(ctx, false)
		}
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "req-m1204",
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "deploy_recipe",
				"arguments": args,
			},
		})
		respBytes, _ := a.MCP.HandleJSONRPC(runCtx, payload)
		var out map[string]any
		if err := json.Unmarshal(respBytes, &out); err != nil {
			t.Fatalf("解析响应失败：%v raw=%s", err, respBytes)
		}
		res, _ := out["result"].(map[string]any)
		return res
	}

	// 1. 上下文显式清零且未传 force_override 时，server.go:605 严格拦截独占节点。
	blocked := call(&struct{ withFalse bool }{withFalse: true}, map[string]any{
		"recipe_id": recipeID,
		"node_id":   "node-m1204-locked",
	})
	if blocked["isError"] != true {
		t.Fatalf("上下文显式清零且无 force_override 应被独占锁拦截，实际：%+v", blocked)
	}
	if raw, _ := json.Marshal(blocked["content"]); !strings.Contains(string(raw), "owner-m1204") {
		t.Fatalf("拦截提示应指明独占持有人 owner-m1204，实际：%s", string(raw))
	}

	// 2. 省略 confirm_locked_node 仅传 force_override=true 时，保持旧版兼容放行。
	compat := call(nil, map[string]any{
		"recipe_id":      recipeID,
		"node_id":        "node-m1204-locked",
		"force_override": true,
	})
	if compat["isError"] == true {
		t.Fatalf("省略 confirm_locked_node 且 force_override=true 应保持旧版兼容放行，实际：%+v", compat)
	}
	sc, _ := compat["structuredContent"].(map[string]any)
	if sc == nil || sc["node_id"] != "node-m1204-locked" || sc["deployment_id"] == "" {
		t.Fatalf("兼容部署返回结构异常：%+v", sc)
	}
}
