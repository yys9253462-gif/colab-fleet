package app

import (
	"encoding/json"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS53MCPClaimCountsStartingDeploymentVRAM 验证 P1-11：节点已上报过真实显存（vram_used_observed=1，空闲底噪 0.2 GB），
// 同卡正在启动或下载的大模型尚未载入显存时，自动领卡也必须计入其预估显存，不能领走这张卡；
// 无法估算的未知部署同样禁止混部。
func TestS53MCPClaimCountsStartingDeploymentVRAM(t *testing.T) {
	for _, tc := range []struct{ name, recipeID, status string }{
		{"大模型启动中", "s53-big", "starting"},
		{"大模型下载权重中", "s53-big", "downloading"},
		{"配方缺失的未知部署", "s53-missing", "starting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			a := newTestApp(t, core.RoleAll, core.ModeSimulation)
			now := core.UTCNowISO()
			if _, err := a.Store.SQL.ExecContext(ctx, `INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
				VALUES ('acc-s53', '测试', 'fixture@example.invalid', 'pro', 'compute', 'active', 100, 100, '2026-01-01', '2026-01-01')`); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Store.SQL.ExecContext(ctx, `INSERT INTO recipes (id, name, category, description, model_repo, params_b, default_quant, estimated_vram_gb, created_at, updated_at)
				VALUES ('s53-big', '大模型', 'llm', '', 'org/big', 9, 'fp16', 20, ?, ?)`, now, now); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, vram_used_observed, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
				VALUES ('n-s53-l4', '部署中的 L4', 'colab', 'L4-24GB', 24, 0.2, 1, 150, 0, 'running', 'simulation', ?, ?, ?)`, now, now, now); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Store.SQL.ExecContext(ctx, `INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, mode, created_at)
				VALUES ('dep-s53', ?, '大模型', 'n-s53-l4', ?, 'simulation', ?)`, tc.recipeID, tc.status, now); err != nil {
				t.Fatal(err)
			}
			payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "s53", "method": "tools/call",
				"params": map[string]any{"name": "claim_or_race_gpu", "arguments": map[string]any{"min_vram_gb": 16, "holder": "agent-s53"}}})
			respBytes, _ := a.MCP.HandleJSONRPC(ctx, payload)
			var env map[string]any
			_ = json.Unmarshal(respBytes, &env)
			res, _ := env["result"].(map[string]any)
			sc, _ := res["structuredContent"].(map[string]any)
			if sc["node_id"] == "n-s53-l4" || sc["action"] != "racer_started" {
				t.Fatalf("误领正在部署大模型的显卡：%s", respBytes)
			}
			if id, _ := sc["task_id"].(string); id != "" {
				_, _ = a.Racer.StopTask(ctx, id, "test")
			}
		})
	}
}

// TestS53MCPClaimSharesNodeWithRoomLeft 回归：已观测节点上小模型预估占用不多、余量足够时，没有空闲卡仍可领用该节点。
func TestS53MCPClaimSharesNodeWithRoomLeft(t *testing.T) {
	ctx := t.Context()
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	now := core.UTCNowISO()
	if _, err := a.Store.SQL.ExecContext(ctx, `INSERT INTO recipes (id, name, category, description, model_repo, params_b, default_quant, estimated_vram_gb, created_at, updated_at)
		VALUES ('s53-small', '小模型', 'llm', '', 'org/small', 1, 'int4', 2, ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, vram_used_observed, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('n-s53-g4', 'G4', 'colab', 'G4-Blackwell-96GB', 96, 0.2, 1, 200, 0, 'running', 'simulation', ?, ?, ?)`, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.SQL.ExecContext(ctx, `INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, mode, created_at)
		VALUES ('dep-s53s', 's53-small', '小模型', 'n-s53-g4', 'starting', 'simulation', ?)`, now); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "s53", "method": "tools/call",
		"params": map[string]any{"name": "claim_or_race_gpu", "arguments": map[string]any{"min_vram_gb": 16, "holder": "agent-s53"}}})
	respBytes, _ := a.MCP.HandleJSONRPC(ctx, payload)
	var env map[string]any
	_ = json.Unmarshal(respBytes, &env)
	res, _ := env["result"].(map[string]any)
	sc, _ := res["structuredContent"].(map[string]any)
	if sc["node_id"] != "n-s53-g4" {
		t.Fatalf("余量充足的节点未被领用：%s", respBytes)
	}
}
