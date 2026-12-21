// 包 pool S68 专项回归测试：验证停机尾差按「上次官方扣费至今」防豁免白估、高频静默窗口、长断网不硬砍，以及单卡实时续航字段。
package pool

import (
	"context"
	"math"
	"testing"
	"time"
)

func TestS68_StopSettlementWindow_HighFreqSilence_And_LongOutage(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	nowISO := now.Format(time.RFC3339)

	// 插入基础账号（pro_plus，100 CU）。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-s68-settle', '结算测试号', 'settle@example.invalid', 'pro_plus', 'compute', 'active', 100.0, 100.0, ?, ?)`,
		nowISO, nowISO); err != nil {
		t.Fatal(err)
	}

	// 场景 1（防 10h 豁免白估）：开卡 10 小时（理论静态消耗 11.7 CU），15 分钟前刚落一笔官方实扣 2.0 CU，
	// 轮询周期默认 900s（非高频）。停机尾差只能按「上次官方扣费至今 15m」窗口上限（~0.2925 CU），严禁按全生命周期倒扣 9.7 CU！
	created10hAgo := now.Add(-10 * time.Hour).Format(time.RFC3339)
	charge15mAgo := now.Add(-15 * time.Minute).Format(time.RFC3339)
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records(id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
		VALUES('led-s68-1', 'acc-s68-settle', '结算测试号', 'node-10h', 'T4-16GB', 30, 2.0, 0.0, 'live', '谷歌官方账单余额同步实扣', ?)`,
		charge15mAgo); err != nil {
		t.Fatal(err)
	}
	tx1, err := env.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan1, err := ComputeStopSettlement(ctx, tx1, "acc-s68-settle", "node-10h", "live", 1.17, created10hAgo, now)
	_ = tx1.Rollback()
	if err != nil {
		t.Fatal(err)
	}
	want15m := RoundFloat((15.0/60.0)*1.17, 4) // 0.2925
	if math.Abs(plan1.SettledCU-want15m) > 0.01 {
		t.Fatalf("防 10h 豁免白估失败：仅应估算上次官方扣费至今 15m 窗口 %.4f CU，实际=%.4f", want15m, plan1.SettledCU)
	}

	// 场景 2（高频轮询 <=300s 停机 10 分钟静默等待）：设置 billing_reconcile_interval_seconds=180，上次官方实扣在 8 分钟前。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO system_settings(key, value_json, updated_at) VALUES('billing_reconcile_interval_seconds', '180', ?)
		ON CONFLICT(key) DO UPDATE SET value_json='180'`, nowISO); err != nil {
		t.Fatal(err)
	}
	charge8mAgo := now.Add(-8 * time.Minute).Format(time.RFC3339)
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records(id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
		VALUES('led-s68-2', 'acc-s68-settle', '结算测试号', 'node-hf', 'T4-16GB', 15, 0.5, 0.0, 'live', '谷歌官方账单余额同步实扣', ?)`,
		charge8mAgo); err != nil {
		t.Fatal(err)
	}
	tx2, err := env.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan2, err := ComputeStopSettlement(ctx, tx2, "acc-s68-settle", "node-hf", "live", 1.17, now.Add(-2*time.Hour).Format(time.RFC3339), now)
	_ = tx2.Rollback()
	if err != nil {
		t.Fatal(err)
	}
	if !plan2.DedupSkipped || plan2.SettledCU != 0 {
		t.Fatalf("高频轮询(<=300s)且上次官方扣费在 10 分钟内时应静默跳过白估，实际 plan=%+v", plan2)
	}

	// 场景 3（长断网超 2h 不再被 2h 硬封顶腰斩）：恢复 900s，上次官方实扣 5 小时前，会话已运行 6 小时。
	if _, err := env.store.SQL.ExecContext(ctx, `UPDATE system_settings SET value_json='900' WHERE key='billing_reconcile_interval_seconds'`); err != nil {
		t.Fatal(err)
	}
	charge5hAgo := now.Add(-5 * time.Hour).Format(time.RFC3339)
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records(id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
		VALUES('led-s68-3', 'acc-s68-settle', '结算测试号', 'node-outage', 'L4-24GB', 60, 2.0, 0.0, 'live', '谷歌官方账单余额同步实扣', ?)`,
		charge5hAgo); err != nil {
		t.Fatal(err)
	}
	tx3, err := env.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan3, err := ComputeStopSettlement(ctx, tx3, "acc-s68-settle", "node-outage", "live", 2.0, now.Add(-6*time.Hour).Format(time.RFC3339), now)
	_ = tx3.Rollback()
	if err != nil {
		t.Fatal(err)
	}
	// 全会话估算 12.0 - 已同步 2.0 = 10.0，5h 窗口上限 = 10.0 => 完整结算 10.0 CU（而非被旧 2h 硬上限砍为 4.0 CU）。
	if math.Abs(plan3.SettledCU-10.0) > 0.01 || math.Abs(plan3.SettledMinutes-300.0) > 1.0 {
		t.Fatalf("长断网 5h 尾差不应被 2h 硬封顶腰斩，预期 10.0 CU / 300m，实际 %+v", plan3)
	}
}

func TestS68_NodeOutEstimatedRunwayHoursAndServerNow(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return now })
	nowISO := now.Format(time.RFC3339)

	// 账号：100 CU 已确认 24h 后到期，挂 1 张 2.0 CU/h 卡 => 单卡续航被硬截断为 24.0h（非 50.0h）。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-nrun', '单卡续航号', 'nrun@example.invalid', 'pro', 'compute', 'active', 100.0, 100.0, ?, ?)`,
		nowISO, nowISO); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed)
		VALUES ('b-nrun-24h', 'acc-nrun', 100.0, 100.0, ?, ?, '确认24h到期', 1)`,
		now.Add(-24*time.Hour).Format(time.RFC3339), now.Add(24*time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-run-1', '续航L4', 'colab', 'acc-nrun', 'L4-24GB', 2.0, 'running', 'live', ?, ?, ?)`,
		nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}

	nodes, _, err := env.svc.ListNodes(ctx, "", "")
	if err != nil {
		t.Fatalf("ListNodes 失败: %v", err)
	}
	var target *NodeOut
	for i := range nodes {
		if nodes[i].ID == "node-run-1" {
			target = &nodes[i]
			break
		}
	}
	if target == nil {
		t.Fatalf("未找到测试节点 node-run-1")
	}
	if target.ServerNow == "" {
		t.Fatalf("NodeOut 必须返回非空 server_now 字段供前端消除时钟偏移")
	}
	if target.EstimatedRunwayHours == nil || *target.EstimatedRunwayHours != 24.0 {
		t.Fatalf("NodeOut.estimated_runway_hours 应按已确认到期批硬截断为 24.0h，实际 %+v", target.EstimatedRunwayHours)
	}
}
