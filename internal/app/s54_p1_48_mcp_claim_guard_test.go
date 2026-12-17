package app

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P148MCPClaimWithoutHolderRespectsDeployLockAndNodeGuards 验证 P1-48：
// MCP 省略 holder 认领显卡时，必须与配方部署共享 bus 节点操作锁 recipes:node:<mode>:<nodeID>，
// 并复核 training_node_guards 无未过期外部维护保护，杜绝与远端部署脚本双赢同一显卡。
func TestS54P148MCPClaimWithoutHolderRespectsDeployLockAndNodeGuards(t *testing.T) {
	callClaim := func(t *testing.T, a *Application) map[string]any {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "p148",
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "claim_or_race_gpu",
				"arguments": map[string]any{"min_vram_gb": 16, "gpu_priority": []string{"L4"}},
			},
		})
		respBytes, _ := a.MCP.HandleJSONRPC(t.Context(), payload)
		var env map[string]any
		if err := json.Unmarshal(respBytes, &env); err != nil {
			t.Fatalf("解析 MCP 响应失败：%v raw=%s", err, respBytes)
		}
		res, _ := env["result"].(map[string]any)
		sc, _ := res["structuredContent"].(map[string]any)
		if id, _ := sc["task_id"].(string); id != "" {
			_, _ = a.Racer.StopTask(t.Context(), id, "test-cleanup")
		}
		return sc
	}

	t.Run("DeployRecipe持有共享bus节点锁时省略holder领卡必须跳过该卡", func(t *testing.T) {
		ctx := t.Context()
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		now := core.UTCNowISO()
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES
				('n-p148-deploying', '正在部署的 L4', 'colab', 'L4-24GB', 24, 0, 150, 0, 'running', 'simulation', ?, ?, ?),
				('n-p148-idle', '空闲 L4', 'colab', 'L4-24GB', 24, 0, 150, 0, 'running', 'simulation', ?, ?, ?)`,
			now, now, now, now, now, now); err != nil {
			t.Fatal(err)
		}

		unlock, acquired, err := a.Bus.TryLock(ctx, "recipes:node:simulation:n-p148-deploying", time.Minute)
		if err != nil || !acquired {
			t.Fatalf("模拟 DeployRecipe 持有节点锁失败：acquired=%t err=%v", acquired, err)
		}
		defer unlock()

		sc := callClaim(t, a)
		if sc["node_id"] == "n-p148-deploying" {
			t.Fatalf("省略 holder 的 MCP 领卡无视 DeployRecipe 节点锁发生双赢：%v", sc)
		}
		if sc["node_id"] != "n-p148-idle" {
			t.Fatalf("跳过正在部署的卡后应领到另一张空闲卡 n-p148-idle，实际：%v", sc)
		}
	})

	t.Run("存在未过期外部training_node_guards保护时省略holder领卡必须拒绝该卡", func(t *testing.T) {
		ctx := t.Context()
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		now := core.UTCNowISO()
		if _, err := a.Store.SQL.ExecContext(ctx, `INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
			VALUES ('acc-p148', '测试', 'p148@example.invalid', 'pro', 'compute', 'active', 100, 100, ?, ?)`, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES ('n-p148-guarded', '保护期 L4', 'colab', 'L4-24GB', 24, 0, 150, 0, 'running', 'simulation', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.SQL.ExecContext(ctx,
			`INSERT INTO training_node_guards (token, node_id, expires_at) VALUES ('deploy-guard-p148', 'n-p148-guarded', ?)`,
			time.Now().Add(5*time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}

		sc := callClaim(t, a)
		if sc["node_id"] == "n-p148-guarded" {
			t.Fatalf("省略 holder 的 MCP 领卡无视未过期外部节点保护表发生双赢：%v", sc)
		}
		if sc["action"] != "racer_started" {
			t.Fatalf("无其他可用卡时应转为发起抢卡而非认领受保护卡，实际：%v", sc)
		}
	})
}
