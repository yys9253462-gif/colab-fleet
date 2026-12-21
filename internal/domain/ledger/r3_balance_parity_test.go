// 本文件验证第 3 轮账本汇总与账号池余额口径 100% 同源一致（全池剩余、可调度算力号余额与续航对齐）。
package ledger

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestR3LedgerSummaryBalanceMatchesAccountsTotalAndDispatchable(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return fixedNow })

	nowISO := fixedNow.Format("2006-01-02T15:04:05Z")
	futureExp := fixedNow.AddDate(0, 0, 30).Format("2006-01-02T15:04:05Z")
	pastExp := fixedNow.AddDate(0, 0, -5).Format("2006-01-02T15:04:05Z")

	// 构造与真实压测一致的多状态混态账号池：
	// - acc-act: active + compute，有未过期批次 400.5 与过期批次 200.0 => 有效 400.5（计入总池与可调度）
	// - acc-cool: cooldown + hybrid，cu_balance=120.25 => 有效 120.25（计入总池与可调度）
	// - acc-low: low_balance + compute，cu_balance=35.0 => 有效 35.0（计入总池与可调度）
	// - acc-store: active + storage，cu_balance=300.0 => 有效 300.0（计入全池总余额，不计入可调度算力号）
	// - acc-frozen: frozen + compute，cu_balance=999.0 => 冻结禁用，总池与可调度均不计入
	// - acc-paused: paused + compute，cu_balance=888.0 => 暂停禁用，总池与可调度均不计入
	// - acc-unsynced: active + compute，未同步 CLI 余额，cu_balance=777.0 => 余额未公开，总池与可调度均不计入
	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cli_profile_dir, cu_balance, cu_total_granted, created_at, updated_at) VALUES
		('acc-act', '健康算力号', 'act@example.invalid', 'pro_plus', 'compute', 'active', '', 600.5, 600.5, ?, ?),
		('acc-cool', '冷却混合号', 'cool@example.invalid', 'pro', 'hybrid', 'cooldown', '', 120.25, 120.25, ?, ?),
		('acc-low', '低余算力号', 'low@example.invalid', 'pro', 'compute', 'low_balance', '', 35.0, 100.0, ?, ?),
		('acc-store', '纯存储号', 'store@example.invalid', 'free', 'storage', 'active', '', 300.0, 300.0, ?, ?),
		('acc-frozen', '冻结号', 'frz@example.invalid', 'pro', 'compute', 'frozen', '', 999.0, 999.0, ?, ?),
		('acc-paused', '暂停号', 'pau@example.invalid', 'pro', 'compute', 'paused', '', 888.0, 888.0, ?, ?),
		('acc-unsynced', '未同步CLI号', 'uns@example.invalid', 'pro', 'compute', 'active', 'env-unsynced', 777.0, 777.0, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入测试账号失败: %v", err)
	}
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
		('b-ok', 'acc-act', 400.5, 400.5, ?, ?, '有效批次', 1),
		('b-exp', 'acc-act', 200.0, 200.0, ?, ?, '过期批次', 1)`,
		nowISO, futureExp, nowISO, pastExp)
	if err != nil {
		t.Fatalf("插入测试批次失败: %v", err)
	}
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO cli_account_environments (id, alias, expires_at, result_status, account_id, balance_synced)
		VALUES ('env-unsynced', '未同步CLI号', ?, 'registered', 'acc-unsynced', 0)`,
		futureExp)
	if err != nil {
		t.Fatalf("插入未同步CLI环境失败: %v", err)
	}
	// 放 1 张归属 acc-act 每小时烧 10.0 CU 的活跃卡用于核验续航（决策 2 方案 A：主续航按最快断卡 400.5/10=40.1h，闲置备用 155.25 CU）。
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('n-burn', '计费卡', 'colab', 'acc-act', 'G4-96GB', 10.0, 'running', 'live', ?, ?, ?)`,
		nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入计费节点失败: %v", err)
	}

	// 预期：
	// 全池总余额 total_cu_balance == total_cu_remaining == 400.5 + 120.25 + 35.0 + 300.0 = 855.75
	// 可调度算力号余额 dispatchable_cu_remaining == 400.5 + 120.25 + 35.0 = 555.75
	// 预计续航 = 555.75 / 10.0 = 55.6 小时
	rec := env.doJSON(t, http.MethodGet, "/api/ledger/summary?mode=live&days=7", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/ledger/summary 失败: %d %s", rec.Code, rec.Body.String())
	}
	var sum LedgerSummaryOut
	if err := json.Unmarshal(rec.Body.Bytes(), &sum); err != nil {
		t.Fatalf("解析摘要响应失败: %v", err)
	}
	if sum.TotalCUBalance != 855.75 {
		t.Fatalf("全池剩余 total_cu_balance 应囊括冷却/低余/存储等全部非禁用已知余额账号，预期 855.75 实际 %.2f", sum.TotalCUBalance)
	}
	if sum.TotalCURemaining != 855.75 {
		t.Fatalf("全池剩余别名 total_cu_remaining 应与 total_cu_balance 完全一致，预期 855.75 实际 %.2f", sum.TotalCURemaining)
	}
	if sum.DispatchableCURemaining != 555.75 {
		t.Fatalf("可调度余额 dispatchable_cu_remaining 预期 555.75 实际 %.2f", sum.DispatchableCURemaining)
	}
	if sum.EstimatedRunwayHours == nil || *sum.EstimatedRunwayHours != 40.1 || sum.IdleStandbyCUBalance != 155.25 {
		t.Fatalf("预计续航应基于在跑账号 acc-act 最短板 400.5/10=40.1h 且闲置备用 155.25 CU，实际 runway=%+v idle=%.2f", sum.EstimatedRunwayHours, sum.IdleStandbyCUBalance)
	}
}
