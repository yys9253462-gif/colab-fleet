// 本文件验证清空账单流水时保留停机结算去重所需的近 72 小时同步实扣与余额校准记录，防止停机重复计费。
package ledger

import (
	"context"
	"testing"
	"time"
)

func TestR9PruneAllKeepsRecentSettlementDedupRecords(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return fixedNow })
	iso := func(d time.Duration) string { return fixedNow.Add(-d).Format("2006-01-02T15:04:05Z") }

	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-r9', 'r9', 'r9@example.invalid', 'pro', 'compute', 'active', 100.0, 100.0, ?, ?)`, iso(0), iso(0)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at) VALUES
		('lr-sync-recent', 'acc-r9', 'r9', 'n1', 'L4', 0, 3.2, 0, 'live', ?, ?),
		('lr-adj-recent', 'acc-r9', 'r9', NULL, '', 0, 0, -5.0, 'live', '官方核减', ?),
		('lr-sync-old', 'acc-r9', 'r9', 'n1', 'L4', 0, 1.1, 0, 'live', ?, ?),
		('lr-normal', 'acc-r9', 'r9', 'n1', 'L4', 60, 2.0, 0, 'live', '普通停机流水', ?),
		('lr-sim', 'acc-r9', 'r9', 'n1', 'L4', 0, 1.0, 0, 'simulation', ?, ?)`,
		liveBalanceSyncNotePrefix+"：近期", iso(2*time.Hour),
		iso(3*time.Hour),
		liveBalanceSyncNotePrefix+"：过期", iso(80*time.Hour),
		iso(time.Hour),
		liveBalanceSyncNotePrefix+"：演练", iso(time.Hour)); err != nil {
		t.Fatal(err)
	}

	deleted, err := env.svc.PruneRecords(ctx, 0, "", "tester")
	if err != nil {
		t.Fatalf("清空账单失败: %v", err)
	}
	if deleted != 3 {
		t.Fatalf("预期删除 3 条（过期同步、普通流水、演练流水），实际 %d", deleted)
	}
	for _, id := range []string{"lr-sync-recent", "lr-adj-recent"} {
		var n int
		if err := env.store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM ledger_records WHERE id = ?`, id).Scan(&n); err != nil || n != 1 {
			t.Fatalf("结算去重依赖的记录 %s 被误删（count=%d err=%v）", id, n, err)
		}
	}
}
