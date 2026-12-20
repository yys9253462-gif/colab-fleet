package pool

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type cl64SecondScanWithErrOperator struct {
	*fakePoolOperator
	onScanInventory func(ctx context.Context, accountID string) ([]RemoteAssignment, *colab.CCUInfo, error)
	onConfirmAbsent func(ctx context.Context, accountID, endpoint string) (bool, error)
}

func (o *cl64SecondScanWithErrOperator) ScanRemoteInventory(ctx context.Context, accountID string) ([]RemoteAssignment, *colab.CCUInfo, error) {
	return o.onScanInventory(ctx, accountID)
}

func (o *cl64SecondScanWithErrOperator) ConfirmRuntimeAbsent(ctx context.Context, accountID, endpoint string) (bool, error) {
	return o.onConfirmAbsent(ctx, accountID, endpoint)
}

// TestCL64_B04_P2_02_SecondScanWithErrorDoesNotExportSecondInventory 验证 B04-P2-02：
// 离线二次复核返回 secondErr != nil 时（即便伴随非空 secondInfo 且未触发计费冲突），
// 绝不可置 hasSecondInventory=true 或回传伴错二次快照覆写库存观测与纳管新游离卡。
func TestCL64_B04_P2_02_SecondScanWithErrorDoesNotExportSecondInventory(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })

	seedAccountAndColabNode(t, e.store, "acc-b04-p22", "n-p22-0", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-p22-0' WHERE id='n-p22-0'`); err != nil {
		t.Fatal(err)
	}
	// 两张待复核离线候选卡，触发二次批量 ScanRemoteInventory。
	for _, item := range []struct{ id, ep string }{{"n-p22-1", "ep-p22-1"}, {"n-p22-2", "ep-p22-2"}} {
		seedO05Card(t, e, "acc-b04-p22", item.id, item.ep, now.Add(-time.Hour))
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=0 WHERE id=?`, item.id); err != nil {
			t.Fatal(err)
		}
	}

	// 预置旧库存观测（Count=1），验证伴错二次快照绝不会把它覆写成 Count=2。
	prevObs := InventoryObservation{Count: 1, Rate: 1.96, ObservedAt: now.Add(-5 * time.Minute).Format(time.RFC3339)}.JSON()
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET inventory_observation=? WHERE id='acc-b04-p22'`, prevObs); err != nil {
		t.Fatal(err)
	}

	var invCalls atomic.Int32
	e.svc.operator = &cl64SecondScanWithErrOperator{
		fakePoolOperator: e.op,
		onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
			if invCalls.Add(1) == 1 {
				// 首轮完整正常：仅 ep-p22-0 在线。
				return []RemoteAssignment{
					{ColabEndpoint: "ep-p22-0", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
				}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
			}
			// 二次扫描伴错返回（模拟 CLI 部分错误但仍拼出了看似完整的残缺快照 + 伪造新游离卡 ep-bogus-second）。
			return []RemoteAssignment{
				{ColabEndpoint: "ep-p22-0", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
				{ColabEndpoint: "ep-bogus-second", GPUType: "G4-Blackwell-96GB", VRAMTotalGB: 96, CUPerHour: 12.0},
			}, &colab.CCUInfo{AssignmentsCount: 2, ConsumptionRateHourly: 13.96}, errors.New("瞬时部分读错")
		},
		onConfirmAbsent: func(_ context.Context, _, _ string) (bool, error) {
			return true, nil
		},
	}

	if _, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-b04-p22"}, "admin"); err != nil {
		t.Fatal(err)
	}

	// 伴错二次快照绝不可被当成有效二次库存纳管 ep-bogus-second，也绝不可用其 Count=2 覆写库存观测。
	var bogusCnt int
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE colab_endpoint='ep-bogus-second'`).Scan(&bogusCnt); err != nil {
		t.Fatal(err)
	}
	if bogusCnt != 0 {
		t.Fatalf("B04-P2-02 复现：伴错二次快照被用于纳管了游离卡 ep-bogus-second（count=%d）", bogusCnt)
	}
	var obsRaw string
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(inventory_observation,'') FROM accounts WHERE id='acc-b04-p22'`).Scan(&obsRaw); err != nil {
		t.Fatal(err)
	}
	obs := ReadInventoryObservation(obsRaw)
	if obs.Count != 1 {
		t.Fatalf("B04-P2-02 复现：伴错二次快照覆写了库存观测（got Count=%d want 1，raw=%s）", obs.Count, obsRaw)
	}
}
