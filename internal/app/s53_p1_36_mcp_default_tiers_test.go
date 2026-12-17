package app

import (
	"encoding/json"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS53MCPClaimLargeVRAMWithoutPriorityStartsRacer 验证 P1-36：智能体只给显存下限 80 GB、省略 gpu_priority，
// 池内无卡回退抢卡时必须启动任务，不能被默认三档过滤成空集报错。
func TestS53MCPClaimLargeVRAMWithoutPriorityStartsRacer(t *testing.T) {
	ctx := t.Context()
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	if _, err := a.Store.SQL.ExecContext(ctx, `INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-s53', '测试', 'fixture@example.invalid', 'pro', 'compute', 'active', 100, 100, '2026-01-01', '2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "s53", "method": "tools/call",
		"params": map[string]any{"name": "claim_or_race_gpu", "arguments": map[string]any{"min_vram_gb": 80}}})
	respBytes, _ := a.MCP.HandleJSONRPC(ctx, payload)
	var env map[string]any
	_ = json.Unmarshal(respBytes, &env)
	res, _ := env["result"].(map[string]any)
	sc, _ := res["structuredContent"].(map[string]any)
	if res["isError"] == true || sc["action"] != "racer_started" {
		t.Fatalf("回退抢卡未启动：%s", respBytes)
	}
	if id, _ := sc["task_id"].(string); id != "" {
		_, _ = a.Racer.StopTask(ctx, id, "test")
	}
}
