package accounts

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type permissionFixture struct {
	info         colab.CCUInfo
	calls, lists int
	listErr      error
}

func (p *permissionFixture) GetCCUInfo(context.Context, string) (*colab.CCUInfo, error) {
	p.calls++
	v := p.info
	return &v, nil
}
func (p *permissionFixture) ListAssignments(context.Context, string) ([]colab.ListedAssignment, error) {
	p.lists++
	return nil, p.listErr
}

func hardwareAccount(t *testing.T) (*Service, *permissionFixture, string, *time.Time) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	p := &permissionFixture{info: colab.CCUInfo{CurrentBalance: 200, SubscriptionStatus: "api_disabled", Hardware: &colab.HardwareEligibility{EligibleGPUs: []string{"G4"}, IneligibleGPUs: []string{"H100"}}}}
	s, _, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) { return p, nil }), WithClock(func() time.Time { return now }))
	a, err := s.CreateAccount(t.Context(), AccountCreateInput{Alias: "月度账号", Email: "example@sample.invalid", Tier: "free", Role: "compute", CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": now.Add(48 * time.Hour).Format(time.RFC3339)}}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SyncAccount(t.Context(), a.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	return s, p, a.ID, &now
}
func permissionQueue(t *testing.T, s *Service, id string) []string {
	t.Helper()
	var raw string
	if err := s.store.Reader().QueryRow("SELECT colab_entitlements FROM accounts WHERE id=?", id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return FilterAllowedGPUs(raw, []string{"H100-80GB"}, s.now())
}
func TestHardwareRechargeDropsOldDenial(t *testing.T) {
	s, p, id, now := hardwareAccount(t)
	if len(permissionQueue(t, s, id)) != 0 {
		t.Fatal("官方明确排除 H100 应生效")
	}
	*now = now.Add(time.Minute)
	p.info.CurrentBalance = 2000
	p.info.Hardware = &colab.HardwareEligibility{EligibleGPUs: []string{"G4"}, IneligibleGPUs: []string{}}
	result, err := s.SyncAccount(t.Context(), id, "test")
	if err != nil || result.Account.CUBalance != 2000 || p.calls != 2 || result.Account.Entitlements.HardwareCheckedAt != formatISOUTC(*now) || len(permissionQueue(t, s, id)) != 1 {
		t.Fatal("充值后排除名单已清空，下一次同步应直接放行 H100", err)
	}
	p.info.Hardware = &colab.HardwareEligibility{IneligibleGPUs: []string{"H100"}}
	if _, err = s.SyncAccount(t.Context(), id, "test"); err != nil || len(permissionQueue(t, s, id)) != 0 {
		t.Fatal("余额未变时漏掉硬件表变化")
	}
}
func TestHardwareReceiptSurvivesListFailure(t *testing.T) {
	s, p, id, now := hardwareAccount(t)
	*now = now.Add(10 * time.Minute)
	p.info.CurrentBalance = 2000
	p.info.Hardware = &colab.HardwareEligibility{EligibleGPUs: []string{"G4", "H100"}, IneligibleGPUs: []string{}}
	p.listErr = errors.New("临时清单不可用")
	_, err := s.SyncAccount(t.Context(), id, "test")
	if !errors.Is(err, p.listErr) {
		t.Fatal("不能吞掉会话同步错误", err)
	}
	a, err := s.GetAccount(t.Context(), id)
	if err != nil || a.CUBalance != 200 {
		t.Fatal("会话清单失败不应提前改动账本余额", err)
	}
	e := a.Entitlements
	if !e.HardwareFresh || e.HardwareCheckedAt != formatISOUTC(*now) || !slices.Contains(e.EligibleGPUs, "H100") || len(e.IneligibleGPUs) > 0 {
		t.Fatal("会话清单失败吞掉了同一次读取到的有效硬件权限")
	}
}
func TestHardwareTwoHourExpiryAndPeriodicRefresh(t *testing.T) {
	s, p, id, now := hardwareAccount(t)
	*now = now.Add(2*time.Hour - time.Second)
	if len(permissionQueue(t, s, id)) != 0 {
		t.Fatal("排除名单提前失效")
	}
	*now = now.Add(time.Second)
	a, err := s.GetAccount(t.Context(), id)
	if err != nil || a.Entitlements.HardwareFresh || len(permissionQueue(t, s, id)) != 1 {
		t.Error("排除名单 2 小时后仍在拦截")
	}
	p.info.Hardware = &colab.HardwareEligibility{EligibleGPUs: []string{"H100"}}
	for _, elapsed := range []time.Duration{0, 10*time.Hour - time.Second} {
		*now = now.Add(elapsed)
		if err := s.refreshDueEntitlements(t.Context()); err != nil || p.calls != 1 || p.lists != 1 {
			t.Fatalf("排除名单过期不应提前刷新，12 小时内调用用量 %d 次、清单 %d 次：%v", p.calls, p.lists, err)
		}
	}
	*now = now.Add(time.Second)
	if err := s.refreshDueEntitlements(t.Context()); err != nil || p.calls != 2 || p.lists != 1 {
		t.Error("后台未按 12 小时刷新硬件信息，或多做了清单请求", err)
	}
}
func TestUnavailableHardwareRefreshInterval(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, status := range []string{"ok", "api_disabled", "permission_denied"} {
		c := decodeEntitlements(entitlementCache{}.observe(&colab.CCUInfo{SubscriptionTier: "pro", SubscriptionStatus: status}, now, true))
		if c.refreshDue(now.Add(2*time.Hour)) || c.refreshDue(now.Add(12*time.Hour-time.Second)) || !c.refreshDue(now.Add(12*time.Hour)) {
			t.Errorf("硬件不可用、订阅状态为 %s 时应每 12 小时刷新", status)
		}
	}
}
func TestRacerPermissionRefreshUsesAccountLock(t *testing.T) {
	s, p, id, now := hardwareAccount(t)
	p.info.Hardware = &colab.HardwareEligibility{EligibleGPUs: []string{"H100"}}
	*now = now.Add(30 * time.Minute)
	release, err := s.lockAccountSync(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err = s.RefreshRacerPermissions(ctx, id)
	release()
	if !errors.Is(err, context.DeadlineExceeded) || p.calls != 1 {
		t.Fatal("补查没有等待账号锁或未尊重取消", err)
	}
	if err = s.RefreshRacerPermissions(t.Context(), id); err != nil || p.calls != 2 || p.lists != 1 || len(permissionQueue(t, s, id)) != 1 {
		t.Fatal("半小时补查被长期缓存挡住，或发出多余查询", err)
	}
}
