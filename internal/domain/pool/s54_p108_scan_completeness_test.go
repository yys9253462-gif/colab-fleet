package pool

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54P108IncompleteInventoryNeverClosesWinnerNoticeAndVanishedBeforeObservation 验证：
// 1）清单漏列但官方用量报 AssignmentsCount=1, Rate=1.96 时，游离扫描绝不关闭未定位胜卡告警；
// 2）同时本地存在已过宽限期、云端确认消失的旧卡时，必须先做离线清理再执行 RecordInventoryCheck，
//
//	避免旧卡被计入 known 抵消 Unlocated 计数（必须观测到 Unlocated=1 并输出告警）；
//
// 3）各种不完整/不一致用量均拦住自动关闭，完整官方用量背书才允许自动关闭缺失告警；
// 4）无可用官方用量背书（如公开 v1beta）时必须逐端点经 ConfirmRuntimeAbsent 核实缺失后方可关闭，
//
//	既无用量背书又无 ConfirmRuntimeAbsent 时绝不盲目关闭。
func TestS54P108IncompleteInventoryNeverClosesWinnerNoticeAndVanishedBeforeObservation(t *testing.T) {
	t.Run("清单漏列带计费不误关告警且先离线清理再判库存观测", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		// 本地有一张 1 小时前建的旧卡（将在云端确认消失）与一条真实的未定位胜卡告警（仍在云端计费）。
		seedAccountAndColabNode(t, e.store, "acc-p108", "node-old-gone", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='m-s-old-gone' WHERE id='node-old-gone'`); err != nil {
			t.Fatal(err)
		}
		s53SeedWinnerNotice(t, e, "aud-p108-billing", "acc-p108", "m-s-billing-ep", now.Add(-10*time.Minute))

		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{}, &colab.CCUInfo{
					AssignmentsCount:      1,
					ConsumptionRateHourly: 1.96,
				}, nil
			},
			onConfirmAbsent: func(_ context.Context, _, ep string) (bool, error) {
				return ep == "m-s-old-gone", nil
			},
		}

		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-p108"}, "test")
		if err != nil {
			t.Fatalf("扫描返回意外错误：%v", err)
		}
		if s53Acked(t, e, "aud-p108-billing") {
			t.Fatal("官方用量明确报告 1 卡计费 1.96 CU/时且清单漏列为空，游离扫描仍误关了未定位胜卡告警")
		}
		var st string
		var vf int
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT status, verified_stopped FROM pool_nodes WHERE id='node-old-gone'`).Scan(&st, &vf); err != nil {
			t.Fatal(err)
		}
		if st != "stopped" || vf != 1 {
			t.Fatalf("云端已确认消失的旧卡应被标停：status=%s verified=%d", st, vf)
		}
		var obsRaw string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(inventory_observation, '') FROM accounts WHERE id='acc-p108'`).Scan(&obsRaw); err != nil {
			t.Fatal(err)
		}
		obs := ReadInventoryObservation(obsRaw)
		if obs.Unlocated != 1 || obs.Count != 1 {
			t.Fatalf("先离线清理后库存观测应报 Unlocated=1，避免已消失旧卡抵消观测，实际=%+v raw=%s", obs, obsRaw)
		}
		if !strings.Contains(strings.Join(res.Errors, " "), "无法自动定位") {
			t.Fatalf("库存观测检测到未定位计费但未在扫描结果告警：errors=%v", res.Errors)
		}
	})

	t.Run("各类不完整与完整官方用量门禁对照", func(t *testing.T) {
		cases := []struct {
			name      string
			remotes   []RemoteAssignment
			info      *colab.CCUInfo
			wantAcked bool
		}{
			{
				name:      "零清单但仍有燃速拒关",
				remotes:   []RemoteAssignment{},
				info:      &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 1.96},
				wantAcked: false,
			},
			{
				name:      "官方计数大于清单数拒关",
				remotes:   []RemoteAssignment{{ColabEndpoint: "m-s-other", GPUType: "T4"}},
				info:      &colab.CCUInfo{AssignmentsCount: 2, ConsumptionRateHourly: 3.92},
				wantAcked: false,
			},
			{
				name:      "官方计数小于清单数口径不符拒关",
				remotes:   []RemoteAssignment{{ColabEndpoint: "m-s-a", GPUType: "T4"}, {ColabEndpoint: "m-s-b", GPUType: "T4"}},
				info:      &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96},
				wantAcked: false,
			},
			{
				name:      "完整空清单且零燃速放行关闭",
				remotes:   []RemoteAssignment{},
				info:      &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0},
				wantAcked: true,
			},
			{
				name:      "完整非空清单仅关不在清单的端点",
				remotes:   []RemoteAssignment{{ColabEndpoint: "m-s-other", GPUType: "T4"}},
				info:      &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96},
				wantAcked: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				e := newPoolTestEnv(t)
				ctx := t.Context()
				now := time.Date(2026, 12, 17, 10, 30, 0, 0, time.UTC)
				e.svc.SetNowFunc(func() time.Time { return now })

				seedAccountAndColabNode(t, e.store, "acc-gate", "n-gate", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
				if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='n-gate'`); err != nil {
					t.Fatal(err)
				}
				s53SeedWinnerNotice(t, e, "aud-gone", "acc-gate", "m-s-gone", now.Add(-5*time.Minute))
				s53SeedWinnerNotice(t, e, "aud-other", "acc-gate", "m-s-other", now.Add(-5*time.Minute))

				e.svc.operator = &a45InventoryOperator{
					fakePoolOperator: e.op,
					onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
						return tc.remotes, tc.info, nil
					},
				}
				if _, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-gate"}, "test"); err != nil {
					t.Fatal(err)
				}
				if got := s53Acked(t, e, "aud-gone"); got != tc.wantAcked {
					t.Fatalf("用例「%s」aud-gone 关闭状态=%v，期望=%v", tc.name, got, tc.wantAcked)
				}
			})
		}
	})

	t.Run("无可用用量背书须逐端点经ConfirmRuntimeAbsent核实缺失", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-pub", "n-pub", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='n-pub'`); err != nil {
			t.Fatal(err)
		}
		s53SeedWinnerNotice(t, e, "aud-confirmed-gone-1", "acc-pub", "m-s-gone-pub", now.Add(-10*time.Minute))
		s53SeedWinnerNotice(t, e, "aud-confirmed-gone-2", "acc-pub", "m-s-gone-pub", now.Add(-8*time.Minute))
		s53SeedWinnerNotice(t, e, "aud-still-alive", "acc-pub", "m-s-still-alive", now.Add(-6*time.Minute))
		s53SeedWinnerNotice(t, e, "aud-check-err", "acc-pub", "m-s-check-err", now.Add(-4*time.Minute))

		calls := map[string]int{}
		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				// 公开 v1beta 通道：info 为 nil 或 BalanceUnavailable=true。
				return []RemoteAssignment{}, &colab.CCUInfo{BalanceUnavailable: true}, nil
			},
			onConfirmAbsent: func(_ context.Context, _, ep string) (bool, error) {
				calls[ep]++
				switch ep {
				case "m-s-gone-pub":
					return true, nil
				case "m-s-still-alive":
					return false, nil
				default:
					return false, errors.New("上游暂时不可用")
				}
			},
		}

		if _, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-pub"}, "test"); err != nil {
			t.Fatal(err)
		}
		if !s53Acked(t, e, "aud-confirmed-gone-1") || !s53Acked(t, e, "aud-confirmed-gone-2") {
			t.Fatal("经 ConfirmRuntimeAbsent 明确确认缺失的端点告警应关闭")
		}
		if calls["m-s-gone-pub"] != 1 {
			t.Fatalf("同一端点的两条告警应复用单次 ConfirmRuntimeAbsent 核实，实际调用 %d 次", calls["m-s-gone-pub"])
		}
		if s53Acked(t, e, "aud-still-alive") {
			t.Fatal("ConfirmRuntimeAbsent 报告仍在线的端点告警被误关")
		}
		if s53Acked(t, e, "aud-check-err") {
			t.Fatal("ConfirmRuntimeAbsent 查询失败的端点告警被误关")
		}
	})

	t.Run("既无可用用量背书又无逐端点确认能力绝不盲目关闭", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 11, 30, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-bare", "n-bare", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='n-bare'`); err != nil {
			t.Fatal(err)
		}
		s53SeedWinnerNotice(t, e, "aud-bare", "acc-bare", "m-s-bare-ep", now.Add(-5*time.Minute))

		// 默认 fakePoolOperator 既未实现 inventoryScanner 也未实现 runtimeAbsenceChecker。
		if _, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-bare"}, "test"); err != nil {
			t.Fatal(err)
		}
		if s53Acked(t, e, "aud-bare") {
			t.Fatal("既无官方用量背书又无 ConfirmRuntimeAbsent 确认时，不得凭空列表关闭未定位胜卡告警")
		}
	})
}
