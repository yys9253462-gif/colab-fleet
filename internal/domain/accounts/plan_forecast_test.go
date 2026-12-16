package accounts

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func planAt(t *testing.T, samples entitlementCache, manual string, now time.Time) map[string]any {
	t.Helper()
	a := AccountOut{Role: "compute"}
	b, err := json.Marshal(samples)
	if err != nil {
		t.Fatal(err)
	}
	a.applyEntitlements("live", string(b), manual, now)
	return rightsOf(t, a)
}
func samplePlan(c entitlementCache, now time.Time, balance, rate float64) entitlementCache {
	info := &colab.CCUInfo{CurrentBalance: balance, ConsumptionRateHourly: rate}
	if rate > 0 {
		info.AssignmentsCount = 1
	}
	return decodeEntitlements(c.observe(info, now, false))
}

func TestPlan48SingleAndCalendar(t *testing.T) {
	for name, n := range map[string]float64{"plus": 50, "pro": 200, "ultra_5x": 1000, "ultra_20x": 2000} {
		t.Run(name, func(t *testing.T) {
			now := time.Date(2028, 1, 31, 12, 0, 0, 0, time.UTC)
			start := samplePlan(entitlementCache{}, now.Add(-time.Hour), 2000, 0)
			base := planAt(t, start, "", now)
			if base["plan_status"] != "insufficient" || base["next_grant_at"] != nil || base["suggested_plan"] != nil {
				t.Fatalf("首次余额不应判档 %v", base)
			}
			c := samplePlan(start, now, 2000+n, 0)
			v := planAt(t, c, "", now)
			if v["suggested_plan"] != name || v["plan_confidence"] != "initial" || v["google_ai_plan"] != nil || v["next_grant_at"] != nil || v["plan_reason"] == nil {
				t.Fatalf("首次仅初判 %v", v)
			}
			feb := time.Date(2028, 2, 29, 12, 0, 0, 0, time.UTC)
			c = samplePlan(c, feb.Add(-time.Hour), 35, 0)
			c = samplePlan(c, feb, 35+n, 0)
			v = planAt(t, c, "", feb)
			if v["matched_months"] != float64(2) || v["plan_confidence"] != "high" || v["next_grant_cu"] != n || v["next_grant_at"] != "2028-03-31T12:00:00Z" || v["google_ai_plan"] != nil {
				t.Fatalf("月底自然月预测 %v", v)
			}
			if v := planAt(t, c, name, feb); v["plan_confidence"] != "manual" || v["suggested_plan"] != nil || v["next_grant_cu"] != n {
				t.Fatal("手动档位一致时可显示到账预测", v)
			}
			if v := planAt(t, c, "none", feb); v["google_ai_plan"] != "none" || v["next_grant_cu"] != nil || v["plan_confidence"] != "manual" {
				t.Fatal("手动冲突不应覆盖或预测", v)
			}
		})
	}
}
func TestPlan48UsageAndInterference(t *testing.T) {
	now := time.Date(2026, 1, 10, 8, 0, 0, 0, time.UTC)
	c := samplePlan(entitlementCache{}, now.Add(-30*time.Minute), 153.50, 14)
	c = samplePlan(c, now.Add(-15*time.Minute), 150, 14)
	for _, x := range []struct {
		name          string
		balance, rate float64
		wait          time.Duration
		want          bool
	}{
		{"连续费率", 1146.50, 14, 0, true}, {"费率变化", 1146.50, 8, 0, false}, {"长期缺样", 1146.50, 14, 24 * time.Hour, false}, {"非标准充值", 199, 14, 0, false}, {"余额下降", 140, 14, 0, false},
	} {
		t.Run(x.name, func(t *testing.T) {
			next := now.Add(x.wait)
			v := planAt(t, samplePlan(c, next, x.balance, x.rate), "", next)
			if x.want {
				if v["suggested_plan"] != "ultra_5x" || v["plan_confidence"] != "initial" {
					t.Fatal(v)
				}
				e := v["plan_evidence"].([]any)[0].(map[string]any)
				if e["net_cu"] != 996.5 || e["usage_cu"] != 3.5 || e["estimated_cu"] != 1000.0 || e["usage_estimated"] != true {
					t.Fatal(e)
				}
			} else if v["suggested_plan"] != nil || v["next_grant_at"] != nil || v["plan_confidence"] != "unknown" {
				t.Fatal(v)
			}
		})
	}
}
func TestPlan48ChangeOverdueAndConflicts(t *testing.T) {
	jan := time.Date(2026, 1, 20, 3, 0, 0, 0, time.UTC)
	add := func(c entitlementCache, at time.Time, n float64) entitlementCache {
		return samplePlan(samplePlan(c, at.Add(-time.Hour), 0, 0), at, n, 0)
	}
	c := add(entitlementCache{}, jan, 200)
	feb := jan.AddDate(0, 1, 0)
	high := add(c, feb, 200)
	for _, tc := range []struct {
		label string
		cache entitlementCache
		at    time.Time
		want  string
	}{
		{"升级", add(c, feb, 1000), feb, "upgraded"},
		{"降级", add(add(entitlementCache{}, jan, 1000), feb, 200), feb, "downgraded"},
		{"可能停订", samplePlan(high, feb.AddDate(0, 1, 5), 150, 0), feb.AddDate(0, 1, 5), "overdue"},
		{"失联", high, feb.AddDate(0, 1, 5), "stale"},
		{"反复加款", add(high, feb.AddDate(0, 0, 1), 200), feb.AddDate(0, 0, 1), "ambiguous"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			v := planAt(t, tc.cache, "", tc.at)
			if v["plan_status"] != tc.want || v["next_grant_at"] != nil || v["plan_reason"] == nil {
				t.Fatal(v)
			}
			if tc.want == "upgraded" || tc.want == "downgraded" {
				if v["plan_confidence"] != "initial" || v["suggested_plan"] == nil {
					t.Fatal(v)
				}
			} else if v["suggested_plan"] != nil {
				t.Fatal(v)
			}
		})
	}
}

