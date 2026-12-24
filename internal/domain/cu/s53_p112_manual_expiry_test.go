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
	var totalGranted, batchGranted float64
	if err := store.SQL.QueryRowContext(ctx, `SELECT last_cu_official_snapshot, cu_total_granted FROM accounts WHERE id='acc'`).Scan(&raw, &totalGranted); err != nil {
		t.Fatal(err)
	}
	if err := store.SQL.QueryRowContext(ctx, `SELECT granted_cu FROM cu_batches WHERE id='b-manual'`).Scan(&batchGranted); err != nil {
		t.Fatal(err)
	}
	var got struct {
		CurrentBalance float64            `json:"current_balance"`
		Delta          float64            `json:"manual_batch_delta_cu"`
		IDs            []string           `json:"manual_batch_ids"`
		Amounts        map[string]float64 `json:"manual_batch_amounts"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	// 部分消费 5 后剩余 25 到期：净变动仅抵减一次至 5.0，且旧版缺失 manual_batch_amounts 快照
	// 须按库内剩余 granted_cu(5.0) 保留 b-manual 追踪，供下次官方对账撤回残余未印证授信；重复到期结算不得再扣减。
	if got.Delta != 5.0 || got.CurrentBalance != 100.0 || len(got.IDs) != 1 || got.IDs[0] != "b-manual" || got.Amounts["b-manual"] != 5.0 {
		t.Fatalf("手工批次部分消费后到期额未正确抵减或丢失残额追踪：%s", raw)
	}
	if totalGranted != 105.0 || batchGranted != 5.0 {
		t.Fatalf("到期释放后累计授信/批次授信不一致：totalGranted=%.4f batchGranted=%.4f (want 105 / 5)", totalGranted, batchGranted)
	}

	// 对照场景：未消费全额 30 到期时，manual_batch_delta_cu、manual_batch_ids、manual_batch_amounts 须全部清空。
	t.Run("全额未消费到期清空追踪名单与净变动", func(t *testing.T) {
		snapFull := `{"current_balance":100,"observed_stop_ids":[],"manual_batch_delta_cu":30,"manual_batch_ids":["b-man-full"]}`
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, last_cu_official_snapshot, created_at, updated_at)
			VALUES ('acc-full', 'acc-full', 'acc-full@example.invalid', 'pro', 'compute', 'active', 130, 130, ?, ?, ?)`, snapFull, iso(now), iso(now)); err != nil {
			t.Fatal(err)
		}
		for _, b := range [][]any{{"b-off-full", 100.0, iso(now.AddDate(0, 0, 60))}, {"b-man-full", 30.0, iso(now.Add(time.Hour))}} {
			if _, err := store.SQL.ExecContext(ctx, `INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES (?, 'acc-full', ?, ?, ?, ?, '', 1)`, b[0], b[1], b[1], iso(now), b[2]); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			if _, _, _, err := Settle(ctx, store.SQL, "acc-full", 0, later); err != nil {
				t.Fatal(err)
			}
		}
		var fullRaw string
		var fullTotal, fullBatch float64
		if err := store.SQL.QueryRowContext(ctx, `SELECT last_cu_official_snapshot, cu_total_granted FROM accounts WHERE id='acc-full'`).Scan(&fullRaw, &fullTotal); err != nil {
			t.Fatal(err)
		}
		if err := store.SQL.QueryRowContext(ctx, `SELECT granted_cu FROM cu_batches WHERE id='b-man-full'`).Scan(&fullBatch); err != nil {
			t.Fatal(err)
		}
		var fullGot map[string]any
		if err := json.Unmarshal([]byte(fullRaw), &fullGot); err != nil {
			t.Fatal(err)
		}
		if fullGot["manual_batch_delta_cu"] != nil || fullGot["manual_batch_ids"] != nil || fullGot["manual_batch_amounts"] != nil || fullGot["current_balance"] != 100.0 {
			t.Fatalf("全额到期后手工追踪字段未清空：%s", fullRaw)
		}
		if fullTotal != 100.0 || fullBatch != 0.0 {
			t.Fatalf("全额到期后授信未归回 100/0：total=%.4f batch=%.4f", fullTotal, fullBatch)
		}
	})
}
