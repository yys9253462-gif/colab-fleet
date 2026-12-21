package pool

import (
	"testing"
	"time"
)

func TestStopNodeSubsecondExpiry(t *testing.T) {
	e := newPoolTestEnv(t)
	seedAccountAndColabNode(t, e.store, "a", "n", 10, 60, "2026-12-01T12:00:00Z", "")
	if _, err := e.store.SQL.Exec(`INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,expiry_confirmed) VALUES ('expired','a',1,1,'','2026-12-01T12:00:00.5Z',1)`); err != nil {
		t.Fatal(err)
	}
	e.svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 800_000_000, time.UTC) })
	if _, err := e.svc.StopNode(t.Context(), "n", StopNodeRequest{}, "test"); err != nil {
		t.Fatal(err)
	}
	var balance, expired, active, spent float64
	var stamp string
	err := e.store.Reader().QueryRow(`SELECT cu_balance,
		(SELECT remaining_cu FROM cu_batches WHERE id='expired'),
		(SELECT remaining_cu FROM cu_batches WHERE id='bat-a'),
		(SELECT SUM(cu_consumed) FROM ledger_records WHERE account_id='a'),
		(SELECT MAX(created_at) FROM ledger_records WHERE account_id='a') FROM accounts WHERE id='a'`).Scan(&balance, &expired, &active, &spent, &stamp)
	if err != nil || balance != 9 || expired != 0 || active != 9 || spent != 1 || stamp != "2026-12-01T12:00:00Z" {
		t.Fatalf("余额 %.4f，过期批次 %.4f，有效批次 %.4f，流水 %.4f，时间 %s，err=%v", balance, expired, active, spent, stamp, err)
	}
}
