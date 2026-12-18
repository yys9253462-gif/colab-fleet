package accounts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type s58MockBootstrapper struct {
	mu      sync.Mutex
	calls   int
	lastAcc string
	lastPre string
	fn      func(ctx context.Context, accountID, preferredProjectID string) (*AsyncQuotaBootstrapResult, error)
}

func (m *s58MockBootstrapper) BootstrapCLIQuotaProject(ctx context.Context, accountID, preferredProjectID string) (*AsyncQuotaBootstrapResult, error) {
	m.mu.Lock()
	m.calls++
	m.lastAcc = accountID
	m.lastPre = preferredProjectID
	fn := m.fn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, accountID, preferredProjectID)
	}
	return &AsyncQuotaBootstrapResult{
		ProjectID: "colab-auto-1001",
		Source:    AsyncQuotaSourceAuto,
		Status:    AsyncQuotaStatusReady,
		Message:   "自动引导成功",
	}, nil
}

func (m *s58MockBootstrapper) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func (m *s58MockBootstrapper) lastPreferred() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastPre
}

// seedS58CLIAccount 在测试库中创建一个已登记的原生官方命令行账号（含合法 cli_account_environments 记录）。
func seedS58CLIAccount(t *testing.T, svc *Service, store *db.Store, alias, email, role string) (string, string) {
	t.Helper()
	ctx := context.Background()
	if role == "" {
		role = "compute"
	}
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     alias,
		Email:     email,
		Tier:      "pro",
		Role:      role,
		CUBalance: 100,
	}, "admin")
	if err != nil {
		t.Fatalf("创建测试账号失败: %v", err)
	}
	envID := "cli-" + strings.Repeat("a", 32)
	// 若已有同名环境则生成唯一十六进制标识。
	var exists bool
	if err := store.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM cli_account_environments WHERE id=?)`, envID).Scan(&exists); err == nil && exists {
		seq := strings.ReplaceAll(strings.TrimPrefix(acc.ID, "acc-"), "-", "")
		for len(seq) < 32 {
			seq += "0"
		}
		hexChars := make([]byte, 32)
		for i := 0; i < 32; i++ {
			ch := seq[i]
			if (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') {
				hexChars[i] = ch
			} else {
				hexChars[i] = byte('a' + (ch % 6))
			}
		}
		envID = "cli-" + string(hexChars)
	}
	nowISO := formatISOUTC(svc.now())
	if _, err := store.SQL.ExecContext(
		ctx,
		`INSERT INTO cli_account_environments (id, alias, account_id, result_status, balance_synced, expires_at)
		 VALUES (?, ?, ?, 'registered', 1, ?)`,
		envID, alias, acc.ID, nowISO,
	); err != nil {
		t.Fatalf("写入测试命令行环境失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET cli_profile_dir = ? WHERE id = ?`, envID, acc.ID); err != nil {
		t.Fatalf("关联账号命令行目录失败: %v", err)
	}
	return acc.ID, envID
}

func TestS58AsyncQuotaBackwardCompatibilityAndObserveRetention(t *testing.T) {
	now := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)

	// 1. 旧版权益 JSON 不含任何 async_* 字段时须零误差兼容且序列化不输出多余键。
	legacyJSON := `{"hardware_status":"ok","hardware_checked_at":"2026-12-18T07:30:00Z","eligible_gpus":["T4","A100"],"subscription_tier":"pro","subscription_status":"ok","subscription_checked_at":"2026-12-18T07:30:00Z"}`
	legacyCache := decodeEntitlements(legacyJSON)
	if legacyCache.AsyncQuotaProject != "" || legacyCache.AsyncAPIStatus != "" || legacyCache.ManualQuotaProject != "" {
		t.Fatalf("旧版 JSON 解码不应出现异步配额残留: %+v", legacyCache)
	}
	accLegacy := AccountOut{Role: "compute", CUBalance: 200, CLIManaged: true}
	accLegacy.applyEntitlements(string(core.ModeLive), legacyJSON, "", now)
	marshaled, err := json.Marshal(accLegacy.Entitlements)
	if err != nil {
		t.Fatalf("序列化旧版权益失败: %v", err)
	}
	if strings.Contains(string(marshaled), "async_") {
		t.Fatalf("旧版未配置异步配额时序列化应省略全部 async_* 字段，实际: %s", string(marshaled))
	}

	// 2. 带有异步配额字段的缓存，在 observe() 成功和失败更新硬件/余额/订阅后必须 100% 完整保留。
	c := entitlementCache{
		AsyncQuotaProject:  "colab-nexus-abc12345",
		AsyncQuotaSource:   AsyncQuotaSourceManual,
		AsyncAPIStatus:     AsyncQuotaStatusReady,
		AsyncAPIMessage:    "已验证手动配额项目",
		AsyncCheckedAt:     formatISOUTC(now),
		AsyncAttemptedAt:   formatISOUTC(now),
		ManualQuotaProject: "colab-nexus-abc12345",
	}
	info := &colab.CCUInfo{
		CurrentBalance:        188.5,
		ConsumptionRateHourly: 2.5,
		Hardware:              &colab.HardwareEligibility{EligibleGPUs: []string{"T4", "G4"}, IneligibleGPUs: []string{"H100"}},
		SubscriptionTier:      "pro_plus",
		SubscriptionStatus:    "ok",
	}
	afterOK := decodeEntitlements(c.observe(info, now.Add(5*time.Minute), true))
	if afterOK.AsyncQuotaProject != "colab-nexus-abc12345" ||
		afterOK.AsyncQuotaSource != AsyncQuotaSourceManual ||
		afterOK.AsyncAPIStatus != AsyncQuotaStatusReady ||
		afterOK.AsyncAPIMessage != "已验证手动配额项目" ||
		afterOK.AsyncCheckedAt != formatISOUTC(now) ||
		afterOK.AsyncAttemptedAt != formatISOUTC(now) ||
		afterOK.ManualQuotaProject != "colab-nexus-abc12345" {
		t.Fatalf("observe 成功路径冲掉了异步配额字段: %+v", afterOK)
	}
	if afterOK.HardwareStatus != "ok" || !slices.Equal(afterOK.EligibleGPUs, []string{"T4", "G4"}) || afterOK.SubscriptionTier != "pro_plus" {
		t.Fatalf("observe 成功路径未正确写入硬件与订阅字段: %+v", afterOK)
	}

	afterFailRaw := afterOK.observe(nil, now.Add(10*time.Minute), true)
	afterFail := decodeEntitlements(afterFailRaw)
	if afterFail.AsyncQuotaProject != "colab-nexus-abc12345" ||
		afterFail.ManualQuotaProject != "colab-nexus-abc12345" ||
		afterFail.AsyncAPIStatus != AsyncQuotaStatusReady ||
		afterFail.AsyncAttemptedAt != formatISOUTC(now) {
		t.Fatalf("observe 失败路径冲掉了异步配额字段: %+v", afterFail)
	}

	// 3. applyEntitlements 在 live 计算号上对外透出 5 个展示字段，演练模式与存储号不混入云端异步状态。
	liveAcc := AccountOut{Role: "compute", CUBalance: 188.5, CLIManaged: true}
	liveAcc.applyEntitlements(string(core.ModeLive), afterFailRaw, "", now.Add(10*time.Minute))
	if liveAcc.Entitlements.AsyncQuotaProject != "colab-nexus-abc12345" ||
		liveAcc.Entitlements.AsyncQuotaSource != AsyncQuotaSourceManual ||
		liveAcc.Entitlements.AsyncAPIStatus != AsyncQuotaStatusReady ||
		liveAcc.Entitlements.AsyncAPIMessage != "已验证手动配额项目" ||
		liveAcc.Entitlements.AsyncCheckedAt != formatISOUTC(now) {
		t.Fatalf("live 视图未正确透出异步配额字段: %+v", liveAcc.Entitlements)
	}

	simAcc := AccountOut{Role: "compute", CUBalance: 188.5, CLIManaged: true}
	simAcc.applyEntitlements(string(core.ModeSimulation), afterFailRaw, "", now.Add(10*time.Minute))
	if simAcc.Entitlements.AsyncQuotaProject != "" || simAcc.Entitlements.AsyncAPIStatus != "" {
		t.Fatalf("演练模式不应混入云端异步配额状态: %+v", simAcc.Entitlements)
	}

	storageAcc := AccountOut{Role: "storage", CUBalance: 0, CLIManaged: true}
	storageAcc.applyEntitlements(string(core.ModeLive), afterFailRaw, "", now.Add(10*time.Minute))
	if storageAcc.Entitlements.AsyncQuotaProject != "" || storageAcc.Entitlements.AsyncAPIStatus != "" {
		t.Fatalf("存储账号不应混入云端异步配额状态: %+v", storageAcc.Entitlements)
	}
}

