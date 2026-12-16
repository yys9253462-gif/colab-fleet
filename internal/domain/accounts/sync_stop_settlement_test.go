package accounts

import (
	"context"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
)

type syncStopOperator struct{ pool.ColabRuntimeOperator }

func (syncStopOperator) ReleaseRuntime(_ context.Context, req pool.ReleaseRuntimeRequest) (bool, error) {
	return req.EnforceDoubleCheck, nil
}

func TestSyncRegistrationDebitCountsAtStop(t *testing.T) {
	for _, tc := range []struct {
		name    string
		resume  bool
		minutes int
		tail    float64
	}{
		{"首次登记", false, 10, 0},
		{"重新纳管", true, 15, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, p, id := newTimedPlanAccount(t)
			ps := pool.NewService(s.store, s.vault, nil, s.lock, core.ModeLive, syncStopOperator{})
			ps.SetNowFunc(s.now)
			p.balance, p.stopped = 100, !tc.resume
			first, err := s.SyncAccount(ctx, id, "test")
			if err != nil {
				t.Fatal(err)
			}
			if tc.resume {
				if len(first.SyncedNodes) != 1 {
					t.Fatal("缺少待停机节点")
				}
				check := false
				stopped, err := ps.StopNode(ctx, first.SyncedNodes[0].ID, pool.StopNodeRequest{EnforceDoubleCheck: &check}, "test")
				if err != nil || stopped.VerifiedStopped {
					t.Fatalf("未进入待复核状态，err=%v", err)
				}
				p.balance -= stopped.SettledCU
			}

			// 余额实扣 2 CU，清单迟到 7 秒。按 12 CU/小时，10 分钟已全额覆盖，15 分钟只补 1 CU。
			sample := p.now.Add(10 * time.Minute)
			p.now, p.balance, p.stopped = sample, p.balance-2, false
			got, err := s.SyncAccount(ctx, id, "test")
			if err != nil || len(got.SyncedNodes) != 1 || got.CCUInfo.LoggedCUConsumed != 2 {
				t.Fatalf("本轮应有一张在用卡并实扣 2 CU，err=%v", err)
			}
			node := got.SyncedNodes[0].ID
			if tc.resume && node != first.SyncedNodes[0].ID {
				t.Fatal("未复用待复核节点")
			}
			var debit string
			if err := s.store.Reader().QueryRow("SELECT created_at FROM ledger_records WHERE node_id=? AND cu_consumed=2", node).Scan(&debit); err != nil || debit != formatISOUTC(sample) {
				t.Fatalf("实扣时间未归属余额采样，at=%s err=%v", debit, err)
			}
			p.now = sample.Add(time.Duration(tc.minutes) * time.Minute)
			stop, err := ps.StopNode(ctx, node, pool.StopNodeRequest{}, "test")
			if err != nil {
				t.Fatal(err)
			}
			var balance float64
			if err := s.store.Reader().QueryRow("SELECT cu_balance FROM accounts WHERE id=?", id).Scan(&balance); err != nil {
				t.Fatal(err)
			}
			t.Logf("已同步 %.4f CU，停机补记 %.4f CU，结余 %.4f CU", stop.AlreadySyncedCU, stop.SettledCU, balance)
			if stop.AlreadySyncedCU != 2 || stop.SettledCU != tc.tail || stop.DedupSkipped != (tc.tail == 0) || balance != round4(p.balance-tc.tail) {
				t.Errorf("应抵扣 2 CU 并仅补记 %.4f CU", tc.tail)
			}
		})
	}
}
