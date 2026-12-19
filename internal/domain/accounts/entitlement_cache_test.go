package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestGPUFilterEvidence(t *testing.T) {
	now := time.Now().UTC()
	at := now.Format(time.RFC3339)
	priority := []string{"H100-80GB", "A100-40GB", "A100-80GB", "G4-Blackwell-96GB", "L4-24GB", "T4-16GB"}
	for _, tc := range []struct {
		label           string
		allowed, denied []string
		status, stamp   string
		want            []string
	}{
		{"可用表缺少H100仍放行", []string{"T4", "L4", "A100", "G4"}, nil, "ok", at, priority},
		{"冲突时否定优先", []string{"H100", "A100"}, []string{"H100"}, "ok", at, priority[1:]},
		{"只有负表", nil, []string{"H100"}, "ok", at, priority[1:]},
		{"显式空表", []string{}, nil, "ok", at, priority},
		{"缺少列表", nil, nil, "ok", at, priority},
		{"最近失败", []string{}, nil, "unavailable", at, priority},
		{"时间过期", []string{}, nil, "ok", now.Add(-24 * time.Hour).Format(time.RFC3339), priority},
		{"未来时间", []string{}, nil, "ok", now.Add(time.Hour).Format(time.RFC3339), priority},
	} {
		t.Run(tc.label, func(t *testing.T) {
			snap := hardwareSnapshot{EligibleGPUs: tc.allowed, IneligibleGPUs: tc.denied, HardwareStatus: tc.status, HardwareCheckedAt: tc.stamp}
			b, _ := json.Marshal(snap)
			input := slices.Clone(priority)
			got := FilterAllowedGPUs(string(b), input, now)
			if !slices.Equal(got, tc.want) || !slices.Equal(input, priority) {
				t.Fatalf("实际 %v 期望 %v", got, tc.want)
			}
		})
	}
}
func TestPlanEvidenceOnlyOfficialObservations(t *testing.T) {
	now := time.Now().UTC()
	a := AccountOut{Role: "compute", CUBalance: 2000, Batches: []CUBatchOut{
		{GrantedAt: now.Format(time.RFC3339), GrantedCU: 200, Note: "谷歌官方余额增额同步"},
		{GrantedAt: now.AddDate(0, 0, -30).Format(time.RFC3339), GrantedCU: 200, Note: "谷歌官方余额增额同步"},
	}}
	a.applyEntitlements("live", "{}", "", now)
	if a.Entitlements.SuggestedPlan != "" {
		t.Error("仅凭手工批次备注就推测套餐")
	}
	var cache entitlementCache
	var raw string
	for _, o := range []struct {
		days    int
		balance float64
	}{{31, 0}, {30, 200}, {1, 23}, {0, 223}} {
		raw = cache.observe(&colab.CCUInfo{CurrentBalance: o.balance}, now.AddDate(0, 0, -o.days), false)
		cache = decodeEntitlements(raw)
	}
	a.Batches = nil
	a.applyEntitlements("live", raw, "", now)
	if a.Entitlements.SuggestedPlan != "pro" || a.Entitlements.GoogleAIPlan != "" || a.Entitlements.MonthlyCU != 0 {
		t.Error("重复增额只能作为建议，不能确认套餐")
	}
	a.applyEntitlements("live", raw, "ultra_5x", now)
	if a.Entitlements.SuggestedPlan != "" || a.Entitlements.MonthlyCU != 1000 {
		t.Error("手动选择优先且仅展示参考月额")
	}
	a.applyEntitlements("live", raw, "", now.AddDate(0, 0, 36))
	if a.Entitlements.SuggestedPlan != "" {
		t.Error("过期证据仍参与推测")
	}
}
func TestEntitlementFailureRetentionAndTTL(t *testing.T) {
	now := time.Now().UTC()
	c := entitlementCache{}
	info := &colab.CCUInfo{Hardware: &colab.HardwareEligibility{EligibleGPUs: []string{}, EligibleTPUs: []string{"V5E1"}}, SubscriptionTier: "pro_plus", SubscriptionStatus: "ok"}
	raw := c.observe(info, now, true)
	c = decodeEntitlements(raw)
	if c.subscriptionDue(now.Add(23*time.Hour)) || !c.subscriptionDue(now.Add(24*time.Hour)) {
		t.Error("订阅缓存错误")
	}
	a := AccountOut{CUBalance: 300, Role: "compute"}
	a.applyEntitlements("live", raw, "", now)
	if a.RecommendedGPU != nil || !a.Entitlements.HardwareFresh || a.Entitlements.EligibleGPUs == nil {
		t.Fatal("明确空表被误当作未知或仍推荐显卡")
	}
	raw = c.observe(nil, now.Add(time.Minute), true)
	a.applyEntitlements("live", raw, "", now.Add(time.Minute))
	// S62 契约：2 小时有效期内单次网络失败（info == nil）保留有效硬件快照与排除名单，仅记录失败标记以触发 1 小时快速重试。
	if !a.Entitlements.HardwareFresh || a.Entitlements.HardwareStatus != "ok" || a.Entitlements.SubscriptionTier != "pro_plus" || a.Entitlements.SubscriptionStatus != "unavailable" || !slices.Equal(a.Entitlements.EligibleTPUs, []string{"V5E1"}) {
		t.Error("2 小时内单次网络失败不应使既有硬件快照失活或丢失上次成功的证据")
	}
	if !decodeEntitlements(raw).refreshDue(now.Add(61 * time.Minute)) {
		t.Error("2 小时内单次网络失败仍须维持 1 小时快速退避重试")
	}
	// 超过 2 小时有效期后再次失败，硬件状态才转为 unavailable 且不再新鲜。
	rawAfterTTL := decodeEntitlements(raw).observe(nil, now.Add(2*time.Hour+time.Minute), true)
	a.applyEntitlements("live", rawAfterTTL, "", now.Add(2*time.Hour+time.Minute))
	if a.Entitlements.HardwareFresh || a.Entitlements.HardwareStatus != "unavailable" || !slices.Equal(a.Entitlements.EligibleTPUs, []string{"V5E1"}) {
		t.Error("超过 2 小时有效期后失败应转为 unavailable 同时保留历史证据列表")
	}
	a.applyEntitlements("simulation", raw, "", now)
	if a.Entitlements.HardwareCheckedAt != "" || a.Entitlements.SubscriptionTier != "" {
		t.Error("演练模式不应混入云端权限")
	}
	info.SubscriptionStatus = "unavailable"
	c = decodeEntitlements(c.observe(info, now, true))
	if !c.refreshDue(now.Add(61 * time.Minute)) {
		t.Error("硬件成功后订阅暂时失败需要按小时重试")
	}
	info.SubscriptionStatus = "api_disabled"
	c = decodeEntitlements(c.observe(info, now, true))
	if c.refreshDue(now.Add(61 * time.Minute)) {
		t.Error("未启用的订阅接口不应频繁重试")
	}
}

