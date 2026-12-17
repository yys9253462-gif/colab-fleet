package pool

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS55M1602VanishedOutcomeBlocksStaleObservationAndNoticeClose 验证 M16-02（S55-P1-24）：
// 1）路径 A：首轮扫描滞后看似完整，二次 ScanRemoteInventory 揭露未定位计费时，
//
//	绝不凭陈旧首轮快照覆写库存观测，也绝不误关同账号真实计费的未定位胜卡告警；
//
// 2）路径 B1：二次 ScanRemoteInventory 无错但发现首轮漏列的在线端点 ep2 时，
//
//	绝不误关缺失未定位告警（含 ep2 告警），库存观测采用二次最新快照；
//
// 3）路径 B2：单卡 ConfirmRuntimeAbsent 证实首轮漏列端点仍在线时，
//
//	绝不误关该端点未定位告警，也绝不拿陈旧首轮快照覆写已有未定位观测；
//
// 4）路径 C：离线复核本身返回错误（如 ConfirmRuntimeAbsent 失败或身份失配）时，
//
//	绝不执行缺失未定位告警自动关闭，也不拿陈旧首轮快照覆写已有观测。
func TestS55M1602VanishedOutcomeBlocksStaleObservationAndNoticeClose(t *testing.T) {
	t.Run("路径A_二次核验揭露未定位计费阻断误关告警且写入最新观测", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-m1602-a", "n-a0", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-a0' WHERE id='n-a0'`); err != nil {
			t.Fatal(err)
		}
		// 两张未核实停机待复核卡（status='stopped', verified_stopped=0），触发二次批量 ScanRemoteInventory。
		for _, item := range []struct{ id, ep string }{{"n-a1", "ep-a1"}, {"n-a2", "ep-a2"}} {
			seedO05Card(t, e, "acc-m1602-a", item.id, item.ep, now.Add(-time.Hour))
			if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=0 WHERE id=?`, item.id); err != nil {
				t.Fatal(err)
			}
		}
		// 仍在云端计费的未定位胜卡告警。
		s53SeedWinnerNotice(t, e, "aud-m1602-a-billing", "acc-m1602-a", "ep-a-billing", now.Add(-10*time.Minute))

		var invCalls atomic.Int32
		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if invCalls.Add(1) == 1 {
					// 首轮滞后：官方用量暂时只报 1 卡 1.96（看似完整）。
					return []RemoteAssignment{
						{ColabEndpoint: "ep-a0", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
					}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
				}
				// 二次复核：官方用量更新为 2 卡 3.92，暴露未定位计费。
				return []RemoteAssignment{
					{ColabEndpoint: "ep-a0", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
				}, &colab.CCUInfo{AssignmentsCount: 2, ConsumptionRateHourly: 3.92}, nil
			},
		}

		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-m1602-a"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Errors) == 0 {
			t.Fatal("二次核验揭露未定位计费应记录错误")
		}
		if s53Acked(t, e, "aud-m1602-a-billing") {
			t.Fatal("二次核验已暴露未定位计费，仍凭陈旧首轮快照永久误关了未定位胜卡告警")
		}
		var obsRaw string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(inventory_observation, '') FROM accounts WHERE id='acc-m1602-a'`).Scan(&obsRaw); err != nil {
			t.Fatal(err)
		}
		obs := ReadInventoryObservation(obsRaw)
		if obs.Count != 2 || obs.Unlocated != 1 {
			t.Fatalf("库存观测应采用二次最新官方快照（Count=2, Unlocated=1），绝不得用陈旧首轮 Count=1 覆写，实得=%+v raw=%s", obs, obsRaw)
		}
		if !strings.Contains(strings.Join(res.Errors, " "), "无法自动定位") {
			t.Fatalf("最新二次观测暴露未定位计费但未输出告警：errors=%v", res.Errors)
		}
	})

	t.Run("路径B1_二次批量清单无错但发现首轮漏列在线端点ep2时不误关告警并采用最新观测", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 18, 11, 10, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-m1602-b1", "n-b1-0", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-b1-0' WHERE id='n-b1-0'`); err != nil {
			t.Fatal(err)
		}
		seedO05Card(t, e, "acc-m1602-b1", "n-b1-1", "ep-b1-1", now.Add(-time.Hour))
		seedO05Card(t, e, "acc-m1602-b1", "n-b1-2", "ep-b1-2", now.Add(-time.Hour))
		// ep-b1-2 的未定位胜卡告警（该卡其实仍在线，仅首轮漏列）。
		s53SeedWinnerNotice(t, e, "aud-m1602-b1-ep2", "acc-m1602-b1", "ep-b1-2", now.Add(-10*time.Minute))

		var invCalls atomic.Int32
		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if invCalls.Add(1) == 1 {
					return []RemoteAssignment{
						{ColabEndpoint: "ep-b1-0", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
					}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
				}
				// 二次扫描恢复完整：ep-b1-2 确实仍在线。
				return []RemoteAssignment{
					{ColabEndpoint: "ep-b1-0", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
					{ColabEndpoint: "ep-b1-2", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
				}, &colab.CCUInfo{AssignmentsCount: 2, ConsumptionRateHourly: 3.92}, nil
			},
			onConfirmAbsent: func(_ context.Context, _, ep string) (bool, error) {
				return ep == "ep-b1-1", nil
			},
		}

		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-m1602-b1"}, "admin")
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("扫描失败：err=%v errors=%v", err, res.Errors)
		}
		if s53Acked(t, e, "aud-m1602-b1-ep2") {
			t.Fatal("二次批量清单已证实 ep-b1-2 仍在线，仍凭首轮漏列清单误关了 ep-b1-2 的未定位胜卡告警")
		}
		var obsRaw string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(inventory_observation, '') FROM accounts WHERE id='acc-m1602-b1'`).Scan(&obsRaw); err != nil {
			t.Fatal(err)
		}
		obs := ReadInventoryObservation(obsRaw)
		if obs.Count != 2 || obs.Rate != 3.92 {
			t.Fatalf("库存观测应采用二次最新快照（Count=2, Rate=3.92），实得=%+v", obs)
		}
		var st1, st2 string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT status FROM pool_nodes WHERE id='n-b1-1'`).Scan(&st1); err != nil {
			t.Fatal(err)
		}
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT status FROM pool_nodes WHERE id='n-b1-2'`).Scan(&st2); err != nil {
			t.Fatal(err)
		}
		if st1 != "stopped" || st2 != "running" {
			t.Fatalf("期望 n-b1-1 标停且 n-b1-2 保持运行，实得 n-b1-1=%s n-b1-2=%s", st1, st2)
		}
	})

	t.Run("路径B2_单卡ConfirmRuntimeAbsent反证仍在线时不误关告警且不拿陈旧首轮覆写已有观测", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 18, 11, 20, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-m1602-b2", "n-b2-0", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-b2-0' WHERE id='n-b2-0'`); err != nil {
			t.Fatal(err)
		}
		seedO05Card(t, e, "acc-m1602-b2", "n-b2-2", "ep-b2-2", now.Add(-time.Hour))
		// 账号先前已记录过一条未定位计费观测。
		prevObs := InventoryObservation{
			Count:      2,
			Rate:       3.92,
			ObservedAt: now.Add(-5 * time.Minute).Format(time.RFC3339),
			Unlocated:  1,
		}.JSON()
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET inventory_observation=? WHERE id='acc-m1602-b2'`, prevObs); err != nil {
			t.Fatal(err)
		}
		s53SeedWinnerNotice(t, e, "aud-m1602-b2-ep2", "acc-m1602-b2", "ep-b2-2", now.Add(-10*time.Minute))

		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				// 首轮滞后漏列 ep-b2-2 且用量仅报 1 卡。
				return []RemoteAssignment{
					{ColabEndpoint: "ep-b2-0", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
				}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
			},
			onConfirmAbsent: func(_ context.Context, _, ep string) (bool, error) {
				// ConfirmRuntimeAbsent 证实 ep-b2-2 仍在云端运行。
				if ep == "ep-b2-2" {
					return false, nil
				}
				return true, nil
			},
		}

		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-m1602-b2"}, "admin")
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("扫描失败：err=%v errors=%v", err, res.Errors)
		}
		if s53Acked(t, e, "aud-m1602-b2-ep2") {
			t.Fatal("ConfirmRuntimeAbsent 已证实 ep-b2-2 仍在线，仍凭首轮漏列清单误关了未定位胜卡告警")
		}
		var obsRaw string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(inventory_observation, '') FROM accounts WHERE id='acc-m1602-b2'`).Scan(&obsRaw); err != nil {
			t.Fatal(err)
		}
		obs := ReadInventoryObservation(obsRaw)
		if obs.Count != 2 || obs.Unlocated != 1 {
			t.Fatalf("首轮快照已被 ConfirmRuntimeAbsent 反证漏列，不应拿陈旧首轮覆写已有未定位观测，实得=%+v", obs)
		}
	})

	t.Run("路径C_离线复核报错时阻断误关告警且不拿陈旧首轮覆写已有观测", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 18, 11, 30, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-m1602-c", "n-c1", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-c1' WHERE id='n-c1'`); err != nil {
			t.Fatal(err)
		}
		prevObs := InventoryObservation{
			Count:      1,
			Rate:       1.96,
			ObservedAt: now.Add(-5 * time.Minute).Format(time.RFC3339),
			Unlocated:  1,
		}.JSON()
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET inventory_observation=? WHERE id='acc-m1602-c'`, prevObs); err != nil {
			t.Fatal(err)
		}
		s53SeedWinnerNotice(t, e, "aud-m1602-c", "acc-m1602-c", "ep-c-billing", now.Add(-10*time.Minute))

		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{}, &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0}, nil
			},
			onConfirmAbsent: func(_ context.Context, _, _ string) (bool, error) {
				return false, errors.New("核验网络中断")
			},
		}

		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-m1602-c"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Errors) == 0 {
			t.Fatal("离线复核失败应记录错误")
		}
		if s53Acked(t, e, "aud-m1602-c") {
			t.Fatal("离线复核返回错误时仍误关了未定位胜卡告警")
		}
		var obsRaw string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(inventory_observation, '') FROM accounts WHERE id='acc-m1602-c'`).Scan(&obsRaw); err != nil {
			t.Fatal(err)
		}
		obs := ReadInventoryObservation(obsRaw)
		if obs.Count != 1 || obs.Unlocated != 1 {
			t.Fatalf("离线复核失败时不应拿陈旧首轮覆写已有未定位观测，实得=%+v", obs)
		}
	})
}
