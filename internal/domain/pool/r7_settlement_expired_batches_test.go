// 本文件为第 7 轮收官专项单测：验证停机扣减 FIFO 结算前必先归零已过期残批，杜绝过期余额复活及非标准空格时间戳分叉。
package pool

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestR7DeductAccountCUBatchesZerosExpiredResidueWithoutFallingBackToDirectDeduct 验证仅剩过期残批时绝不滑入无批次直扣分支。
func TestR7DeductAccountCUBatchesZerosExpiredResidueWithoutFallingBackToDirectDeduct(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	nowISO := now.Format("2006-01-02T15:04:05Z")
	pastExp := now.Add(-24 * time.Hour).Format("2006-01-02T15:04:05Z")
	pastSpaceExp := now.Add(-12 * time.Hour).Format("2006-01-02 15:04:05")
	futureSpaceExp := now.Add(48 * time.Hour).Format("2006-01-02 15:04:05")

	// 场景 1：账号仅剩 1 笔已过期但尚未归零的历史批次（remaining_cu=50，accounts.cu_balance=50）
	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-r7-exp-only', '仅剩过期批号', 'exponly@example.invalid', 'pro', 'compute', 'active', 50.0, 50.0, ?, ?)
	`, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入测试账号 1 失败：%v", err)
	}
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed)
		VALUES ('b-r7-exp-only', 'acc-r7-exp-only', 50.0, 50.0, ?, ?, '已过期未归零残批', 1)
	`, nowISO, pastExp)
	if err != nil {
		t.Fatalf("插入过期残批失败：%v", err)
	}

	tx, err := env.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("开启事务失败：%v", err)
	}
	if err := DeductAccountCUBatchesInTx(ctx, tx, "acc-r7-exp-only", 10.0, nowISO); err != nil {
		_ = tx.Rollback()
		t.Fatalf("执行扣减失败：%v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交事务失败：%v", err)
	}

	var batchRem, accBal float64
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT remaining_cu FROM cu_batches WHERE id = 'b-r7-exp-only'`).Scan(&batchRem)
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id = 'acc-r7-exp-only'`).Scan(&accBal)
	if batchRem != 0 || accBal != 0 {
		t.Fatalf("账号仅剩过期残批时必须归零（绝不得滑入无批次直扣残留 40）：batch_rem=%.4f acc_bal=%.4f", batchRem, accBal)
	}

	// 场景 2：混合非标准空格时间戳的过期批 + 有效批（20 CU），扣减 5 CU 后过期批归零、有效批剩 15 CU、时间戳规范化
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-r7-mixed', '混合批号', 'mixed@example.invalid', 'pro', 'compute', 'active', 70.0, 70.0, ?, ?)
	`, nowISO, nowISO)
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
			('b-r7-m-exp', 'acc-r7-mixed', 50.0, 50.0, ?, ?, '空格过期批', 1),
			('b-r7-m-act', 'acc-r7-mixed', 20.0, 20.0, ?, ?, '空格有效批', 1)
	`, nowISO, pastSpaceExp, nowISO, futureSpaceExp)

	tx2, _ := env.store.SQL.BeginTx(ctx, nil)
	if err := DeductAccountCUBatchesInTx(ctx, tx2, "acc-r7-mixed", 5.0, nowISO); err != nil {
		_ = tx2.Rollback()
		t.Fatalf("混合批次扣减失败：%v", err)
	}
	_ = tx2.Commit()

	var mExpRem, mActRem, mAccBal float64
	var mActExp string
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT remaining_cu FROM cu_batches WHERE id = 'b-r7-m-exp'`).Scan(&mExpRem)
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT remaining_cu, expires_at FROM cu_batches WHERE id = 'b-r7-m-act'`).Scan(&mActRem, &mActExp)
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id = 'acc-r7-mixed'`).Scan(&mAccBal)
	if mExpRem != 0 || mActRem != 15.0 || mAccBal != 15.0 {
		t.Fatalf("混合扣减结果异常：expRem=%.4f actRem=%.4f accBal=%.4f", mExpRem, mActRem, mAccBal)
	}
	if !strings.Contains(mActExp, "T") || !strings.HasSuffix(mActExp, "Z") {
		t.Fatalf("空格时间戳未在结算时自动规范为 RFC3339 UTC：%q", mActExp)
	}
}
