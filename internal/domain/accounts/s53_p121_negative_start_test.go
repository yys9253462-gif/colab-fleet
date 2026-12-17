package accounts

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// P1-21：手工入批让本地余额高于官方余额后，停机估算超出原官方余额的部分也要能在下次同步冲回。
func TestS53P121SettlementBeyondOfficialBalanceIsOffset(t *testing.T) {
	for _, tc := range []struct {
		name          string
		deleteBatches bool
		official      float64
		wantNet       float64
	}{
		{"保留批次_官方未出账", false, 2, 0},
		{"保留批次_官方扣完", false, 0, 2},
		{"删空批次_官方未出账", true, 2, 0},
		{"删空批次_官方扣完", true, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			start := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
			now := start
			svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
			db := store.SQL
			iso := func(m int) string { return formatISOUTC(start.Add(time.Duration(m) * time.Minute)) }
			mustExec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			mustExec(`INSERT INTO accounts (id,alias,email,created_at,updated_at) VALUES ('acc','A','p121@example.invalid',?,?)`, iso(0), iso(0))
			mustExec(`INSERT INTO pool_nodes (id,name,account_id,source_type,gpu_type,cu_per_hour,status,mode,created_at,updated_at,last_heartbeat_at) VALUES ('other','L4','acc','colab','L4',5,'running','live',?,?,?)`, iso(0), iso(0), iso(0))
			reconcile := func(minute int, balance float64) {
				t.Helper()
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if _, err := reconcileLiveCUBalanceTx(ctx, tx, "acc", balance, 5, true, start.Add(time.Duration(minute)*time.Minute)); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			reconcile(0, 2)
			now = start.Add(time.Minute)
			if _, err := svc.AddBatch(ctx, "acc", AddBatchInput{GrantedCU: 10, Note: "手工补"}, "test"); err != nil {
				t.Fatal(err)
			}
			// 停机估算 5 CU，按扩充后的本地批次全额实扣。
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := deductCUFIFOExec(ctx, tx, "acc", 5, start.Add(10*time.Minute)); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			mustExec(`INSERT INTO ledger_records (id,account_id,account_alias,node_id,gpu_type,duration_minutes,cu_consumed,balance_adjustment_cu,mode,note,created_at)
				VALUES ('led-settle','acc','A','node','L4',60,5,0,'live','节点停机估算补记：测试（手动）',?)`, iso(10))
			if tc.deleteBatches {
				rows, err := db.Query(`SELECT id FROM cu_batches WHERE account_id='acc'`)
				if err != nil {
					t.Fatal(err)
				}
				var ids []string
				for rows.Next() {
					var id string
					_ = rows.Scan(&id)
					ids = append(ids, id)
				}
				rows.Close()
				now = start.Add(15 * time.Minute)
				for _, id := range ids {
					if _, err := svc.DeleteBatch(ctx, "acc", id, "test"); err != nil {
						t.Fatal(err)
					}
				}
			}
			reconcile(20, tc.official)
			var net, balance float64
			if err := db.QueryRow(`SELECT COALESCE(SUM(cu_consumed),0), (SELECT cu_balance FROM accounts WHERE id='acc') FROM ledger_records WHERE account_id='acc'`).Scan(&net, &balance); err != nil {
				t.Fatal(err)
			}
			if math.Abs(net-tc.wantNet) > 0.001 || balance != tc.official {
				t.Fatalf("账本净消耗 %.4f，应为官方真实消费 %.4f；本地余额 %.4f", net, tc.wantNet, balance)
			}
		})
	}
}
