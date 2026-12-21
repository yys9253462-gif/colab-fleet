// 本文件验证第 2 轮账号域修复：手动新建同邮箱防重返回 409 Conflict 以及 persistDirtyAccountBatches 自动清理已过期批次。
package accounts

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestR2DuplicateEmailConflictAndPersistDirtyAccountBatches(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return fixedNow }))

	// 1. 手动新建同邮箱账号（大小写无关）必须拦截返回 ErrConflict（409）。
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "唯一邮箱号",
		Email:     "UniqueOwner@Example.Invalid",
		CUBalance: 100.0,
	}, "admin")
	if err != nil {
		t.Fatalf("首次创建账号失败: %v", err)
	}
	if _, dupErr := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "重复邮箱号",
		Email: "  uniqueowner@example.invalid ",
	}, "admin"); !errors.Is(dupErr, ErrConflict) {
		t.Fatalf("重复邮箱手动建档应返 ErrConflict（409），实际 %v", dupErr)
	}

	// 2. 制造一个已过期但库内 remaining_cu 尚未归零的批次（触发 ListAccounts -> persistDirtyAccountBatches 落库校正）。
	pastExp := formatISOUTC(fixedNow.AddDate(0, 0, -3))
	pastGrant := formatISOUTC(fixedNow.AddDate(0, 0, -93))
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed)
		VALUES ('bat-expired-dirty', ?, 60.0, 60.0, ?, ?, '待归零过期包', 1)`,
		acc.ID, pastGrant, pastExp)
	if err != nil {
		t.Fatalf("造过期未归零批次失败: %v", err)
	}
	_, _ = store.SQL.ExecContext(ctx, `UPDATE accounts SET cu_balance = 160.0 WHERE id = ?`, acc.ID)

	summary, err := svc.ListAccounts(ctx)
	if err != nil || len(summary.Items) != 1 {
		t.Fatalf("ListAccounts 失败: %+v err=%v", summary, err)
	}
	if summary.Items[0].CUBalance != 100.0 {
		t.Fatalf("过期批次应被自动剔除，期望余额 100.0 实际 %.2f", summary.Items[0].CUBalance)
	}
	// 核实 persistDirtyAccountBatches 已真实落库将过期批次归零并回写 accounts.cu_balance=100.0。
	var dbRem, dbBal float64
	_ = store.SQL.QueryRowContext(ctx, `SELECT remaining_cu FROM cu_batches WHERE id = 'bat-expired-dirty'`).Scan(&dbRem)
	_ = store.SQL.QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id = ?`, acc.ID).Scan(&dbBal)
	if dbRem != 0 || dbBal != 100.0 {
		t.Fatalf("persistDirtyAccountBatches 未落库校准: batch_rem=%.2f acc_bal=%.2f", dbRem, dbBal)
	}
}
