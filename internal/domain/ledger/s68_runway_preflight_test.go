// 包 ledger S68 专项回归测试：验证四层统一续航（TC-06）、无主卡与冻结/未上报僵尸卡排除（TC-07），以及体检临期排除纯存储与未确认批次。
package ledger

import (
	"context"
	"testing"
	"time"
)

func TestS68_TC06_TC07_LedgerFourLayerRunwayAndPreflightExclusions(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return now })
	nowISO := now.Format(time.RFC3339)

	// 构造 TC-06 + TC-07 + 体检临期排除组合场景：
	// - acc-a: active/compute 20 CU, 燃 10 CU/h => 2.0h（最短板）
	// - acc-b: active/compute 100 CU, 燃 10 CU/h => 10.0h
	// - acc-c: active/compute 80 CU, 无卡 => 闲置备用 80.0 CU
	// - acc-unavail: active/compute 60 CU, sync_balance_unavailable=1, 燃 8 CU/h => 排除
	// - acc-frz: frozen/compute 50 CU, 燃 10 CU/h => 排除
	// - acc-store: active/storage 40 CU, 含确认 5 天到期批 => 体检临期必须排除纯存储账号
	// - acc-unconf: active/compute 30 CU, 含未确认 5 天到期批 => 体检临期必须排除未确认批次
	// - 无主卡 n-orphan: account_id='', 燃 15 CU/h => 排除出续航分母
	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, sync_balance_unavailable, created_at, updated_at) VALUES
		('acc-a', '号A', 'a@example.invalid', 'pro', 'compute', 'active', 20.0, 20.0, 0, ?, ?),
		('acc-b', '号B', 'b@example.invalid', 'pro_plus', 'compute', 'active', 100.0, 100.0, 0, ?, ?),
		('acc-c', '号C', 'c@example.invalid', 'pro', 'compute', 'active', 80.0, 80.0, 0, ?, ?),
		('acc-unavail', '无余额权限号', 'unavail@example.invalid', 'pro', 'compute', 'active', 60.0, 60.0, 1, ?, ?),
		('acc-frz', '冻结号', 'frz@example.invalid', 'pro', 'compute', 'frozen', 50.0, 50.0, 0, ?, ?),
		('acc-store', '纯存储号', 'sto@example.invalid', 'free', 'storage', 'active', 40.0, 40.0, 0, ?, ?),
		('acc-unconf', '未确认号', 'unconf@example.invalid', 'pro', 'compute', 'active', 30.0, 30.0, 0, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatal(err)
	}
	soonExp := now.AddDate(0, 0, 5).Format(time.RFC3339)
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
		('b-store-soon', 'acc-store', 40.0, 40.0, ?, ?, '存储号临期', 1),
		('b-unconf-soon', 'acc-unconf', 30.0, 30.0, ?, ?, '未确认临期', 0),
		('b-b-confirmed-soon', 'acc-b', 100.0, 100.0, ?, ?, '确认临期', 1)`,
		nowISO, soonExp, nowISO, soonExp, nowISO, soonExp); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at) VALUES
		('n-a', '卡A', 'colab', 'acc-a', 'A100-40GB', 10.0, 'running', 'live', ?, ?, ?),
		('n-b', '卡B', 'colab', 'acc-b', 'A100-40GB', 10.0, 'running', 'live', ?, ?, ?),
		('n-unavail', '无权卡', 'colab', 'acc-unavail', 'L4-24GB', 8.0, 'running', 'live', ?, ?, ?),
		('n-frz', '冻结卡', 'colab', 'acc-frz', 'A100-40GB', 10.0, 'running', 'live', ?, ?, ?),
		('n-orphan', '无主卡', 'colab', '', 'H100-80GB', 15.0, 'running', 'live', ?, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}

	sum, err := env.svc.GetSummary(ctx, "live", 7)
	if err != nil {
		t.Fatalf("GetSummary 失败: %v", err)
	}
	if sum.MinActiveAccountRunwayHours == nil || *sum.MinActiveAccountRunwayHours != 2.0 {
		t.Fatalf("TC-06 min_active_account_runway_hours 预期 2.0h，实际 %+v", sum.MinActiveAccountRunwayHours)
	}
	if sum.ActivePoolRunwayHours == nil || *sum.ActivePoolRunwayHours != 6.0 {
		t.Fatalf("TC-06 active_pool_runway_hours 预期 6.0h，实际 %+v", sum.ActivePoolRunwayHours)
	}
	// acc-c(80) + acc-unconf(30) 均无在跑卡且为已上报活跃计算号 => 110.0 CU
	if sum.IdleStandbyCUBalance != 110.0 {
		t.Fatalf("TC-06 idle_standby_cu_balance 预期 110.0，实际 %.4f", sum.IdleStandbyCUBalance)
	}
	if sum.RunwayBurnRateCUPerHour != 20.0 {
		t.Fatalf("TC-07 runway_burn_rate_cu_per_hour 必须排除无主/冻结/余额不可用卡，预期 20.0，实际 %.4f", sum.RunwayBurnRateCUPerHour)
	}
	if sum.EstimatedRunwayHours == nil || *sum.EstimatedRunwayHours != 2.0 {
		t.Fatalf("决策 2 方案 A 主数字 estimated_runway_hours 预期 2.0h，实际 %+v", sum.EstimatedRunwayHours)
	}

	// 验证体检临期排除纯存储账号与未确认到期批次：仅统计 acc-b 的 100.0 CU（1 个账号）。
	rep, err := env.svc.GetPreflightWithFresh(ctx, true)
	if err != nil {
		t.Fatalf("GetPreflightWithFresh 失败: %v", err)
	}
	if rep.ExpiringSoonCU != 100.0 || rep.ExpiringAccountsCount != 1 {
		t.Fatalf("体检临期必须排除纯存储与未确认批次，预期 100.0 CU / 1 账号，实际 %.4f CU / %d 账号",
			rep.ExpiringSoonCU, rep.ExpiringAccountsCount)
	}
}
