package ledger

import (
	"context"
	"testing"
	"time"
)

func TestPreflightSubsecondExpiry(t *testing.T) {
	e := newLedgerTestEnv(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 100_000_000, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })
	if _, err := e.store.SQL.Exec(`INSERT INTO accounts(id,alias,email,status,created_at,updated_at) VALUES('a','a','a@example.invalid','active','','')`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec(`INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,expiry_confirmed) VALUES
		('valid','a',1,1,'','2026-12-01T12:00:00.5Z',1),
		('later','a',2,2,'','2026-12-15T12:00:00.5Z',1)`); err != nil {
		t.Fatal(err)
	}
	report, err := e.svc.GetPreflightWithFresh(t.Context(), true)
	if err != nil || report.ExpiringSoonCU != 1 || report.ExpiringAccountsCount != 1 {
		t.Fatalf("临期 %.4f CU，期望 1 CU，账号 %d，err=%v", report.ExpiringSoonCU, report.ExpiringAccountsCount, err)
	}
}

func TestPreflightExpiryBoundariesWhileWriting(t *testing.T) {
	e := newLedgerTestEnv(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 100_000_000, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })
	if _, err := e.store.SQL.Exec(`INSERT INTO accounts(id,alias,email,status,created_at,updated_at) VALUES
		('a','a','a@example.invalid','active','',''),('b','b','b@example.invalid','active','','')`); err != nil {
		t.Fatal(err)
	}
	// 同一时刻按不同时区表示；同一账号的相同到期日和不同到期日都只能计为一个账号。
	if _, err := e.store.SQL.Exec(`INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,expiry_confirmed) VALUES
		('now','a',100,100,'','2026-12-01T20:00:00.1+08:00',1),
		('cutoff','a',2,2,'','2026-12-15T20:00:00.1+08:00',1),
		('cutoff-again','a',1,1,'','2026-12-15T20:00:00.1+08:00',1),
		('old','a',4,4,'','2026-12-01 12:00:01',1),
		('near','b',0.0001,0.0001,'','2026-12-01T04:00:01-08:00',1),
		('far','b',100,100,'','2026-12-15T04:00:00.100000001-08:00',1)`); err != nil {
		t.Fatal(err)
	}
	tx, err := e.store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE cu_batches SET remaining_cu=0"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	report, err := e.svc.GetPreflightWithFresh(ctx, true)
	if err != nil || report.ExpiringSoonCU != 7.0001 || report.ExpiringAccountsCount != 2 {
		t.Fatalf("临期 %.4f CU，期望 7.0001 CU，账号 %d，err=%v", report.ExpiringSoonCU, report.ExpiringAccountsCount, err)
	}
}

func TestPreflightExpiryReadFailureIsReported(t *testing.T) {
	e := newLedgerTestEnv(t)
	if _, err := e.store.SQL.Exec("ALTER TABLE cu_batches RENAME TO unavailable_batches"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.GetPreflightWithFresh(t.Context(), true); err == nil {
		t.Fatal("读取临期批次失败仍返回正常体检结果")
	}
}
