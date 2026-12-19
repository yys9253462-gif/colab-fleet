package cu

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS62ShrinkGrantedIDsAndSaveChanges 验证未印证手工批次缩减授信额度的边界与持久化：
// 1. ShrinkGrantedIDs 仅缩减指定集合内未过期批次中已扣减的差额（GrantedCU - RemainingCU），绝不低于 RemainingCU；
// 2. SaveChanges 能正确将 granted_cu 与 remaining_cu 一并持久化落库。
func TestS62ShrinkGrantedIDsAndSaveChanges(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "s62_cu.db"), "")
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	nowISO := now.Format(time.RFC3339)
	expISO := now.AddDate(0, 0, 90).Format(time.RFC3339)
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-s62', 'S62测试', 's62-cu@example.invalid', 'pro', 'compute', 'active', 150, 150, ?, ?)`,
		nowISO, nowISO,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note) VALUES
		('b-off', 'acc-s62', 100, 100, ?, ?, '官方批'),
		('b-man', 'acc-s62', 50, 50, ?, ?, '手工批')`,
		nowISO, expISO, nowISO, expISO,
	); err != nil {
		t.Fatal(err)
	}

	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	bs, err := Load(ctx, tx, "acc-s62", now)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{"b-man": true}
	if got := bs.DeductIDs(30, ids); got != 30 {
		t.Fatalf("DeductIDs 期望 30，实际 %.4f", got)
	}
	if shrunk := bs.ShrinkGrantedIDs(50, ids); shrunk != 30 {
		t.Fatalf("ShrinkGrantedIDs 不得缩减超过可缩差额（Granted-Remaining=30），实际 %.4f", shrunk)
	}
	if err := bs.SaveChanges(ctx, tx); err != nil {
		t.Fatalf("SaveChanges 持久化失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var offGranted, manGranted, manRem float64
	if err := store.Reader().QueryRowContext(ctx, `SELECT granted_cu FROM cu_batches WHERE id='b-off'`).Scan(&offGranted); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT granted_cu, remaining_cu FROM cu_batches WHERE id='b-man'`).Scan(&manGranted, &manRem); err != nil {
		t.Fatal(err)
	}
	if offGranted != 100 || manGranted != 20 || manRem != 20 {
		t.Fatalf("持久化结果异常：offGranted=%.4f manGranted=%.4f manRem=%.4f (want 100 / 20 / 20)", offGranted, manGranted, manRem)
	}
}