func TestS58ValidateAsyncQuotaProjectID(t *testing.T) {
	validCases := []struct {
		in   string
		want string
	}{
		{"colab-nexus-123456", "colab-nexus-123456"},
		{"abcdef", "abcdef"},
		{"a" + strings.Repeat("b", 28) + "9", "a" + strings.Repeat("b", 28) + "9"},
		{"  my-quota-proj-01  ", "my-quota-proj-01"},
	}
	for _, tc := range validCases {
		got, err := ValidateAsyncQuotaProjectID(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("合法项目编号 %q 校验失败: got=%q err=%v", tc.in, got, err)
		}
	}

	invalidCases := []string{
		"",
		"   ",
		"abcde",                             // 过短（5 位）
		"a" + strings.Repeat("b", 29) + "9", // 过长（31 位）
		"My-Project-01",                     // 含大写字母
		"1project-01",                       // 数字开头
		"-project-01",                       // 连字符开头
		"project-01-",                       // 连字符结尾
		"project_01",                        // 下划线
		"project.01",                        // 点号
		"project 01",                        // 中间空白
		"proj-01\r\nX-Injected: evil",       // CRLF 请求头注入
		"proj-01\nX-Injected: evil",         // LF 请求头注入
		"\tproj-01",                         // 制表控制字符
		"proj-01\x00",                       // NUL 控制字符
		"proj-01\x7f",                       // DEL 控制字符
	}
	for _, raw := range invalidCases {
		if got, err := ValidateAsyncQuotaProjectID(raw); err == nil || !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("非法项目编号 %q 应返回 ErrInvalidInput，实际 got=%q err=%v", raw, got, err)
		}
	}
}

func TestS58ResolveAccountQuotaProjectPriority(t *testing.T) {
	now := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	ctx := context.Background()

	cliID, _ := seedS58CLIAccount(t, svc, store, "CLI主号", "cli-prio@example.invalid", "compute")
	storageID, _ := seedS58CLIAccount(t, svc, store, "CLI存储号", "cli-store@example.invalid", "storage")
	oauthAcc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:           "网页号",
		Email:           "oauth-prio@example.invalid",
		Role:            "compute",
		CredentialsJSON: map[string]any{"access_token": "FAKE-TOKEN-TEST-ONLY"},
	}, "admin")
	if err != nil {
		t.Fatalf("创建网页号失败: %v", err)
	}

	// 0. 未配置任何项目：返回空串不报错，平滑回退旧同步接口。
	if pid, src, st := svc.ResolveAccountQuotaProject(ctx, cliID); pid != "" || src != "" || st != "" {
		t.Fatalf("未配置项目时应返回空串，实际 pid=%q src=%q st=%q", pid, src, st)
	}
	// 不存在的账号安全返回空串。
	if pid, src, st := svc.ResolveAccountQuotaProject(ctx, "acc-nonexistent"); pid != "" || src != "" || st != "" {
		t.Fatalf("不存在账号应返回空串，实际 pid=%q src=%q st=%q", pid, src, st)
	}

	// 1. 优先级 3：配置全局兜底项目（system_settings）。
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)`,
		GlobalAsyncQuotaSettingKey, `"global-quota-proj-01"`, formatISOUTC(now),
	); err != nil {
		t.Fatalf("写入全局配额设置失败: %v", err)
	}
	if pid, src, st := svc.ResolveAccountQuotaProject(ctx, cliID); pid != "global-quota-proj-01" || src != AsyncQuotaSourceGlobal || st != AsyncQuotaStatusReady {
		t.Fatalf("全局兜底解析异常: pid=%q src=%q st=%q", pid, src, st)
	}
	// 验证 GetAccount / ListAccounts 对未单独配置的官方命令行号展示全局来源。
	accOut, err := svc.GetAccount(ctx, cliID)
	if err != nil || accOut.Entitlements == nil || accOut.Entitlements.AsyncQuotaProject != "global-quota-proj-01" || accOut.Entitlements.AsyncQuotaSource != AsyncQuotaSourceGlobal {
		t.Fatalf("GetAccount 全局兜底展示异常: %+v err=%v", accOut, err)
	}
	// 非 CLI 号与存储号即使配置了全局兜底也返回 disabled。
	if pid, _, st := svc.ResolveAccountQuotaProject(ctx, oauthAcc.ID); pid != "" || st != AsyncQuotaStatusDisabled {
		t.Fatalf("非命令行号应返回 disabled，实际 pid=%q st=%q", pid, st)
	}
	if pid, _, st := svc.ResolveAccountQuotaProject(ctx, storageID); pid != "" || st != AsyncQuotaStatusDisabled {
		t.Fatalf("存储号应返回 disabled，实际 pid=%q st=%q", pid, st)
	}

	// 2. 优先级 2：账号自动发现已就绪高于全局兜底。
	autoCache, _ := json.Marshal(entitlementCache{
		AsyncQuotaProject: "auto-quota-proj-02",
		AsyncQuotaSource:  AsyncQuotaSourceAuto,
		AsyncAPIStatus:    AsyncQuotaStatusReady,
		AsyncCheckedAt:    formatISOUTC(now),
		AsyncAttemptedAt:  formatISOUTC(now),
	})
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(autoCache), cliID); err != nil {
		t.Fatalf("写入自动配额缓存失败: %v", err)
	}
	if pid, src, st := svc.ResolveAccountQuotaProject(ctx, cliID); pid != "auto-quota-proj-02" || src != AsyncQuotaSourceAuto || st != AsyncQuotaStatusReady {
		t.Fatalf("自动发现项目应优先于全局兜底，实际 pid=%q src=%q st=%q", pid, src, st)
	}

	// 3. 优先级 1：账号手动覆盖高于自动发现与全局兜底（支持已就绪与显式配置两种状态）。
	manualExplicit, _ := json.Marshal(entitlementCache{
		ManualQuotaProject: "manual-quota-proj-03",
		AsyncQuotaProject:  "auto-quota-proj-02",
		AsyncQuotaSource:   AsyncQuotaSourceAuto,
		AsyncAPIStatus:     AsyncQuotaStatusReady,
	})
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(manualExplicit), cliID); err != nil {
		t.Fatalf("写入手动覆盖缓存失败: %v", err)
	}
	if pid, src, st := svc.ResolveAccountQuotaProject(ctx, cliID); pid != "manual-quota-proj-03" || src != AsyncQuotaSourceManual || st != AsyncQuotaStatusReady {
		t.Fatalf("手动覆盖项目应具有最高优先级，实际 pid=%q src=%q st=%q", pid, src, st)
	}

	// 显式仅写 manual_quota_project（状态空）也应生效。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = '{"manual_quota_project":"manual-only-proj-04"}' WHERE id = ?`, cliID); err != nil {
		t.Fatalf("写入纯手动覆盖失败: %v", err)
	}
	if pid, src, st := svc.ResolveAccountQuotaProject(ctx, cliID); pid != "manual-only-proj-04" || src != AsyncQuotaSourceManual || st != AsyncQuotaStatusReady {
		t.Fatalf("显式手动覆盖应生效，实际 pid=%q src=%q st=%q", pid, src, st)
	}

	// 4. 若账号缓存为 tos_required 且删除全局兜底，则返回空项目与 tos_required 状态。
	if _, err := store.SQL.ExecContext(ctx, `DELETE FROM system_settings WHERE key = ?`, GlobalAsyncQuotaSettingKey); err != nil {
		t.Fatalf("删除全局设置失败: %v", err)
	}
	tosCache, _ := json.Marshal(entitlementCache{
		AsyncAPIStatus:  AsyncQuotaStatusTOSRequired,
		AsyncAPIMessage: "需同意谷歌云服务条款",
	})
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(tosCache), cliID); err != nil {
		t.Fatalf("写入条款阻塞缓存失败: %v", err)
	}
	if pid, src, st := svc.ResolveAccountQuotaProject(ctx, cliID); pid != "" || src != "" || st != AsyncQuotaStatusTOSRequired {
		t.Fatalf("未就绪且无全局兜底时应返回空项目与当前状态，实际 pid=%q src=%q st=%q", pid, src, st)
	}

	// 5. 演练模式不返回云端配额项目。
	simSvc, simStore, _, _ := newTestEnv(t, core.ModeSimulation, WithClock(func() time.Time { return now }))
	simCLI, _ := seedS58CLIAccount(t, simSvc, simStore, "演练CLI", "sim-cli@example.invalid", "compute")
	if pid, _, st := simSvc.ResolveAccountQuotaProject(ctx, simCLI); pid != "" || st != AsyncQuotaStatusDisabled {
		t.Fatalf("演练模式应返回 disabled，实际 pid=%q st=%q", pid, st)
	}
}

