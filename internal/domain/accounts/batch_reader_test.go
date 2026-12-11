package accounts

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestBatchListReadsCommittedBalanceWhileWriterIsBusy(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeSimulation, WithClock(func() time.Time { return now }))
	account, err := svc.CreateAccount(t.Context(), AccountCreateInput{Alias: "有批次的账号", Email: "a@example.invalid"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	empty, err := svc.CreateAccount(t.Context(), AccountCreateInput{Alias: "无批次的账号", Email: "b@example.invalid"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	batch, err := svc.AddBatch(t.Context(), account.ID, AddBatchInput{GrantedCU: 1.2345, ValidDays: 1}, "test")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE cu_batches SET remaining_cu=0 WHERE id=?", batch.ID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, id string
		count    int
		balance  float64
	}{{"有批次", account.ID, 1, 1.2345}, {"无批次", empty.ID, 0, 0}, {"账号不存在", "missing", -1, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			list, err := svc.ListBatches(ctx, tc.id)
			if tc.count == -1 {
				if !errors.Is(err, ErrNotFound) {
					t.Fatalf("缺失账号应返回不存在：%v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("读取已提交批次超时或失败：%v", err)
			}
			if list.Total != tc.count || list.ActiveBalance != tc.balance || list.ExpiringSoonCU != tc.balance {
				t.Fatalf("已提交批次数 %d、余额 %.4f、临期 %.4f", list.Total, list.ActiveBalance, list.ExpiringSoonCU)
			}
		})
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	now = now.Add(48 * time.Hour)
	list, err := svc.ListBatches(t.Context(), account.ID)
	if err != nil || list.Total != 1 || list.ActiveBalance != 0 || list.Items[0].RemainingCU != 0 {
		t.Fatalf("过期批次未归零：%v", err)
	}
	var remaining, balance float64
	if err := store.Reader().QueryRow("SELECT remaining_cu, cu_balance FROM cu_batches b JOIN accounts a ON a.id=b.account_id WHERE b.id=?", batch.ID).Scan(&remaining, &balance); err != nil || remaining != 0 || balance != 0 {
		t.Fatalf("过期校准未持久化：批次 %.4f，余额 %.4f，错误 %v", remaining, balance, err)
	}
}
