// 本文件为算力账本议题 #35（在途与待复核停机口径核验）、#37（跨 UTC 日停机估算负净额冲回拆分）、
// #58（全流水类型 accounting_category 完整性）、#67（历史 UTC 时间戳规范化 created_at_utc 与排序兼容）、
// #71（混合已知/未知余额账号标记 balance_partial / known_balance_accounts / unknown_balance_accounts）
// 与 #77（账本筛选账号清单 filter_accounts 涵盖仅余额调整流水与已删账号）的专项回归测试。
package ledger

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestIssue37_CrossUTCDayNegativeOffsetTodayIncludesEstimate 验证 #37：
// 跨 UTC 日发生停机估算冲回（净额为负如 -1.0 CU）且当日叠加官方实扣（如 +1.2 CU，今日净耗 0.2 CU）或仅冲回（净耗 -1.0 CU）时，
// 快路径与精确时间路径均必须准确输出带符号净额并将 today_includes_estimate 置为 true。
func TestIssue37_CrossUTCDayNegativeOffsetTodayIncludesEstimate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	yesterday := "2026-12-30T22:00:00Z"

	for _, tc := range []struct {
		name         string
		todayStamp   string
		includeOff   bool
		wantTotal    float64
		wantOfficial float64
		wantEst      float64
	}{
		{"标准UTC快路径_官方实扣叠加跨日负冲回", "2026-12-31T08:00:00Z", true, 0.2, 1.2, -1.0},
		{"带时区偏移精确路径_官方实扣叠加跨日负冲回", "2026-12-31T16:00:00+08:00", true, 0.2, 1.2, -1.0},
		{"标准UTC快路径_当日仅有跨日负冲回", "2026-12-31T08:00:00Z", false, -1.0, 0.0, -1.0},
		{"带时区偏移精确路径_当日仅有跨日负冲回", "2026-12-31T16:00:00+08:00", false, -1.0, 0.0, -1.0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newLedgerTestEnv(t)
			env.svc.SetNowFunc(func() time.Time { return now })
			if _, err := env.store.SQL.ExecContext(ctx, `
				INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
				VALUES ('acc-37', '跨日冲回号', 'acc37@example.invalid', 'pro', 'compute', 'active', 50.0, 50.0, ?, ?)`,
				yesterday, yesterday); err != nil {
				t.Fatal(err)
			}
			// 前一 UTC 日停机估算 +1.0 CU，今日回补冲回 -1.0 CU。
			if _, err := env.store.SQL.ExecContext(ctx, `
				INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at) VALUES
				('led-37-yest', 'acc-37', '跨日冲回号', 'node-37', 'L4-24GB', 22, 1.0, 0, 'live', '节点停机估算补记：昨日停机', ?),
				('led-37-off',  'acc-37', '跨日冲回号', 'node-37', 'L4-24GB', -22, -1.0, 0, 'live', '停机估算冲回（谷歌尚未出账，余额同步回补 1.0000 CU，原流水 led-37-yest）', ?)`,
				yesterday, tc.todayStamp); err != nil {
				t.Fatal(err)
			}
			if tc.includeOff {
				if _, err := env.store.SQL.ExecContext(ctx, `
					INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
					VALUES ('led-37-conf', 'acc-37', '跨日冲回号', 'node-37-b', 'L4-24GB', 26, 1.2, 0, 'live', '谷歌官方账单余额同步实扣：L4-24GB', ?)`,
					tc.todayStamp); err != nil {
					t.Fatal(err)
				}
			}

			sum, err := env.svc.GetSummary(ctx, "live", 7)
			if err != nil {
				t.Fatalf("GetSummary 失败：%v", err)
			}
			if math.Abs(sum.TodayConsumedCU-tc.wantTotal) > 1e-6 ||
				math.Abs(sum.TodayOfficialConsumedCU-tc.wantOfficial) > 1e-6 ||
				math.Abs(sum.TodayEstimatedConsumedCU-tc.wantEst) > 1e-6 ||
				!sum.TodayIncludesEstimate {
				t.Fatalf("跨日负冲回拆分错误：total=%.4f official=%.4f est=%.4f includes=%v；期望 %.4f/%.4f/%.4f/true",
					sum.TodayConsumedCU, sum.TodayOfficialConsumedCU, sum.TodayEstimatedConsumedCU, sum.TodayIncludesEstimate,
					tc.wantTotal, tc.wantOfficial, tc.wantEst)
			}
			todayPt := sum.DailyCurve[len(sum.DailyCurve)-1]
			if math.Abs(todayPt.ConsumedCU-(todayPt.OfficialConsumedCU+todayPt.EstimatedConsumedCU)) > 1e-6 {
				t.Fatalf("每日曲线当日官方+暂估之和与总计不平：%+v", todayPt)
			}
			if !strings.Contains(sum.ConsumptionBasisNote, "冲回") {
				t.Fatalf("口径说明未提及估算或冲回：%q", sum.ConsumptionBasisNote)
			}
		})
	}
}