func TestPlan48HistoryBackfill(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	s, st, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	ctx := t.Context()
	for j, kind := range []string{"clean", "bridge", "estimate", "adjust", "manual", "owner", "conflicting"} {
		id := fmt.Sprintf("fixture-%d", j)
		if _, err := st.SQL.Exec("INSERT INTO accounts(id,alias,email,role,status,cu_balance,created_at,updated_at) VALUES(?,?,?,'compute','active',77,?,?)", id, id, id+"@example.invalid", formatISOUTC(now.AddDate(0, 0, -80)), formatISOUTC(now)); err != nil {
			t.Fatal(err)
		}
		audit := func(at time.Time, action string, amount float64) {
			m := fmt.Sprintf("{\"current_balance\":%.4f,\"consumption_rate_hourly\":0,\"assignments_count\":0}", amount)
			if _, e := st.SQL.Exec("INSERT INTO audit_logs(id,actor,action,resource,status,metadata_json,created_at) VALUES(?,?,?,?,'ok',?,?)", fmt.Sprintf("%s-%s-%d-%.2f", id, action, at.Unix(), amount), "fixture", action, id, m, formatISOUTC(at)); e != nil {
				t.Fatal(e)
			}
		}
		for i := 1; i >= 0; i-- {
			at := now.AddDate(0, 0, -1-30*i)
			audit(at.Add(-time.Hour), "account.sync_live", 150)
			bal := 350.0
			if kind == "bridge" || kind == "estimate" || kind == "adjust" {
				bal = 346.5
				note := LiveBalanceSyncLedgerNotePrefix
				adj := 0
				if kind == "estimate" {
					note = settlementNotePrefix
				}
				if kind == "adjust" {
					adj = -1
				}
				if _, e := st.SQL.Exec("INSERT INTO ledger_records(id,account_id,gpu_type,node_id,cu_consumed,balance_adjustment_cu,note,created_at) VALUES(?,?,'G4','test-node',3.5,?,?,?)", fmt.Sprintf("cost-%d-%d", j, i), id, adj, note, formatISOUTC(at.Add(-30*time.Minute))); e != nil {
					t.Fatal(e)
				}
			}
			if kind == "manual" {
				audit(at.Add(-time.Minute), "account.batch_add", 0)
			}
			if kind == "conflicting" {
				audit(at, "account.sync_live", 300)
			}
			audit(at, "account.sync_live", bal)
		}
		if kind == "owner" {
			audit(now.Add(-time.Hour), "account.registered_email_changed", 0)
		}
	}
	for range 2 {
		if err := s.refreshDueEntitlements(ctx); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.ListAccounts(ctx)
	if err != nil || len(list.Items) != 7 {
		t.Fatal(err)
	}
	for _, v := range list.Items {
		r := rightsOf(t, v)
		one, e := s.GetAccount(ctx, v.ID)
		if e != nil {
			t.Fatal(e)
		}
		if rightsOf(t, *one)["plan_status"] != r["plan_status"] || v.CUBalance != 77 {
			t.Fatal("列表详情不一致或改动了余额")
		}
		if v.ID == "fixture-0" || v.ID == "fixture-1" {
			if r["plan_confidence"] != "high" || r["suggested_plan"] != "pro" || r["next_grant_cu"] != 200.0 || r["matched_months"] != 2.0 {
				t.Errorf("回填失败 %s %v", v.ID, r)
				continue
			}
			if v.ID == "fixture-1" {
				ev := r["plan_evidence"].([]any)[0].(map[string]any)
				if ev["usage_estimated"] != false || ev["usage_cu"] != 3.5 {
					t.Fatal("独立区间实扣未使用", ev)
				}
			}
		} else if r["suggested_plan"] != nil || r["plan_confidence"] != "unknown" {
			t.Errorf("不可信记录被采信 %s %v", v.ID, r)
		}
	}
	var count int
	if err := st.Reader().QueryRow("SELECT count(*) FROM ledger_records").Scan(&count); err != nil || count != 6 {
		t.Fatal("推断写入了账单")
	}
	var b string
	if err := st.Reader().QueryRow("SELECT colab_entitlements FROM accounts WHERE id='fixture-0'").Scan(&b); err != nil || strings.Contains(b, "test-node") {
		t.Fatal("缓存不应包含节点")
	}
}

func TestPlan48SyncAndIdleShareHistory(t *testing.T) {
	now := time.Now().UTC().AddDate(0, -2, 0).Truncate(time.Second)
	reply := &colab.CCUInfo{CurrentBalance: 150}
	provider := &entitlementProvider{get: func() (*colab.CCUInfo, error) { return reply, nil }}
	s, st, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }), WithColabClientFactory(func(string) (ColabAPI, error) { return provider, nil }))
	ctx := t.Context()
	acc, err := s.CreateAccount(ctx, AccountCreateInput{Alias: "演练", Email: "test-plan@example.invalid", Tier: "free", Role: "compute", CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().Add(100 * 24 * time.Hour).Format(time.RFC3339)}}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	sync := func() {
		t.Helper()
		if _, err = s.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
	}
	sync()
	if _, err = st.SQL.Exec("INSERT INTO ledger_records(id,account_id,gpu_type,node_id,cu_consumed,note,created_at) VALUES('intermediate',?,'G4','test',3.5,?,?)", acc.ID, LiveBalanceSyncLedgerNotePrefix, formatISOUTC(now.Add(20*time.Minute))); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	reply.CurrentBalance = 1146.5
	sync()
	a, err := s.GetAccount(ctx, acc.ID)
	if err != nil || rightsOf(t, *a)["suggested_plan"] != "ultra_5x" {
		t.Fatal("新观察未结合中间的账本实扣")
	}
	now = now.AddDate(0, 0, 29)
	reply.CurrentBalance = 25
	if err = s.refreshEntitlement(ctx, acc.ID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	reply.CurrentBalance = 1025
	if err = s.refreshEntitlement(ctx, acc.ID); err != nil {
		t.Fatal(err)
	}
	a, err = s.GetAccount(ctx, acc.ID)
	if err != nil || rightsOf(t, *a)["plan_confidence"] != "high" || a.CUBalance != 1146.5 {
		t.Fatal("闲置观察丢失消费证据或影响原有余额")
	}
	now = now.AddDate(0, 0, 1)
	reply.CurrentBalance = 1025
	sync()
	a, err = s.GetAccount(ctx, acc.ID)
	if err != nil || rightsOf(t, *a)["plan_confidence"] != "high" {
		t.Fatal("重复观察不应清除前次结论")
	}
}

