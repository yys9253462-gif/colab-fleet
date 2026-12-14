package accounts

import (
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
)

func TestBillingReviewClearBeforePosting(t *testing.T) {
	for _, tc := range []struct {
		label string
		prune bool
		topup float64
	}{
		{"保留批次", false, 0},
		{"清理耗尽批次", true, 0},
		{"清批后同时充值", true, 1.2345},
	} {
		t.Run(tc.label, func(t *testing.T) {
			f := newSecondSettlementFixture(t)
			f.observe(0, 2)
			if _, err := f.SQL.Exec("UPDATE accounts SET cu_total_granted=100 WHERE id='acc'"); err != nil {
				t.Fatal(err)
			}
			f.settle(10*time.Minute, "stop-1", 2)
			if tc.prune {
				svc := NewService(f.Store, nil, nil, core.Settings{Mode: core.ModeLive}, WithClock(func() time.Time { return f.base.Add(11 * time.Minute) }))
				n, err := svc.DeleteExpiredBatches(t.Context(), "acc", "fixture")
				if err != nil || n != 1 {
					t.Fatalf("清批失败 %d %v", n, err)
				}
			}
			checkGrant := func() {
				t.Helper()
				var grant float64
				if err := f.Reader().QueryRow("SELECT cu_total_granted FROM accounts WHERE id='acc'").Scan(&grant); err != nil {
					t.Fatal(err)
				}
				if round4(grant) != round4(100+tc.topup) {
					t.Errorf("累计授信 %.4f，应为 %.4f", grant, 100+tc.topup)
				}
			}
			f.observe(12*time.Minute, 2+tc.topup)
			f.observe(13*time.Minute, 2+tc.topup)
			checkGrant()
			f.check(2+tc.topup, 0, 2, 1)
			f.observe(22*time.Minute, tc.topup)
			checkGrant()
			f.check(tc.topup, 2, 2, 1)
		})
	}
}

func TestBillingReviewMultiGPUOffset(t *testing.T) {
	for _, tc := range []struct {
		label, gpu string
		billed     float64
	}{
		{"同卡型", "L4", 0},
		{"不同卡型", "G4", 0},
		{"部分出账保留四位精度", "G4", 7.9999},
	} {
		t.Run(tc.label, func(t *testing.T) {
			f := newSecondSettlementFixture(t)
			f.observe(0, 100)
			f.settle(10*time.Minute, "first", 8)
			f.settle(11*time.Minute, "second", 2)
			if _, err := f.SQL.Exec("UPDATE ledger_records SET gpu_type=?, node_id='other-ended' WHERE id='first'", tc.gpu); err != nil {
				t.Fatal(err)
			}
			f.observe(12*time.Minute, 100-tc.billed)
			f.observe(13*time.Minute, 100-tc.billed)
			svc := ledger.NewService(f.Store, nil, core.Settings{Mode: core.ModeLive})
			svc.SetNowFunc(func() time.Time { return f.base.Add(14 * time.Minute) })
			summary, err := svc.GetSummary(t.Context(), "live", 1)
			if err != nil {
				t.Fatal(err)
			}
			var detailSum float64
			for _, entry := range summary.ByGPU {
				detailSum += entry.ConsumedCU
			}
			if summary.WindowConsumedCU != tc.billed || summary.TotalConsumedCU != tc.billed || round4(detailSum) != tc.billed {
				t.Errorf("期望 %.4f CU，账本净耗 %.4f，窗口净耗 %.4f，卡型明细 %+v", tc.billed, summary.TotalConsumedCU, summary.WindowConsumedCU, summary.ByGPU)
			}
			f.check(100-tc.billed, tc.billed, 10-tc.billed, 2)
			for _, e := range []struct {
				node, gpu string
				amount    float64
			}{{"other-ended", tc.gpu, round4(8 - tc.billed)}, {"ended", "L4", 2}} {
				var amount float64
				err := f.Reader().QueryRow("SELECT COALESCE(SUM(-cu_consumed),0) FROM ledger_records WHERE node_id=? AND gpu_type=? AND note LIKE '停机估算冲回%'", e.node, e.gpu).Scan(&amount)
				if err != nil || round4(amount) != e.amount {
					t.Errorf("节点 %s %s 冲回 %.4f，期望 %.4f，错误 %v", e.node, e.gpu, amount, e.amount, err)
				}
			}
		})
	}
}
