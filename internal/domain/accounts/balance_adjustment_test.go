package accounts

import (
	"context"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
)

func TestBalanceAdjustmentKeepsOriginalAmountAndSettlesOnlyLaterUsage(t *testing.T) {
	ctx := context.Background()
	_, store, vault, _ := newTestEnv(t, core.ModeLive)
	start := time.Date(2026, 12, 9, 11, 16, 56, 0, time.UTC)
	startISO := start.Format(time.RFC3339)
	sql := store.SQL
	if _, err := sql.Exec(`INSERT INTO accounts (id,alias,email,created_at,updated_at) VALUES ('acc','A','a@example.invalid',?,?)`, startISO, startISO); err != nil {
		t.Fatal(err)
	}
	if _, err := sql.Exec(`INSERT INTO pool_nodes (id,name,account_id,source_type,gpu_type,cu_per_hour,status,mode,created_at,updated_at,last_heartbeat_at) VALUES ('node','G4','acc','colab','G4',12.35,'running','live',?,?,?)`, startISO, startISO, startISO); err != nil {
		t.Fatal(err)
	}
	reconcile := func(minutes int, balance, wantUsage float64) {
		t.Helper()
		tx, err := sql.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		usage, err := reconcileLiveCUBalanceTx(ctx, tx, "acc", balance, 12.35, true, start.Add(time.Duration(minutes)*time.Minute))
		if err != nil || usage != wantUsage {
			t.Fatalf("minute %d usage=%v want=%v err=%v", minutes, usage, wantUsage, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	reconcile(0, 1507.5483, 0)
	// The first interval of an upgraded account can use its last numeric audit.
	if _, err := sql.Exec(`UPDATE accounts SET last_cu_observed_at=NULL WHERE id='acc'`); err != nil {
		t.Fatal(err)
	}
	if _, err := sql.Exec(`INSERT INTO audit_logs (id,actor,action,resource,status,detail,metadata_json,created_at) VALUES ('old','test','account.sync_live','acc','ok','','{"current_balance":1507.5483,"consumption_rate_hourly":12.35}',?)`, startISO); err != nil {
		t.Fatal(err)
	}
	reconcile(15, 1504.4571, 3.0912)
	reconcile(30, 0, 0)
	reconcile(31, 0, 0)

	svc := ledger.NewService(store, vault, core.Settings{Mode: core.ModeLive})
	svc.SetNowFunc(func() time.Time { return start.Add(time.Hour) })
	summary, err := svc.GetSummary(ctx, "live", 1)
	if err != nil || summary.TotalConsumedCU != 3.0912 || summary.TodayConsumedCU != 3.0912 || summary.DailyCurve[0].RecordsCount != 1 || len(summary.ByGPU) != 1 || len(summary.ByAccount) != 1 || summary.TotalCUBalance != 0 {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}
	rows, total, err := svc.ListRecords(ctx, "live", "acc", "", 1, 50, 0)
	if err != nil || total != 2 || len(rows) != 2 || rows[0].BalanceAdjustmentCU != -1504.4571 || rows[0].CUConsumed != 0 || rows[0].NodeID != nil || rows[0].GPUType != "" || rows[0].DurationMinutes != 0 {
		t.Fatalf("records=%+v total=%v err=%v", rows, total, err)
	}
	reconcile(32, 20, 0)
	reconcile(35, 19.5, 0.5)
	tx, err := sql.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	plan, err := pool.ComputeStopSettlement(ctx, tx, "acc", "node", "live", 12.35, startISO, start.Add(42*time.Minute))
	// S68 停机尾差按「上次官方扣费(35m)至今(42m)=7m」窗口估算：7/60 * 12.35 = 1.4408 CU（不倒扣 30m~35m 的已过账期豁免差额）。
	if err != nil || plan.SettledCU != 1.4408 || plan.AlreadySyncedCU != 0.5 {
		t.Fatalf("settlement=%+v err=%v", plan, err)
	}
}

func TestBalanceDeltaRequiresEvidenceForItsNode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		count  int
		status string
		drop   float64
	}{
		{"new_node_cannot_explain_previous_days", 1, "running", 200},
		{"two_recently_stopped_nodes_have_no_unique_owner", 2, "stopped", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			_, store, _, _ := newTestEnv(t, core.ModeLive)
			now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
			tx, err := store.SQL.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec(`INSERT INTO accounts (id,alias,email,created_at,updated_at) VALUES ('a','A','a@example.invalid',?,?)`, formatISOUTC(now.AddDate(0, 0, -2)), formatISOUTC(now)); err != nil {
				t.Fatal(err)
			}
			if _, err := reconcileLiveCUBalanceTx(ctx, tx, "a", 250, 12.35, true, now.AddDate(0, 0, -2)); err != nil {
				t.Fatal(err)
			}
			recent := formatISOUTC(now.Add(-time.Minute))
			for _, nodeID := range []string{"node-a", "node-b"}[:tc.count] {
				_, err = tx.Exec(`INSERT INTO pool_nodes (id,name,account_id,source_type,gpu_type,cu_per_hour,status,mode,created_at,updated_at,last_heartbeat_at) VALUES (?,?, 'a','colab','G4',12.35,?,'live',?,?,?)`, nodeID, "G4", tc.status, recent, recent, recent)
				if err != nil {
					t.Fatal(err)
				}
			}
			usage, err := reconcileLiveCUBalanceTx(ctx, tx, "a", 250-tc.drop, 12.35, true, now)
			if err != nil || usage != 0 {
				t.Fatalf("usage=%v err=%v", usage, err)
			}
			var adjustments int
			if err := tx.QueryRow(`SELECT count(*) FROM ledger_records WHERE balance_adjustment_cu=? AND node_id IS NULL AND duration_minutes=0 AND cu_consumed=0`, -tc.drop).Scan(&adjustments); err != nil || adjustments != 1 {
				t.Fatalf("adjustments=%d err=%v", adjustments, err)
			}
		})
	}
}
