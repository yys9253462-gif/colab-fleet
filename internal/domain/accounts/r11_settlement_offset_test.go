// 本文件验证：停机结算先按估算扣费、谷歌尚未出账时余额同步回补，要冲回估算流水；谷歌随后出账再按实扣记账，合计不重复。
package accounts

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestR11SettlementEstimateOffsetWhenGoogleNotBilledYet(t *testing.T) {
	ctx := context.Background()
	_, store, _, _ := newTestEnv(t, core.ModeLive)
	start := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	iso := func(m int) string { return formatISOUTC(start.Add(time.Duration(m) * time.Minute)) }
	db := store.SQL
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`INSERT INTO accounts (id,alias,email,created_at,updated_at) VALUES ('acc','A','a@example.invalid',?,?)`, iso(0), iso(0))
	mustExec(`INSERT INTO pool_nodes (id,name,account_id,source_type,gpu_type,cu_per_hour,status,mode,created_at,updated_at,last_heartbeat_at) VALUES ('other','L4','acc','colab','L4',12,'running','live',?,?,?)`, iso(0), iso(0), iso(0))
	reconcile := func(minute int, balance float64) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := reconcileLiveCUBalanceTx(ctx, tx, "acc", balance, 12, true, start.Add(time.Duration(minute)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	reconcile(0, 100) // 首次同步建立批次与观测基线
	// 停机结算：估算 5 CU，扣批次并记账。
	mustExec(`UPDATE cu_batches SET remaining_cu = remaining_cu - 5 WHERE account_id = 'acc'`)
	mustExec(`UPDATE accounts SET cu_balance = 95 WHERE id = 'acc'`)
	mustExec(`INSERT INTO ledger_records (id,account_id,account_alias,node_id,gpu_type,duration_minutes,cu_consumed,balance_adjustment_cu,mode,note,created_at)
		VALUES ('led-settle','acc','A','node','L4',150,5,0,'live','节点停机估算补记：测试（手动）',?)`, iso(10))
	reconcile(20, 100) // 谷歌尚未出账：余额仍是 100
	reconcile(40, 96)  // 谷歌出账 4 CU（实际消耗）

	var net float64
	if err := db.QueryRow(`SELECT COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE account_id='acc'`).Scan(&net); err != nil {
		t.Fatal(err)
	}
	if math.Abs(net-4) > 0.01 {
		t.Fatalf("账单净消耗应等于谷歌实扣 4 CU，实际 %.4f（估算 5 + 实扣 4 被重复计入）", net)
	}
}
