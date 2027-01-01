package ledger

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// TestS97LedgerAllUnknownBalanceContract 验证议题 #71 后端全未知余额契约：
// 1）当全部活跃算力/存算一体账号余额均未公开（known=0, unknown>0）时，BalancePartial 必须为 false，
//    由 known_balance_accounts=0 与 unknown_balance_accounts>0 准确表达全未知，避免与前端 all_unknown 语义冲突；
// 2）仅当同时存在已知与未知余额活跃算力账号（known>0 && unknown>0）时，BalancePartial 才为 true；
// 3）全已知、停用账号（frozen/paused/disabled/expired）、纯存储角色及空池均按统一口径过滤。
func TestS97LedgerAllUnknownBalanceContract(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	ts := now.Format(time.RFC3339)

	t.Run("单元函数_覆盖全已知_混合_全未知_停用与纯存储边界", func(t *testing.T) {
		cases := []struct {
			name             string
			items            []AccountBalanceView
			wantTotal        float64
			wantDispatchable float64
			wantKnown        int
			wantUnknown      int
			wantPartial      bool
		}{
			{
				name: "全部活跃算力账号均未公开_BalancePartial必须为false",
				items: []AccountBalanceView{
					{ID: "u1", Role: "compute", Status: "active", CUBalance: 0, CUBalanceReported: false},
					{ID: "u2", Role: "hybrid", Status: "active", CUBalance: 0, CUBalanceReported: false},
				},
				wantTotal: 0, wantDispatchable: 0, wantKnown: 0, wantUnknown: 2, wantPartial: false,
			},
			{
				name: "混合已知0余额与未知算力账号_BalancePartial为true",
				items: []AccountBalanceView{
					{ID: "k0", Role: "compute", Status: "active", CUBalance: 0, CUBalanceReported: true},
					{ID: "u1", Role: "compute", Status: "active", CUBalance: 0, CUBalanceReported: false},
				},
				wantTotal: 0, wantDispatchable: 0, wantKnown: 1, wantUnknown: 1, wantPartial: true,
			},
			{
				name: "混合已知正余额与未知算力账号_BalancePartial为true",
				items: []AccountBalanceView{
					{ID: "k5", Role: "hybrid", Status: "active", CUBalance: 5.25, CUBalanceReported: true},
					{ID: "u1", Role: "compute", Status: "active", CUBalance: 0, CUBalanceReported: false},
				},
				wantTotal: 5.25, wantDispatchable: 5.25, wantKnown: 1, wantUnknown: 1, wantPartial: true,
			},
			{
				name: "全部活跃算力账号均公开余额_含0余额_BalancePartial为false",
				items: []AccountBalanceView{
					{ID: "k1", Role: "compute", Status: "active", CUBalance: 0, CUBalanceReported: true},
					{ID: "k2", Role: "hybrid", Status: "active", CUBalance: 0, CUBalanceReported: true},
				},
				wantTotal: 0, wantDispatchable: 0, wantKnown: 2, wantUnknown: 0, wantPartial: false,
			},
			{
				name: "全未知算力池叠加已公开纯存储号与停用已知号_不得误翻转BalancePartial",
				items: []AccountBalanceView{
					{ID: "u1", Role: "compute", Status: "active", CUBalance: 0, CUBalanceReported: false},
					{ID: "u2", Role: "hybrid", Status: "active", CUBalance: 0, CUBalanceReported: false},
					{ID: "st", Role: "storage", Status: "active", CUBalance: 9.5, CUBalanceReported: true},
					{ID: "st-u", Role: "storage", Status: "active", CUBalance: 0, CUBalanceReported: false},
					{ID: "frz", Role: "compute", Status: "frozen", CUBalance: 100, CUBalanceReported: true},
					{ID: "psd", Role: "compute", Status: "paused", CUBalance: 50, CUBalanceReported: true},
					{ID: "dis", Role: "hybrid", Status: "disabled", CUBalance: 20, CUBalanceReported: true},
					{ID: "exp", Role: "compute", Status: "expired", CUBalance: 10, CUBalanceReported: true},
				},
				wantTotal: 9.5, wantDispatchable: 0, wantKnown: 0, wantUnknown: 2, wantPartial: false,
			},
			{
				name: "全已知算力池叠加停用未公开号与纯存储未公开号_BalancePartial保持false",
				items: []AccountBalanceView{
					{ID: "k1", Role: "compute", Status: "active", CUBalance: 12.5, CUBalanceReported: true},
					{ID: "st-u", Role: "storage", Status: "active", CUBalance: 0, CUBalanceReported: false},
					{ID: "psd-u", Role: "compute", Status: "paused", CUBalance: 0, CUBalanceReported: false},
					{ID: "frz-u", Role: "hybrid", Status: "frozen", CUBalance: 0, CUBalanceReported: false},
				},
				wantTotal: 12.5, wantDispatchable: 12.5, wantKnown: 1, wantUnknown: 0, wantPartial: false,
			},
			{
				name:             "空账号池_BalancePartial为false",
				items:            nil,
				wantTotal:        0,
				wantDispatchable: 0,
				wantKnown:        0,
				wantUnknown:      0,
				wantPartial:      false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := SummarizeAccountBalancesDetailed(tc.items)
				if got.TotalCU != tc.wantTotal || got.DispatchableCU != tc.wantDispatchable ||
					got.KnownBalanceAccounts != tc.wantKnown || got.UnknownBalanceAccounts != tc.wantUnknown ||
					got.BalancePartial != tc.wantPartial {
					t.Fatalf("汇总结果不符：got=%+v want={Total:%.4f Disp:%.4f Known:%d Unknown:%d Partial:%v}",
						got, tc.wantTotal, tc.wantDispatchable, tc.wantKnown, tc.wantUnknown, tc.wantPartial)
				}
			})
		}
	})

	t.Run("路由端到端_全部活跃算力账号未公开时HTTP返回balance_partial=false且known=0_unknown=2", func(t *testing.T) {
		env := newLedgerTestEnv(t)
		env.svc.SetNowFunc(func() time.Time { return now })
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, sync_balance_unavailable, created_at, updated_at) VALUES
			('acc-u1', '未公开算力一', 'u1@example.invalid', 'pro', 'compute', 'active', 0.0, 0.0, TRUE,  ?, ?),
			('acc-u2', '未公开混合二', 'u2@example.invalid', 'pro', 'hybrid',  'active', 0.0, 0.0, TRUE,  ?, ?),
			('acc-p1', '已暂停已知号', 'p1@example.invalid', 'pro', 'compute', 'paused', 8.0, 8.0, FALSE, ?, ?),
			('acc-s1', '纯存储未公开', 's1@example.invalid', 'pro', 'storage', 'active', 0.0, 0.0, TRUE,  ?, ?)`,
			ts, ts, ts, ts, ts, ts, ts, ts); err != nil {
			t.Fatal(err)
		}

		sum, err := env.svc.GetSummary(ctx, "live", 7)
		if err != nil {
			t.Fatalf("GetSummary 失败：%v", err)
		}
		if sum.BalancePartial || sum.KnownBalanceAccounts != 0 || sum.UnknownBalanceAccounts != 2 ||
			sum.TotalCURemaining != 0 || sum.DispatchableCURemaining != 0 {
			t.Fatalf("全未知余额池汇总错误：partial=%v known=%d unknown=%d total=%.4f disp=%.4f",
				sum.BalancePartial, sum.KnownBalanceAccounts, sum.UnknownBalanceAccounts,
				sum.TotalCURemaining, sum.DispatchableCURemaining)
		}

		resp := env.doJSON(t, http.MethodGet, "/api/ledger/summary?mode=live&days=7", nil, true)
		if resp.Code != http.StatusOK {
			t.Fatalf("HTTP 状态异常：%d %s", resp.Code, resp.Body.String())
		}
		var raw map[string]any
		if err := json.Unmarshal(resp.Body.Bytes(), &raw); err != nil {
			t.Fatalf("解析 JSON 响应失败：%v", err)
		}
		if raw["balance_partial"] != false || raw["known_balance_accounts"] != float64(0) ||
			raw["unknown_balance_accounts"] != float64(2) || raw["total_cu_remaining"] != float64(0) {
			t.Fatalf("全未知余额 HTTP JSON 契约不符：partial=%v known=%v unknown=%v total=%v",
				raw["balance_partial"], raw["known_balance_accounts"], raw["unknown_balance_accounts"], raw["total_cu_remaining"])
		}
	})

	t.Run("路由端到端_演练模式同样遵循全未知与混合余额覆盖契约", func(t *testing.T) {
		env := newLedgerTestEnv(t)
		env.svc.SetNowFunc(func() time.Time { return now })
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, sync_balance_unavailable, created_at, updated_at) VALUES
			('acc-sim-u1', '演练未公开一', 'su1@example.invalid', 'pro', 'compute', 'active', 0.0, 0.0, TRUE, ?, ?),
			('acc-sim-u2', '演练未公开二', 'su2@example.invalid', 'pro', 'compute', 'active', 0.0, 0.0, TRUE, ?, ?)`,
			ts, ts, ts, ts); err != nil {
			t.Fatal(err)
		}
		resp := env.doJSON(t, http.MethodGet, "/api/ledger/summary?mode=simulation&days=7", nil, true)
		if resp.Code != http.StatusOK {
			t.Fatalf("演练模式 HTTP 状态异常：%d %s", resp.Code, resp.Body.String())
		}
		var raw map[string]any
		if err := json.Unmarshal(resp.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		if raw["balance_partial"] != false || raw["known_balance_accounts"] != float64(0) || raw["unknown_balance_accounts"] != float64(2) {
			t.Fatalf("演练模式全未知契约不符：partial=%v known=%v unknown=%v",
				raw["balance_partial"], raw["known_balance_accounts"], raw["unknown_balance_accounts"])
		}
	})
}
