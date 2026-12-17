package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P211MCPClaimUnlockAndMissingKeyGuard 验证 P2-11：
// 1）加锁后复核遇上下文取消时，补偿解锁使用 context.WithoutCancel 派生独立超时上下文，绝不导致 lock_holder 永久泄漏；
// 2）加锁后显存复核缺失目标节点键时（如并发切模式），绝不按零占用放行认领，必须回滚解锁。
func TestS54P211MCPClaimUnlockAndMissingKeyGuard(t *testing.T) {
	t.Run("复核遇请求上下文取消仍安全释放已加上的独占锁", func(t *testing.T) {
		ctx := t.Context()
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		now := core.UTCNowISO()
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES ('n-p211-cancel', '取消测试 L4', 'colab', 'L4-24GB', 24, 0, 150, 0, 'running', 'simulation', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		updated, ok, err := a.Pool.ClaimNodeLock(ctx, "n-p211-cancel", "agent-p211-cancel")
		if err != nil || !ok {
			t.Fatalf("前置加锁失败：ok=%t err=%v", ok, err)
		}

		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		confirmed, confirmErr := confirmLockedMCPCandidate(
			canceledCtx,
			a.Pool,
			func(rCtx context.Context, _ string) (map[string]float64, error) {
				return nil, rCtx.Err()
			},
			updated,
			"agent-p211-cancel",
			16,
		)
		if confirmed || !errors.Is(confirmErr, context.Canceled) {
			t.Fatalf("期望返回 context.Canceled 且未确认认领，实际 confirmed=%t err=%v", confirmed, confirmErr)
		}
		var holder sql.NullString
		if err := a.Store.Reader().QueryRowContext(ctx, `SELECT lock_holder FROM pool_nodes WHERE id = 'n-p211-cancel'`).Scan(&holder); err != nil {
			t.Fatal(err)
		}
		if holder.Valid && holder.String != "" {
			t.Fatalf("上下文取消后补偿解锁失败导致 lock_holder 永久泄漏：%q", holder.String)
		}
	})

	t.Run("复核结果缺失目标节点键时不按零占用放行并回滚解锁", func(t *testing.T) {
		ctx := t.Context()
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		now := core.UTCNowISO()
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES ('n-p211-miss', '缺键测试 L4', 'colab', 'L4-24GB', 24, 0, 150, 0, 'running', 'simulation', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		updated, ok, err := a.Pool.ClaimNodeLock(ctx, "n-p211-miss", "agent-p211-miss")
		if err != nil || !ok {
			t.Fatalf("前置加锁失败：ok=%t err=%v", ok, err)
		}

		confirmed, confirmErr := confirmLockedMCPCandidate(
			ctx,
			a.Pool,
			func(context.Context, string) (map[string]float64, error) {
				return map[string]float64{}, nil
			},
			updated,
			"agent-p211-miss",
			16,
		)
		if confirmed || confirmErr != nil {
			t.Fatalf("缺键复核必须拒绝认领且无错回滚，实际 confirmed=%t err=%v", confirmed, confirmErr)
		}
		var holder sql.NullString
		if err := a.Store.Reader().QueryRowContext(ctx, `SELECT lock_holder FROM pool_nodes WHERE id = 'n-p211-miss'`).Scan(&holder); err != nil {
			t.Fatal(err)
		}
		if holder.Valid && holder.String != "" {
			t.Fatalf("缺键复核回滚后 lock_holder 泄漏：%q", holder.String)
		}
	})

	t.Run("端到端同模式并发占满显存导致复核不达标绝不放行认领且彻底清空独占锁", func(t *testing.T) {
		ctx := t.Context()
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		now := core.UTCNowISO()
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES
				('n-p211-busy', '并发占满 L4', 'colab', 'L4-24GB', 24, 0, 150, 0, 'running', 'simulation', ?, ?, ?),
				('n-p211-fallback', '备选空闲 L4', 'colab', 'L4-24GB', 24, 2, 150, 0, 'running', 'simulation', ?, ?, ?)`,
			now, now, now, now, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.SQL.ExecContext(ctx, `
			CREATE TRIGGER s54_p211_occupy_vram AFTER UPDATE OF lock_holder ON pool_nodes
			WHEN NEW.id = 'n-p211-busy' AND COALESCE(NEW.lock_holder, '') = 'agent-p211-busy'
			BEGIN
				UPDATE pool_nodes SET vram_used_gb = 20 WHERE id = 'n-p211-busy';
			END;`); err != nil {
			t.Fatal(err)
		}

		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "p211",
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "claim_or_race_gpu",
				"arguments": map[string]any{"min_vram_gb": 16, "holder": "agent-p211-busy"},
			},
		})
		respBytes, _ := a.MCP.HandleJSONRPC(ctx, payload)
		var env map[string]any
		if err := json.Unmarshal(respBytes, &env); err != nil {
			t.Fatalf("解析响应失败：%v raw=%s", err, respBytes)
		}
		res, _ := env["result"].(map[string]any)
		if res["isError"] == true {
			t.Fatalf("同模式复核不达标补偿解锁后应平滑转选备选节点而非报错：%s", respBytes)
		}
		sc, _ := res["structuredContent"].(map[string]any)
		if sc == nil || sc["node_id"] != "n-p211-fallback" {
			t.Fatalf("复核余量不足后应跳过 n-p211-busy 并认领备选节点 n-p211-fallback，实际：%s", respBytes)
		}
		var holder sql.NullString
		if err := a.Store.Reader().QueryRowContext(ctx, `SELECT lock_holder FROM pool_nodes WHERE id = 'n-p211-busy'`).Scan(&holder); err != nil {
			t.Fatal(err)
		}
		if holder.Valid && holder.String != "" {
			t.Fatalf("端到端复核回滚后 n-p211-busy 的 lock_holder 发生泄漏：%q", holder.String)
		}
	})
}