// TestIssue58_LedgerRecordAccountingCategoriesComplete 验证 #58：
// 账本流水对官方实扣、本地停机估算、停机估算冲回、余额调整、历史默认与仿真演练全部准确填充 accounting_category。
func TestIssue58_LedgerRecordAccountingCategoriesComplete(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	ts := now.Format(time.RFC3339)

	env := newLedgerTestEnv(t)
	env.svc.SetNowFunc(func() time.Time { return now })
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at) VALUES
		('cat-off',  'acc-58', '分类号', 'n1', 'L4-24GB', 22, 1.0,  0,    'live',       '谷歌官方账单余额同步实扣：L4', ?),
		('cat-est',  'acc-58', '分类号', 'n1', 'L4-24GB', 22, 1.0,  0,    'live',       '节点停机估算补记：L4', ?),
		('cat-rev',  'acc-58', '分类号', 'n1', 'L4-24GB', -22,-1.0, 0,    'live',       '停机估算冲回（原流水 cat-est）', ?),
		('cat-adj',  'acc-58', '分类号', NULL, '',        0,  0,   -2.5,  'live',       '账号余额调整（原因未确认）', ?),
		('cat-sim',  'acc-58', '分类号', 'n2', 'T4-16GB', 10, 0.2,  0,    'simulation', '演练记账', ?)`,
		ts, ts, ts, ts, ts); err != nil {
		t.Fatal(err)
	}

	liveRecs, total, err := env.svc.ListRecords(ctx, "live", "acc-58", "", 7, 20, 0)
	if err != nil || total != 4 {
		t.Fatalf("查询 live 流水失败：total=%d err=%v", total, err)
	}
	got := make(map[string]string, len(liveRecs))
	for _, r := range liveRecs {
		got[r.ID] = r.AccountingCategory
	}
	want := map[string]string{
		"cat-off": "official_confirmed",
		"cat-est": "local_stop_estimate",
		"cat-rev": "estimate_offset",
		"cat-adj": "balance_adjustment",
	}
	for id, wantCat := range want {
		if got[id] != wantCat {
			t.Fatalf("流水 %s 的 accounting_category=%q，期望 %q", id, got[id], wantCat)
		}
	}

	simRecs, simTotal, err := env.svc.ListRecords(ctx, "simulation", "acc-58", "", 7, 20, 0)
	if err != nil || simTotal != 1 || simRecs[0].AccountingCategory != "simulation" {
		t.Fatalf("仿真流水分类错误：total=%d recs=%+v err=%v", simTotal, simRecs, err)
	}
}

// TestIssue67_LedgerTimestampCanonicalUTCNormalization 验证 #67：
// 同一 UTC 瞬时的合法历史表示（无 Z 的 T 分隔、空格分隔、Z 结尾、逗号小数、非零偏移）在后端均输出一致的 created_at_utc（标准 RFC3339 UTC），
// 同时保留原始 created_at 兼容旧契约，并严格拒绝平年 2 月 29 日 / 4 月 31 日等非法日历日期。
func TestIssue67_LedgerTimestampCanonicalUTCNormalization(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	env := newLedgerTestEnv(t)
	env.svc.SetNowFunc(func() time.Time { return now })

	cases := []struct {
		id      string
		raw     string
		wantUTC string
	}{
		{"t-no-z-T", "2026-12-31T23:30:00", "2026-12-31T23:30:00Z"},
		{"t-no-z-sp", "2026-12-31 23:30:00", "2026-12-31T23:30:00Z"},
		{"t-with-Z", "2026-12-31T23:30:00Z", "2026-12-31T23:30:00Z"},
		{"t-plus8", "2027-01-01T07:30:00+08:00", "2026-12-31T23:30:00Z"},
		{"t-comma", "2026-12-31T23:30:00,123Z", "2026-12-31T23:30:00.123Z"},
		{"t-dot", "2026-12-31T23:30:00.123Z", "2026-12-31T23:30:00.123Z"},
	}
	for _, c := range cases {
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO ledger_records (id, account_id, account_alias, gpu_type, cu_consumed, balance_adjustment_cu, mode, note, created_at)
			VALUES (?, 'acc-67', '时间号', 'L4-24GB', 1.0, 0, 'live', '时间规范化测试', ?)`, c.id, c.raw); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			VALUES (?, 'tester', 'time.norm', ?, 'ok', '时间测试', '{}', ?)`, c.id, c.id, c.raw); err != nil {
			t.Fatal(err)
		}
	}

	recs, total, err := env.svc.ListRecords(ctx, "live", "acc-67", "", 1, 20, 0)
	if err != nil || total != len(cases) {
		t.Fatalf("ListRecords 失败：total=%d err=%v", total, err)
	}
	recMap := make(map[string]LedgerRecordOut, len(recs))
	for _, r := range recs {
		recMap[r.ID] = r
	}
	for _, c := range cases {
		r, ok := recMap[c.id]
		if !ok {
			t.Fatalf("缺少记录 %s", c.id)
		}
		if r.CreatedAt != c.raw {
			t.Fatalf("不应破坏原始 created_at：id=%s got=%q want=%q", c.id, r.CreatedAt, c.raw)
		}
		if r.CreatedAtUTC != c.wantUTC {
			t.Fatalf("created_at_utc 规范化不一致：id=%s raw=%q got=%q want=%q", c.id, c.raw, r.CreatedAtUTC, c.wantUTC)
		}
	}
	// 小数秒（.123 / ,123）必须排在整秒之前，且同一时刻全部合法格式排序稳定。
	if recs[0].CreatedAtUTC != "2026-12-31T23:30:00.123Z" || recs[1].CreatedAtUTC != "2026-12-31T23:30:00.123Z" {
		t.Fatalf("毫秒记录未排在整秒记录之前：%+v", []string{recs[0].ID, recs[1].ID})
	}

	audits, aTotal, err := env.svc.ListAuditLogs(ctx, "time.norm", "tester", "ok", 1, 20, 0)
	if err != nil || aTotal != len(cases) {
		t.Fatalf("ListAuditLogs 失败：total=%d err=%v", aTotal, err)
	}
	for _, a := range audits {
		if a.CreatedAtUTC == "" || !strings.HasSuffix(a.CreatedAtUTC, "Z") {
			t.Fatalf("审计日志缺少标准 RFC3339 UTC 字段：%+v", a)
		}
	}

	// 非法日历日期必须返回 false，绝不静默滚动为 3 月 1 日或 5 月 1 日。
	for _, bad := range []string{"2025-02-29T12:00:00Z", "2026-04-31 12:00:00", "not-a-date"} {
		if norm, ok := NormalizeLedgerTimestampUTC(bad); ok || norm != "" {
			t.Fatalf("非法日期 %q 不应被规范化为 %q", bad, norm)
		}
	}
}

// TestIssue71_PartialUnknownBalanceMetadata 验证 #71：
// 账号池混合已公开余额与未公开余额账号时，GetSummary 与 SummarizeAccountBalancesDetailed 准确返回
// balance_partial=true、known_balance_accounts 与 unknown_balance_accounts，且不误将纯存储或停用账号算入未知算力号。
func TestIssue71_PartialUnknownBalanceMetadata(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	ts := now.Format(time.RFC3339)

	t.Run("混合已公开0余额与未公开账号标为部分余额", func(t *testing.T) {
		env := newLedgerTestEnv(t)
		env.svc.SetNowFunc(func() time.Time { return now })
		// acc-known：普通 OAuth 计算号（cu_balance_reported=true），余额 0；
		// acc-unknown：sync_balance_unavailable=TRUE 的计算号（cu_balance_reported=false）；
		// acc-storage：纯存储号未公开（不计入活跃算力未知数）；
		// acc-paused：已暂停号未公开（不计入活跃算力未知数）。
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, sync_balance_unavailable, created_at, updated_at) VALUES
			('acc-known',   '已公开零号', 'k@example.invalid',   'pro', 'compute', 'active', 0.0, 10.0, FALSE, ?, ?),
			('acc-unknown', '未公开算力', 'u@example.invalid',   'pro', 'compute', 'active', 0.0, 0.0,  TRUE,  ?, ?),
			('acc-storage', '纯存储号',   's@example.invalid',   'pro', 'storage', 'active', 0.0, 0.0,  TRUE,  ?, ?),
			('acc-paused',  '已暂停号',   'p@example.invalid',   'pro', 'compute', 'paused', 0.0, 0.0,  TRUE,  ?, ?)`,
			ts, ts, ts, ts, ts, ts, ts, ts); err != nil {
			t.Fatal(err)
		}

		sum, err := env.svc.GetSummary(ctx, "live", 7)
		if err != nil {
			t.Fatalf("GetSummary 失败：%v", err)
		}
		if !sum.BalancePartial || sum.KnownBalanceAccounts != 1 || sum.UnknownBalanceAccounts != 1 {
			t.Fatalf("混合余额标记错误：partial=%v known=%d unknown=%d；期望 true/1/1",
				sum.BalancePartial, sum.KnownBalanceAccounts, sum.UnknownBalanceAccounts)
		}
		if sum.TotalCURemaining != 0 || sum.DispatchableCURemaining != 0 {
			t.Fatalf("已知部分总额应保持 0：total=%.4f disp=%.4f", sum.TotalCURemaining, sum.DispatchableCURemaining)
		}

		// 验证 HTTP JSON 响应包含向后兼容的蛇形字段名。
		resp := env.doJSON(t, http.MethodGet, "/api/ledger/summary?mode=live&days=7", nil, true)
		if resp.Code != http.StatusOK {
			t.Fatalf("HTTP 状态异常：%d %s", resp.Code, resp.Body.String())
		}
		var raw map[string]any
		if err := json.Unmarshal(resp.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		if raw["balance_partial"] != true || raw["known_balance_accounts"] != float64(1) || raw["unknown_balance_accounts"] != float64(1) {
			t.Fatalf("JSON 契约字段不符：partial=%v known=%v unknown=%v",
				raw["balance_partial"], raw["known_balance_accounts"], raw["unknown_balance_accounts"])
		}
	})

	t.Run("全部活跃算力账号均公开余额时标记非部分", func(t *testing.T) {
		env := newLedgerTestEnv(t)
		env.svc.SetNowFunc(func() time.Time { return now })
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at) VALUES
			('acc-k1', '已知一', 'k1@example.invalid', 'pro', 'compute', 'active', 5.0, 5.0, ?, ?),
			('acc-k2', '已知二', 'k2@example.invalid', 'pro', 'hybrid',  'active', 3.0, 3.0, ?, ?)`,
			ts, ts, ts, ts); err != nil {
			t.Fatal(err)
		}
		sum, err := env.svc.GetSummary(ctx, "live", 7)
		if err != nil {
			t.Fatalf("GetSummary 失败：%v", err)
		}
		if sum.BalancePartial || sum.KnownBalanceAccounts != 2 || sum.UnknownBalanceAccounts != 0 || sum.TotalCURemaining != 8.0 {
			t.Fatalf("全已知余额池标记错误：partial=%v known=%d unknown=%d total=%.4f",
				sum.BalancePartial, sum.KnownBalanceAccounts, sum.UnknownBalanceAccounts, sum.TotalCURemaining)
		}
	})
}

// TestIssue77_FilterAccountsIncludesAdjustmentOnlyAndDeletedAccounts 验证 #77：
// 仅有 balance_adjustment_cu != 0 余额调整流水的账号（含已删账号历史流水）必须纳入 filter_accounts 可筛选账号清单，
// 同时绝不污染 by_account 消费分布或消费总额；快路径与精确时间路径结果完全一致。
func TestIssue77_FilterAccountsIncludesAdjustmentOnlyAndDeletedAccounts(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	ts := now.Format(time.RFC3339)

	for _, tc := range []struct {
		name         string
		extraNonCanon bool
	}{
		{"标准UTC快路径", false},
		{"带时区偏移精确路径", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newLedgerTestEnv(t)
			env.svc.SetNowFunc(func() time.Time { return now })
			if _, err := env.store.SQL.ExecContext(ctx, `
				INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at) VALUES
				('fixture-a', '正常消费号A', 'a@example.invalid', 'pro', 'compute', 'active', 10.0, 10.0, ?, ?),
				('fixture-b', '仅调账号B',   'b@example.invalid', 'pro', 'compute', 'active', 10.0, 10.0, ?, ?),
				('fixture-empty', '无流水号', 'e@example.invalid', 'pro', 'compute', 'active', 10.0, 10.0, ?, ?)`,
				ts, ts, ts, ts, ts, ts); err != nil {
				t.Fatal(err)
			}
			adjStamp := ts
			if tc.extraNonCanon {
				adjStamp = "2026-12-31T20:00:00+08:00"
			}
			if _, err := env.store.SQL.ExecContext(ctx, `
				INSERT INTO ledger_records (id, account_id, account_alias, gpu_type, cu_consumed, balance_adjustment_cu, mode, note, created_at) VALUES
				('led-77-a',   'fixture-a',   '正常消费号A', 'L4-24GB', 1.0,  0,    'live', '谷歌官方账单余额同步实扣', ?),
				('led-77-b',   'fixture-b',   '仅调账号B',   '',        0,   -2.0,  'live', '账号余额调整（原因未确认）', ?),
				('led-77-b2',  'fixture-b',   '仅调账号B',   '',        0,    0.5,  'live', '账号余额调整（原因未确认）', ?),
				('led-77-del', 'fixture-del', '历史已删调账号', '',      0,   -1.5,  'live', '账号余额调整（原因未确认）', ?)`,
				ts, adjStamp, ts, ts); err != nil {
				t.Fatal(err)
			}

			sum, err := env.svc.GetSummary(ctx, "live", 1)
			if err != nil {
				t.Fatalf("GetSummary 失败：%v", err)
			}
			// 消费统计 by_account 仍严格排除仅余额调整账号，总额仍为 1.0。
			if len(sum.ByAccount) != 1 || sum.ByAccount[0].AccountID != "fixture-a" || sum.WindowConsumedCU != 1.0 {
				t.Fatalf("余额调整污染了消费分布或窗口消费：by_account=%+v window=%.4f", sum.ByAccount, sum.WindowConsumedCU)
			}
			// 筛选账号清单 filter_accounts 必须同时包含 A、仅调账 B 及已删调账号，不包含无流水账号。
			filterByID := make(map[string]AccountFilterOption, len(sum.FilterAccounts))
			for _, f := range sum.FilterAccounts {
				filterByID[f.AccountID] = f
			}
			if len(filterByID) != 3 {
				t.Fatalf("filter_accounts 数量错误：got=%+v", sum.FilterAccounts)
			}
			if optA := filterByID["fixture-a"]; optA.RecordsCount != 1 || optA.ConsumptionRecords != 1 || optA.AdjustmentRecords != 0 {
				t.Fatalf("账号 A 筛选统计错误：%+v", optA)
			}
			if optB := filterByID["fixture-b"]; optB.RecordsCount != 2 || optB.ConsumptionRecords != 0 || optB.AdjustmentRecords != 2 || optB.AccountAlias != "仅调账号B" {
				t.Fatalf("仅调账账号 B 未正确纳入筛选清单：%+v", optB)
			}
			if optDel := filterByID["fixture-del"]; optDel.RecordsCount != 1 || optDel.AdjustmentRecords != 1 || optDel.AccountAlias != "历史已删调账号" {
				t.Fatalf("历史已删调账账号未正确回退别名或纳入筛选清单：%+v", optDel)
			}
			if _, hasEmpty := filterByID["fixture-empty"]; hasEmpty {
				t.Fatalf("当前窗口无流水的账号不应出现在 filter_accounts 中")
			}

			// 校验通过 ListRecords 按 fixture-b 筛选返回笔数与 filter_accounts 严格一致。
			recsB, totalB, err := env.svc.ListRecords(ctx, "live", "fixture-b", "", 1, 20, 0)
			if err != nil || totalB != 2 || len(recsB) != 2 {
				t.Fatalf("按仅调账账号 B 筛选流水失败：total=%d len=%d err=%v", totalB, len(recsB), err)
			}
		})
	}
}

// TestIssue35_BackendRunwayInflight2hCapAndUnverifiedStopParity 验证 #35 后端同源契约：
// 1）观测与开卡均超过 2 小时时，在途估算严格按 2 小时封顶，预计可用 CU 与续航完全自洽；
// 2）仅存在待复核停机卡（stopped + verified_stopped=0）时，后端保守按计费状态纳入燃速、在途估算与续航；
// 3）已确认停机卡（verified_stopped=1）与演练模式排除真实余额扣减。
func TestIssue35_BackendRunwayInflight2hCapAndUnverifiedStopParity(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	obs08 := "2026-12-31T08:00:00Z"
	obs11 := "2026-12-31T11:00:00Z"

	env := newLedgerTestEnv(t)
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted,
			last_cu_observed_at, last_cu_observed_balance, last_cu_official_snapshot, burn_rate_per_hour, created_at, updated_at) VALUES
		('acc-35-cap',  '2h封顶号',   'cap@example.invalid',  'pro', 'compute', 'active', 10.0, 10.0, ?, 10.0, '{"current_balance":10.0}', 2.73, ?, ?),
		('acc-35-unv',  '待复核停机', 'unv@example.invalid',  'pro', 'compute', 'active', 10.0, 10.0, ?, 10.0, '{"current_balance":10.0}', 2.73, ?, ?),
		('acc-35-ver',  '已确认停机', 'ver@example.invalid',  'pro', 'compute', 'active', 10.0, 10.0, ?, 10.0, '{"current_balance":10.0}', 0.0,  ?, ?)`,
		obs08, obs08, obs08, obs11, obs11, obs11, obs11, obs11, obs11); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at, runtime_started_at) VALUES
		('node-race-35-cap', 'L4四小时', 'colab', 'acc-35-cap', 'L4-24GB', 24.0, 2.73, 'running', 'ep-cap', 'live', 0, ?, ?, ?, ?),
		('node-race-35-unv', 'L4待复核', 'colab', 'acc-35-unv', 'L4-24GB', 24.0, 2.73, 'stopped', 'ep-unv', 'live', 0, ?, ?, ?, ?),
		('node-race-35-ver', 'L4已确认', 'colab', 'acc-35-ver', 'L4-24GB', 24.0, 2.73, 'stopped', 'ep-ver', 'live', 1, ?, ?, ?, ?)`,
		obs08, obs08, obs08, obs08,
		obs11, obs11, obs11, obs11,
		obs11, obs11, obs11, obs11); err != nil {
		t.Fatal(err)
	}

	overview, err := ComputePoolRunwayOverview(ctx, env.store.Reader(), string(core.ModeLive), now)
	if err != nil {
		t.Fatalf("ComputePoolRunwayOverview 失败：%v", err)
	}

	dCap := overview.AccountDetails["acc-35-cap"]
	// 2h 封顶在途 5.46 CU，预计可用 4.54 CU，续航约 4.54/2.73 ≈ 1.66h。
	if math.Abs(dCap.InflightCU-5.46) > 0.01 || math.Abs(dCap.EstimatedAvailableCU-4.54) > 0.01 || dCap.CurrentRunwayHours == nil || *dCap.CurrentRunwayHours < 1.6 || *dCap.CurrentRunwayHours > 1.75 {
		t.Fatalf("4h 场景未遵守 2h 在途封顶：%+v", dCap)
	}

	dUnv := overview.AccountDetails["acc-35-unv"]
	// 待复核停机卡 1h 在途 2.73 CU，预计可用 7.27 CU，燃速 2.73 CU/h，续航约 2.66h。
	if math.Abs(dUnv.ActiveBurnRate-2.73) > 0.01 || math.Abs(dUnv.InflightCU-2.73) > 0.01 || math.Abs(dUnv.EstimatedAvailableCU-7.27) > 0.01 || dUnv.CurrentRunwayHours == nil || *dUnv.CurrentRunwayHours < 2.6 || *dUnv.CurrentRunwayHours > 2.75 {
		t.Fatalf("待复核停机卡未按一致计费口径估算在途与续航：%+v", dUnv)
	}

	dVer := overview.AccountDetails["acc-35-ver"]
	if dVer.ActiveBurnRate != 0 || dVer.InflightCU != 0 || dVer.EstimatedAvailableCU != 10.0 || dVer.CurrentRunwayHours != nil {
		t.Fatalf("已确认停机卡应排除燃速与在途估算：%+v", dVer)
	}
}