func TestS58EnsureAccountAsyncQuotaCooldownsTOSAndDisabled(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	curNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(curNow))
	ctx := context.Background()

	mock := &s58MockBootstrapper{}
	svc.SetAsyncQuotaBootstrapper(mock)

	// 1. 非 CLI 账号与存储账号直接返回 disabled 且 0 次调用引导器。
	oauthAcc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:           "普通网页号",
		Email:           "oauth-ens@example.invalid",
		Role:            "compute",
		CredentialsJSON: map[string]any{"access_token": "FAKE-TOKEN-TEST-ONLY"},
	}, "admin")
	if err != nil {
		t.Fatalf("创建普通号失败: %v", err)
	}
	outDisabled, err := svc.EnsureAccountAsyncQuota(ctx, oauthAcc.ID, true)
	if err != nil || outDisabled.AsyncAPIStatus != AsyncQuotaStatusDisabled || mock.callCount() != 0 {
		t.Fatalf("非命令行号应返回 disabled 且不触发引导: out=%+v err=%v calls=%d", outDisabled, err, mock.callCount())
	}

	// 演练模式 CLI 账号也返回 disabled 且 0 次调用引导器。
	simSvc, simStore, _, _ := newTestEnv(t, core.ModeSimulation, WithClock(curNow))
	simMock := &s58MockBootstrapper{}
	simSvc.SetAsyncQuotaBootstrapper(simMock)
	simCLI, _ := seedS58CLIAccount(t, simSvc, simStore, "演练命令行号", "sim-ens@example.invalid", "compute")
	if out, err := simSvc.EnsureAccountAsyncQuota(ctx, simCLI, true); err != nil || out.AsyncAPIStatus != AsyncQuotaStatusDisabled || simMock.callCount() != 0 {
		t.Fatalf("演练模式应返回 disabled 且不触发引导: out=%+v err=%v calls=%d", out, err, simMock.callCount())
	}

	// 2. ready 状态 12 小时冷却与 force=true 强制绕过。
	cliID, _ := seedS58CLIAccount(t, svc, store, "冷却测试号", "cool-cli@example.invalid", "compute")
	mock.fn = func(_ context.Context, _ string, _ string) (*AsyncQuotaBootstrapResult, error) {
		return &AsyncQuotaBootstrapResult{
			ProjectID: "colab-ready-1001",
			Source:    AsyncQuotaSourceAuto,
			Status:    AsyncQuotaStatusReady,
			Message:   "已启用隔离项目",
		}, nil
	}
	out1, err := svc.EnsureAccountAsyncQuota(ctx, cliID, false)
	if err != nil || out1.AsyncAPIStatus != AsyncQuotaStatusReady || out1.AsyncQuotaProject != "colab-ready-1001" || mock.callCount() != 1 {
		t.Fatalf("首次引导应成功: out=%+v err=%v calls=%d", out1, err, mock.callCount())
	}
	advance(11*time.Hour + 59*time.Minute)
	if out2, err := svc.EnsureAccountAsyncQuota(ctx, cliID, false); err != nil || out2.AsyncQuotaProject != "colab-ready-1001" || mock.callCount() != 1 {
		t.Fatalf("12 小时冷却期内不应重复探测: out=%+v err=%v calls=%d", out2, err, mock.callCount())
	}
	// force=true 立即实测。
	if _, err := svc.EnsureAccountAsyncQuota(ctx, cliID, true); err != nil || mock.callCount() != 2 {
		t.Fatalf("force=true 应立即实测: err=%v calls=%d", err, mock.callCount())
	}
	// 跨过 12 小时后自动重新探测。
	advance(12*time.Hour + time.Minute)
	if _, err := svc.EnsureAccountAsyncQuota(ctx, cliID, false); err != nil || mock.callCount() != 3 {
		t.Fatalf("超过 12 小时冷却应重新探测: err=%v calls=%d", err, mock.callCount())
	}

	// 3. tos_required 持久化与 6 小时冷却周期。
	mock.fn = func(_ context.Context, _ string, _ string) (*AsyncQuotaBootstrapResult, error) {
		return &AsyncQuotaBootstrapResult{
			Status:  AsyncQuotaStatusTOSRequired,
			Message: "请先前往谷歌云控制台同意服务条款",
		}, nil
	}
	outTOS, err := svc.EnsureAccountAsyncQuota(ctx, cliID, true)
	if err != nil || outTOS.AsyncAPIStatus != AsyncQuotaStatusTOSRequired || outTOS.ConsoleURL != GoogleCloudConsoleURL {
		t.Fatalf("TOS 状态应持久化并返回控制台链接: out=%+v err=%v", outTOS, err)
	}
	callsAfterTOS := mock.callCount()
	accView, err := svc.GetAccount(ctx, cliID)
	if err != nil || accView.Entitlements == nil || accView.Entitlements.AsyncAPIStatus != AsyncQuotaStatusTOSRequired || !strings.Contains(accView.Entitlements.AsyncAPIMessage, "服务条款") {
		t.Fatalf("GetAccount 未正确持久化 TOS 状态: %+v err=%v", accView, err)
	}
	advance(5*time.Hour + 59*time.Minute)
	if outCached, err := svc.EnsureAccountAsyncQuota(ctx, cliID, false); err != nil || outCached.AsyncAPIStatus != AsyncQuotaStatusTOSRequired || mock.callCount() != callsAfterTOS {
		t.Fatalf("TOS 6 小时冷却期内不应重复探测: out=%+v err=%v calls=%d", outCached, err, mock.callCount())
	}
	advance(2 * time.Minute)
	if _, err := svc.EnsureAccountAsyncQuota(ctx, cliID, false); err != nil || mock.callCount() != callsAfterTOS+1 {
		t.Fatalf("TOS 超过 6 小时冷却应重新探测: err=%v calls=%d", err, mock.callCount())
	}

	// 4. unavailable 1 小时退避（含引导器返回错误落盘退避）。
	mock.fn = func(_ context.Context, _ string, _ string) (*AsyncQuotaBootstrapResult, error) {
		return nil, errors.New("上游谷歌接口临时超时")
	}
	outErr, err := svc.EnsureAccountAsyncQuota(ctx, cliID, true)
	if err == nil || outErr == nil || outErr.AsyncAPIStatus != AsyncQuotaStatusUnavailable {
		t.Fatalf("引导器失败应落盘 unavailable 并返回错误: out=%+v err=%v", outErr, err)
	}
	callsAfterErr := mock.callCount()
	advance(59 * time.Minute)
	if outBackoff, bErr := svc.EnsureAccountAsyncQuota(ctx, cliID, false); bErr != nil || outBackoff.AsyncAPIStatus != AsyncQuotaStatusUnavailable || mock.callCount() != callsAfterErr {
		t.Fatalf("unavailable 1 小时退避期内不应重复探测: out=%+v err=%v calls=%d", outBackoff, bErr, mock.callCount())
	}
	advance(2 * time.Minute)
	mock.fn = func(_ context.Context, _ string, _ string) (*AsyncQuotaBootstrapResult, error) {
		return &AsyncQuotaBootstrapResult{
			ProjectID: "colab-recovered-2002",
			Source:    AsyncQuotaSourceAuto,
			Status:    AsyncQuotaStatusReady,
			Message:   "重试后已恢复",
		}, nil
	}
	outRecovered, err := svc.EnsureAccountAsyncQuota(ctx, cliID, false)
	if err != nil || outRecovered.AsyncAPIStatus != AsyncQuotaStatusReady || outRecovered.AsyncQuotaProject != "colab-recovered-2002" || mock.callCount() != callsAfterErr+1 {
		t.Fatalf("超过 1 小时退避应重新探测并恢复就绪: out=%+v err=%v calls=%d", outRecovered, err, mock.callCount())
	}
}