func TestPlan48ClockAndBoundary(t *testing.T) {
	first := time.Date(2026, 1, 31, 16, 0, 0, 0, time.UTC)
	c := samplePlan(samplePlan(entitlementCache{}, first.Add(-time.Hour), 0, 0), first, 200, 0)
	second := time.Date(2026, 3, 1, 1, 0, 0, 0, time.UTC)
	next := samplePlan(samplePlan(c, second.Add(-time.Hour), 0, 0), second, 200, 0)
	if got := planAt(t, next, "", second)["next_grant_at"]; got != "2026-04-01T01:00:00Z" {
		t.Errorf("跨月迟到不能跳过下一期 %v", got)
	}
	reset := samplePlan(c, first, 0, 0)
	if got := planAt(t, reset, "", first); got["suggested_plan"] != nil {
		t.Error("同秒冲突未清理")
	}
	reset = samplePlan(reset, first.Add(time.Minute), 200, 0)
	if got := planAt(t, reset, "", first.Add(time.Minute)); got["suggested_plan"] != nil || len(reset.RecentGrants) != 0 {
		t.Error("同秒冲突仍被作为基线")
	}
	now := time.Now().UTC()
	s, _, _, _ := newTestEnv(t, core.ModeLive)
	raw := s.observeEntitlements(t.Context(), "rebinding", entitlementCache{VerifyOwner: true}, &colab.CCUInfo{BalanceUnavailable: true}, now, false)
	if decodeEntitlements(raw).PlanHistory == 0 {
		t.Error("换绑后余额不可见时没有切断旧审计")
	}
}
func TestPlan48BackfillFairness(t *testing.T) {
	s, st, _, _ := newTestEnv(t, core.ModeLive)
	for i := 0; i <= 64; i++ {
		id := fmt.Sprintf("busy-%02d", i)
		raw := "{\"verify_owner\":true}"
		if i == 64 {
			raw = "{\"hardware_status\":\"unavailable\"}"
		}
		if _, err := st.SQL.Exec("INSERT INTO accounts(id,alias,email,created_at,updated_at,colab_entitlements) VALUES(?,?,?,'2026-01-01','2026-01-01',?)", id, id, id+"@example.invalid", raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.backfillPlans(t.Context()); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := st.Reader().QueryRow("SELECT colab_entitlements FROM accounts WHERE id='busy-64'").Scan(&raw); err != nil || decodeEntitlements(raw).PlanHistory == 0 {
		t.Fatal("64 个待核账号挡住其余账号", err)
	}
}

func TestPlan48IdleLegacyAndManyDebits(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	s, st, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	for i, n := range []float64{100, 300} {
		_, err := st.SQL.Exec("INSERT INTO audit_logs(id,actor,action,resource,status,metadata_json,created_at) VALUES(?,'test','account.sync_live','legacy','ok',?,?)", fmt.Sprintf("old-%d", i), fmt.Sprintf("{\"current_balance\":%.0f}", n), formatISOUTC(now.AddDate(0, 0, -31).Add(time.Duration(i-1)*time.Hour)))
		if err != nil {
			t.Fatal(err)
		}
	}
	balance := 500.0
	c := entitlementCache{LastReportedBalance: &balance, LastBalanceAt: formatISOUTC(now), IncreaseAt: formatISOUTC(now), IncreaseCU: 200}
	if err := s.replayPlanHistory(ctx, "legacy", &c, now); err != nil {
		t.Fatal(err)
	}
	if got := planAt(t, c, "", now); got["matched_months"] != 2.0 || got["suggested_plan"] != "pro" {
		t.Errorf("旧版最新闲置观察丢失 %v", got)
	}
	if _, err := st.SQL.Exec("WITH RECURSIVE seq(k) AS (SELECT 1 UNION ALL SELECT k+1 FROM seq WHERE k<24001) INSERT INTO ledger_records(id,account_id,gpu_type,cu_consumed,mode,note,created_at) SELECT 'test-'||k,'legacy','G4',1,'live',?,? FROM seq", LiveBalanceSyncLedgerNotePrefix, formatISOUTC(now.AddDate(0, 0, -62))); err != nil {
		t.Fatal(err)
	}
	var b entitlementCache
	if err := s.replayPlanHistory(ctx, "legacy", &b, now); err != nil || len(b.RecentGrants) != 1 {
		t.Fatal("观察区间外的流水不应阻断匹配", err)
	}
}

func TestPlan48MissedDateNeedsTwoPeriods(t *testing.T) {
	at := time.Date(2026, 4, 4, 0, 0, 0, 0, time.UTC)
	c := samplePlan(samplePlan(entitlementCache{}, at.Add(-time.Hour), 0, 0), at, 1000, 0)
	later := at.AddDate(0, 1, 4)
	c = samplePlan(c, later, 100, 0)
	if v := planAt(t, c, "", later); v["plan_status"] == "overdue" || v["suggested_plan"] != nil {
		t.Fatal("没有建立周期时不能提示可能停订")
	}
}
func TestPlan48MonthEndAndEstimatedConfidence(t *testing.T) {
	at := time.Date(2029, 1, 31, 4, 0, 0, 0, time.UTC)
	var c entitlementCache
	for _, when := range []time.Time{at.AddDate(0, -1, 0), at} {
		c = samplePlan(c, when.Add(-15*time.Minute), 15, 14)
		c = samplePlan(c, when, 1011.50, 14)
	}
	v := planAt(t, c, "", at)
	if v["plan_confidence"] != "initial" || v["next_grant_at"] != "2029-02-28T04:00:00Z" || v["next_grant_cu"] != 1000.0 {
		t.Fatal("估算消耗不可升高可信，月底应取最后一天", v)
	}
}
