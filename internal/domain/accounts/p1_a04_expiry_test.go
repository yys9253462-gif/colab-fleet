package accounts

import (
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// 两次同步之间本地批次到期、官方余额同额下降且无运行卡时，不能记成官方实扣或余额调整。
func TestP1A04ExpiredBatchIsNotOfficialUse(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	upstream := &stagedSyncResponse{balance: 100, rate: 0}
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }), WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }))
	a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "批次到期", Email: "a04exp@example.invalid", CUBalance: 100, CredentialsJSON: map[string]any{
		"access_token": "fixture", "expires_at": now.Add(2 * time.Hour).Format(time.RFC3339),
	}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`UPDATE cu_batches SET granted_cu=70, remaining_cu=70 WHERE account_id=?`, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed)
		VALUES ('batch-a04-exp', ?, 30, 30, ?, ?, '即将到期', 1)`, a.ID, formatISOUTC(now.Add(-24*time.Hour)), formatISOUTC(now.Add(10*time.Minute))); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SyncAccount(ctx, a.ID, "test"); err != nil {
		t.Fatal(err)
	}
	before := readSyncedState(t, store, a.ID)
	now = now.Add(20 * time.Minute)
	if _, err := svc.ListAccounts(ctx); err != nil { // 只读列表会先把到期批次清零落库
		t.Fatal(err)
	}
	upstream.balance = 70
	if _, err := svc.SyncAccount(ctx, a.ID, "test"); err != nil {
		t.Fatal(err)
	}
	after := readSyncedState(t, store, a.ID)
	if after.charges != before.charges || after.adjustments != before.adjustments || after.balance != 70 {
		t.Fatalf("批次到期被记成官方变化：charges %.2f->%.2f adjustments %.2f->%.2f balance=%.2f",
			before.charges, after.charges, before.adjustments, after.adjustments, after.balance)
	}
}