func TestS58EnsureAccountAsyncQuotaSingleflightAndAtomicMerge(t *testing.T) {
	now := time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	ctx := context.Background()

	cliID, _ := seedS58CLIAccount(t, svc, store, "单飞压测号", "sf-cli@example.invalid", "compute")

	started := make(chan struct{})
	release := make(chan struct{})
	var hits atomic.Int32
	svc.SetAsyncQuotaBootstrapper(&s58MockBootstrapper{
		fn: func(_ context.Context, accountID, _ string) (*AsyncQuotaBootstrapResult, error) {
			if hits.Add(1) == 1 {
				close(started)
			}
			<-release
			return &AsyncQuotaBootstrapResult{
				ProjectID: "colab-sf-8888",
				Source:    AsyncQuotaSourceAuto,
				Status:    AsyncQuotaStatusReady,
				Message:   "并发单飞引导成功",
			}, nil
		},
	})

	const workers = 16
	results := make([]*AsyncQuotaSetupOutputBody, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = svc.EnsureAccountAsyncQuota(ctx, cliID, false)
		}(i)
	}

	<-started
	// 模拟同账号在引导进行期间，另一条同步链路并发写入了最新硬件与订阅权益。
	concurrentRaw := entitlementCache{}.observe(&colab.CCUInfo{
		CurrentBalance:     321.5,
		Hardware:           &colab.HardwareEligibility{EligibleGPUs: []string{"G4", "H100"}},
		SubscriptionTier:   "pro_plus",
		SubscriptionStatus: "ok",
	}, now, true)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, concurrentRaw, cliID); err != nil {
		t.Fatalf("模拟并发写入硬件权益失败: %v", err)
	}

	// 验证等待者主动取消上下文不会阻塞或破坏主单飞流程。
	cancelCtx, cancel := context.WithCancel(ctx)
	cancelDone := make(chan error, 1)
	go func() {
		_, e := svc.EnsureAccountAsyncQuota(cancelCtx, cliID, false)
		cancelDone <- e
	}()
	time.Sleep(25 * time.Millisecond)
	cancel()
	if err := <-cancelDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("等待者取消上下文应立即返回 context.Canceled，实际: %v", err)
	}

	close(release)
	wg.Wait()

	if got := hits.Load(); got != 1 {
		t.Fatalf("16 路并发调用必须单飞合并为 1 次上游引导，实际调用 %d 次", got)
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil || results[i] == nil || results[i].AsyncQuotaProject != "colab-sf-8888" || results[i].AsyncAPIStatus != AsyncQuotaStatusReady {
			t.Fatalf("第 %d 路单飞调用结果异常: out=%+v err=%v", i, results[i], errs[i])
		}
	}

	// 核验最终落库 JSON 同时保留了并发写入的硬件/订阅字段与新的异步配额字段！
	var finalRaw string
	if err := store.SQL.QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, cliID).Scan(&finalRaw); err != nil {
		t.Fatalf("读取最终权益列失败: %v", err)
	}
	finalCache := decodeEntitlements(finalRaw)
	if !slices.Equal(finalCache.EligibleGPUs, []string{"G4", "H100"}) || finalCache.SubscriptionTier != "pro_plus" || finalCache.HardwareStatus != "ok" {
		t.Fatalf("异步配额落库覆盖了并发写入的硬件与订阅字段: %+v", finalCache)
	}
	if finalCache.AsyncQuotaProject != "colab-sf-8888" || finalCache.AsyncAPIStatus != AsyncQuotaStatusReady {
		t.Fatalf("最终权益列缺少异步配额字段: %+v", finalCache)
	}
}

func TestS58MarkAccountQuotaProjectStale(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	ctx := context.Background()

	cliID, _ := seedS58CLIAccount(t, svc, store, "失效重引导号", "stale-cli@example.invalid", "compute")
	// 先写入既有硬件权益，确认标记失效不伤及硬件字段。
	hwRaw := entitlementCache{}.observe(&colab.CCUInfo{
		Hardware: &colab.HardwareEligibility{EligibleGPUs: []string{"L4", "G4"}},
	}, now, false)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, hwRaw, cliID); err != nil {
		t.Fatalf("预置硬件权益失败: %v", err)
	}

	mock := &s58MockBootstrapper{
		fn: func(_ context.Context, _ string, preferred string) (*AsyncQuotaBootstrapResult, error) {
			pid := preferred
			src := AsyncQuotaSourceManual
			if pid == "" {
				pid = "colab-auto-3003"
				src = AsyncQuotaSourceAuto
			}
			return &AsyncQuotaBootstrapResult{
				ProjectID: pid,
				Source:    src,
				Status:    AsyncQuotaStatusReady,
				Message:   "服务已启用",
			}, nil
		},
	}
	svc.SetAsyncQuotaBootstrapper(mock)

	// 先设置手动配额项目并验证就绪。
	if _, err := svc.SetupAccountAsyncQuota(ctx, cliID, AsyncQuotaSetupInputBody{
		Action:         "set",
		QuotaProjectID: "manual-keep-proj-01",
	}, "admin"); err != nil {
		t.Fatalf("手动设置配额项目失败: %v", err)
	}
	if pid, src, st := svc.ResolveAccountQuotaProject(ctx, cliID); pid != "manual-keep-proj-01" || src != AsyncQuotaSourceManual || st != AsyncQuotaStatusReady {
		t.Fatalf("手动设置后解析异常: pid=%q src=%q st=%q", pid, src, st)
	}

	// 运行期遭遇 403 SERVICE_DISABLED 降级，调用 MarkAccountQuotaProjectStale。
	svc.MarkAccountQuotaProjectStale(ctx, cliID, "谷歌返回 403 SERVICE_DISABLED，已降级回退旧同步通道")

	var raw string
	if err := store.SQL.QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, cliID).Scan(&raw); err != nil {
		t.Fatalf("读取失效后权益失败: %v", err)
	}
	afterStale := decodeEntitlements(raw)
	if afterStale.AsyncAPIStatus != AsyncQuotaStatusUnavailable ||
		afterStale.AsyncQuotaProject != "" ||
		afterStale.AsyncAttemptedAt != "" ||
		afterStale.ManualQuotaProject != "manual-keep-proj-01" ||
		!strings.Contains(afterStale.AsyncAPIMessage, "403 SERVICE_DISABLED") {
		t.Fatalf("MarkAccountQuotaProjectStale 字段落库不符合约定: %+v", afterStale)
	}
	if !slices.Equal(afterStale.EligibleGPUs, []string{"L4", "G4"}) {
		t.Fatalf("MarkAccountQuotaProjectStale 破坏了原有硬件资格字段: %+v", afterStale)
	}
	// 失效后不再返回损坏的手动项目。
	if pid, _, st := svc.ResolveAccountQuotaProject(ctx, cliID); pid != "" || st != AsyncQuotaStatusUnavailable {
		t.Fatalf("失效后不应继续返回旧配额项目: pid=%q st=%q", pid, st)
	}

	// 因为清空了 AsyncAttemptedAt，立即调用 EnsureAccountAsyncQuota(force=false) 必须立刻重引导并携带原手动项目编号！
	beforeCalls := mock.callCount()
	rebuilt, err := svc.EnsureAccountAsyncQuota(ctx, cliID, false)
	if err != nil || rebuilt.AsyncAPIStatus != AsyncQuotaStatusReady || rebuilt.AsyncQuotaProject != "manual-keep-proj-01" || rebuilt.AsyncQuotaSource != AsyncQuotaSourceManual {
		t.Fatalf("失效后应立即重引导原手动项目并恢复就绪: out=%+v err=%v", rebuilt, err)
	}
	if mock.callCount() != beforeCalls+1 || mock.lastPreferred() != "manual-keep-proj-01" {
		t.Fatalf("重引导未按预期调用或丢失手动项目参数: calls=%d preferred=%q", mock.callCount(), mock.lastPreferred())
	}
}

