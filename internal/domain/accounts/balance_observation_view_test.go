package accounts

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestAccountViewsExposeRecordedBalanceObservation(t *testing.T) {
	ctx := t.Context()
	sampled := time.Date(2026, 6, 28, 8, 15, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return sampled }))
	account, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "观测", Email: "observed@example.invalid", CUBalance: 12}, "test")
	if err != nil {
		t.Fatal(err)
	}
	const at = "2026-06-28T08:15:00Z"
	check := func(item *AccountOut, known bool, amount float64) {
		t.Helper()
		data, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		var view struct {
			At     *string  `json:"cu_balance_observed_at"`
			Amount *float64 `json:"cu_balance_observed"`
		}
		if err := json.Unmarshal(data, &view); err != nil {
			t.Fatal(err)
		}
		if !known {
			if view.At != nil || view.Amount != nil {
				t.Fatalf("无可用官方采样时仍返回了余额或时间")
			}
			return
		}
		if view.At == nil || *view.At != at || view.Amount == nil || *view.Amount != amount {
			t.Fatalf("未返回真实的同步时间及余额，预期 %s、%g CU", at, amount)
		}
	}
	check(account, false, 0)
	record := func(amount float64) {
		t.Helper()
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := reconcileLiveCUBalanceTx(ctx, tx, account.ID, amount, 2, true, sampled); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	record(50)
	var batch string
	if err := store.Reader().QueryRowContext(ctx, "SELECT id FROM cu_batches WHERE account_id=? AND remaining_cu=38", account.ID).Scan(&batch); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeleteBatch(ctx, account.ID, batch, "test"); err != nil {
		t.Fatal(err)
	}
	list, err := svc.ListAccounts(ctx)
	if err != nil || len(list.Items) != 1 {
		t.Fatalf("读取账号列表失败: %v", err)
	}
	check(&list.Items[0], true, 50)
	if list.Items[0].CUBalance != 12 {
		t.Fatal("官方快照覆盖了本地有效余额")
	}
	edited, err := svc.UpdateAccount(ctx, account.ID, AccountUpdateInput{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	check(edited, true, 50)
	record(0)
	detail, err := svc.GetAccount(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	check(detail, true, 0)
	if _, err := store.SQL.ExecContext(ctx, "INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES (?,'live','fixture')", account.ID); err != nil {
		t.Fatal(err)
	}
	detail, err = svc.GetAccount(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	check(detail, false, 0)
}

func TestUnusableOfficialBalanceSnapshotStaysUnknown(t *testing.T) {
	at := sql.NullString{String: "2026-06-28T08:15:00Z", Valid: true}
	for _, raw := range []string{"", "invalid", "null", "{}", `{"current_balance":null}`, `{"current_balance":"50"}`, `{"current_balance":-1}`, `{"current_balance":1e999}`, `{"current_balance":0,"balance_unavailable":true}`} {
		account := AccountOut{CUBalanceReported: true}
		account.setBalanceObservation("live", at, sql.NullString{String: raw, Valid: raw != ""})
		if account.CUBalanceObserved != nil || account.CUBalanceObservedAt != nil {
			t.Fatalf("无法核实的快照 %q 不应被展示", raw)
		}
	}
}
