package pool

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func seedO05Card(t *testing.T, e *poolTestEnv, accID, nodeID, ep string, created time.Time) {
	t.Helper()
	ts := created.UTC().Format("2006-01-02T15:04:05Z")
	if _, err := e.store.SQL.Exec(`INSERT INTO pool_nodes
		(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,colab_endpoint,mode,keep_alive_enabled,last_heartbeat_at,created_at,updated_at)
		VALUES (?,?,'colab',?,'T4-16GB',16,1.96,'running',?,'live',1,?,?,?)`,
		nodeID, nodeID, accID, ep, ts, ts, ts); err != nil {
		t.Fatal(err)
	}
}

// TestS54O05BatchVanishedAbsenceCheckEliminatesLinearConfirmCalls 验证：
// 1）同账号多张（K=3）待确认离线卡在有完整官方用量背书时，复用固定 1 次二次 ScanRemoteInventory
//
//	完成账号级批量核验，不再逐张线性调用 K 次 ConfirmRuntimeAbsent；
//
// 2）遇到未定位计费、清单变动或无用量背书时严守安全底线：绝不误标停或安全回退去重 ConfirmRuntimeAbsent。
func TestS54O05BatchVanishedAbsenceCheckEliminatesLinearConfirmCalls(t *testing.T) {
	t.Run("多张离线卡复用固定一次完整清单复核而非线性调用ConfirmRuntimeAbsent", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 18, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-o05", "n-stay", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-stay' WHERE id='n-stay'`); err != nil {
			t.Fatal(err)
		}
		seedO05Card(t, e, "acc-o05", "n-v1", "ep-v1", now.Add(-time.Hour))
		seedO05Card(t, e, "acc-o05", "n-v2", "ep-v2", now.Add(-time.Hour))
		seedO05Card(t, e, "acc-o05", "n-v3", "ep-v3", now.Add(-time.Hour))

		var invCalls, confirmCalls atomic.Int32
		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				invCalls.Add(1)
				return []RemoteAssignment{
					{ColabEndpoint: "ep-stay", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
				}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
			},
			onConfirmAbsent: func(_ context.Context, _, _ string) (bool, error) {
				confirmCalls.Add(1)
				return true, nil
			},
		}

		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-o05"}, "admin")
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("扫描失败：err=%v errors=%v", err, res.Errors)
		}
		if confirmCalls.Load() != 0 {
			t.Fatalf("3 张离线卡在有完整官方用量背书时不应再逐张调用 ConfirmRuntimeAbsent，实际调用 %d 次", confirmCalls.Load())
		}
		if invCalls.Load() != 2 {
			t.Fatalf("期望首轮扫描 + 固定 1 次二次批量核验共 2 次 ScanRemoteInventory，实际 %d 次", invCalls.Load())
		}
		for _, id := range []string{"n-v1", "n-v2", "n-v3"} {
			var st string
			var vf int
			if err := e.store.SQL.QueryRowContext(ctx, `SELECT status, verified_stopped FROM pool_nodes WHERE id=?`, id).Scan(&st, &vf); err != nil {
				t.Fatal(err)
			}
			if st != "stopped" || vf != 1 {
				t.Fatalf("离线卡 %s 未被标停：status=%s verified=%d", id, st, vf)
			}
		}
		var stayStatus string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT status FROM pool_nodes WHERE id='n-stay'`).Scan(&stayStatus); err != nil || stayStatus != "running" {
			t.Fatalf("在线卡 n-stay 被误停：status=%s err=%v", stayStatus, err)
		}
	})

	t.Run("二次核验存在未定位计费时拒停且不轰炸ConfirmRuntimeAbsent", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 19, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-o05-u", "n-u0", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-u0' WHERE id='n-u0'`); err != nil {
			t.Fatal(err)
		}
		seedO05Card(t, e, "acc-o05-u", "n-u1", "ep-u1", now.Add(-time.Hour))
		seedO05Card(t, e, "acc-o05-u", "n-u2", "ep-u2", now.Add(-time.Hour))
		// 同账号存在一条真实计费的未定位胜卡告警，二次复核暴露未定位计费时绝不能凭陈旧首轮快照误关。
		s53SeedWinnerNotice(t, e, "aud-o05-u-billing", "acc-o05-u", "ep-u-billing", now.Add(-10*time.Minute))

		var invCalls, confirmCalls atomic.Int32
		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if invCalls.Add(1) == 1 {
					return []RemoteAssignment{{ColabEndpoint: "ep-u0", GPUType: "T4"}}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
				}
				// 二次扫描时官方报 2 卡计费但清单只有 1 卡（存在未定位计费），绝不能停任何卡。
				return []RemoteAssignment{{ColabEndpoint: "ep-u0", GPUType: "T4"}}, &colab.CCUInfo{AssignmentsCount: 2, ConsumptionRateHourly: 3.92}, nil
			},
			onConfirmAbsent: func(_ context.Context, _, _ string) (bool, error) {
				confirmCalls.Add(1)
				return true, nil
			},
		}

		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-o05-u"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Errors) == 0 {
			t.Fatal("二次核验清单不完整应记录离线复核未完成错误")
		}
		if s53Acked(t, e, "aud-o05-u-billing") {
			t.Fatal("二次核验存在未定位计费时误关了同账号未定位胜卡告警")
		}
		if confirmCalls.Load() != 0 {
			t.Fatalf("官方用量已明确报告未定位计费，不应再逐卡调用 ConfirmRuntimeAbsent，实际 %d 次", confirmCalls.Load())
		}
		for _, id := range []string{"n-u1", "n-u2"} {
			var st string
			if err := e.store.SQL.QueryRowContext(ctx, `SELECT status FROM pool_nodes WHERE id=?`, id).Scan(&st); err != nil {
				t.Fatal(err)
			}
			if st != "running" {
				t.Fatalf("清单存在未定位计费时误停了节点 %s：status=%s", id, st)
			}
		}
	})

	t.Run("无用量背书且同端点重复记录时去重调用ConfirmRuntimeAbsent", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 19, 30, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-o05-d", "n-dup-1", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-dup' WHERE id='n-dup-1'`); err != nil {
			t.Fatal(err)
		}
		seedO05Card(t, e, "acc-o05-d", "n-dup-2", "ep-dup", now.Add(-time.Hour))

		var confirmCalls atomic.Int32
		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{}, nil, nil
			},
			onConfirmAbsent: func(_ context.Context, _, _ string) (bool, error) {
				confirmCalls.Add(1)
				return true, nil
			},
		}

		if _, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-o05-d"}, "admin"); err != nil {
			t.Fatal(err)
		}
		if confirmCalls.Load() != 1 {
			t.Fatalf("同账号同端点两条记录应复用 1 次 ConfirmRuntimeAbsent，实际调用 %d 次", confirmCalls.Load())
		}
	})
}