func TestS58HTTPRouteAsyncQuotaAllActionsAndValidation(t *testing.T) {
	now := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	authSvc := auth.NewService(store, 24)
	ctx := context.Background()

	adminToken, _, err := authSvc.SetupAdmin(ctx, "FAKE-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化测试管理员口令失败: %v", err)
	}

	cliID, _ := seedS58CLIAccount(t, svc, store, "路由测试CLI号", "route-cli@example.invalid", "compute")
	nonCLI, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:           "路由测试网页号",
		Email:           "route-web@example.invalid",
		Role:            "compute",
		CredentialsJSON: map[string]any{"access_token": "FAKE-TOKEN-TEST-ONLY"},
	}, "admin")
	if err != nil {
		t.Fatalf("创建普通账号失败: %v", err)
	}

	var nextAutoProject = "colab-auto-http-01"
	var returnTOS bool
	mock := &s58MockBootstrapper{
		fn: func(_ context.Context, _ string, preferred string) (*AsyncQuotaBootstrapResult, error) {
			if preferred != "" {
				return &AsyncQuotaBootstrapResult{
					ProjectID: preferred,
					Source:    AsyncQuotaSourceManual,
					Status:    AsyncQuotaStatusReady,
					Message:   "手动项目已验证启用",
				}, nil
			}
			if returnTOS {
				return &AsyncQuotaBootstrapResult{
					Status:  AsyncQuotaStatusTOSRequired,
					Message: "需先同意谷歌云服务条款",
				}, nil
			}
			return &AsyncQuotaBootstrapResult{
				ProjectID: nextAutoProject,
				Source:    AsyncQuotaSourceAuto,
				Status:    AsyncQuotaStatusReady,
				Message:   "自动项目已启用",
			}, nil
		},
	}
	svc.SetAsyncQuotaBootstrapper(mock)

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("异步配额路由测试", "2.2.58-test"))
	RegisterRoutes(api, svc, authSvc)

	doReq := func(method, path string, body any, token string) *httptest.ResponseRecorder {
		var payload []byte
		if body != nil {
			payload, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(payload))
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. 鉴权拦截（401）与不存在账号（404）。
	if rec := doReq(http.MethodPost, "/api/accounts/"+cliID+"/async-quota", map[string]any{"action": "auto"}, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录请求应返回 401，实际 %d", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/api/accounts/acc-missing/async-quota", map[string]any{"action": "auto"}, adminToken); rec.Code != http.StatusNotFound {
		t.Fatalf("不存在账号应返回 404，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// 2. 非法 action 与非法/头注入项目号拦截（400）。
	if rec := doReq(http.MethodPost, "/api/accounts/"+cliID+"/async-quota", map[string]any{"action": "drop"}, adminToken); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 action 应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}
	for _, badProj := range []string{"", "UPPER-CASE", "short", "bad-end-", "proj-01\r\nX-Inject: 1", "proj_under"} {
		rec := doReq(http.MethodPost, "/api/accounts/"+cliID+"/async-quota", map[string]any{
			"action":           "set",
			"quota_project_id": badProj,
		}, adminToken)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("非法项目编号 %q 应返回 400，实际 %d: %s", badProj, rec.Code, rec.Body.String())
		}
	}

	// 3. 空 body 默认执行 action=auto -> 返回 ready 与控制台地址。
	recAuto := doReq(http.MethodPost, "/api/accounts/"+cliID+"/async-quota", map[string]any{}, adminToken)
	if recAuto.Code != http.StatusOK {
		t.Fatalf("默认 auto 应返回 200，实际 %d: %s", recAuto.Code, recAuto.Body.String())
	}
	var outAuto AsyncQuotaSetupOutputBody
	if err := json.Unmarshal(recAuto.Body.Bytes(), &outAuto); err != nil {
		t.Fatalf("解析 auto 响应失败: %v", err)
	}
	if outAuto.AccountID != cliID || outAuto.AsyncQuotaProject != "colab-auto-http-01" || outAuto.AsyncQuotaSource != AsyncQuotaSourceAuto ||
		outAuto.AsyncAPIStatus != AsyncQuotaStatusReady || outAuto.ConsoleURL != GoogleCloudConsoleURL {
		t.Fatalf("auto 响应体不符合契约: %+v", outAuto)
	}

	// 4. action=set 设置手动覆盖并验证落库 + 列表可见。
	recSet := doReq(http.MethodPost, "/api/accounts/"+cliID+"/async-quota", map[string]any{
		"action":           "set",
		"quota_project_id": "manual-http-proj-99",
	}, adminToken)
	if recSet.Code != http.StatusOK {
		t.Fatalf("action=set 应返回 200，实际 %d: %s", recSet.Code, recSet.Body.String())
	}
	var outSet AsyncQuotaSetupOutputBody
	_ = json.Unmarshal(recSet.Body.Bytes(), &outSet)
	if outSet.AsyncQuotaProject != "manual-http-proj-99" || outSet.AsyncQuotaSource != AsyncQuotaSourceManual || outSet.AsyncAPIStatus != AsyncQuotaStatusReady {
		t.Fatalf("set 响应体不符合契约: %+v", outSet)
	}
	// GET /api/accounts 确认前端卡片可直接读取 entitlements.async_* 字段。
	listRec := doReq(http.MethodGet, "/api/accounts", nil, adminToken)
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), `"async_quota_project":"manual-http-proj-99"`) ||
		!strings.Contains(listRec.Body.String(), `"async_quota_source":"manual"`) ||
		!strings.Contains(listRec.Body.String(), `"async_api_status":"ready"`) {
		t.Fatalf("GET /api/accounts 未返回手动异步配额字段: %d %s", listRec.Code, listRec.Body.String())
	}

	// 5. action=clear 清除手动覆盖并重新自动发现新项目。
	nextAutoProject = "colab-auto-http-02"
	recClear := doReq(http.MethodPost, "/api/accounts/"+cliID+"/async-quota", map[string]any{"action": "clear"}, adminToken)
	if recClear.Code != http.StatusOK {
		t.Fatalf("action=clear 应返回 200，实际 %d: %s", recClear.Code, recClear.Body.String())
	}
	var outClear AsyncQuotaSetupOutputBody
	_ = json.Unmarshal(recClear.Body.Bytes(), &outClear)
	if outClear.AsyncQuotaProject != "colab-auto-http-02" || outClear.AsyncQuotaSource != AsyncQuotaSourceAuto || outClear.AsyncAPIStatus != AsyncQuotaStatusReady {
		t.Fatalf("clear 后应恢复自动发现项目: %+v", outClear)
	}
	var rawAfterClear string
	if err := store.SQL.QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, cliID).Scan(&rawAfterClear); err != nil {
		t.Fatalf("读取 clear 后缓存失败: %v", err)
	}
	if decodeEntitlements(rawAfterClear).ManualQuotaProject != "" {
		t.Fatalf("clear 后 manual_quota_project 必须清空，实际: %s", rawAfterClear)
	}

	// 6. action=auto 返回 tos_required 状态。
	returnTOS = true
	recTOS := doReq(http.MethodPost, "/api/accounts/"+cliID+"/async-quota", map[string]any{"action": "auto"}, adminToken)
	if recTOS.Code != http.StatusOK {
		t.Fatalf("TOS 引导应返回 200 结构化提示，实际 %d: %s", recTOS.Code, recTOS.Body.String())
	}
	var outTOS AsyncQuotaSetupOutputBody
	_ = json.Unmarshal(recTOS.Body.Bytes(), &outTOS)
	if outTOS.AsyncAPIStatus != AsyncQuotaStatusTOSRequired || outTOS.ConsoleURL != GoogleCloudConsoleURL {
		t.Fatalf("TOS 响应体不符合契约: %+v", outTOS)
	}

	// 7. 非命令行账号返回 disabled 且不调用引导器。
	callsBefore := mock.callCount()
	recNonCLI := doReq(http.MethodPost, "/api/accounts/"+nonCLI.ID+"/async-quota", map[string]any{"action": "auto"}, adminToken)
	if recNonCLI.Code != http.StatusOK {
		t.Fatalf("非 CLI 账号应返回 200 disabled，实际 %d: %s", recNonCLI.Code, recNonCLI.Body.String())
	}
	var outNonCLI AsyncQuotaSetupOutputBody
	_ = json.Unmarshal(recNonCLI.Body.Bytes(), &outNonCLI)
	if outNonCLI.AsyncAPIStatus != AsyncQuotaStatusDisabled || mock.callCount() != callsBefore {
		t.Fatalf("非 CLI 账号应返回 disabled 且零调用引导器: out=%+v calls=%d", outNonCLI, mock.callCount())
	}

	// 8. 确认已写入审计日志。
	var auditCnt int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action = 'account.async_quota_setup' AND resource = ?`, cliID).Scan(&auditCnt); err != nil || auditCnt < 4 {
		t.Fatalf("应记录管理员配额配置审计日志，实际 count=%d err=%v", auditCnt, err)
	}
}

func TestS58SyncSilentBootstrapAndTransferCompatibility(t *testing.T) {
	now := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	ctx := context.Background()

	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	// 按真实官方 CLI 流程登记一个原生命令行账号。
	start, err := svc.startCLIEnvironment(ctx, "同步联动CLI")
	if err != nil {
		t.Fatal(err)
	}
	// 使用与测试注入时钟一致的登录校验时刻，避免系统墙钟越过固定测试日期后误判登录环境过期。
	dir, finish, err := beginCLIProfileLoginAt(ctx, store, svc.settings.DataDir, start.EnvironmentID, now)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, dir, "whoami", "Email: sync-async@example.test\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email")
	writeCLIReply(t, dir, "usage", "Current balance: 88.50 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
	writeCLIReply(t, dir, "sessions", "[colab] No active sessions found on server.")
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	// 同时写入非空密钥环夹具文件供导出/导入迁移兼容性核验。
	keyringDir := filepath.Join(dir, ".local", "share", "python_keyring")
	if err := os.MkdirAll(keyringDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyringDir, "keyring_pass.cfg"), []byte("[colab]\ntoken=FAKE-KEYRING-TEST-ONLY\n"), 0600); err != nil {
		t.Fatal(err)
	}

	comp, err := svc.completeCLIEnvironment(ctx, start.EnvironmentID)
	if err != nil || comp.Status != "registered" {
		t.Fatalf("注册测试 CLI 账号失败: out=%+v err=%v", comp, err)
	}

	// 1. 注入引导器，触发 SyncAccount：应自动静默引导异步配额项目且返回在同步结果中。
	mock := &s58MockBootstrapper{
		fn: func(_ context.Context, _ string, _ string) (*AsyncQuotaBootstrapResult, error) {
			return &AsyncQuotaBootstrapResult{
				ProjectID: "colab-sync-5005",
				Source:    AsyncQuotaSourceAuto,
				Status:    AsyncQuotaStatusReady,
				Message:   "同步后静默启用成功",
			}, nil
		},
	}
	svc.SetAsyncQuotaBootstrapper(mock)

	syncRes, err := svc.SyncAccount(ctx, comp.AccountID, "admin")
	if err != nil {
		t.Fatalf("CLI 账号同步失败: %v", err)
	}
	if syncRes.Account.CUBalance != 88.5 || syncRes.Account.Entitlements == nil ||
		syncRes.Account.Entitlements.AsyncQuotaProject != "colab-sync-5005" ||
		syncRes.Account.Entitlements.AsyncAPIStatus != AsyncQuotaStatusReady ||
		mock.callCount() != 1 {
		t.Fatalf("同步后未静默完成异步配额引导: acc=%+v calls=%d", syncRes.Account, mock.callCount())
	}

	// 2. 冷却期内再次同步不重复调用引导器。
	if _, err := svc.SyncAccount(ctx, comp.AccountID, "admin"); err != nil {
		t.Fatalf("第二次同步失败: %v", err)
	}
	if mock.callCount() != 1 {
		t.Fatalf("12 小时冷却期内再次同步不应重复打引导器，实际 %d 次", mock.callCount())
	}

	// 3. 标记失效并让引导器报错：SyncAccount 余额同步必须照常成功，绝不被异步配额异常阻断！
	svc.MarkAccountQuotaProjectStale(ctx, comp.AccountID, "模拟 403 降级")
	mock.fn = func(_ context.Context, _ string, _ string) (*AsyncQuotaBootstrapResult, error) {
		return nil, errors.New("模拟引导失败")
	}
	writeCLIReply(t, dir, "usage", "Current balance: 80.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
	syncRes2, err := svc.SyncAccount(ctx, comp.AccountID, "admin")
	if err != nil {
		t.Fatalf("异步配额引导失败绝不应阻断普通余额同步: %v", err)
	}
	if syncRes2.Account.CUBalance != 80.0 {
		t.Fatalf("余额同步结果应更新为 80.0，实际 %.2f", syncRes2.Account.CUBalance)
	}

	// 4. 验证含异步配额字段的 CLI 账号迁移导出与跨实例导入 100% 兼容无校验冲突。
	exp, err := svc.ExportCredentials(ctx, "", "admin")
	if err != nil || exp.Accounts != 1 || exp.CLIAccounts != 1 {
		t.Fatalf("含异步配额字段账号导出失败: out=%+v err=%v", exp, err)
	}
	dstSvc, _, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	imp, err := dstSvc.ImportCredentials(ctx, CredentialImportInput{Bundle: exp.Bundle}, "admin")
	if err != nil || imp.Created != 1 || imp.Failed != 0 {
		t.Fatalf("含异步配额字段账号导入新实例失败: out=%+v err=%v", imp, err)
	}
}

func TestS58EntitlementRefreshAndNoBootstrapperAndCLIWebOAuthDisabled(t *testing.T) {
	now := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	ctx := context.Background()

	// 1. CLI Web OAuth 账号（带 google_account_bindings mode='live'）应直接判定 disabled，不触发引导。
	cliWebID, _ := seedS58CLIAccount(t, svc, store, "网页CLI号", "cli-web@example.invalid", "compute")
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO google_account_bindings (account_id, mode, email_key, google_subject_hash)
		 VALUES (?, 'live', 'cli-web@example.invalid', 'FAKE-SUBJ-HASH-TEST-ONLY')`,
		cliWebID,
	); err != nil {
		t.Fatalf("写入网页绑定记录失败: %v", err)
	}
	if pid, _, st := svc.ResolveAccountQuotaProject(ctx, cliWebID); pid != "" || st != AsyncQuotaStatusDisabled {
		t.Fatalf("CLI Web OAuth 账号应返回 disabled，实际 pid=%q st=%q", pid, st)
	}

	// 2. 无 bootstrapper 注入时，set / clear / auto 与全局兜底仍应安全可用。
	cliID, _ := seedS58CLIAccount(t, svc, store, "无引导器CLI号", "noboot@example.invalid", "compute")
	outSet, err := svc.SetupAccountAsyncQuota(ctx, cliID, AsyncQuotaSetupInputBody{
		Action:         "set",
		QuotaProjectID: "manual-offline-proj-01",
	}, "admin")
	if err != nil || outSet.AsyncQuotaProject != "manual-offline-proj-01" || outSet.AsyncQuotaSource != AsyncQuotaSourceManual || outSet.AsyncAPIStatus != AsyncQuotaStatusReady {
		t.Fatalf("无引导器时手动设置应落库生效: out=%+v err=%v", outSet, err)
	}
	if pid, src, st := svc.ResolveAccountQuotaProject(ctx, cliID); pid != "manual-offline-proj-01" || src != AsyncQuotaSourceManual || st != AsyncQuotaStatusReady {
		t.Fatalf("无引导器手动设置后解析异常: pid=%q src=%q st=%q", pid, src, st)
	}
	// 清空手动覆盖并配置全局兜底（使用对象格式 JSON 测试兼容性）。
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)`,
		GlobalAsyncQuotaSettingKey, `{"project_id":"global-obj-proj-09"}`, formatISOUTC(now),
	); err != nil {
		t.Fatalf("写入全局对象配额设置失败: %v", err)
	}
	outClear, err := svc.SetupAccountAsyncQuota(ctx, cliID, AsyncQuotaSetupInputBody{Action: "clear"}, "admin")
	if err != nil || outClear.AsyncQuotaProject != "global-obj-proj-09" || outClear.AsyncQuotaSource != AsyncQuotaSourceGlobal || outClear.AsyncAPIStatus != AsyncQuotaStatusReady {
		t.Fatalf("clear 后无引导器时应回退展示全局配额项目: out=%+v err=%v", outClear, err)
	}

	// 3. set 在引导器返回 unavailable 时：保存 manual_quota_project，但不被 ResolveAccountQuotaProject 当作 ready 返回。
	if _, err := store.SQL.ExecContext(ctx, `DELETE FROM system_settings WHERE key = ?`, GlobalAsyncQuotaSettingKey); err != nil {
		t.Fatalf("清理全局设置失败: %v", err)
	}
	svc.SetAsyncQuotaBootstrapper(&s58MockBootstrapper{
		fn: func(_ context.Context, _ string, preferred string) (*AsyncQuotaBootstrapResult, error) {
			return &AsyncQuotaBootstrapResult{
				ProjectID: preferred,
				Source:    AsyncQuotaSourceManual,
				Status:    AsyncQuotaStatusUnavailable,
				Message:   "该项目暂无权限启用 colaboratory.googleapis.com",
			}, nil
		},
	})
	outUnavail, err := svc.SetupAccountAsyncQuota(ctx, cliID, AsyncQuotaSetupInputBody{
		Action:         "set",
		QuotaProjectID: "manual-denied-proj-02",
	}, "admin")
	if err != nil || outUnavail.AsyncAPIStatus != AsyncQuotaStatusUnavailable || outUnavail.AsyncQuotaProject != "manual-denied-proj-02" {
		t.Fatalf("set 返回 unavailable 响应异常: out=%+v err=%v", outUnavail, err)
	}
	if pid, _, st := svc.ResolveAccountQuotaProject(ctx, cliID); pid != "" || st != AsyncQuotaStatusUnavailable {
		t.Fatalf("校验失败的手动项目不应被当作可用项目返回: pid=%q st=%q", pid, st)
	}

	// 4. 后台权益刷新 refreshEntitlement 对原生 CLI 账号静默触发异步配额引导。
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
	start, err := svc.startCLIEnvironment(ctx, "权益刷新CLI号")
	if err != nil {
		t.Fatal(err)
	}
	// 使用与测试注入时钟一致的登录校验时刻，避免系统墙钟越过固定测试日期后误判登录环境过期。
	dir, finish, err := beginCLIProfileLoginAt(ctx, store, svc.settings.DataDir, start.EnvironmentID, now)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, dir, "whoami", "Email: refresh-async@example.test\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email")
	writeCLIReply(t, dir, "usage", "Current balance: 66.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
	writeCLIReply(t, dir, "sessions", "[colab] No active sessions found on server.")
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	// 注册期间先不注入引导器，避免注册自带同步提前触发。
	svc.SetAsyncQuotaBootstrapper(nil)
	comp, err := svc.completeCLIEnvironment(ctx, start.EnvironmentID)
	if err != nil || comp.Status != "registered" {
		t.Fatalf("注册权益刷新 CLI 号失败: out=%+v err=%v", comp, err)
	}
	// 清空权益缓存时间使其满足 refreshDue，随后注入引导器并跑一次 refreshEntitlement。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = '{}' WHERE id = ?`, comp.AccountID); err != nil {
		t.Fatal(err)
	}
	refMock := &s58MockBootstrapper{
		fn: func(_ context.Context, _ string, _ string) (*AsyncQuotaBootstrapResult, error) {
			return &AsyncQuotaBootstrapResult{
				ProjectID: "colab-refresh-7007",
				Source:    AsyncQuotaSourceAuto,
				Status:    AsyncQuotaStatusReady,
				Message:   "定期权益刷新静默启用成功",
			}, nil
		},
	}
	svc.SetAsyncQuotaBootstrapper(refMock)
	if err := svc.refreshEntitlement(ctx, comp.AccountID); err != nil {
		t.Fatalf("refreshEntitlement 执行失败: %v", err)
	}
	if refMock.callCount() != 1 {
		t.Fatalf("refreshEntitlement 应静默触发 1 次异步配额引导，实际 %d 次", refMock.callCount())
	}
	pid, src, st := svc.ResolveAccountQuotaProject(ctx, comp.AccountID)
	if pid != "colab-refresh-7007" || src != AsyncQuotaSourceAuto || st != AsyncQuotaStatusReady {
		t.Fatalf("refreshEntitlement 静默引导后应可解析出新项目: pid=%q src=%q st=%q", pid, src, st)
	}
}

