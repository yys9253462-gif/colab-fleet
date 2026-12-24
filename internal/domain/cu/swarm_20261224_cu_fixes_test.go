package cu

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestSwarm20261224ReleaseManualExpirySyncsMemoryAndLegacySnapshot 验证：
//  1. ReleaseManualExpiry 缩减库内手工批 granted_cu 时必须同步更新内存 Batch.GrantedCU，
//     避免后续 ShrinkGrantedIDs + SaveChanges 用旧内存值覆盖数据库，导致删批时累计授信双减。
//  2. 旧版快照缺少 manual_batch_amounts 时，部分消费后到期的手工批不得被提前移出 manual_batch_ids，
//     须按库内剩余 granted_cu 回填追踪额，保证后续对账或清理能准确撤回残余未印证授信。
func TestSwarm20261224ReleaseManualExpirySyncsMemoryAndLegacySnapshot(t *testing.T) {
	t.Run("ReleaseManualExpiry同步内存GrantedCU防止SaveChanges回写旧值", func(t *testing.T) {
		ctx := t.Context()
		store, err := db.Open(ctx, filepath.Join(t.TempDir(), "cu_mem_sync.db"), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })

		now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		later := now.Add(2 * time.Hour)
		iso := func(tm time.Time) string { return tm.Format(time.RFC3339) }

		snap := `{"current_balance":100,"observed_stop_ids":[],"manual_batch_delta_cu":30,"manual_batch_ids":["b-man"],"manual_batch_amounts":{"b-man":30}}`
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, last_cu_official_snapshot, created_at, updated_at)
			VALUES ('acc-mem', '内存同步号', 'mem@example.invalid', 'pro', 'compute', 'active', 120, 130, ?, ?, ?)`,
			snap, iso(now), iso(now),
		); err != nil {
			t.Fatal(err)
		}
		// 官方批 100/100，手工批 30 已消费 10 剩余 20 且将于 now+1h 到期。
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
				('b-off', 'acc-mem', 100, 100, ?, ?, '谷歌官方首次同步余额', 0),
				('b-man', 'acc-mem', 30, 20, ?, ?, '短效手工批', 1)`,
			iso(now), iso(now.AddDate(0, 0, 90)),
			iso(now), iso(now.Add(time.Hour)),
		); err != nil {
			t.Fatal(err)
		}

		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()

		bs, err := Load(ctx, tx, "acc-mem", later)
		if err != nil {
			t.Fatal(err)
		}
		if err := bs.ReleaseManualExpiry(ctx, tx); err != nil {
			t.Fatal(err)
		}

		// 关键断言 1：ReleaseManualExpiry 后内存 b-man.GrantedCU 必须与数据库同步为 10（而非滞留旧值 30）。
		var memGranted float64
		for _, b := range bs {
			if b.ID == "b-man" {
				memGranted = b.GrantedCU
			}
		}
		if memGranted != 10 {
			t.Fatalf("ReleaseManualExpiry 未同步内存 GrantedCU：memory=%.4f want=10.0000", memGranted)
		}

		// 关键断言 2：随后对账撤回剩余 10 CU 并 SaveChanges，数据库 granted_cu 必须归零而非被旧内存覆盖成 20。
		shrunk := bs.ShrinkGrantedIDs(10, map[string]bool{"b-man": true})
		if shrunk != 10 {
			t.Fatalf("ShrinkGrantedIDs 预期缩减 10，实际 %.4f", shrunk)
		}
		if err := bs.SaveChanges(ctx, tx); err != nil {
			t.Fatal(err)
		}
		var dbGranted, dbRem float64
		if err := tx.QueryRowContext(ctx, `SELECT granted_cu, remaining_cu FROM cu_batches WHERE id='b-man'`).Scan(&dbGranted, &dbRem); err != nil {
			t.Fatal(err)
		}
		if dbGranted != 0 || dbRem != 0 {
			t.Fatalf("SaveChanges 后数据库 granted_cu 异常：dbGranted=%.4f dbRem=%.4f (want 0 / 0)", dbGranted, dbRem)
		}
	})

	t.Run("旧版快照缺少manual_batch_amounts时部分消费到期保留追踪残额", func(t *testing.T) {
		ctx := t.Context()
		store, err := db.Open(ctx, filepath.Join(t.TempDir(), "cu_legacy_snap.db"), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })

		now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		later := now.Add(2 * time.Hour)
		iso := func(tm time.Time) string { return tm.Format(time.RFC3339) }

		// 旧版快照：仅含 manual_batch_delta_cu 与 manual_batch_ids，缺失 manual_batch_amounts。
		legacySnap := `{"current_balance":100,"observed_stop_ids":[],"manual_batch_delta_cu":30,"manual_batch_ids":["b-man"]}`
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, last_cu_official_snapshot, created_at, updated_at)
			VALUES ('acc-leg', '旧快照号', 'leg@example.invalid', 'pro', 'compute', 'active', 120, 130, ?, ?, ?)`,
			legacySnap, iso(now), iso(now),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
				('b-off', 'acc-leg', 100, 100, ?, ?, '谷歌官方首次同步余额', 0),
				('b-man', 'acc-leg', 30, 20, ?, ?, '短效手工批', 1)`,
			iso(now), iso(now.AddDate(0, 0, 90)),
			iso(now), iso(now.Add(time.Hour)),
		); err != nil {
			t.Fatal(err)
		}

		// 重复 Settle 两次验证幂等且不提前丢失剩余 10 CU 追踪。
		for range 2 {
			if _, _, _, err := Settle(ctx, store.SQL, "acc-leg", 0, later); err != nil {
				t.Fatal(err)
			}
		}

		var raw string
		var totalGranted, batchGranted float64
		if err := store.SQL.QueryRowContext(ctx, `SELECT last_cu_official_snapshot, cu_total_granted FROM accounts WHERE id='acc-leg'`).Scan(&raw, &totalGranted); err != nil {
			t.Fatal(err)
		}
		if err := store.SQL.QueryRowContext(ctx, `SELECT granted_cu FROM cu_batches WHERE id='b-man'`).Scan(&batchGranted); err != nil {
			t.Fatal(err)
		}
		var snap struct {
			Delta   float64            `json:"manual_batch_delta_cu"`
			IDs     []string           `json:"manual_batch_ids"`
			Amounts map[string]float64 `json:"manual_batch_amounts"`
		}
		if err := json.Unmarshal([]byte(raw), &snap); err != nil {
			t.Fatal(err)
		}
		if snap.Delta != 10 || len(snap.IDs) != 1 || snap.IDs[0] != "b-man" || snap.Amounts["b-man"] != 10 {
			t.Fatalf("旧版快照部分消费到期后应保留残余 10 CU 追踪：raw=%s", raw)
		}
		if totalGranted != 110 || batchGranted != 10 {
			t.Fatalf("到期释放后授信异常：totalGranted=%.4f batchGranted=%.4f (want 110 / 10)", totalGranted, batchGranted)
		}
	})
}
