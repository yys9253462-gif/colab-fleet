package app

import (
	"encoding/json"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// MCP 自动领卡要看剩余显存并优先选没有活跃部署的节点。
func TestP1M01MCPClaimSkipsOccupiedNode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		g4Used float64
		holder string
	}{
		{"余量不足且有模型/不加锁", 95, ""},
		{"余量不足且有模型/加锁", 95, "agent-m01"},
		{"余量充足但有模型/加锁", 10, "agent-m01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			a := newTestApp(t, core.RoleAll, core.ModeSimulation)
			nowISO := core.UTCNowISO()
			if _, err := a.Store.SQL.ExecContext(ctx, `
				INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
				VALUES
					('n-m01-g4', '已跑模型的 G4', 'colab', 'G4-Blackwell-96GB', 96, ?, 200, 0, 'running', 'simulation', ?, ?, ?),
					('n-m01-l4', '空闲 L4', 'colab', 'L4-24GB', 24, 0, 150, 0, 'running', 'simulation', ?, ?, ?)`,
				tc.g4Used, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO); err != nil {
				t.Fatal(err)
			}
			if _, err := a.Store.SQL.ExecContext(ctx, `INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, mode, created_at)
				VALUES ('dep-m01', 'fixture-recipe', '测试模型', 'n-m01-g4', 'running', 'simulation', ?)`, nowISO); err != nil {
				t.Fatal(err)
			}
			args := map[string]any{"min_vram_gb": 16, "gpu_priority": []string{"G4", "L4"}}
			if tc.holder != "" {
				args["holder"] = tc.holder
			}
			payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "m01", "method": "tools/call",
				"params": map[string]any{"name": "claim_or_race_gpu", "arguments": args}})
			respBytes, _ := a.MCP.HandleJSONRPC(ctx, payload)
			var env map[string]any
			_ = json.Unmarshal(respBytes, &env)
			res, _ := env["result"].(map[string]any)
			sc, _ := res["structuredContent"].(map[string]any)
			if sc["node_id"] != "n-m01-l4" {
				t.Fatalf("领到了忙碌节点：g4Used=%.0f holder=%q res=%v", tc.g4Used, tc.holder, sc)
			}
		})
	}
}
