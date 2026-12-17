package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
)

// TestS55M1201MCPClaimCrossModeRollbackUnlock 验证 S55-P1-14（M12-01）：
// 真实通过 system_settings.runtime_mode 并发切换运行模式（simulation -> live）时，
// confirmLockedMCPCandidate 复核缺键后的补偿解锁必须按原节点模式原子回滚并清空库中 lock_holder。
// 注：遵循跨组零冲突契约，当 s55-pool 尚未合入（pool.Service 尚未导出 UnlockNodeByHolderInMode）时，
// 本测试确认不误放行认领并记录待集成 1 行接线状态；一旦合入 s55-pool，自动切换为严格断言无错且 lock_holder 为空。
func TestS55M1201MCPClaimCrossModeRollbackUnlock(t *testing.T) {
	type modeScopedHolderUnlocker interface {
		UnlockNodeByHolderInMode(ctx context.Context, id, nodeMode, expectedHolder string) error
	}

	t.Run("真实切换system_settings运行模式后补偿解锁验证", func(t *testing.T) {
		ctx := t.Context()
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		now := core.UTCNowISO()
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES ('n-m1201-mode', '跨模式回滚 L4', 'colab', 'L4-24GB', 24, 0, 150, 0, 'running', 'simulation', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.SQL.ExecContext(ctx, `
			CREATE TRIGGER s55_m1201_switch_runtime_mode AFTER UPDATE OF lock_holder ON pool_nodes
			WHEN NEW.id = 'n-m1201-mode' AND COALESCE(NEW.lock_holder, '') = 'agent-m1201-mode'
			BEGIN
				INSERT OR REPLACE INTO system_settings (key, value_json, updated_at)
				VALUES ('runtime_mode', '"live"', NEW.updated_at);
			END;`); err != nil {
			t.Fatal(err)
		}

		updated, ok, err := a.Pool.ClaimNodeLock(ctx, "n-m1201-mode", "agent-m1201-mode")
		if err != nil || !ok {
			t.Fatalf("前置加锁失败：ok=%v err=%v", ok, err)
		}
		confirmed, confirmErr := confirmLockedMCPCandidate(
			ctx, a.Pool, a.Recipes.NodeOccupiedVRAM, updated, "agent-m1201-mode", 16,
		)
		if confirmed {
			t.Fatal("并发切换 system_settings.runtime_mode 导致复核缺键时绝不可放行认领")
		}

		var holder sql.NullString
		if err := a.Store.Reader().QueryRowContext(ctx, `SELECT lock_holder FROM pool_nodes WHERE id = 'n-m1201-mode'`).Scan(&holder); err != nil {
			t.Fatal(err)
		}

		_, hasModeUnlocker := any(a.Pool).(modeScopedHolderUnlocker)
		if !hasModeUnlocker {
			// 独立分支（尚未合入 s55-pool）：确认旧接口确凿复现 ErrNodeStateConflict 且锁残留，
			// 等待集成期在 server.go:confirmLockedMCPCandidate 接通 1 行 UnlockNodeByHolderInMode。
			if !errors.Is(confirmErr, pool.ErrNodeStateConflict) {
				t.Fatalf("未合入 s55-pool 前预期触发跨模式 ErrNodeStateConflict，实际 err=%v", confirmErr)
			}
			if !holder.Valid || holder.String != "agent-m1201-mode" {
				t.Fatalf("预期复现旧解锁跨模式失败导致锁残留，实际 holder=%q", holder.String)
			}
			t.Log("跨组隔离态确认：待合入 s55-pool 并接通 server.go 1 行 poolSvc.UnlockNodeByHolderInMode 后自动启用空锁强断言")
			return
		}

		if confirmErr != nil {
			t.Fatalf("已合入 s55-pool 后并发切模式补偿解锁不得报 ErrNodeStateConflict，实际 err=%v", confirmErr)
		}
		if holder.Valid && holder.String != "" {
			t.Fatalf("并发切模式补偿解锁后库中 lock_holder 必须为空，实际残留：%q", holder.String)
		}
	})

	t.Run("端到端claim_or_race_gpu并发切runtime_mode不得假绿且合入后必清锁", func(t *testing.T) {
		ctx := t.Context()
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		now := core.UTCNowISO()
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES ('n-m1201-e2e', '端到端切模式 L4', 'colab', 'L4-24GB', 24, 0, 150, 0, 'running', 'simulation', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.SQL.ExecContext(ctx, `
			CREATE TRIGGER s55_m1201_e2e_switch_mode AFTER UPDATE OF lock_holder ON pool_nodes
			WHEN NEW.id = 'n-m1201-e2e' AND COALESCE(NEW.lock_holder, '') = 'agent-m1201-e2e'
			BEGIN
				INSERT OR REPLACE INTO system_settings (key, value_json, updated_at)
				VALUES ('runtime_mode', '"live"', NEW.updated_at);
			END;`); err != nil {
			t.Fatal(err)
		}

		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "m1201-e2e",
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "claim_or_race_gpu",
				"arguments": map[string]any{"min_vram_gb": 16, "holder": "agent-m1201-e2e"},
			},
		})
		respBytes, _ := a.MCP.HandleJSONRPC(ctx, payload)
		var env map[string]any
		if err := json.Unmarshal(respBytes, &env); err != nil {
			t.Fatalf("解析响应失败：%v raw=%s", err, respBytes)
		}
		res, _ := env["result"].(map[string]any)
		sc, _ := res["structuredContent"].(map[string]any)
		if sc["node_id"] == "n-m1201-e2e" {
			t.Fatalf("并发切模式复核缺键时绝不可放行认领：%s", respBytes)
		}

		var holder sql.NullString
		if err := a.Store.Reader().QueryRowContext(ctx, `SELECT lock_holder FROM pool_nodes WHERE id = 'n-m1201-e2e'`).Scan(&holder); err != nil {
			t.Fatal(err)
		}

		_, hasModeUnlocker := any(a.Pool).(modeScopedHolderUnlocker)
		if !hasModeUnlocker {
			if res["isError"] != true {
				t.Fatalf("未合入 s55-pool 前预期触发跨模式解锁错误，实际 resp=%s", respBytes)
			}
			t.Log("跨组隔离态确认：已复现旧路径跨模式解锁报错，待集成接通 1 行 UnlockNodeByHolderInMode 后自动启用空锁强断言")
			return
		}

		if holder.Valid && holder.String != "" {
			t.Fatalf("端到端并发切模式回滚后 lock_holder 必须为空，实际残留：%q（resp=%s）", holder.String, respBytes)
		}
	})
}
