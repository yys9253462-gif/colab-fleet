package pool

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type s55InventoryOnlyOperator struct {
	*fakePoolOperator
	onScanInventory func(ctx context.Context, accountID string) ([]RemoteAssignment, *colab.CCUInfo, error)
}

func (o *s55InventoryOnlyOperator) ScanRemoteInventory(ctx context.Context, accountID string) ([]RemoteAssignment, *colab.CCUInfo, error) {
	return o.onScanInventory(ctx, accountID)
}

// TestS55M1603SecondInventoryScanBusyOrTransientFallsBackToConfirmAbsent 验证 M16-03（S55-P1-25）：
// 1）二次 ScanRemoteInventory 遇 ErrCLIProfileBusy 或非权威瞬时超时/读错（且外层 ctx 未取消）时，
//
//	安全回退至按端点去重的阻塞式 ConfirmRuntimeAbsent 完成全部离线卡标停；
//
// 2）遇明确身份失配（ErrCLIIdentityMismatch）或已返回官方未定位计费不一致时，必须直接报错拒停绝不回退；
// 3）操作器未实现 runtimeAbsenceChecker 时遇二次扫描错误仍直接报错拒停，不退化为无用量背书的裸列表扫描。
func TestS55M1603SecondInventoryScanBusyOrTransientFallsBackToConfirmAbsent(t *testing.T) {
	t.Run("二次扫描遇ErrCLIProfileBusy安全回退去重阻塞ConfirmRuntimeAbsent", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-m1603-busy", "n-stay", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-stay' WHERE id='n-stay'`); err != nil {
			t.Fatal(err)
		}
		seedO05Card(t, e, "acc-m1603-busy", "n-dup-1", "ep-dup", now.Add(-time.Hour))
		seedO05Card(t, e, "acc-m1603-busy", "n-dup-2", "ep-dup", now.Add(-time.Hour))
		seedO05Card(t, e, "acc-m1603-busy", "n-v2", "ep-v2", now.Add(-time.Hour))

		var invCalls, confirmCalls atomic.Int32
		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if invCalls.Add(1) == 1 {
					return []RemoteAssignment{
						{ColabEndpoint: "ep-stay", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
					}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
				}
				return nil, nil, fmt.Errorf("短暂占锁：%w", colab.ErrCLIProfileBusy)
			},
			onConfirmAbsent: func(_ context.Context, _, ep string) (bool, error) {
				confirmCalls.Add(1)
				return ep == "ep-dup" || ep == "ep-v2", nil
			},
		}

		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-m1603-busy"}, "admin")
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("二次扫描遇锁忙应安全回退 ConfirmRuntimeAbsent 完成清理，实际 err=%v errors=%v", err, res.Errors)
		}
		if invCalls.Load() != 2 || confirmCalls.Load() != 2 {
			t.Fatalf("期望 2 次 ScanRemoteInventory + 按端点去重 2 次 ConfirmRuntimeAbsent，实得 inv=%d confirm=%d", invCalls.Load(), confirmCalls.Load())
		}
		for _, id := range []string{"n-dup-1", "n-dup-2", "n-v2"} {
			var st string
			var vf int
			if err := e.store.SQL.QueryRowContext(ctx, `SELECT status, verified_stopped FROM pool_nodes WHERE id=?`, id).Scan(&st, &vf); err != nil {
				t.Fatal(err)
			}
			if st != "stopped" || vf != 1 {
				t.Fatalf("回退 ConfirmRuntimeAbsent 后离线卡 %s 应已标停：status=%s verified=%d", id, st, vf)
			}
		}
	})

	t.Run("二次扫描遇非权威瞬时超时安全回退ConfirmRuntimeAbsent", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 18, 10, 10, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-m1603-to", "n-stay-to", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-stay-to' WHERE id='n-stay-to'`); err != nil {
			t.Fatal(err)
		}
		seedO05Card(t, e, "acc-m1603-to", "n-to-1", "ep-to-1", now.Add(-time.Hour))
		seedO05Card(t, e, "acc-m1603-to", "n-to-2", "ep-to-2", now.Add(-time.Hour))

		var invCalls, confirmCalls atomic.Int32
		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if invCalls.Add(1) == 1 {
					return []RemoteAssignment{
						{ColabEndpoint: "ep-stay-to", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
					}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
				}
				return nil, nil, fmt.Errorf("8 秒用量读取超时：%w", context.DeadlineExceeded)
			},
			onConfirmAbsent: func(_ context.Context, _, _ string) (bool, error) {
				confirmCalls.Add(1)
				return true, nil
			},
		}

		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-m1603-to"}, "admin")
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("二次扫描瞬时超时应安全回退 ConfirmRuntimeAbsent，实际 err=%v errors=%v", err, res.Errors)
		}
		if confirmCalls.Load() != 2 {
			t.Fatalf("期望回退调用 2 次 ConfirmRuntimeAbsent，实得 %d 次", confirmCalls.Load())
		}
	})

	t.Run("二次扫描遇ErrCLIIdentityMismatch直接拒停不回退", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 18, 10, 20, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-m1603-id", "n-stay-id", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-stay-id' WHERE id='n-stay-id'`); err != nil {
			t.Fatal(err)
		}
		seedO05Card(t, e, "acc-m1603-id", "n-id-1", "ep-id-1", now.Add(-time.Hour))
		seedO05Card(t, e, "acc-m1603-id", "n-id-2", "ep-id-2", now.Add(-time.Hour))

		var invCalls, confirmCalls atomic.Int32
		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if invCalls.Add(1) == 1 {
					return []RemoteAssignment{
						{ColabEndpoint: "ep-stay-id", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
					}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
				}
				return nil, nil, fmt.Errorf("身份变化：%w", colab.ErrCLIIdentityMismatch)
			},
			onConfirmAbsent: func(_ context.Context, _, _ string) (bool, error) {
				confirmCalls.Add(1)
				return true, nil
			},
		}

		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-m1603-id"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Errors) == 0 {
			t.Fatal("身份失配必须记录离线复核未完成错误")
		}
		if confirmCalls.Load() != 0 {
			t.Fatalf("身份失配绝不允许回退 ConfirmRuntimeAbsent，实得调用 %d 次", confirmCalls.Load())
		}
		for _, id := range []string{"n-id-1", "n-id-2"} {
			var st string
			if err := e.store.SQL.QueryRowContext(ctx, `SELECT status FROM pool_nodes WHERE id=?`, id).Scan(&st); err != nil {
				t.Fatal(err)
			}
			if st != "running" {
				t.Fatalf("身份失配时误停了节点 %s：status=%s", id, st)
			}
		}
	})

	t.Run("二次扫描伴错但已返回官方未定位计费不一致时直接拒停不回退", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 18, 10, 25, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-m1603-unloc", "n-stay-u", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-stay-u' WHERE id='n-stay-u'`); err != nil {
			t.Fatal(err)
		}
		seedO05Card(t, e, "acc-m1603-unloc", "n-u1", "ep-u1", now.Add(-time.Hour))
		seedO05Card(t, e, "acc-m1603-unloc", "n-u2", "ep-u2", now.Add(-time.Hour))

		var invCalls, confirmCalls atomic.Int32
		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if invCalls.Add(1) == 1 {
					return []RemoteAssignment{
						{ColabEndpoint: "ep-stay-u", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
					}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
				}
				return []RemoteAssignment{
					{ColabEndpoint: "ep-stay-u", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
				}, &colab.CCUInfo{AssignmentsCount: 2, ConsumptionRateHourly: 3.92}, errors.New("部分读取警告")
			},
			onConfirmAbsent: func(_ context.Context, _, _ string) (bool, error) {
				confirmCalls.Add(1)
				return true, nil
			},
		}

		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-m1603-unloc"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Errors) == 0 || confirmCalls.Load() != 0 {
			t.Fatalf("二次扫描已返回官方未定位计费不一致，必须直接拒停不回退：errors=%v confirmCalls=%d", res.Errors, confirmCalls.Load())
		}
	})

	t.Run("未实现runtimeAbsenceChecker时二次扫描锁忙直接拒停不退化为裸清单", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 18, 10, 30, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-m1603-nocheck", "n-stay-nc", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-stay-nc' WHERE id='n-stay-nc'`); err != nil {
			t.Fatal(err)
		}
		seedO05Card(t, e, "acc-m1603-nocheck", "n-nc-1", "ep-nc-1", now.Add(-time.Hour))
		seedO05Card(t, e, "acc-m1603-nocheck", "n-nc-2", "ep-nc-2", now.Add(-time.Hour))

		var invCalls atomic.Int32
		e.svc.operator = &s55InventoryOnlyOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if invCalls.Add(1) == 1 {
					return []RemoteAssignment{
						{ColabEndpoint: "ep-stay-nc", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
					}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
				}
				return nil, nil, colab.ErrCLIProfileBusy
			},
		}

		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-m1603-nocheck"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Errors) == 0 {
			t.Fatal("不支持 ConfirmRuntimeAbsent 的驱动在二次扫描报错时应拒绝标停并记录错误")
		}
		for _, id := range []string{"n-nc-1", "n-nc-2"} {
			var st string
			if err := e.store.SQL.QueryRowContext(ctx, `SELECT status FROM pool_nodes WHERE id=?`, id).Scan(&st); err != nil {
				t.Fatal(err)
			}
			if st != "running" {
				t.Fatalf("无 ConfirmRuntimeAbsent 时不应退化为裸清单误停节点 %s：status=%s", id, st)
			}
		}
	})
}
