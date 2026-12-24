package cu

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestDotUnverifiedStopRemainsPotentialSharedBillingPeer(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "cu-peer.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	iso := func(t time.Time) string { return t.Format(time.RFC3339) }
	if _, err = store.SQL.Exec(`INSERT INTO accounts(id,alias,email,created_at,updated_at) VALUES ('acc','fixture','peer@example.invalid',?,?)`, iso(now), iso(now)); err != nil {
		t.Fatal(err)
	}
	if _, err = store.SQL.Exec(`INSERT INTO pool_nodes(id,name,source_type,account_id,gpu_type,cu_per_hour,status,mode,verified_stopped,stopped_at,created_at,updated_at,last_heartbeat_at) VALUES ('peer','fixture','colab','acc','L4',2,'stopped','live',0,?,?,?,?)`, iso(now.Add(-time.Hour)), iso(now.Add(-2*time.Hour)), iso(now), iso(now)); err != nil {
		t.Fatal(err)
	}
	if _, err = store.SQL.Exec(`INSERT INTO ledger_records(id,account_id,gpu_type,cu_consumed,mode,note,created_at) VALUES ('bill','acc','L4',10,'live',?,?)`, LiveBalanceSyncLedgerNotePrefix, iso(now)); err != nil {
		t.Fatal(err)
	}
	check := func(want float64) {
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		charges, _, err := StopCharges(ctx, tx, "acc", "self", LiveBalanceSyncLedgerNotePrefix, now.Add(-3*time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		if len(charges) != 1 || charges[0].OtherRates != want {
			t.Fatalf("peer charges=%+v want rate=%v", charges, want)
		}
	}
	check(2)
	if _, err = store.SQL.Exec("UPDATE pool_nodes SET verified_stopped=1 WHERE id='peer'"); err != nil {
		t.Fatal(err)
	}
	check(0)
}
