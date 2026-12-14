package ledger

import (
	"testing"
	"time"
)

func TestLegacyOffsetsCannotExceedOriginalGPUUsage(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()
	env.svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC) })
	for _, row := range []struct {
		id, account, gpu, stamp, note string
		amount                        float64
	}{
		{"g4", "a", "G4", "12:00:00", "节点停机估算补记", 8},
		{"l4", "a", "L4", "12:01:00", "节点停机估算补记", 2},
		{"old-credit", "a", "", "12:02:00", "停机估算冲回", -2.0001},
		{"old-credit-2", "a", "", "12:03:00", "停机估算冲回", -3},
		{"other", "b", "L4", "12:00:00", "节点停机估算补记", 1},
	} {
		_, err := env.store.SQL.ExecContext(ctx, "INSERT INTO ledger_records(id,account_id,gpu_type,created_at,note,cu_consumed,mode) VALUES(?,?,?,?,?,?,'live')",
			row.id, row.account, row.gpu, "2026-12-14T"+row.stamp+"Z", row.note, row.amount)
		if err != nil {
			t.Fatal(err)
		}
	}
	s, err := env.svc.GetSummary(ctx, "live", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.ByGPU) != 2 || s.ByGPU[0].GPUType != "G4" || s.ByGPU[0].ConsumedCU != 4.9999 || s.ByGPU[1].GPUType != "L4" || s.ByGPU[1].ConsumedCU != 1 || s.WindowConsumedCU != 5.9999 {
		t.Fatalf("旧合并冲回只可逐项抵扣同账号估算，明细 %+v，净耗 %.4f", s.ByGPU, s.WindowConsumedCU)
	}
}

// 今日冲回前一日的估算，即使本日该卡型没有新的消费，分项也应保留已知卡型的退款。
func TestGPUOffsetsAcrossUTCWindow(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()
	env.svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) })
	for _, item := range []struct {
		id, gpu, stamp, note string
		amount               float64
	}{
		{"prior", "G4", "2026-12-13T23:58:00Z", "节点停机估算补记", 8},
		{"refund", "G4", "2026-12-14T00:01:00Z", "停机估算冲回（原流水 prior）", -8},
		{"usage", "L4", "2026-12-14T00:03:00Z", "官方实际消耗", 10},
	} {
		if _, err := env.store.SQL.ExecContext(ctx, "INSERT INTO ledger_records(id,account_id,gpu_type,created_at,note,cu_consumed,mode) VALUES(?,'a',?,?,?,?,'live')", item.id, item.gpu, item.stamp, item.note, item.amount); err != nil {
			t.Fatal(err)
		}
	}
	for days, want := range map[int]float64{1: 2, 2: 10} {
		sum, err := env.svc.GetSummary(ctx, "live", days)
		if err != nil {
			t.Fatal(err)
		}
		rows := map[string]float64{}
		var net float64
		for _, row := range sum.ByGPU {
			rows[row.GPUType] = row.ConsumedCU
			net += row.ConsumedCU
		}
		if sum.WindowConsumedCU != want || net != want || days == 1 && rows["G4"] != -8 || days == 2 && len(rows) != 1 {
			t.Errorf("%d 日窗口净耗 %.4f，按卡型合计 %.4f，分项 %v", days, sum.WindowConsumedCU, net, rows)
		}
	}
}
