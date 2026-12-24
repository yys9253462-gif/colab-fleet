package accounts

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func dotSyncCU(t *testing.T, store *db.Store, accountID string, now time.Time, balance float64) {
	t.Helper()
	ctx := context.Background()
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := reconcileLiveCUBalanceTx(ctx, tx, accountID, balance, 0, true, now); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func dotAssertCU(t *testing.T, store *db.Store, accountID string, balance, total float64) {
	t.Helper()
	var gotBalance, gotTotal float64
	if err := store.Reader().QueryRow("SELECT cu_balance,cu_total_granted FROM accounts WHERE id=?", accountID).Scan(&gotBalance, &gotTotal); err != nil {
		t.Fatal(err)
	}
	if gotBalance != balance || gotTotal != total {
		t.Fatalf("balance/grant = %v/%v, want %v/%v", gotBalance, gotTotal, balance, total)
	}
}

func TestDotCUExpiryAndManualDeletionConserveGrant(t *testing.T) {
	t.Run("partially consumed expiring manual batch reconciled and deleted", func(t *testing.T) {
		now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
		ctx := t.Context()
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
		a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "fixture", Email: "dot-cu-a@example.invalid", Role: "compute", CUBalance: 100}, "test")
		if err != nil {
			t.Fatal(err)
		}
		dotSyncCU(t, store, a.ID, now, 100)
		b, err := svc.AddBatch(ctx, a.ID, AddBatchInput{GrantedCU: 30, ValidDays: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Hour)
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		_, _, _, applied, err := cu.SettleApplied(ctx, tx, a.ID, 10, now)
		if err != nil || applied != 10 {
			t.Fatalf("fake stop settled %v err=%v", applied, err)
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO ledger_records(id,account_id,account_alias,gpu_type,duration_minutes,cu_consumed,mode,note,created_at) VALUES ('dot-stop',?,'fixture','L4',60,10,'live',?,?)`, a.ID, settlementNotePrefix, formatISOUTC(now)); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		now = now.Add(25 * time.Hour)
		dotSyncCU(t, store, a.ID, now, 100)
		dotAssertCU(t, store, a.ID, 100, 100)
		var grant, rem float64
		if err := store.Reader().QueryRow("SELECT granted_cu,remaining_cu FROM cu_batches WHERE id=?", b.ID).Scan(&grant, &rem); err != nil {
			t.Fatal(err)
		}
		if grant != 0 || rem != 0 {
			t.Fatalf("unconfirmed expired grant resurrected: %v/%v", grant, rem)
		}
		if _, err := svc.DeleteBatch(ctx, a.ID, b.ID, "test"); err != nil {
			t.Fatal(err)
		}
		dotAssertCU(t, store, a.ID, 100, 100)
	})
	t.Run("deleting another batch discovers expiry", func(t *testing.T) {
		now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
		ctx := t.Context()
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
		a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "fixture", Email: "dot-cu-b@example.invalid", Role: "compute", CUBalance: 100}, "test")
		if err != nil {
			t.Fatal(err)
		}
		dotSyncCU(t, store, a.ID, now, 100)
		if _, err := svc.AddBatch(ctx, a.ID, AddBatchInput{GrantedCU: 30, ValidDays: 1}, "test"); err != nil {
			t.Fatal(err)
		}
		b, err := svc.AddBatch(ctx, a.ID, AddBatchInput{GrantedCU: 10, ValidDays: 30}, "test")
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(48 * time.Hour)
		if _, err = svc.DeleteBatch(ctx, a.ID, b.ID, "test"); err != nil {
			t.Fatal(err)
		}
		dotAssertCU(t, store, a.ID, 100, 100)
	})
}

func TestDotCUMixedLegacyTracking(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	ctx := t.Context()
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "fixture", Email: "dot-mixed@example.invalid", Role: "compute", CUBalance: 100}, "test")
	if err != nil {
		t.Fatal(err)
	}
	dotSyncCU(t, store, a.ID, now, 100)
	b, err := svc.AddBatch(ctx, a.ID, AddBatchInput{GrantedCU: 30, ValidDays: 1}, "test")
	if err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := store.Reader().QueryRow("SELECT last_cu_official_snapshot FROM accounts WHERE id=?", a.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var snap officialBalanceSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		t.Fatal(err)
	}
	snap.ManualBatchAmounts = nil // pre-per-ID-amount snapshot
	v, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.SQL.Exec("UPDATE accounts SET last_cu_official_snapshot=? WHERE id=?", string(v), a.ID); err != nil {
		t.Fatal(err)
	}
	b2, err := svc.AddBatch(ctx, a.ID, AddBatchInput{GrantedCU: 10, ValidDays: 2}, "test")
	if err != nil {
		t.Fatal(err)
	}
	dotSyncCU(t, store, a.ID, now, 100)
	dotAssertCU(t, store, a.ID, 100, 100)
	var grants float64
	if err := store.Reader().QueryRow("SELECT SUM(granted_cu) FROM cu_batches WHERE id IN (?,?)", b.ID, b2.ID).Scan(&grants); err != nil {
		t.Fatal(err)
	}
	if grants != 0 {
		t.Fatalf("mixed legacy grants left %v", grants)
	}
}

func TestDotCUTransferUnobservedManualTracking(t *testing.T) {
	src, _, _ := qaTransferEnv(t)
	dst, store, _ := qaTransferEnv(t)
	a := qaTransferCreate(t, src, "compute", 0, nil)
	if _, err := src.AddBatch(t.Context(), a.ID, AddBatchInput{GrantedCU: 30, ValidDays: 1}, "test"); err != nil {
		t.Fatal(err)
	}
	got := qaTransferRestore(t, dst, qaTransferExport(t, src))
	if got.CUBalanceObservedAt != nil || got.CUBalanceObserved != nil {
		t.Fatalf("unexpected official observation: %#v %#v", got.CUBalanceObservedAt, got.CUBalanceObserved)
	}
	var raw string
	if err := store.Reader().QueryRow("SELECT last_cu_official_snapshot FROM accounts WHERE id=?", got.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var snap officialBalanceSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Amount != nil || len(snap.ManualBatchIDs) != 1 || snap.ManualBatchDeltaCU != 30 || snap.ManualBatchAmounts[snap.ManualBatchIDs[0]] != 30 {
		t.Fatalf("lost tracking %s", raw)
	}
	dotSyncCU(t, store, got.ID, dst.now(), 0)
	dotAssertCU(t, store, got.ID, 0, 0)
}
func TestDotCUMultiCardRoundingConserves(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	prev := now.Add(-time.Hour)
	rates := make([]float64, 20)
	times := make([]string, 20)
	for i := range rates {
		rates[i] = 1
		times[i] = formatISOUTC(prev.Add(-time.Hour))
	}
	parts := allocateMultiCardDebit(rates, times, now, prev, true, true, 0.0051)
	var sum float64
	for _, p := range parts {
		if p < 0 {
			t.Fatalf("negative part %v", p)
		}
		sum = round4(sum + p)
	}
	if sum != 0.0051 {
		t.Fatalf("rounded shares total %.4f (%v)", sum, parts)
	}
}
