package ledger

import (
	"testing"
	"time"
)

func TestDotPoolRunwayIncludesFutureConfirmedExpiry(t *testing.T) {
	e := newLedgerTestEnv(t)
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	stamp := now.Format(time.RFC3339)
	e.svc.SetNowFunc(func() time.Time { return now })
	if _, err := e.store.SQL.Exec(`INSERT INTO accounts(id,alias,email,role,status,cu_balance,cu_total_granted,created_at,updated_at) VALUES ('dot','fixture','dot@example.invalid','compute','active',100,100,?,?)`, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec(`INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,expiry_confirmed) VALUES ('dot-b','dot',100,100,?,?,1)`, stamp, now.Add(time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec(`INSERT INTO pool_nodes(id,name,source_type,account_id,gpu_type,cu_per_hour,status,mode,last_heartbeat_at,created_at,updated_at) VALUES ('dot-node','fixture','colab','dot','L4',10,'running','live',?,?,?)`, stamp, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	out, err := e.svc.GetSummary(t.Context(), "live", 1)
	if err != nil {
		t.Fatal(err)
	}
	if out.MinActiveAccountRunwayHours == nil || *out.MinActiveAccountRunwayHours != 1 || out.ActivePoolRunwayHours == nil || *out.ActivePoolRunwayHours != 1 {
		t.Fatalf("minimum=%v weighted=%v want 1/1", out.MinActiveAccountRunwayHours, out.ActivePoolRunwayHours)
	}
	if _, err = e.store.SQL.Exec("UPDATE pool_nodes SET status='stopped',verified_stopped=0 WHERE id='dot-node'"); err != nil {
		t.Fatal(err)
	}
	out, err = e.svc.GetSummary(t.Context(), "live", 1)
	if err != nil {
		t.Fatal(err)
	}
	if out.ActivePoolRunwayHours == nil || *out.ActivePoolRunwayHours != 1 {
		t.Fatalf("unverified stop risk excluded: %+v", out.ActivePoolRunwayHours)
	}
	if _, err = e.store.SQL.Exec("UPDATE pool_nodes SET verified_stopped=1 WHERE id='dot-node'"); err != nil {
		t.Fatal(err)
	}
	out, err = e.svc.GetSummary(t.Context(), "live", 1)
	if err != nil {
		t.Fatal(err)
	}
	if out.ActivePoolRunwayHours != nil {
		t.Fatalf("confirmed stop still counted: %+v", out.ActivePoolRunwayHours)
	}
}