func TestS58RevP13TimeoutWritesShortBackoffAndStopsRetryStorm(t *testing.T) {
	now := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	curNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(curNow))
	ctx := context.Background()

	cliID, _ := seedS58CLIAccount(t, svc, store, "超时退避CLI号", "timeout-cli@example.invalid", "compute")
	// 预置硬件权益，确认超时落盘退避绝不破坏既有硬件字段。
	hwRaw := entitlementCache{}.observe(&colab.CCUInfo{
		Hardware: &colab.HardwareEligibility{EligibleGPUs: []string{"T4", "G4"}},
	}, curNow(), false)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, hwRaw, cliID); err != nil {
		t.Fatalf("预置硬件权益失败: %v", err)
	}

	entered := make(chan struct{})
	var hits atomic.Int32
	mock := &s58MockBootstrapper{
		fn: func(callCtx context.Context, _ string, _ string) (*AsyncQuotaBootstrapResult, error) {
			if hits.Add(1) == 1 {
				close(entered)
				<-callCtx.Done()
				return nil, callCtx.Err()
			}
			return &AsyncQuotaBootstrapResult{
				ProjectID: "colab-after-backoff-01",
				Source:    AsyncQuotaSourceAuto,
				Status:    AsyncQuotaStatusReady,
				Message:   "退避期后重试成功",
			}, nil
		},
	}
	svc.SetAsyncQuotaBootstrapper(mock)

	// 1. 主叫带短超时，并发等待者带长上下文：主叫超时后等待者不得立刻二次重起建项！
	shortCtx, cancelShort := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancelShort()

	leaderErrCh := make(chan error, 1)
	go func() {
		_, e := svc.EnsureAccountAsyncQuota(shortCtx, cliID, false)
		leaderErrCh <- e
	}()
	<-entered

	waiterErrCh := make(chan error, 1)
	go func() {
		_, e := svc.EnsureAccountAsyncQuota(ctx, cliID, false)
		waiterErrCh <- e
	}()
	time.Sleep(15 * time.Millisecond)

	if err := <-leaderErrCh; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("主叫短超时应返回 DeadlineExceeded，实际: %v", err)
	}
	if err := <-waiterErrCh; err != nil {
		t.Fatalf("并发非强制等待者在短退避落盘后应安全返回缓存态而非报错: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("短超时放弃后，并发等待者不得二次重起建项，期望调用 1 次，实际 %d 次", got)
	}

	// 核验数据库已落盘退避时间戳，且不污染状态与既有硬件资格。
	var raw string
	if err := store.SQL.QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, cliID).Scan(&raw); err != nil {
		t.Fatalf("读取权益列失败: %v", err)
	}
	c := decodeEntitlements(raw)
	if c.AsyncAttemptedAt == "" {
		t.Fatalf("超时放弃后必须写入 AsyncAttemptedAt 退避记录，实际为空: %+v", c)
	}
	if c.AsyncAPIStatus != "" || !slices.Equal(c.EligibleGPUs, []string{"T4", "G4"}) {
		t.Fatalf("超时退避不得破坏原状态或硬件资格: %+v", c)
	}

	// 2. 紧接着 1 秒及 4 分 59 秒内非强制调用均应命中短退避，不触发重复建项。
	advance(time.Second)
	if _, err := svc.EnsureAccountAsyncQuota(ctx, cliID, false); err != nil || hits.Load() != 1 {
		t.Fatalf("超时后 1 秒内应命中短退避，实际 hits=%d err=%v", hits.Load(), err)
	}
	advance(4*time.Minute + 58*time.Second)
	if _, err := svc.EnsureAccountAsyncQuota(ctx, cliID, false); err != nil || hits.Load() != 1 {
		t.Fatalf("超时后 4 分 59 秒内仍应在短退避窗口内，实际 hits=%d err=%v", hits.Load(), err)
	}

	// 3. 超过 5 分钟短退避窗口后，自动重试并成功就绪。
	advance(2 * time.Second)
	out, err := svc.EnsureAccountAsyncQuota(ctx, cliID, false)
	if err != nil || out.AsyncAPIStatus != AsyncQuotaStatusReady || out.AsyncQuotaProject != "colab-after-backoff-01" || hits.Load() != 2 {
		t.Fatalf("超过短退避窗口后应自动重试并就绪: out=%+v err=%v hits=%d", out, err, hits.Load())
	}

	// 4. 失效态（MarkAccountQuotaProjectStale）遇超时同样落 5 分钟短退避（而非 1 小时或 0 秒风暴），且 force=true 可立即绕过。
	svc.MarkAccountQuotaProjectStale(ctx, cliID, "模拟 403 降级")
	hits.Store(0)
	mock.fn = func(callCtx context.Context, _ string, _ string) (*AsyncQuotaBootstrapResult, error) {
		n := hits.Add(1)
		if n == 1 {
			<-callCtx.Done()
			return nil, callCtx.Err()
		}
		return &AsyncQuotaBootstrapResult{
			ProjectID: "colab-force-recover-02",
			Source:    AsyncQuotaSourceAuto,
			Status:    AsyncQuotaStatusReady,
			Message:   "强制重试恢复",
		}, nil
	}
	shortCtx2, cancelShort2 := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancelShort2()
	if _, err := svc.EnsureAccountAsyncQuota(shortCtx2, cliID, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("失效后短超时应返回 DeadlineExceeded，实际: %v", err)
	}
	advance(time.Second)
	if _, err := svc.EnsureAccountAsyncQuota(ctx, cliID, false); err != nil || hits.Load() != 1 {
		t.Fatalf("失效后超时 1 秒内应命中短退避，实际 hits=%d err=%v", hits.Load(), err)
	}
	// force=true 立即绕过短退避。
	outForce, err := svc.EnsureAccountAsyncQuota(ctx, cliID, true)
	if err != nil || outForce.AsyncQuotaProject != "colab-force-recover-02" || hits.Load() != 2 {
		t.Fatalf("force=true 应立即绕过短退避: out=%+v err=%v hits=%d", outForce, err, hits.Load())
	}
}

