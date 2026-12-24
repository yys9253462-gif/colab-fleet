package accounts

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestDotCUPublicRuntimeAttributionRequiresLocalIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		rate       float64
		wantNode   string
	}{
		{"pending-delayed", "pending", 0, ""},
		{"pending-recent-stop", "pending", 4, ""},
		{"bound-but-not-registered", "bound", 0, ""},
		{"bound-id-is-endpoint-not-registered", "boundSame", 4, ""},
		{"registered-alias-does-not-block", "registered", 4, "node-new"},
		{"retired-does-not-block", "retired", 0, "node-old"},
		{"other-account-does-not-block", "other", 4, "node-old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
			svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
			create := func(email string) string {
				t.Helper()
				a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: email, Email: email, Role: "compute", CUBalance: 100}, "test")
				if err != nil {
					t.Fatal(err)
				}
				return a.ID
			}
			id := create("dot-public@example.invalid")
			dotSyncCU(t, store, id, now, 100)
			now = now.Add(time.Hour)
			stopAt := formatISOUTC(now.Add(-30 * time.Minute))
			startAt := formatISOUTC(now.Add(-2 * time.Hour))
			if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
				id,name,source_type,account_id,gpu_type,cu_per_hour,status,colab_endpoint,
				mode,verified_stopped,last_heartbeat_at,created_at,updated_at,stopped_at
				) VALUES ('node-old','old','colab',?,'L4',4,'stopped','ep-old','live',1,?,?,?,?)`,
				id, stopAt, startAt, stopAt, stopAt); err != nil {
				t.Fatal(err)
			}
			link := func(account, ep string, pending, released int) {
				t.Helper()
				if _, err := store.SQL.ExecContext(ctx, `INSERT INTO colab_public_runtime_links
					(account_id,endpoint,runtime_id,owner_hash,pending_create,released,updated_at)
					VALUES (?,?,'nexus-fixture-runtime','fixture-owner',?,?,?)`,
					account, ep, pending, released, formatISOUTC(now)); err != nil {
					t.Fatal(err)
				}
			}
			addNewNode := func() {
				t.Helper()
				if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
					id,name,source_type,account_id,gpu_type,cu_per_hour,status,colab_endpoint,
					mode,verified_stopped,last_heartbeat_at,created_at,updated_at
					) VALUES ('node-new','new','colab',?,'L4',4,'running','ep-new','live',0,?,?,?)`,
					id, formatISOUTC(now), startAt, formatISOUTC(now)); err != nil {
					t.Fatal(err)
				}
			}
			roster := map[string]bool{}
			switch tc.kind {
			case "pending":
				link(id, "nexus-fixture-runtime", 1, 0)
			case "bound", "registered":
				link(id, "nexus-fixture-runtime", 0, 0)
				link(id, "ep-new", 0, 0)
				if tc.kind == "registered" {
					addNewNode()
					roster["ep-new"] = true
				}
			case "boundSame":
				link(id, "nexus-fixture-runtime", 0, 0)
			case "retired":
				link(id, "nexus-fixture-runtime", 0, 1)
				link(id, "ep-new", 0, 1)
			case "other":
				link(create("dot-public-other@example.invalid"), "nexus-fixture-runtime", 1, 0)
			}
			observe := func(balance float64, rate float64) float64 {
				t.Helper()
				tx, err := store.SQL.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				logged, err := reconcileSampledCUBalanceTx(ctx, tx, id, balance, rate, true, now, now, roster)
				if err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				return logged
			}
			logged := observe(99, tc.rate)
			dotAssertCU(t, store, id, 99, 100)
			var raw string
			if err := store.Reader().QueryRow("SELECT last_cu_official_snapshot FROM accounts WHERE id=?", id).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var snap officialBalanceSnapshot
			if err := json.Unmarshal([]byte(raw), &snap); err != nil || snap.Amount == nil || *snap.Amount != 99 {
				t.Fatalf("official snapshot=%s err=%v", raw, err)
			}
			assertRows := func(wantCount int, wantConsumed, wantAdjustment float64) {
				t.Helper()
				var count int
				var consumed, adjustment float64
				if err := store.Reader().QueryRow(`SELECT COUNT(*), COALESCE(SUM(cu_consumed),0),
					COALESCE(SUM(balance_adjustment_cu),0) FROM ledger_records WHERE account_id=?`, id).Scan(&count, &consumed, &adjustment); err != nil {
					t.Fatal(err)
				}
				if count != wantCount || consumed != wantConsumed || adjustment != wantAdjustment {
					t.Fatalf("ledger rows=%d consumed=%v adjustment=%v; expected %d/%v/%v", count, consumed, adjustment, wantCount, wantConsumed, wantAdjustment)
				}
			}
			var node sql.NullString
			if err := store.Reader().QueryRow("SELECT node_id FROM ledger_records WHERE account_id=?", id).Scan(&node); err != nil {
				t.Fatal(err)
			}
			if tc.wantNode == "" {
				if logged != 0 || node.Valid {
					t.Fatalf("unresolved public runtime attributed: logged=%v node=%+v", logged, node)
				}
				assertRows(1, 0, -1)
				now = now.Add(time.Minute)
				observe(99, tc.rate)
				assertRows(1, 0, -1)
				// A later independent observation, after durable resolution and local registration,
				// may be attributed normally; the earlier adjustment is never reassigned.
				if _, err := store.SQL.Exec("UPDATE colab_public_runtime_links SET pending_create=0,released=1 WHERE account_id=?", id); err != nil {
					t.Fatal(err)
				}
				addNewNode()
				roster["ep-new"] = true
				now = now.Add(time.Hour)
				if got := observe(98, 4); got != 1 {
					t.Fatalf("resolved later debit=%v", got)
				}
				dotAssertCU(t, store, id, 98, 100)
				assertRows(2, 1, -1)
			} else {
				if logged != 1 || !node.Valid || node.String != tc.wantNode {
					t.Fatalf("confirmed association lost: logged=%v node=%+v want=%s", logged, node, tc.wantNode)
				}
				assertRows(1, 1, 0)
			}
		})
	}
}
