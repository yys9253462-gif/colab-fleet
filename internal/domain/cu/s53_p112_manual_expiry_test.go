package cu

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// P1-12：停机结算等任何经 SaveChanges 落库的到期清零，都要把本周期手工批次的到期额从手工净变动抵减，且只抵减一次。
func TestS53P112SettleReleasesManualExpiryOnce(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "cu_manual.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	iso := func(t time.Time) string { return t.Format(time.RFC3339) }
	snap := `{"current_balance":100,"observed_stop_ids":[],"manual_batch_delta_cu":30,"manual_batch_ids":["b-manual"]}`
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, last_cu_official_snapshot, created_at, updated_at)
		VALUES ('acc', 'acc', 'acc@example.invalid', 'pro', 'compute', 'active', 130, 130, ?, ?, ?)`, snap, iso(now), iso(now)); err != nil {
		t.Fatal(err)
	}
	for _, b := range [][]any{{"b-official", 100.0, iso(now.AddDate(0, 0, 60))}, {"b-manual", 30.0, iso(now.Add(time.Hour))}} {
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES (?, 'acc', ?, ?, ?, ?, '', 1)`, b[0], b[1], b[1], iso(now), b[2]); err != nil {
			t.Fatal(err)
		}
	}
	later := now.Add(2 * time.Hour)
	// 停机估算先扣 5（先扣最早到期的手工批次），随后手工批次以剩余 25 到期。
	if _, _, _, err := Settle(ctx, store.SQL, "acc", 0, now); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := Settle(ctx, store.SQL, "acc", 5, now); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, _, _, err := Settle(ctx, store.SQL, "acc", 0, later); err != nil {
			t.Fatal(err)
		}
	}
	var raw string
	if err := store.SQL.QueryRowContext(ctx, `SELECT last_cu_official_snapshot FROM accounts WHERE id='acc'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	ids, _ := got["manual_batch_ids"].([]any)
	amounts, _ := got["manual_batch_amounts"].(map[string]any)
	// The remaining 5 was already estimated as consumed, but has not
	// been confirmed by the official balance. Keep its lineage until
	// the next reconciliation; repeated expiry passes must not release it.
	if got["manual_batch_delta_cu"] != 5.0 || len(ids) != 1 || ids[0] != "b-manual" ||
		amounts["b-manual"] != 5.0 || got["current_balance"] != 100.0 {
		t.Fatalf("手工批次到期额未正确抵减：%s", raw)
	}
}