func TestS58RevP15SingleflightRespectsForceAndSaveManual(t *testing.T) {
	now := time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	ctx := context.Background()

	cliID, _ := seedS58CLIAccount(t, svc, store, "单飞意图CLI号", "sf-intent@example.invalid", "compute")
	// 预置失效的手动项目 manual-race-01，使后台 EnsureAccountAsyncQuota(force=false) 带 preferred="manual-race-01" 发起单飞。
	staleManual, _ := json.Marshal(entitlementCache{
		ManualQuotaProject: "manual-race-01",
		AsyncAPIStatus:     AsyncQuotaStatusUnavailable,
		AsyncAttemptedAt:   "",
	})
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(staleManual), cliID); err != nil {
		t.Fatalf("写入初始状态失败: %v", err)
	}

	bgEntered := make(chan struct{})
	bgRelease := make(chan struct{})
	var calls atomic.Int32
	svc.SetAsyncQuotaBootstrapper(&s58MockBootstrapper{
		fn: func(_ context.Context, _ string, preferred string) (*AsyncQuotaBootstrapResult, error) {
			n := calls.Add(1)
			if n == 1 {
				close(bgEntered)
				<-bgRelease
				return &AsyncQuotaBootstrapResult{
					ProjectID: preferred,
					Source:    AsyncQuotaSourceManual,
					Status:    AsyncQuotaStatusReady,
					Message:   "后台探测完成",
				}, nil
			}
			return &AsyncQuotaBootstrapResult{
				ProjectID: preferred,
				Source:    AsyncQuotaSourceManual,
				Status:    AsyncQuotaStatusReady,
				Message:   "管理员强制保存并验证完成",
			}, nil
		},
	})

	// 1. 后台 EnsureAccountAsyncQuota(force=false, saveManual=false) 先占住单飞槽位。
	bgDone := make(chan error, 1)
	go func() {
		_, e := svc.EnsureAccountAsyncQuota(ctx, cliID, false)
		bgDone <- e
	}()
	<-bgEntered

	// 模拟后台探测期间数据库中的 manual_quota_project 已被并发清空，此时管理员并发发起 action="set"（force=true, saveManual=true, 同 preferred）。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = '{}' WHERE id = ?`, cliID); err != nil {
		t.Fatalf("模拟清空手动项目失败: %v", err)
	}
	adminOutCh := make(chan *AsyncQuotaSetupOutputBody, 1)
	adminErrCh := make(chan error, 1)
	go func() {
		out, e := svc.SetupAccountAsyncQuota(ctx, cliID, AsyncQuotaSetupInputBody{
			Action:         "set",
			QuotaProjectID: "manual-race-01",
		}, "admin")
		adminOutCh <- out
		adminErrCh <- e
	}()

	// 稍候让管理员协程进入单飞等待队列，然后放行后台单飞。
	time.Sleep(25 * time.Millisecond)
	close(bgRelease)

	if err := <-bgDone; err != nil {
		t.Fatalf("后台单飞失败: %v", err)
	}
	adminOut := <-adminOutCh
	if err := <-adminErrCh; err != nil {
		t.Fatalf("管理员并发 set 失败: %v", err)
	}

	// 关键断言：管理员的 saveManual=true / force=true 绝不能被后台单飞吞掉，必须独立执行第 2 次并落库 manual_quota_project！
	if got := calls.Load(); got != 2 {
		t.Fatalf("管理员并发 set（force=true, saveManual=true）被后台单飞错误吞掉：期望引导 2 次，实际 %d 次", got)
	}
	if adminOut == nil || adminOut.AsyncAPIMessage != "管理员强制保存并验证完成" {
		t.Fatalf("管理员应收到独立强制验证结果，实际: %+v", adminOut)
	}
	var finalRaw string
	if err := store.SQL.QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, cliID).Scan(&finalRaw); err != nil {
		t.Fatalf("读取最终权益列失败: %v", err)
	}
	if gotManual := decodeEntitlements(finalRaw).ManualQuotaProject; gotManual != "manual-race-01" {
		t.Fatalf("管理员并发 set 后 manual_quota_project 丢失（被后台单飞吞掉），实际 %q", gotManual)
	}

	// 2. 再验证同账号后台 EnsureAccountAsyncQuota(force=false) 占槽时，并发的 EnsureAccountAsyncQuota(force=true) 同样不被吞掉。
	calls.Store(0)
	bg2Entered := make(chan struct{})
	bg2Release := make(chan struct{})
	svc.MarkAccountQuotaProjectStale(ctx, cliID, "重置以测试 force 并发")
	svc.SetAsyncQuotaBootstrapper(&s58MockBootstrapper{
		fn: func(_ context.Context, _ string, preferred string) (*AsyncQuotaBootstrapResult, error) {
			if calls.Add(1) == 1 {
				close(bg2Entered)
				<-bg2Release
			}
			return &AsyncQuotaBootstrapResult{
				ProjectID: preferred,
				Source:    AsyncQuotaSourceManual,
				Status:    AsyncQuotaStatusReady,
				Message:   "ok",
			}, nil
		},
	})
	bg2Done := make(chan error, 1)
	go func() {
		_, e := svc.EnsureAccountAsyncQuota(ctx, cliID, false)
		bg2Done <- e
	}()
	<-bg2Entered

	forceDone := make(chan error, 1)
	go func() {
		_, e := svc.EnsureAccountAsyncQuota(ctx, cliID, true)
		forceDone <- e
	}()
	time.Sleep(25 * time.Millisecond)
	close(bg2Release)
	if err := <-bg2Done; err != nil {
		t.Fatalf("后台探测失败: %v", err)
	}
	if err := <-forceDone; err != nil {
		t.Fatalf("并发 force=true 刷新失败: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("并发 force=true 刷新不得被后台 force=false 单飞吞掉，期望 2 次，实际 %d 次", got)
	}
}