type entitlementProvider struct {
	ColabAPI
	reads int
	get   func() (*colab.CCUInfo, error)
	list  func()
}

func (p *entitlementProvider) GetCCUInfo(context.Context, string) (*colab.CCUInfo, error) {
	p.reads++
	return p.get()
}
func (p *entitlementProvider) ListAssignments(context.Context, string) ([]colab.ListedAssignment, error) {
	if p.list != nil {
		p.list()
	}
	return nil, nil
}

func TestEntitlementIdleBackfillAndConcurrentSync(t *testing.T) {
	now := time.Now().UTC()
	info := &colab.CCUInfo{Hardware: &colab.HardwareEligibility{EligibleGPUs: []string{"T4"}}, CurrentBalance: 56, SubscriptionTier: "pro", SubscriptionStatus: "ok"}
	p := &entitlementProvider{get: func() (*colab.CCUInfo, error) { return info, nil }}
	s, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }), WithColabClientFactory(func(string) (ColabAPI, error) { return p, nil }))
	acct, err := s.CreateAccount(t.Context(), AccountCreateInput{Alias: "闲置号", Email: "idle@example.invalid", Tier: "free", Role: "compute", CUBalance: 20, CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": now.Add(48 * time.Hour).Format(time.RFC3339)}}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	p.list = func() { t.Error("后台查询权益不应扫描或处置会话") }
	for i := 0; i < 2; i++ {
		if err = s.refreshDueEntitlements(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	old, err := s.GetAccount(t.Context(), acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	if p.reads != 1 || old.CUBalance != 20 || !old.Entitlements.HardwareFresh || old.Entitlements.SubscriptionTier != "pro" || old.Tier != "free" {
		t.Fatalf("空闲补查污染账号或没有缓存，读取 %d 次", p.reads)
	}
	p.list = func() {
		newer := &colab.HardwareEligibility{EligibleGPUs: []string{"T4", "H100"}}
		value := entitlementCache{}.observe(&colab.CCUInfo{Hardware: newer}, now.Add(time.Second), false)
		if _, e := store.SQL.Exec("UPDATE accounts SET colab_entitlements=? WHERE id=?", value, acct.ID); e != nil {
			t.Fatal(e)
		}
	}
	now = now.Add(time.Hour)
	if _, err = s.SyncAccount(t.Context(), acct.ID, "test"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	latest, err := s.GetAccount(t.Context(), acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(latest.Entitlements.EligibleGPUs, "H100") {
		t.Error("旧账单回执覆盖了并发保存的更新权限")
	}
	// 推进至超过 2 小时有效期后模拟失败，确认过期后单次失败转为 unavailable 且不再新鲜。
	now = now.Add(2 * time.Hour)
	p.get = func() (*colab.CCUInfo, error) { return nil, errors.New("账户读取暂时失败") }
	if _, err = s.SyncAccount(t.Context(), acct.ID, "test"); err == nil {
		t.Fatal("错误路径没有执行")
	}
	latest, err = s.GetAccount(t.Context(), acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	if latest.Entitlements.HardwareFresh || latest.Entitlements.HardwareStatus != "unavailable" {
		t.Error("超期失败后仍按旧权限拦截")
	}
	email := "changed@example.invalid"
	changed, err := s.UpdateAccount(t.Context(), acct.ID, AccountUpdateInput{Email: &email}, "admin")
	if err != nil || changed.Entitlements.HardwareCheckedAt != "" {
		t.Error("账号邮箱更改后残留旧权限")
	}
}

type entitlementOAuth struct {
	OAuthAPI
	email string
}

func (o *entitlementOAuth) FetchUserInfo(context.Context, string) (*colab.UserInfo, error) {
	return &colab.UserInfo{VerifiedEmail: true, Email: o.email}, nil
}
func TestEntitlementReboundMustVerifyNewOwner(t *testing.T) {
	p := &entitlementProvider{get: func() (*colab.CCUInfo, error) {
		return &colab.CCUInfo{Hardware: &colab.HardwareEligibility{EligibleGPUs: []string{"H100"}}, CurrentBalance: 20}, nil
	}}
	o := &entitlementOAuth{email: "before@example.invalid"}
	s, _, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) { return p, nil }), WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return o, nil }))
	ctx := t.Context()
	acct, err := s.CreateAccount(ctx, AccountCreateInput{Alias: "换绑验证", Email: o.email, Tier: "free", Role: "compute", CUBalance: 20, CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().UTC().Add(12 * time.Hour).Format(time.RFC3339)}}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	after := "after@example.invalid"
	if _, err = s.UpdateAccount(ctx, acct.ID, AccountUpdateInput{Email: &after}, "admin"); err != nil {
		t.Fatal(err)
	}
	_, _ = s.SyncAccount(ctx, acct.ID, "test")
	got, err := s.GetAccount(ctx, acct.ID)
	if err != nil || got.Entitlements.HardwareFresh || len(got.Entitlements.EligibleGPUs) > 0 {
		t.Error("旧授权的权限覆盖了新登记邮箱")
	}
	o.email = after
	if _, err = s.SyncAccount(ctx, acct.ID, "test"); err != nil {
		t.Fatal(err)
	}
	got, err = s.GetAccount(ctx, acct.ID)
	if err != nil || !got.Entitlements.HardwareFresh {
		t.Error("身份重新确认后未恢复")
	}
}

func TestEntitlementReauthorizationExpiresPreviousGrant(t *testing.T) {
	ctx := t.Context()
	f := &bindingOAuthFixture{email: "legacy-regrant@example.invalid", subject: "legacy-owner", scope: colab.GoogleColabScope, token: "fixture"}
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithOAuthConfigOverride(colab.OAuthConfig{ClientID: "fixture", ClientSecret: "fixture", RedirectURI: "https://site.invalid/callback"}),
		WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return f, nil }))
	a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "权益重授", Email: f.email, Role: "compute", CredentialsJSON: map[string]any{"google_email": f.email, "type": "google_oauth_pkce", "mode": "live", "access_token": "fixture"}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.SQL.Exec(`UPDATE accounts SET sync_revision=10,colab_entitlements='{"hardware_status":"ok","ineligible_gpus":["H100"]}' WHERE id=?`, a.ID); err != nil {
		t.Fatal(err)
	}
	start, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "ignored", ReauthorizeAccountID: a.ID}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: start.SessionID, State: start.State, Code: "fixture"}, "test"); err != nil {
		t.Fatal(err)
	}
	var revision, applied int64
	var raw string
	err = store.Reader().QueryRow("SELECT colab_entitlements,sync_revision,sync_applied_revision FROM accounts WHERE id=?", a.ID).Scan(&raw, &revision, &applied)
	if err != nil || raw != "{}" || revision <= 10 || applied < revision {
		t.Fatal("重新授权仍沿用旧权限或允许旧回执覆盖")
	}
}
