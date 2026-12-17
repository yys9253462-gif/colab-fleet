// 本文件为 S55-P1-22（M15-04/X6-03）账本汇总预计续航分母与账号列表同源口径回归测试。
package ledger

import (
	"context"
	"testing"
	"time"
)

func TestS55M1504LedgerSummaryRunwayDenominatorParity(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return fixedNow })
	nowISO := fixedNow.Format("2006-01-02T15:04:05Z")
	futureExp := fixedNow.AddDate(0, 0, 30).Format("2006-01-02T15:04:05Z")

	// 场景 1：存在未首次同步余额的 CLI 账号、公开 v1beta 绑定账号、冻结/暂停/过期账号、纯存储账号各自持有在线计费卡，
	// 而已上报余额的活跃算力号余额为 0 且未挂卡：
	// 全池总燃速必须如实展示，但预计续航必须为 nil（不得误报 0.0 小时余额耗尽）。
	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cli_profile_dir, cu_balance, cu_total_granted, created_at, updated_at) VALUES
		('acc-zero-idle', '零余闲置算力号', 'zero@example.invalid', 'pro', 'compute', 'active', '', 0.0, 100.0, ?, ?),
		('acc-unsynced-cli', '未同步CLI号', 'cli@example.invalid', 'pro', 'compute', 'active', 'env-cli-unsynced', 0.0, 0.0, ?, ?),
		('acc-public-v1b', '公开绑定号', 'v1b@example.invalid', 'pro', 'compute', 'active', '', 0.0, 0.0, ?, ?),
		('acc-frozen', '冻结持卡号', 'frz@example.invalid', 'pro', 'compute', 'frozen', '', 50.0, 50.0, ?, ?),
		('acc-paused', '暂停持卡号', 'pau@example.invalid', 'pro', 'compute', 'paused', '', 50.0, 50.0, ?, ?),
		('acc-expired', '过期持卡号', 'exp@example.invalid', 'pro', 'compute', 'expired', '', 50.0, 50.0, ?, ?),
		('acc-storage', '纯存储持卡号', 'sto@example.invalid', 'pro', 'storage', 'active', '', 50.0, 50.0, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("写入测试账号失败：%v", err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO cli_account_environments (id, alias, expires_at, result_status, account_id, balance_synced)
		VALUES ('env-cli-unsynced', '未同步CLI号', ?, 'registered', 'acc-unsynced-cli', 0)`, futureExp); err != nil {
		t.Fatalf("写入未同步 CLI 环境失败：%v", err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO google_account_bindings (account_id, mode, email_key)
		VALUES ('acc-public-v1b', 'live', 'v1b@example.invalid')`); err != nil {
		t.Fatalf("写入公开绑定失败：%v", err)
	}
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at) VALUES
		('n-cli', 'CLI未同步卡', 'colab', 'acc-unsynced-cli', 'L4-24GB', 4.0, 'running', 'live', ?, ?, ?),
		('n-v1b', '公开绑定卡', 'colab', 'acc-public-v1b', 'L4-24GB', 3.0, 'running', 'live', ?, ?, ?),
		('n-frz', '冻结号卡', 'colab', 'acc-frozen', 'T4-16GB', 2.0, 'warm', 'live', ?, ?, ?),
		('n-pau', '暂停号卡', 'colab', 'acc-paused', 'T4-16GB', 1.5, 'running', 'live', ?, ?, ?),
		('n-exp', '过期号卡', 'colab', 'acc-expired', 'T4-16GB', 1.0, 'orphan', 'live', ?, ?, ?),
		('n-sto', '存储号卡', 'colab', 'acc-storage', 'T4-16GB', 0.5, 'running', 'live', ?, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("写入测试节点失败：%v", err)
	}

	sum1, err := env.svc.GetSummary(ctx, "live", 7)
	if err != nil {
		t.Fatalf("场景 1 查询账本汇总失败：%v", err)
	}
	if sum1.ActiveBurnRatePerHour != 12.0 {
		t.Fatalf("场景 1 全池实际总燃速展示必须保留为 12.0，实际 %.4f", sum1.ActiveBurnRatePerHour)
	}
	if sum1.EstimatedRunwayHours != nil {
		t.Fatalf("场景 1 无已上报余额可调度算力号持卡时，预计续航必须为 nil（禁止误报耗尽），实际=%.4f", *sum1.EstimatedRunwayHours)
	}

	// 场景 2：新增 1 个已上报余额 20.0 CU 的活跃混合算力号并持有 2.0 CU/h 在线卡：
	// 全池总燃速展示为 14.0 CU/h，预计续航必须严格按同口径分母 20.0 / 2.0 = 10.0 小时计算（而非 20.0 / 14.0）。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cli_profile_dir, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-reported-hybrid', '已上报混合号', 'hyb@example.invalid', 'pro_plus', 'hybrid', 'active', '', 20.0, 20.0, ?, ?)`,
		nowISO, nowISO); err != nil {
		t.Fatalf("写入已上报混合号失败：%v", err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('n-hyb', '已上报混合号卡', 'colab', 'acc-reported-hybrid', 'T4-16GB', 2.0, 'running', 'live', ?, ?, ?)`,
		nowISO, nowISO, nowISO); err != nil {
		t.Fatalf("写入已上报混合号卡失败：%v", err)
	}

	sum2, err := env.svc.GetSummary(ctx, "live", 7)
	if err != nil {
		t.Fatalf("场景 2 查询账本汇总失败：%v", err)
	}
	if sum2.ActiveBurnRatePerHour != 14.0 {
		t.Fatalf("场景 2 全池总燃速展示应为 14.0，实际 %.4f", sum2.ActiveBurnRatePerHour)
	}
	if sum2.EstimatedRunwayHours == nil || *sum2.EstimatedRunwayHours != 10.0 {
		t.Fatalf("场景 2 预计续航分母应仅计入已上报余额可调度账号燃速（20/2=10.0h），实际=%+v", sum2.EstimatedRunwayHours)
	}
}