func TestS58RevP24GlobalFallbackDisplayMatchesResolve(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	ctx := context.Background()

	cliID, _ := seedS58CLIAccount(t, svc, store, "全局兜底一致CLI号", "global-parity@example.invalid", "compute")
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)`,
		GlobalAsyncQuotaSettingKey, `"global-parity-proj-99"`, formatISOUTC(now),
	); err != nil {
		t.Fatalf("写入全局默认配额项目失败: %v", err)
	}

	assertParity := func(label, wantProject, wantSource, wantStatus, wantMsgSubstr string) {
		t.Helper()
		rProj, rSrc, rStatus := svc.ResolveAccountQuotaProject(ctx, cliID)
		if rProj != wantProject || rSrc != wantSource || rStatus != wantStatus {
			t.Fatalf("[%s] ResolveAccountQuotaProject 返回 (%q,%q,%q)，期望 (%q,%q,%q)",
				label, rProj, rSrc, rStatus, wantProject, wantSource, wantStatus)
		}
		acc, err := svc.GetAccount(ctx, cliID)
		if err != nil || acc.Entitlements == nil {
			t.Fatalf("[%s] GetAccount 失败: %v", label, err)
		}
		if acc.Entitlements.AsyncQuotaProject != rProj || acc.Entitlements.AsyncQuotaSource != rSrc || acc.Entitlements.AsyncAPIStatus != rStatus {
			t.Fatalf("[%s] GetAccount 展示 (%q,%q,%q) 与 ResolveAccountQuotaProject (%q,%q,%q) 口径不一致",
				label, acc.Entitlements.AsyncQuotaProject, acc.Entitlements.AsyncQuotaSource, acc.Entitlements.AsyncAPIStatus, rProj, rSrc, rStatus)
		}
		if wantMsgSubstr != "" && !strings.Contains(acc.Entitlements.AsyncAPIMessage, wantMsgSubstr) {
			t.Fatalf("[%s] GetAccount 兜底说明应包含 %q，实际 %q", label, wantMsgSubstr, acc.Entitlements.AsyncAPIMessage)
		}
		list, err := svc.ListAccounts(ctx)
		if err != nil || len(list.Items) == 0 || list.Items[0].Entitlements == nil {
			t.Fatalf("[%s] ListAccounts 失败: %v", label, err)
		}
		le := list.Items[0].Entitlements
		if le.AsyncQuotaProject != rProj || le.AsyncQuotaSource != rSrc || le.AsyncAPIStatus != rStatus {
			t.Fatalf("[%s] ListAccounts 展示 (%q,%q,%q) 与 ResolveAccountQuotaProject (%q,%q,%q) 口径不一致",
				label, le.AsyncQuotaProject, le.AsyncQuotaSource, le.AsyncAPIStatus, rProj, rSrc, rStatus)
		}
	}

	// 1. 账号独立项目处于 tos_required 时：调度实际回退全局默认项目，展示层必须同步体现全局兜底与原因。
	tosRaw, _ := json.Marshal(entitlementCache{
		AsyncAPIStatus:  AsyncQuotaStatusTOSRequired,
		AsyncAPIMessage: "需先前往谷歌云控制台同意服务条款",
		AsyncCheckedAt:  formatISOUTC(now),
	})
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(tosRaw), cliID); err != nil {
		t.Fatal(err)
	}
	assertParity("tos_required回退全局", "global-parity-proj-99", AsyncQuotaSourceGlobal, AsyncQuotaStatusReady, "服务条款")

	// 2. 账号独立项目处于 unavailable 时：调度实际回退全局默认项目，展示层必须同步体现全局兜底与原故障说明。
	svc.MarkAccountQuotaProjectStale(ctx, cliID, "403 SERVICE_DISABLED")
	assertParity("unavailable回退全局", "global-parity-proj-99", AsyncQuotaSourceGlobal, AsyncQuotaStatusReady, "403 SERVICE_DISABLED")

	// 3. 账号存在显式手动覆盖项目且状态为 ready（即使缓存里旧 async_quota_project 为 auto）：展示与解析均须返回手动项目。
	manRaw, _ := json.Marshal(entitlementCache{
		ManualQuotaProject: "manual-override-proj-07",
		AsyncQuotaProject:  "auto-stale-proj-01",
		AsyncQuotaSource:   AsyncQuotaSourceAuto,
		AsyncAPIStatus:     AsyncQuotaStatusReady,
	})
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(manRaw), cliID); err != nil {
		t.Fatal(err)
	}
	assertParity("手动覆盖优先", "manual-override-proj-07", AsyncQuotaSourceManual, AsyncQuotaStatusReady, "")

	// 4. 移除全局默认项目后，底层 unavailable 状态重新如实透出（证明全局兜底展示不覆盖库内原始探测状态）。
	svc.MarkAccountQuotaProjectStale(ctx, cliID, "403 SERVICE_DISABLED")
	if _, err := store.SQL.ExecContext(ctx, `DELETE FROM system_settings WHERE key = ?`, GlobalAsyncQuotaSettingKey); err != nil {
		t.Fatal(err)
	}
	assertParity("无全局后还原unavailable", "", "", AsyncQuotaStatusUnavailable, "403 SERVICE_DISABLED")
}
