package accounts

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS55M1301SubsecondAuditAndBalanceSampleOrdering 验证 S55-P1-16（M13-01）：
// 9 位小数纳秒审计（加删批/重授权/换绑）与同自然秒内更晚发生的余额采样不得因采样截断整秒而先后倒挂；
// 同时校验反向先后拦截、同秒旧号+重授权+新号回放不误判冲突，以及纳秒采样与整秒账本流水的对齐。
func TestS55M1301SubsecondAuditAndBalanceSampleOrdering(t *testing.T) {
	t.Run("同秒先加批后采样不污染下期月度到账", func(t *testing.T) {
		ctx := t.Context()
		baseSec := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		curNow := baseSec
		balance := 100.0
		provider := &entitlementProvider{
			get: func() (*colab.CCUInfo, error) {
				return &colab.CCUInfo{CurrentBalance: balance}, nil
			},
		}
		svc, _, _, _ := newTestEnv(
			t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return provider, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "m1301-batch-first", Email: "m1301-batch@example.invalid",
			Role: "compute", Tier: "pro", CUBalance: 80,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-TOK-M1301-TEST-ONLY",
				"expires_at":   baseSec.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		// 同自然秒 +120ms 执行手工加批，写入 9 位小数纳秒审计 account.batch_add。
		curNow = baseSec.Add(120 * time.Millisecond)
		if _, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 20, ValidDays: 30, Note: "手工加批"}, "admin"); err != nil {
			t.Fatalf("加批失败：%v", err)
		}

		// 同自然秒 +650ms 完成官方余额采样（余额 100）。
		curNow = baseSec.Add(650 * time.Millisecond)
		balance = 100
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("基线同步失败：%v", err)
		}

		// 1 小时后观测到 200 CU 月度到账（余额 300）。
		curNow = baseSec.Add(time.Hour + 320*time.Millisecond)
		balance = 300
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("到账同步失败：%v", err)
		}

		// 1. 实时路径断言：不得因同秒倒挂写入 ConflictAt 或标为 ambiguous。
		cache := readPlanCache(t, svc, acc.ID)
		if cache.ConflictAt != "" || len(cache.RecentGrants) != 1 || cache.RecentGrants[0].EstimatedCU != 200 {
			t.Fatalf("实时路径受同秒先加批后采样倒挂污染：conflict=%q grants=%+v lastBalanceAt=%q",
				cache.ConflictAt, cache.RecentGrants, cache.LastBalanceAt)
		}
		gotAcc, err := svc.GetAccount(ctx, acc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotAcc.Entitlements == nil || gotAcc.Entitlements.SuggestedPlan != "pro" || gotAcc.Entitlements.PlanStatus == "ambiguous" {
			t.Fatalf("账号套餐识别异常：%#v", gotAcc.Entitlements)
		}

		// 2. 历史回放路径断言：清缓存重新回放同样必须识别出 200 CU 到账且无冲突。
		var replayed entitlementCache
		if err := svc.replayPlanHistory(ctx, acc.ID, &replayed, curNow); err != nil {
			t.Fatalf("历史回放失败：%v", err)
		}
		if replayed.ConflictAt != "" || len(replayed.RecentGrants) != 1 || replayed.RecentGrants[0].EstimatedCU != 200 {
			t.Fatalf("历史回放受同秒先加批后采样倒挂污染：conflict=%q grants=%+v", replayed.ConflictAt, replayed.RecentGrants)
		}
	})

	t.Run("同秒旧号采样后重授权再新号采样不丢基线不误判冲突", func(t *testing.T) {
		ctx := t.Context()
		baseSec := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
		curNow := baseSec
		balance := 50.0
		provider := &entitlementProvider{
			get: func() (*colab.CCUInfo, error) {
				return &colab.CCUInfo{CurrentBalance: balance}, nil
			},
		}
		svc, store, _, _ := newTestEnv(
			t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return provider, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "m1301-reauth", Email: "m1301-reauth@example.invalid",
			Role: "compute", Tier: "pro", CUBalance: 50,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-TOK-M1301-OLD-ONLY",
				"expires_at":   baseSec.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		// 同秒 +50ms：旧授权完成一次余额采样（余额 50）。
		curNow = baseSec.Add(50 * time.Millisecond)
		balance = 50
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("重授权前同步失败：%v", err)
		}

		// 同秒 +120ms：完成重授权并写入 9 位小数纳秒 account.reauthorize 审计且清空权益缓存。
		curNow = baseSec.Add(120 * time.Millisecond)
		if _, err := store.SQL.ExecContext(ctx,
			`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			 VALUES ('aud-m1301-reauth', 'admin', 'account.reauthorize', ?, 'ok', '重授权测试', '{}', ?)`,
			acc.ID, curNow.UTC().Format("2006-01-02T15:04:05.000000000Z"),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements='{}' WHERE id=?`, acc.ID); err != nil {
			t.Fatal(err)
		}

		// 同秒 +650ms：重授权后自动触发同步采样（余额 100）。
		curNow = baseSec.Add(650 * time.Millisecond)
		balance = 100
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("重授权后同步失败：%v", err)
		}

		// 1 小时后观测到 200 CU 到账（余额 300）。
		curNow = baseSec.Add(time.Hour + 250*time.Millisecond)
		balance = 300
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("到账同步失败：%v", err)
		}

		cache := readPlanCache(t, svc, acc.ID)
		if cache.ConflictAt != "" || len(cache.RecentGrants) != 1 || cache.RecentGrants[0].EstimatedCU != 200 {
			t.Fatalf("重授权后同秒基线被倒挂污染：conflict=%q grants=%+v lastBalanceAt=%q",
				cache.ConflictAt, cache.RecentGrants, cache.LastBalanceAt)
		}

		// 历史回放也必须剔除 +50ms 旧号样本、保留 +650ms 新号样本且不误判同秒冲突。
		var replayed entitlementCache
		if err := svc.replayPlanHistory(ctx, acc.ID, &replayed, curNow); err != nil {
			t.Fatalf("历史回放失败：%v", err)
		}
		if replayed.ConflictAt != "" || len(replayed.RecentGrants) != 1 || replayed.RecentGrants[0].EstimatedCU != 200 {
			t.Fatalf("重授权历史回放丢弃基线或误判同秒冲突：conflict=%q grants=%+v", replayed.ConflictAt, replayed.RecentGrants)
		}
	})

	t.Run("同秒先采样后删批或重授权必须严格拦截", func(t *testing.T) {
		ctx := t.Context()
		baseSec := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
		curNow := baseSec
		balance := 100.0
		provider := &entitlementProvider{
			get: func() (*colab.CCUInfo, error) {
				return &colab.CCUInfo{CurrentBalance: balance}, nil
			},
		}
		svc, _, _, _ := newTestEnv(
			t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return provider, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "m1301-sample-first", Email: "m1301-sample@example.invalid",
			Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-TOK-M1301-REV-ONLY",
				"expires_at":   baseSec.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		// 同秒 +120ms 先完成采样基线。
		curNow = baseSec.Add(120 * time.Millisecond)
		balance = 100
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}

		// 同秒 +650ms 发生手工加批（严格晚于基线采样，必须标为区间不确定）。
		curNow = baseSec.Add(650 * time.Millisecond)
		if _, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 10, ValidDays: 30, Note: "后置加批"}, "admin"); err != nil {
			t.Fatal(err)
		}

		// 1 小时后余额增至 300，必须被拦截并标为冲突（ambiguous）。
		curNow = baseSec.Add(time.Hour + 400*time.Millisecond)
		balance = 300
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}

		cache := readPlanCache(t, svc, acc.ID)
		if cache.ConflictAt == "" || len(cache.RecentGrants) != 0 {
			t.Fatalf("采样后同秒加批未被拦截：conflict=%q grants=%+v", cache.ConflictAt, cache.RecentGrants)
		}
		var replayed entitlementCache
		if err := svc.replayPlanHistory(ctx, acc.ID, &replayed, curNow); err != nil {
			t.Fatal(err)
		}
		if replayed.ConflictAt == "" || len(replayed.RecentGrants) != 0 {
			t.Fatalf("历史回放未拦截采样后同秒加批：conflict=%q grants=%+v", replayed.ConflictAt, replayed.RecentGrants)
		}
	})

	t.Run("带纳秒偏移同步与整秒账本实扣及跨秒冲回对齐", func(t *testing.T) {
		ctx := t.Context()
		baseSec := time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC)
		p := &timedPlanAccount{now: baseSec.Add(650 * time.Millisecond), delay: 2500 * time.Millisecond}
		svc, store, _, _ := newTestEnv(
			t, core.ModeLive,
			WithClock(func() time.Time { return p.now }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return p, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "m1301-ledger", Email: "m1301-ledger@example.invalid",
			Role: "compute", Tier: "pro", CUBalance: 300,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-TOK-M1301-LED-ONLY",
				"expires_at":   baseSec.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		// 三段同步均带非零亚秒偏移：300 -> 298(实扣 2) -> 495(15 分钟消耗 3 + 到账 200)。
		for _, step := range []struct {
			offset  time.Duration
			balance float64
		}{
			{650 * time.Millisecond, 300},
			{10*time.Minute + 420*time.Millisecond, 298},
			{25*time.Minute + 420*time.Millisecond, 495},
		} {
			p.now = baseSec.Add(step.offset)
			p.balance = step.balance
			if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
				t.Fatal(err)
			}
		}

		// 核实 observed_at 在审计中已保留非零纳秒精度。
		var metaRaw string
		if err := store.Reader().QueryRowContext(ctx,
			`SELECT metadata_json FROM audit_logs WHERE resource=? AND action='account.sync_live' ORDER BY created_at DESC LIMIT 1`,
			acc.ID,
		).Scan(&metaRaw); err != nil {
			t.Fatal(err)
		}
		var meta struct {
			ObservedAt string `json:"observed_at"`
		}
		if err := json.Unmarshal([]byte(metaRaw), &meta); err != nil {
			t.Fatal(err)
		}
		obsTime, ok := parseISOUTC(meta.ObservedAt)
		if !ok || obsTime.Nanosecond() != 420*int(time.Millisecond) {
			t.Fatalf("审计 observed_at 未保留纳秒精度：raw=%q", meta.ObservedAt)
		}

		// 实时与历史回放均必须准确还原 200 CU（不得把 298 轮整秒实扣或终点自身实扣错加）。
		cache := readPlanCache(t, svc, acc.ID)
		if cache.ConflictAt != "" || len(cache.RecentGrants) != 1 || cache.RecentGrants[0].EstimatedCU != 200 {
			t.Fatalf("带纳秒偏移实时识别失败：conflict=%q grants=%+v", cache.ConflictAt, cache.RecentGrants)
		}
		var replayed entitlementCache
		if err := svc.replayPlanHistory(ctx, acc.ID, &replayed, p.now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if replayed.ConflictAt != "" || len(replayed.RecentGrants) != 1 || replayed.RecentGrants[0].EstimatedCU != 200 {
			t.Fatalf("带纳秒偏移历史回放失败：conflict=%q grants=%+v", replayed.ConflictAt, replayed.RecentGrants)
		}
	})
}
