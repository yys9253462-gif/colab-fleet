package pool

import (
	"context"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 停机估算超过现有余额时，账本只能记录批次实际扣到的数额。
func TestP1A02StopSettlementLedgerMatchesActualDeduction(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	nowISO := now.Format("2006-01-02T15:04:05Z")
	exp := now.Add(30 * 24 * time.Hour).Format("2006-01-02T15:04:05Z")
	if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-a02', '余额不足', 'a02@example.invalid', 'pro', 'compute', 'active', 2.0, 2.0, ?, ?)`, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note)
		VALUES ('b-a02', 'acc-a02', 2.0, 2.0, ?, ?, '测试批次')`, nowISO, exp); err != nil {
		t.Fatal(err)
	}
	tx, err := env.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 1 小时 × 5 CU/h 估算 5 CU，余额只有 2 CU。
	plan, err := settleCloudNodeStopInTx(ctx, tx, db.DialectSQLite, "node-a02", "acc-a02", "余额不足", "测试卡", "L4-24GB",
		string(core.ModeLive), 5.0, now.Add(-time.Hour).Format("2006-01-02T15:04:05Z"), "测试停机", now)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var ledgerCU, balance float64
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE account_id='acc-a02'`).Scan(&ledgerCU); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id='acc-a02'`).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	if balance != 0 || ledgerCU != 2 || plan.SettledCU != 2 || plan.UncoveredCU != 3 {
		t.Fatalf("账本与实际扣减不一致：ledger=%.4f balance=%.4f plan=%+v", ledgerCU, balance, plan)
	}
}
