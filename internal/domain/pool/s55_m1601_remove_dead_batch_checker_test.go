package pool

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type s55DeadBatchStubOperator struct {
	*a45InventoryOperator
	deadBatchCalls atomic.Int32
}

// ConfirmAccountActiveEndpoints 故意伪造已废弃的死接口签名，用于校验生产路径不再断言调用该死接口。
func (o *s55DeadBatchStubOperator) ConfirmAccountActiveEndpoints(_ context.Context, _ string) (map[string]bool, bool, error) {
	o.deadBatchCalls.Add(1)
	return map[string]bool{"ep-stay-m1601": true}, true, nil
}

// TestS55M1601DeadBatchCheckerRemovedUsesInventoryScanner 验证 M16-01（S55-P1-23 / O-05 裁定）：
// 即使操作器上存在同名的 ConfirmAccountActiveEndpoints 方法，离线批量复核也绝不走死接口分支，
// 而是直接复用已对生产生效的 inventoryScanner.ScanRemoteInventory 二次完整清单核验完成批量标停。
func TestS55M1601DeadBatchCheckerRemovedUsesInventoryScanner(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })

	seedAccountAndColabNode(t, e.store, "acc-m1601", "n-stay-m1601", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-stay-m1601' WHERE id='n-stay-m1601'`); err != nil {
		t.Fatal(err)
	}
	seedO05Card(t, e, "acc-m1601", "n-m1601-1", "ep-m1601-1", now.Add(-time.Hour))
	seedO05Card(t, e, "acc-m1601", "n-m1601-2", "ep-m1601-2", now.Add(-time.Hour))
	seedO05Card(t, e, "acc-m1601", "n-m1601-3", "ep-m1601-3", now.Add(-time.Hour))

	var invCalls, confirmCalls atomic.Int32
	stub := &s55DeadBatchStubOperator{
		a45InventoryOperator: &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				invCalls.Add(1)
				return []RemoteAssignment{
					{ColabEndpoint: "ep-stay-m1601", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
				}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
			},
			onConfirmAbsent: func(_ context.Context, _, _ string) (bool, error) {
				confirmCalls.Add(1)
				return true, nil
			},
		},
	}
	e.svc.operator = stub

	res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-m1601"}, "admin")
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("游离扫描失败：err=%v errors=%v", err, res.Errors)
	}
	if stub.deadBatchCalls.Load() != 0 {
		t.Fatalf("死接口 ConfirmAccountActiveEndpoints 已被裁定删除，不应再被调用，实际调用 %d 次", stub.deadBatchCalls.Load())
	}
	if invCalls.Load() != 2 || confirmCalls.Load() != 0 {
		t.Fatalf("应走生产生效的二次 ScanRemoteInventory 批量复核（inv=2, confirm=0），实得 inv=%d confirm=%d", invCalls.Load(), confirmCalls.Load())
	}
	for _, id := range []string{"n-m1601-1", "n-m1601-2", "n-m1601-3"} {
		var st string
		var vf int
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT status, verified_stopped FROM pool_nodes WHERE id=?`, id).Scan(&st, &vf); err != nil {
			t.Fatal(err)
		}
		if st != "stopped" || vf != 1 {
			t.Fatalf("离线卡 %s 未按二次清单批量标停：status=%s verified=%d", id, st, vf)
		}
	}
}
