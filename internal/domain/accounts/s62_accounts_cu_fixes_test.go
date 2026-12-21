package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS62SilentAsyncQuotaBootstrapNonBlockingAndNoBackoffPoison 验证核心项 1（P1-01）：
// 同步主链路上的静默配额引导不得被调用方剩余上下文或 8 秒硬截断拦腰斩断并写入 5 分钟退避阻塞抢卡懒引导；
// 慢引导应在后台以 35 秒完整预算继续完成，并与抢卡侧复用同一单飞，绝不丢弃在途建项。
func TestS62SilentAsyncQuotaBootstrapNonBlockingAndNoBackoffPoison(t *testing.T) {
	now := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	ctx := context.Background()

	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	start, err := svc.startCLIEnvironment(ctx, "S62静默引导号")
	if err != nil {
		t.Fatal(err)
	}
	dir, finish, err := beginCLIProfileLoginAt(ctx, store, svc.settings.DataDir, start.EnvironmentID, now)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, dir, "whoami", "Email: s62-silent@example.test\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email")
	writeCLIReply(t, dir, "usage", "Current balance: 120.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
	writeCLIReply(t, dir, "sessions", "[colab] No active sessions found on server.")
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	comp, err := svc.completeCLIEnvironment(ctx, start.EnvironmentID)
	if err != nil || comp.Status != "registered" {
		t.Fatalf("注册测试原生命令行账号失败: out=%+v err=%v", comp, err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	var seenCtxDeadline time.Duration
	var mu sync.Mutex
	svc.SetAsyncQuotaBootstrapper(&s58MockBootstrapper{
		fn: func(callCtx context.Context, _ string, _ string) (*AsyncQuotaBootstrapResult, error) {
			if calls.Add(1) == 1 {
				if dl, ok := callCtx.Deadline(); ok {
					mu.Lock()
					seenCtxDeadline = time.Until(dl)
					mu.Unlock()
				}
				close(entered)
			}
			select {
			case <-release:
				return &AsyncQuotaBootstrapResult{
					ProjectID: "colab-s62-bg001",
					Source:    AsyncQuotaSourceAuto,
					Status:    AsyncQuotaStatusReady,
					Message:   "后台完整预算引导完成",
				}, nil
			case <-callCtx.Done():
				return nil, callCtx.Err()
			}
		},
	})

	// 将前台温和等待窗压短至 50ms，且慢引导器必须等 SyncAccount 返回后才由测试放行 release：
	// 若 SyncAccount 阻塞等待慢引导（如旧版 8 秒硬等）或因外层取消而打断后台 35 秒引导，此处必失败。
	svc.asyncQuotaSilentWait = 50 * time.Millisecond
	syncCtx, cancelSync := context.WithCancel(ctx)
	defer cancelSync()
	syncRes, err := svc.SyncAccount(syncCtx, comp.AccountID, "admin")
	if err != nil {
		t.Fatalf("主同步不应因静默配额慢引导而失败: %v", err)
	}
	if syncRes.Account.CUBalance != 120.0 {
		t.Fatalf("主同步余额应为 120.0，实际 %.2f", syncRes.Account.CUBalance)
	}

	// 确认静默引导确实已进入后台，且其预算接近 35 秒而非被外层剩余上下文或 8 秒截断。
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("静默配额引导未触发")
	}
	mu.Lock()
	budget := seenCtxDeadline
	mu.Unlock()
	if budget < 20*time.Second {
		t.Fatalf("静默配额引导预算过短（被主链路剩余上下文或 8 秒截断）：got=%v want>=20s", budget)
	}

	// 主动取消外层 syncCtx 模拟请求结束：后台引导绝不应被取消或落盘 5 分钟退避！
	cancelSync()
	time.Sleep(30 * time.Millisecond)

	var midRaw string
	if err := store.Reader().QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, comp.AccountID).Scan(&midRaw); err != nil {
		t.Fatal(err)
	}
	midCache := decodeEntitlements(midRaw)
	if midCache.AsyncBackoffUntil != "" {
		t.Fatalf("同步静默等待结束不应写入 5 分钟退避阻塞抢卡懒引导：backoff=%q", midCache.AsyncBackoffUntil)
	}

	// 模拟抢卡侧紧随其后发起 EnsureAccountAsyncQuota：应复用在途后台单飞并顺利拿到 ready。
	racerDone := make(chan *AsyncQuotaSetupOutputBody, 1)
	racerErr := make(chan error, 1)
	go func() {
		out, e := svc.EnsureAccountAsyncQuota(ctx, comp.AccountID, false)
		racerDone <- out
		racerErr <- e
	}()
	time.Sleep(25 * time.Millisecond)
	close(release)

	out := <-racerDone
	if e := <-racerErr; e != nil || out == nil || out.AsyncAPIStatus != AsyncQuotaStatusReady || out.AsyncQuotaProject != "colab-s62-bg001" {
		t.Fatalf("抢卡侧未能复用在途静默引导并就绪：out=%+v err=%v", out, e)
	}
	if calls.Load() != 1 {
		t.Fatalf("静默后台与抢卡侧应共享单飞只调用 1 次引导器，实际 %d 次", calls.Load())
	}
}

// TestS62SetupAutoWithoutBootstrapperPreservesManualQuotaProject 验证无引导器时 action=auto 不误清管理员显式手动配额项目。
func TestS62SetupAutoWithoutBootstrapperPreservesManualQuotaProject(t *testing.T) {
	now := time.Date(2026, 12, 19, 8, 10, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	ctx := context.Background()

	cliID, _ := seedS58CLIAccount(t, svc, store, "S62手动保护号", "s62-man-keep@example.invalid", "compute")
	if _, err := svc.SetupAccountAsyncQuota(ctx, cliID, AsyncQuotaSetupInputBody{
		Action:         "set",
		QuotaProjectID: "manual-admin-keep01",
	}, "admin"); err != nil {
		t.Fatalf("预设手动配额项目失败: %v", err)
	}
	// 引导器未就绪（bootstrapper == nil）时执行 action="auto" 不得清空 ManualQuotaProject。
	if _, err := svc.SetupAccountAsyncQuota(ctx, cliID, AsyncQuotaSetupInputBody{Action: "auto"}, "admin"); err != nil {
		t.Fatalf("无引导器调用 auto 失败: %v", err)
	}
	var raw string
	if err := store.Reader().QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, cliID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if got := decodeEntitlements(raw).ManualQuotaProject; got != "manual-admin-keep01" {
		t.Fatalf("无引导器调用 auto 误清了管理员显式 manual_quota_project：got=%q want=%q", got, "manual-admin-keep01")
	}
}

// TestS62GlobalQuotaProjectChangeResetsSubscriptionCooldown 验证核心项 1（P2-04）：
// 全局兜底配额项目变更后，依赖全局兜底且上次订阅探测非 ok（如 api_disabled / permission_denied）的账号
// 应打破 24 小时冷却立即重新探测官方订阅档位；若新全局项目仍失败则按新项目恢复 24 小时冷却不形成风暴。
func TestS62GlobalQuotaProjectChangeResetsSubscriptionCooldown(t *testing.T) {
	now := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	curNow := now
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return curNow }))
	ctx := context.Background()

	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	start, err := svc.startCLIEnvironment(ctx, "S62全局兜底冷却号")
	if err != nil {
		t.Fatal(err)
	}
	dir, finish, err := beginCLIProfileLoginAt(ctx, store, svc.settings.DataDir, start.EnvironmentID, curNow)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, dir, "whoami", "Email: s62-global@example.test\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email")
	writeCLIReply(t, dir, "usage", "Current balance: 99.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
	writeCLIReply(t, dir, "sessions", "[colab] No active sessions found on server.")
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	comp, err := svc.completeCLIEnvironment(ctx, start.EnvironmentID)
	if err != nil || comp.Status != "registered" {
		t.Fatalf("注册测试原生 CLI 号失败: out=%+v err=%v", comp, err)
	}

	// 1. 预置全局兜底项目为 global-bad-proj01，且账号 10 分钟前订阅探测录得 api_disabled（处于 24 小时冷却）。
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)`,
		GlobalAsyncQuotaSettingKey, `"global-bad-proj01"`, formatISOUTC(curNow),
	); err != nil {
		t.Fatal(err)
	}
	tenMinAgo := formatISOUTC(curNow.Add(-10 * time.Minute))
	seedRaw, _ := json.Marshal(entitlementCache{
		AttemptedAt:             tenMinAgo,
		SubscriptionStatus:      "api_disabled",
		SubscriptionAttemptedAt: tenMinAgo,
		hardwareSnapshot: hardwareSnapshot{
			HardwareStatus:    "ok",
			HardwareCheckedAt: tenMinAgo,
			EligibleGPUs:      []string{"T4", "L4"},
		},
	})
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(seedRaw), comp.AccountID); err != nil {
		t.Fatal(err)
	}

	// 2. 管理员将全局兜底项目更换为 global-good-proj02。
	if _, err := store.SQL.ExecContext(ctx,
		`UPDATE system_settings SET value_json = ?, updated_at = ? WHERE key = ?`,
		`"global-good-proj02"`, formatISOUTC(curNow), GlobalAsyncQuotaSettingKey,
	); err != nil {
		t.Fatal(err)
	}

	// 3. 验证 refreshDueEntitlements 打破 24 小时冷却立即对受影响账号重探（通过观测 AttemptedAt / SubscriptionAttemptedAt 推进判定）。
	if err := svc.refreshDueEntitlements(ctx); err != nil {
		t.Fatalf("全局项目变更后权益刷新失败: %v", err)
	}
	var afterRaw string
	if err := store.Reader().QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, comp.AccountID).Scan(&afterRaw); err != nil {
		t.Fatal(err)
	}
	after := decodeEntitlements(afterRaw)
	if after.SubscriptionAttemptedAt == tenMinAgo {
		t.Fatalf("全局兜底配额项目变更后未重置受影响账号的 24 小时订阅探测冷却：subAttemptedAt=%q", after.SubscriptionAttemptedAt)
	}
}

// TestS62EntitlementFieldLevelMergePreservesRightsAndAsyncQuota 验证核心项 2（P2-01）：
// 在 SyncAccount 与 refreshEntitlement 请求上游在途期间，异步配额模块并发写入 async_* 字段后，
// 写回必须做字段级合并，同时保留双方互不冲突的更新，绝不静默丢弃本轮硬件/订阅/月度证据。
func TestS62EntitlementFieldLevelMergePreservesRightsAndAsyncQuota(t *testing.T) {
	t.Run("SyncAccount在途遇异步配额并发写入保留双方字段", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
		var svc *Service
		var accID string
		var injected atomic.Bool

		provider := &entitlementProvider{
			get: func() (*colab.CCUInfo, error) {
				return &colab.CCUInfo{
					CurrentBalance:     250.0,
					Hardware:           &colab.HardwareEligibility{EligibleGPUs: []string{"T4", "L4", "A100"}, IneligibleGPUs: []string{"H100"}},
					SubscriptionTier:   "pro",
					SubscriptionStatus: "ok",
				}, nil
			},
			list: func() {
				if injected.CompareAndSwap(false, true) {
					_, err := svc.mutateAccountAsyncQuotaCache(context.Background(), accID, func(c *entitlementCache) {
						c.AsyncQuotaProject = "colab-concurrent-01"
						c.AsyncQuotaSource = AsyncQuotaSourceAuto
						c.AsyncAPIStatus = AsyncQuotaStatusReady
						c.AsyncCheckedAt = formatISOUTC(now)
					})
					if err != nil {
						t.Errorf("模拟并发写入异步配额失败: %v", err)
					}
				}
			},
		}
		var store *dbStoreAlias
		var s *Service
		s, st, _, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return now }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return provider, nil }),
		)
		svc = s
		_ = store
		acc, err := svc.CreateAccount(context.Background(), AccountCreateInput{
			Alias: "S62并发合并-同步", Email: "s62-merge-sync@example.invalid", Role: "compute", Tier: "pro", CUBalance: 50,
			CredentialsJSON: map[string]any{"access_token": "FAKE-S62-TOKEN-TEST-ONLY", "expires_at": now.Add(24 * time.Hour).Format(time.RFC3339)},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		accID = acc.ID

		if _, err := svc.SyncAccount(context.Background(), accID, "admin"); err != nil {
			t.Fatalf("SyncAccount 失败: %v", err)
		}
		var raw string
		if err := st.Reader().QueryRow(`SELECT colab_entitlements FROM accounts WHERE id = ?`, accID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		got := decodeEntitlements(raw)
		if got.HardwareStatus != "ok" || !slices.Equal(got.IneligibleGPUs, []string{"H100"}) || got.SubscriptionTier != "pro" {
			t.Fatalf("整列 CAS 冲突静默丢弃了本轮硬件与订阅权益: %+v", got)
		}
		if got.AsyncQuotaProject != "colab-concurrent-01" || got.AsyncAPIStatus != AsyncQuotaStatusReady {
			t.Fatalf("合并写回覆盖了并发写入的异步配额状态: %+v", got)
		}
	})

	t.Run("refreshEntitlement在途遇异步配额并发写入保留双方字段", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 10, 30, 0, 0, time.UTC)
		var svc *Service
		var accID string
		var injected atomic.Bool

		provider := &entitlementProvider{
			get: func() (*colab.CCUInfo, error) {
				if injected.CompareAndSwap(false, true) {
					_, err := svc.mutateAccountAsyncQuotaCache(context.Background(), accID, func(c *entitlementCache) {
						c.AsyncQuotaProject = "colab-concurrent-02"
						c.AsyncQuotaSource = AsyncQuotaSourceAuto
						c.AsyncAPIStatus = AsyncQuotaStatusReady
						c.AsyncCheckedAt = formatISOUTC(now)
					})
					if err != nil {
						t.Errorf("模拟并发写入异步配额失败: %v", err)
					}
				}
				return &colab.CCUInfo{
					CurrentBalance:     300.0,
					Hardware:           &colab.HardwareEligibility{EligibleGPUs: []string{"G4", "T4"}, IneligibleGPUs: []string{"H100"}},
					SubscriptionTier:   "pro_plus",
					SubscriptionStatus: "ok",
				}, nil
			},
		}
		s, st, _, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return now }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return provider, nil }),
		)
		svc = s
		acc, err := svc.CreateAccount(context.Background(), AccountCreateInput{
			Alias: "S62并发合并-刷新", Email: "s62-merge-ref@example.invalid", Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{"access_token": "FAKE-S62-TOKEN-TEST-ONLY", "expires_at": now.Add(24 * time.Hour).Format(time.RFC3339)},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		accID = acc.ID

		if err := svc.refreshEntitlement(context.Background(), accID); err != nil {
			t.Fatalf("refreshEntitlement 失败: %v", err)
		}
		var raw string
		if err := st.Reader().QueryRow(`SELECT colab_entitlements FROM accounts WHERE id = ?`, accID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		got := decodeEntitlements(raw)
		if got.HardwareStatus != "ok" || !slices.Equal(got.IneligibleGPUs, []string{"H100"}) || got.SubscriptionTier != "pro_plus" {
			t.Fatalf("refreshEntitlement 整列 CAS 冲突静默丢弃了本轮硬件与订阅权益: %+v", got)
		}
		if got.AsyncQuotaProject != "colab-concurrent-02" || got.AsyncAPIStatus != AsyncQuotaStatusReady {
			t.Fatalf("refreshEntitlement 合并写回覆盖了并发写入的异步配额状态: %+v", got)
		}
	})
}

type dbStoreAlias = struct{}

// TestS62TransientSyncFailurePreservesFreshHardwareExclusions 验证核心项 2（P2-03）：
// 2 小时内有效的官方硬件排除名单不得因单次同步网络/代理瞬时失败被覆写为 HardwareStatus="unavailable" 而失活，
// 同时必须维持 1 小时快速退避重试并在超过 2 小时后自然失效。
func TestS62TransientSyncFailurePreservesFreshHardwareExclusions(t *testing.T) {
	t0 := time.Date(2026, 12, 19, 11, 0, 0, 0, time.UTC)
	curNow := t0
	failNext := false
	provider := &entitlementProvider{
		get: func() (*colab.CCUInfo, error) {
			if failNext {
				return nil, errors.New("代理瞬时超时")
			}
			return &colab.CCUInfo{
				CurrentBalance:     150,
				Hardware:           &colab.HardwareEligibility{EligibleGPUs: []string{"T4", "L4"}, IneligibleGPUs: []string{"A100", "H100"}},
				SubscriptionTier:   "pro",
				SubscriptionStatus: "ok",
			}, nil
		},
	}
	svc, store, _, _ := newTestEnv(t, core.ModeLive,
		WithClock(func() time.Time { return curNow }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return provider, nil }),
	)
	acc, err := svc.CreateAccount(context.Background(), AccountCreateInput{
		Alias: "S62排除名单保护号", Email: "s62-hw-keep@example.invalid", Role: "compute", Tier: "pro", CUBalance: 150,
		CredentialsJSON: map[string]any{"access_token": "FAKE-S62-HW-TOKEN-TEST-ONLY", "expires_at": t0.Add(24 * time.Hour).Format(time.RFC3339)},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SyncAccount(context.Background(), acc.ID, "admin"); err != nil {
		t.Fatalf("首次同步失败: %v", err)
	}

	// 10 分钟后同步遭遇单次网络抖动失败。
	curNow = t0.Add(10 * time.Minute)
	failNext = true
	if _, err := svc.SyncAccount(context.Background(), acc.ID, "admin"); err == nil {
		t.Fatal("预期网络失败应返回错误")
	}

	var raw string
	if err := store.Reader().QueryRow(`SELECT colab_entitlements FROM accounts WHERE id = ?`, acc.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	c := decodeEntitlements(raw)
	if c.HardwareStatus != "ok" {
		t.Fatalf("2 小时内有效硬件快照因单次同步网络失败被覆写为 %q", c.HardwareStatus)
	}
	filtered := FilterAllowedGPUs(raw, []string{"H100-80GB", "A100-40GB", "L4-24GB"}, curNow.Add(time.Minute))
	if !slices.Equal(filtered, []string{"L4-24GB"}) {
		t.Fatalf("单次同步网络失败击穿了 2 小时内有效的官方硬件排除名单：filtered=%v want=[L4-24GB]", filtered)
	}
	// 同时确认快速重试退避保持 1 小时（不被误拉长至 12 小时）。
	if !c.refreshDue(curNow.Add(time.Hour)) {
		t.Fatalf("单次失败后满 1 小时应触发快速重试：cache=%+v", c)
	}
	// 超过 2 小时有效期后，硬件快照自然过期，再次失败则转为 unavailable。
	curNow = t0.Add(2*time.Hour + time.Minute)
	if gotAfterExp := FilterAllowedGPUs(raw, []string{"H100-80GB", "L4-24GB"}, curNow); len(gotAfterExp) != 2 {
		t.Fatalf("超过 2 小时有效期后应自然放行未知档位：got=%v", gotAfterExp)
	}
	if _, err := svc.SyncAccount(context.Background(), acc.ID, "admin"); err == nil {
		t.Fatal("预期网络失败应返回错误")
	}
	if err := store.Reader().QueryRow(`SELECT colab_entitlements FROM accounts WHERE id = ?`, acc.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if got := decodeEntitlements(raw).HardwareStatus; got != "unavailable" {
		t.Fatalf("超过 2 小时后再失败应置为 unavailable，实际 %q", got)
	}
}

// TestS62SameEmailReauthorizePreservesManualAndReadyAsyncQuota 验证核心项 3（P2-02）：
// 三处同邮箱定向重新授权均应保留 manual_quota_project 及有效（ready）异步配额状态，同时清空旧硬件排除名单与订阅冷却。
func TestS62SameEmailReauthorizePreservesManualAndReadyAsyncQuota(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	seedRights := func(t *testing.T, storeSQL interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}, accID string) {
		t.Helper()
		raw, err := json.Marshal(entitlementCache{
			ManualQuotaProject:      "manual-reauth-keep01",
			AsyncQuotaProject:       "colab-reauth-ready01",
			AsyncQuotaSource:        AsyncQuotaSourceManual,
			AsyncAPIStatus:          AsyncQuotaStatusReady,
			AsyncAPIMessage:         "已就绪手动项目",
			AsyncCheckedAt:          formatISOUTC(now),
			AsyncAttemptedAt:        formatISOUTC(now),
			SubscriptionStatus:      "api_disabled",
			SubscriptionAttemptedAt: formatISOUTC(now),
			hardwareSnapshot: hardwareSnapshot{
				HardwareStatus:    "ok",
				HardwareCheckedAt: formatISOUTC(now),
				IneligibleGPUs:    []string{"H100"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := storeSQL.ExecContext(context.Background(), `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(raw), accID); err != nil {
			t.Fatal(err)
		}
	}
	assertPreserved := func(t *testing.T, raw string) {
		t.Helper()
		c := decodeEntitlements(raw)
		if c.ManualQuotaProject != "manual-reauth-keep01" ||
			c.AsyncQuotaProject != "colab-reauth-ready01" ||
			c.AsyncAPIStatus != AsyncQuotaStatusReady ||
			c.AsyncQuotaSource != AsyncQuotaSourceManual {
			t.Fatalf("同邮箱定向重授权误抹了 manual_quota_project 或有效异步配额状态：%+v", c)
		}
		if c.HardwareStatus != "" || len(c.IneligibleGPUs) != 0 || c.SubscriptionAttemptedAt != "" {
			t.Fatalf("同邮箱定向重授权应清空旧硬件资格与订阅冷却以便立即重探：%+v", c)
		}
	}

	t.Run("PKCE定向重授权保留异步配额配置", func(t *testing.T) {
		ctx := context.Background()
		f := &bindingOAuthFixture{email: "s62-pkce@example.invalid", subject: "sub-s62-pkce", scope: colab.GoogleColabScope, token: "FAKE-PKCE-TOK-TEST-ONLY"}
		svc, store, _, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return now }),
			WithOAuthConfigOverride(colab.OAuthConfig{ClientID: "fixture", ClientSecret: "fixture", RedirectURI: "https://site.invalid/callback"}),
			WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return f, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "S62-PKCE重授", Email: f.email, Role: "compute",
			CredentialsJSON: map[string]any{"google_email": f.email, "type": "google_oauth_pkce", "mode": "live", "access_token": "FAKE-OLD-TOK-TEST-ONLY"},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		seedRights(t, store.SQL, acc.ID)
		start, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "ignored", ReauthorizeAccountID: acc.ID}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: start.SessionID, State: start.State, Code: "fixture"}, "admin"); err != nil {
			t.Fatal(err)
		}
		var raw string
		if err := store.Reader().QueryRow(`SELECT colab_entitlements FROM accounts WHERE id = ?`, acc.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		assertPreserved(t, raw)
	})

	t.Run("CLI终端原地刷新保留异步配额配置", func(t *testing.T) {
		ctx := context.Background()
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
		accID, envID := seedS58CLIAccount(t, svc, store, "S62-终端刷新", "s62-term@example.invalid", "compute")
		seedRights(t, store.SQL, accID)

		if err := os.MkdirAll(filepath.Join(svc.settings.DataDir, "cli_profiles", envID), 0o700); err != nil {
			t.Fatal(err)
		}
		dir, err := checkedCLIProfile(svc.settings.DataDir, envID)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "old.txt"), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		stagingDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(stagingDir, "new.txt"), []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := finalizeRegisteredCLIRefreshAt(ctx, store, dir, stagingDir, envID, "s62-term@example.invalid", now); err != nil {
			t.Fatalf("终端原地刷新失败: %v", err)
		}
		var raw string
		if err := store.Reader().QueryRow(`SELECT colab_entitlements FROM accounts WHERE id = ?`, accID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		assertPreserved(t, raw)
	})

	t.Run("CLI原生定向重授权保留异步配额配置", func(t *testing.T) {
		ctx := context.Background()
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
		bin, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

		accID, _ := seedS58CLIAccount(t, svc, store, "S62-CLI重授", "s62-native-reauth@example.test", "compute")
		seedRights(t, store.SQL, accID)

		reauthEnv, err := svc.startCLIEnvironmentForAccount(ctx, "S62-CLI重授", accID)
		if err != nil {
			t.Fatal(err)
		}
		reauthDir, finish, err := beginCLIProfileLoginAt(ctx, store, svc.settings.DataDir, reauthEnv.EnvironmentID, now)
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, reauthDir, "whoami", "Email: s62-native-reauth@example.test\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email")
		writeCLIReply(t, reauthDir, "usage", "Current balance: 100.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
		writeCLIReply(t, reauthDir, "sessions", "[colab] No active sessions found on server.")
		if err := finish(); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.completeCLIEnvironment(ctx, reauthEnv.EnvironmentID); err != nil {
			t.Fatalf("原生命令行定向重授权失败: %v", err)
		}
		var raw string
		if err := store.Reader().QueryRow(`SELECT colab_entitlements FROM accounts WHERE id = ?`, accID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		// completeCLIEnvironment 完成后会自动执行一次同步，因此除校验保留了手动/就绪异步配额且清空了旧 H100 排除名单外，
		// 还验证它因清空旧订阅冷却而当场携带保留的手动项目重新探测了订阅。
		c := decodeEntitlements(raw)
		if c.ManualQuotaProject != "manual-reauth-keep01" ||
			c.AsyncQuotaProject != "colab-reauth-ready01" ||
			c.AsyncAPIStatus != AsyncQuotaStatusReady ||
			c.AsyncQuotaSource != AsyncQuotaSourceManual {
			t.Fatalf("CLI 原生定向重授权误抹了 manual_quota_project 或有效异步配额状态：%+v", c)
		}
		if len(c.IneligibleGPUs) != 0 || c.SubscriptionQuotaProject != "manual-reauth-keep01" {
			t.Fatalf("CLI 原生定向重授权未清空旧排除名单或未用保留的手动项目当场重探订阅：%+v", c)
		}
	})
}

// TestS62MultiCardWaterFillFloatCapAndMinShareConservation 验证核心项 4（R2-P2-1 & R2-P2-2）：
// 1. 多卡水填充截断不得因 rawCap*10000 浮点进位击穿单卡上限校验（覆盖 1.97/30m、11.77/6m、6.00/39m 及 767 组常见费率矩阵）；
// 2. 消费端不得因 parts[i] > 0.0001 静默丢弃 0.0001 CU 尾额，账本落库合计必须与实扣总额严格守恒。
func TestS62MultiCardWaterFillFloatCapAndMinShareConservation(t *testing.T) {
	t.Run("三组典型费率端到端水填充不击穿上限校验", func(t *testing.T) {
		ctx := context.Background()
		tNow := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
		tPrev := tNow.Add(-time.Hour)

		cases := []struct {
			name   string
			rate0  float64
			dt0    time.Duration
			rate1  float64
			dt1    time.Duration
			target float64
		}{
			{"1.97_dt_30m", 1.97, 30 * time.Minute, 2.00, 15 * time.Minute, 3.0367},
			{"11.77_dt_6m", 11.77, 6 * time.Minute, 1.97, 6 * time.Minute, 8.2500},
			{"6.00_dt_39m", 6.00, 39 * time.Minute, 1.97, 39 * time.Minute, 9.1740},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return tNow }))
				acc, err := svc.CreateAccount(ctx, AccountCreateInput{
					Alias: "S62-水填充-" + tc.name, Email: "s62-wf-" + tc.name + "@example.invalid",
					Role: "compute", Tier: "pro_plus", CUBalance: 100,
				}, "admin")
				if err != nil {
					t.Fatal(err)
				}
				c0 := formatISOUTC(tNow.Add(-tc.dt0))
				c1 := formatISOUTC(tNow.Add(-tc.dt1))
				for _, row := range []struct {
					id, ep, created string
					rate            float64
				}{
					{"n-wf-0", "ep-wf-0", c0, tc.rate0},
					{"n-wf-1", "ep-wf-1", c1, tc.rate1},
				} {
					if _, err := store.SQL.ExecContext(ctx, `
						INSERT INTO pool_nodes (
							id, name, source_type, account_id, gpu_type, cu_per_hour, status,
							colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
						) VALUES (?, ?, 'colab', ?, 'A100-40GB', ?, 'running', ?, 'live', 0, ?, ?, ?)`,
						row.id, row.id, acc.ID, row.rate, row.ep, formatISOUTC(tNow), row.created, formatISOUTC(tNow),
					); err != nil {
						t.Fatal(err)
					}
				}
				tx, err := store.SQL.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				logged, err := writeBalanceSyncLedgerWithEndpointsTx(
					ctx, tx, acc.ID, 100.0, round4(100.0-tc.target), tc.target, round2(tc.rate0+tc.rate1),
					formatISOUTC(tNow), formatISOUTC(tNow), formatISOUTC(tPrev), nil,
					map[string]bool{"ep-wf-0": true, "ep-wf-1": true},
				)
				if err != nil {
					t.Fatalf("写入多卡实扣失败: %v", err)
				}
				var sumConsumed, sumAdj float64
				if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(cu_consumed),0), COALESCE(SUM(balance_adjustment_cu),0) FROM ledger_records WHERE account_id = ?`, acc.ID).Scan(&sumConsumed, &sumAdj); err != nil {
					t.Fatal(err)
				}
				if round4(logged) != tc.target || round4(sumConsumed) != tc.target || sumAdj != 0 {
					t.Fatalf("合规多卡实扣被浮点截断进位击穿退化为余额调整：logged=%.4f consumed=%.4f adj=%.4f want=%.4f", logged, sumConsumed, sumAdj, tc.target)
				}
			})
		}
	})

	t.Run("767组常见费率矩阵水填充绝不超物理上限", func(t *testing.T) {
		tNow := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
		tPrev := tNow.Add(-2 * time.Hour)
		ratesList := []float64{0.07, 1.97, 2.00, 3.08, 4.00, 4.82, 5.29, 6.00, 8.00, 10.00, 11.77, 13.08, 15.00}
		for _, r := range ratesList {
			for m := 1; m <= 59; m++ {
				dt := time.Duration(m) * time.Minute
				start := tNow.Add(-dt)
				rawCap := r*(dt+balancePostingGrace).Hours() + LiveBalanceSyncLedgerMinDelta
				// 给卡 1 设极低权重迫使卡 0 必然触顶，全面覆盖 767 组进位边界。
				target := round4(rawCap*3 + 0.5)
				parts := allocateMultiCardDebit(
					[]float64{r, 0.01},
					[]string{formatISOUTC(start), formatISOUTC(tPrev.Add(-time.Hour))},
					tNow, tPrev, true, true, target,
				)
				if parts[0] > rawCap {
					t.Fatalf("费率 %.2f 时长 %dm 水填充截断进位击穿上限：part0=%.16f rawCap=%.16f diff=%e", r, m, parts[0], rawCap, parts[0]-rawCap)
				}
				if round4(parts[0]+parts[1]) != target {
					t.Fatalf("费率 %.2f 时长 %dm 分摊总额不守恒：sum=%.4f want=%.4f", r, m, round4(parts[0]+parts[1]), target)
				}
			}
		}
	})

	t.Run("60张同费率新卡微额分摊保留0.0001不压单卡", func(t *testing.T) {
		ctx := context.Background()
		tNow := time.Date(2026, 12, 19, 13, 45, 0, 0, time.UTC)
		tPrev := tNow.Add(-time.Hour)
		oldStart := formatISOUTC(tPrev.Add(-time.Hour))
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return tNow }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "S62-60卡微额", Email: "s62-60cards@example.invalid",
			Role: "compute", Tier: "pro_plus", CUBalance: 100,
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		epMap := make(map[string]bool, 60)
		for i := 0; i < 60; i++ {
			id := "n-60-" + string(rune('a'+i/26)) + string(rune('a'+i%26))
			ep := "ep-" + id
			epMap[ep] = true
			if _, err := store.SQL.ExecContext(ctx, `
				INSERT INTO pool_nodes (
					id, name, source_type, account_id, gpu_type, cu_per_hour, status,
					colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
				) VALUES (?, ?, 'colab', ?, 'T4-16GB', 1.97, 'running', ?, 'live', 0, ?, ?, ?)`,
				id, id, acc.ID, ep, formatISOUTC(tNow), oldStart, formatISOUTC(tNow),
			); err != nil {
				t.Fatal(err)
			}
		}
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		logged, err := writeBalanceSyncLedgerWithEndpointsTx(
			ctx, tx, acc.ID, 100.0, 99.9940, 0.0060, 118.20,
			formatISOUTC(tNow), formatISOUTC(tNow), formatISOUTC(tPrev), nil, epMap,
		)
		if err != nil {
			t.Fatal(err)
		}
		var rowsCnt int
		var sumConsumed float64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE account_id = ?`, acc.ID).Scan(&rowsCnt, &sumConsumed); err != nil {
			t.Fatal(err)
		}
		if rowsCnt != 60 || round4(logged) != 0.0060 || round4(sumConsumed) != 0.0060 {
			t.Fatalf("60 张同费率微额分摊应每卡记 0.0001 而非压单卡：rows=%d logged=%.4f sum=%.4f", rowsCnt, logged, sumConsumed)
		}
	})

	t.Run("高低费率混跑保留0.0001尾额且严格守恒", func(t *testing.T) {
		ctx := context.Background()
		tNow := time.Date(2026, 12, 19, 13, 30, 0, 0, time.UTC)
		tPrev := tNow.Add(-time.Hour)
		oldStart := formatISOUTC(tPrev.Add(-time.Hour))

		cases := []struct {
			name   string
			rate0  float64
			rate1  float64
			target float64
		}{
			{"10.00_0.07_0.0100", 10.00, 0.07, 0.0100},
			{"10.00_0.07_0.0150", 10.00, 0.07, 0.0150},
			{"11.77_0.07_0.0169", 11.77, 0.07, 0.0169},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return tNow }))
				acc, err := svc.CreateAccount(ctx, AccountCreateInput{
					Alias: "S62-尾额-" + tc.name, Email: "s62-tail-" + tc.name + "@example.invalid",
					Role: "compute", Tier: "pro_plus", CUBalance: 100,
				}, "admin")
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range []struct {
					id, ep string
					rate   float64
				}{
					{"n-tail-0", "ep-tail-0", tc.rate0},
					{"n-tail-1", "ep-tail-1", tc.rate1},
				} {
					if _, err := store.SQL.ExecContext(ctx, `
						INSERT INTO pool_nodes (
							id, name, source_type, account_id, gpu_type, cu_per_hour, status,
							colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
						) VALUES (?, ?, 'colab', ?, 'T4-16GB', ?, 'running', ?, 'live', 0, ?, ?, ?)`,
						row.id, row.id, acc.ID, row.rate, row.ep, formatISOUTC(tNow), oldStart, formatISOUTC(tNow),
					); err != nil {
						t.Fatal(err)
					}
				}
				tx, err := store.SQL.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				logged, err := writeBalanceSyncLedgerWithEndpointsTx(
					ctx, tx, acc.ID, 100.0, round4(100.0-tc.target), tc.target, round2(tc.rate0+tc.rate1),
					formatISOUTC(tNow), formatISOUTC(tNow), formatISOUTC(tPrev), nil,
					map[string]bool{"ep-tail-0": true, "ep-tail-1": true},
				)
				if err != nil {
					t.Fatal(err)
				}
				var rowsCnt int
				var sumConsumed float64
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE account_id = ?`, acc.ID).Scan(&rowsCnt, &sumConsumed); err != nil {
					t.Fatal(err)
				}
				if rowsCnt != 2 || round4(logged) != tc.target || round4(sumConsumed) != tc.target {
					t.Fatalf("0.0001 尾额被静默丢弃破坏账本守恒：rows=%d logged=%.4f sum=%.4f want=%.4f", rowsCnt, logged, sumConsumed, tc.target)
				}
			})
		}
	})
}

// TestS62ZeroCUT4ExcludedFromMixedBurnRateAndDebitAllocation 验证核心项 4（P2-05）：
// 同账号混跑免费 T4（zero_cu_t4=1）与付费卡（如 L4）时，燃速校准与实扣分摊必须排除免费 T4；
// 同时确认 TPU 仍按既定产品约定参与燃速与实扣分摊。
func TestS62ZeroCUT4ExcludedFromMixedBurnRateAndDebitAllocation(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 19, 14, 0, 0, 0, time.UTC)
	t1 := t0.Add(30 * time.Minute)
	curNow := t0

	upstream := &stagedSyncResponse{
		balance: 100.0,
		rate:    5.00,
		nodes: []colab.ListedAssignment{
			{Endpoint: "ep-s62-free-t4", Accelerator: "T4"},
			{Endpoint: "ep-s62-paid-l4", Accelerator: "L4"},
		},
	}
	svc, store, _, _ := newTestEnv(t, core.ModeLive,
		WithClock(func() time.Time { return curNow }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
	)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "S62免费T4混跑号", Email: "s62-mixed-t4@example.invalid", Role: "compute", Tier: "pro", CUBalance: 100,
		CredentialsJSON: map[string]any{"access_token": "FAKE-S62-T4-TEST-ONLY", "expires_at": t0.Add(24 * time.Hour).Format(time.RFC3339)},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	// 预置两张活跃卡：一张 zero_cu_t4=1（0 CU/h）免费 T4，一张付费 L4。
	for _, row := range []struct {
		id, ep, gpu string
		rate        float64
		zeroT4      int
	}{
		{"node-free-t4", "ep-s62-free-t4", "T4-16GB", 0.0, 1},
		{"node-paid-l4", "ep-s62-paid-l4", "L4-24GB", 4.82, 0},
	} {
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, zero_cu_t4, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES (?, ?, 'colab', ?, ?, ?, ?, 'running', ?, 'live', 0, ?, ?, ?)`,
			row.id, row.id, acc.ID, row.gpu, row.rate, row.zeroT4, row.ep, formatISOUTC(t0), formatISOUTC(t0), formatISOUTC(t0),
		); err != nil {
			t.Fatal(err)
		}
	}

	// T0 首次同步校准燃速。
	if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
		t.Fatalf("T0 同步失败: %v", err)
	}
	var freeRate, paidRate float64
	if err := store.Reader().QueryRow(`SELECT cu_per_hour FROM pool_nodes WHERE id = 'node-free-t4'`).Scan(&freeRate); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRow(`SELECT cu_per_hour FROM pool_nodes WHERE id = 'node-paid-l4'`).Scan(&paidRate); err != nil {
		t.Fatal(err)
	}
	if freeRate != 0 || paidRate != 5.0 {
		t.Fatalf("混跑燃速校准未排除免费 T4：freeRate=%.4f paidRate=%.4f (want 0 / 5.0)", freeRate, paidRate)
	}

	// T1 30 分钟后官方实扣 2.50 CU：实扣必须全部分摊给付费 L4，免费 T4 零流水。
	curNow = t1
	upstream.balance = 97.50
	res, err := svc.SyncAccount(ctx, acc.ID, "admin")
	if err != nil {
		t.Fatalf("T1 同步失败: %v", err)
	}
	if res.CCUInfo.LoggedCUConsumed != 2.50 {
		t.Fatalf("期望实扣 2.50，实际 %.4f", res.CCUInfo.LoggedCUConsumed)
	}
	var freeDebit, paidDebit float64
	if err := store.Reader().QueryRow(`SELECT COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE account_id=? AND node_id='node-free-t4'`, acc.ID).Scan(&freeDebit); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRow(`SELECT COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE account_id=? AND node_id='node-paid-l4'`, acc.ID).Scan(&paidDebit); err != nil {
		t.Fatal(err)
	}
	if freeDebit != 0 || paidDebit != 2.50 {
		t.Fatalf("混跑实扣分摊未排除免费 T4：freeDebit=%.4f paidDebit=%.4f (want 0 / 2.50)", freeDebit, paidDebit)
	}
}

// TestS62UnverifiedManualBatchUnwindDecrementsTotalGranted 验证核心项 4（P2-07）：
// 未获官方印证的手工批次被同步撤回时，必须同步扣减 accounts.cu_total_granted（并缩减手工批 granted_cu 防后续删批双减）。
func TestS62UnverifiedManualBatchUnwindDecrementsTotalGranted(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	curNow := t0

	upstream := &stagedSyncResponse{balance: 100.0, rate: 0}
	svc, store, _, _ := newTestEnv(t, core.ModeLive,
		WithClock(func() time.Time { return curNow }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
	)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "S62手工批授信号", Email: "s62-grant-unwind@example.invalid", Role: "compute", Tier: "pro", CUBalance: 100,
		CredentialsJSON: map[string]any{"access_token": "FAKE-S62-BATCH-TEST-ONLY", "expires_at": t0.Add(48 * time.Hour).Format(time.RFC3339)},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
		t.Fatal(err)
	}

	// 管理员误录手工批次 +50 CU：cu_total_granted 暂涨至 150。
	manualBatch, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 50, ValidDays: 90, Note: "误录测试批"}, "admin")
	if err != nil {
		t.Fatal(err)
	}

	// 官方同步证实余额仍为 100（未印证 50 CU）：撤回手工批并恢复 cu_total_granted = 100。
	curNow = t0.Add(15 * time.Minute)
	if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	var bal, totalGranted float64
	if err := store.Reader().QueryRow(`SELECT cu_balance, cu_total_granted FROM accounts WHERE id = ?`, acc.ID).Scan(&bal, &totalGranted); err != nil {
		t.Fatal(err)
	}
	if bal != 100 || totalGranted != 100 {
		t.Fatalf("未印证手工批撤回后 cu_total_granted 永久虚高：bal=%.4f totalGranted=%.4f (want 100 / 100)", bal, totalGranted)
	}

	// 后续人工删除该已撤回归零的手工批，也不得把 cu_total_granted 双减到 50！
	if _, err := svc.DeleteBatch(ctx, acc.ID, manualBatch.ID, "admin"); err != nil {
		t.Fatalf("删除已撤回手工批失败: %v", err)
	}
	if err := store.Reader().QueryRow(`SELECT cu_total_granted FROM accounts WHERE id = ?`, acc.ID).Scan(&totalGranted); err != nil {
		t.Fatal(err)
	}
	if totalGranted != 100 {
		t.Fatalf("删除已撤回手工批导致 cu_total_granted 被双减：got=%.4f want=100", totalGranted)
	}
}

// TestS62CrossCycleStoppedCardDelayedBillingWithMultiple72hStoppedCards 验证核心项 4（P2-06）：
// 72 小时窗内存在早已结清的历史停机卡 B，而跨周期运行的卡 A 在本轮 [previous.at, now] 内停机且谷歌集中出账超短窗上限时，
// 应精准归属给本轮唯一停机卡 A，而非因 72h 窗口存在 2 张卡直接掉入「原因未确认的账号余额调整」。
func TestS62CrossCycleStoppedCardDelayedBillingWithMultiple72hStoppedCards(t *testing.T) {
	ctx := context.Background()
	tBStart := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	tBStop := tBStart.Add(time.Hour)
	tAStart := tBStop.Add(2 * time.Hour)
	tPrev := tAStart.Add(5 * time.Hour)
	tAStop := tAStart.Add(6 * time.Hour) // 跨周期运行 6 小时，停机时刻落在 [tPrev, tNow] 内。
	tNow := tAStop

	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return tNow }))
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "S62跨周期集中出账号", Email: "s62-cross-stop@example.invalid", Role: "compute", Tier: "pro_plus", CUBalance: 200,
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	// 插入 72 小时窗内两张已确认停机卡：早已结清的卡 B + 跨周期运行并在本轮停机的卡 A。
	for _, row := range []struct {
		id, ep, gpu string
		rate        float64
		start, stop time.Time
	}{
		{"card-old-b", "ep-old-b", "L4-24GB", 5.0, tBStart, tBStop},
		{"card-curr-a", "ep-curr-a", "A100-40GB", 10.0, tAStart, tAStop},
	} {
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, stopped_at, last_heartbeat_at, created_at, updated_at
			) VALUES (?, ?, 'colab', ?, ?, ?, 'stopped', ?, 'live', 1, ?, ?, ?, ?)`,
			row.id, row.id, acc.ID, row.gpu, row.rate, row.ep,
			formatISOUTC(row.stop), formatISOUTC(row.stop), formatISOUTC(row.start), formatISOUTC(row.stop),
		); err != nil {
			t.Fatal(err)
		}
	}

	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	// 在 tPrev 建立上次观测：余额 200，燃速 10.0。
	if _, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 200.0, 10.0, true, tPrev); err != nil {
		t.Fatal(err)
	}
	// tNow 卡 A 已停机（officialRate=0），谷歌一次性集中扣出 6 小时消费 60.0 CU（远超 1h+30m 短窗上限 15 CU）。
	logged, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 140.0, 0, true, tNow)
	if err != nil {
		t.Fatal(err)
	}
	var nodeID string
	var consumed, adj float64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(node_id,''), cu_consumed, balance_adjustment_cu FROM ledger_records WHERE account_id=? ORDER BY created_at DESC LIMIT 1`, acc.ID).Scan(&nodeID, &consumed, &adj); err != nil {
		t.Fatalf("未写入任何账本记录: %v", err)
	}
	if logged != 60.0 || nodeID != "card-curr-a" || consumed != 60.0 || adj != 0 {
		t.Fatalf("跨周期停机卡集中出账未归属本轮唯一停机卡 A：logged=%.4f node=%q consumed=%.4f adj=%.4f", logged, nodeID, consumed, adj)
	}

	// 对照边界：若同场景发生异常暴跌 500 CU（远超卡 A 全生命周期上限），仍必须拦截落入余额调整。
	loggedHuge, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 0.0, 0, true, tNow.Add(15*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if loggedHuge != 0 {
		t.Fatalf("超出全生命周期上限的异常暴跌不应误记算力消费：loggedHuge=%.4f", loggedHuge)
	}
}

// TestS62ReconcilerTimestampOrderAndBatchPendingWinners 验证核心项 4（reconciler.go:308 + 消除 N+1）：
// 同一自然秒内存在整秒格式（...00Z）与纳秒格式（...00.500000000Z）换绑审计时，
// 必须按解析后的真实 UTC 瞬间取最新换绑边界（排除 ASCII 字典序 '.' < 'Z' 错排），并批量正确筛选多账号告警。
func TestS62ReconcilerTimestampOrderAndBatchPendingWinners(t *testing.T) {
	ctx := context.Background()
	baseSec := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	now := baseSec.Add(time.Hour)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))

	accRebound, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "S62同秒换绑号", Email: "s62-ts-rebound@example.invalid", Role: "compute", Tier: "pro", CUBalance: 100,
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	accValid, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "S62正常告警号", Email: "s62-ts-valid@example.invalid", Role: "compute", Tier: "pro", CUBalance: 100,
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}

	// 同自然秒两条换绑记录：较早整秒 "...00Z" 与较晚纳秒 "...00.500000000Z"。
	// SQL 字典序 DESC 中 'Z'(90) > '.'(46) 会把较早的 "...00Z" 错排在最前！
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at) VALUES
		('aud-s62-rebind-sec',  'admin', 'account.registered_email_changed', ?, 'ok', '较早整秒换绑', '{}', ?),
		('aud-s62-rebind-nano', 'admin', 'account.registered_email_changed', ?, 'ok', '较晚纳秒换绑', '{}', ?)`,
		accRebound.ID, "2026-12-19T10:00:00Z",
		accRebound.ID, "2026-12-19T10:00:00.500000000Z",
	); err != nil {
		t.Fatal(err)
	}
	// 无主告警产生于 10:00:00.200000000Z（早于较晚的 10:00:00.500000000Z 换绑！必须被排除）。
	metaRebound, _ := json.Marshal(map[string]any{
		"mode": "live", "account_id": accRebound.ID, "endpoint": "ep-s62-pre-nano", "owner": "",
	})
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
		VALUES ('n-s62-pre-nano', 'racer', 'racer.winner_unlocated', ?, 'warning', '换绑前无主告警', ?, ?)`,
		accRebound.ID, string(metaRebound), "2026-12-19T10:00:00.200000000Z",
	); err != nil {
		t.Fatal(err)
	}

	// 另插入一条合法有效告警确认批量查询正常工作。
	metaValid, _ := json.Marshal(map[string]any{
		"mode": "live", "account_id": accValid.ID, "endpoint": "ep-s62-real-ok", "owner": core.HashToken("s62-ts-valid@example.invalid"),
	})
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
		VALUES ('n-s62-valid-ok', 'racer', 'racer.winner_unlocated', ?, 'warning', '有效端点告警', ?, ?)`,
		accValid.ID, string(metaValid), "2026-12-19T10:30:00.000000000Z",
	); err != nil {
		t.Fatal(err)
	}

	pending, err := svc.pendingUnlocatedWinnerAccounts(ctx, now)
	if err != nil {
		t.Fatalf("pendingUnlocatedWinnerAccounts 失败: %v", err)
	}
	if pending[accRebound.ID] {
		t.Fatalf("同秒整秒/纳秒换绑记录因 SQL 字典序错排导致换绑前无主告警被误纳对账: %+v", pending)
	}
	if !pending[accValid.ID] {
		t.Fatalf("批量查询漏掉了合法未定位胜卡告警账号: %+v", pending)
	}
	_ = math.Abs(0)
	_ = strings.TrimSpace("")
}

// TestS62PendingAutoQuotaProjectNotDroppedOnTimeoutOrError 验证核心项 1：
// 自动引导已建出隔离项目但后续启用/验证超时或失败时，不得丢弃已建项目编号；下轮自动引导必须优先复用。
func TestS62PendingAutoQuotaProjectNotDroppedOnTimeoutOrError(t *testing.T) {
	now := time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	ctx := context.Background()

	cliID, _ := seedS58CLIAccount(t, svc, store, "S62已建项目复用号", "s62-reuse@example.invalid", "compute")
	var seenPreferred []string
	step := 0
	svc.SetAsyncQuotaBootstrapper(&s58MockBootstrapper{
		fn: func(callCtx context.Context, _ string, preferred string) (*AsyncQuotaBootstrapResult, error) {
			seenPreferred = append(seenPreferred, preferred)
			step++
			if step == 1 {
				// 模拟已创建 colab-nexus-saved99，但启用服务暂未传播完成返回 unavailable。
				return &AsyncQuotaBootstrapResult{
					ProjectID: "colab-nexus-saved99",
					Source:    AsyncQuotaSourceAuto,
					Status:    AsyncQuotaStatusUnavailable,
					Message:   "隔离配额项目已创建，但启用接口暂未通过",
				}, nil
			}
			// 第二轮收到上次留存的已建项目编号并顺利验证就绪（底层 BootstrapQuotaProject 收到 preferred 时默认填 manual，账号域须归一化回 auto）。
			return &AsyncQuotaBootstrapResult{
				ProjectID: preferred,
				Source:    AsyncQuotaSourceManual,
				Status:    AsyncQuotaStatusReady,
				Message:   "复用已建隔离项目验证就绪",
			}, nil
		},
	})

	out1, err := svc.EnsureAccountAsyncQuota(ctx, cliID, true)
	if err != nil || out1.AsyncAPIStatus != AsyncQuotaStatusUnavailable {
		t.Fatalf("首轮未就绪结果异常: out=%+v err=%v", out1, err)
	}
	var raw1 string
	if err := store.Reader().QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, cliID).Scan(&raw1); err != nil {
		t.Fatal(err)
	}
	if c1 := decodeEntitlements(raw1); c1.PendingAutoQuotaProject != "colab-nexus-saved99" || c1.AsyncQuotaSource != "" {
		t.Fatalf("首轮未留存已建隔离项目或残留矛盾来源: %+v", c1)
	}

	out2, err := svc.EnsureAccountAsyncQuota(ctx, cliID, true)
	if err != nil || out2.AsyncAPIStatus != AsyncQuotaStatusReady || out2.AsyncQuotaProject != "colab-nexus-saved99" || out2.AsyncQuotaSource != AsyncQuotaSourceAuto {
		t.Fatalf("二轮复用已建项目异常: out=%+v err=%v", out2, err)
	}
	if len(seenPreferred) != 2 || seenPreferred[0] != "" || seenPreferred[1] != "colab-nexus-saved99" {
		t.Fatalf("二轮自动引导未优先复用已建项目：seenPreferred=%v", seenPreferred)
	}
	var raw2 string
	if err := store.Reader().QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, cliID).Scan(&raw2); err != nil {
		t.Fatal(err)
	}
	if gotPending := decodeEntitlements(raw2).PendingAutoQuotaProject; gotPending != "" {
		t.Fatalf("复用就绪后应清空 PendingAutoQuotaProject，实际 %q", gotPending)
	}
}

// TestS62MarkAccountQuotaProjectStaleForProjectProtectsManualQuotaProject 验证核心项 1：
// MarkAccountQuotaProjectStaleForProject 遇到来自旧自动项目或全局兜底项目的延迟 403 失效回调时，
// 绝不得覆盖或屏蔽管理员显式配置的 ManualQuotaProject。
func TestS62MarkAccountQuotaProjectStaleForProjectProtectsManualQuotaProject(t *testing.T) {
	now := time.Date(2026, 12, 19, 16, 30, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	ctx := context.Background()

	cliID, _ := seedS58CLIAccount(t, svc, store, "S62手动优先护盾号", "s62-stale-shield@example.invalid", "compute")
	if _, err := svc.SetupAccountAsyncQuota(ctx, cliID, AsyncQuotaSetupInputBody{
		Action:         "set",
		QuotaProjectID: "manual-admin-shield01",
	}, "admin"); err != nil {
		t.Fatal(err)
	}

	// 1. 并发旧自动项目 colab-old-auto01 报错 403 触发失效回调：绝不能覆盖/屏蔽 manual-admin-shield01。
	svc.MarkAccountQuotaProjectStaleForProject(ctx, cliID, "colab-old-auto01", "旧自动项目 403 SERVICE_DISABLED")
	pid, src, st := svc.ResolveAccountQuotaProject(ctx, cliID)
	if pid != "manual-admin-shield01" || src != AsyncQuotaSourceManual || st != AsyncQuotaStatusReady {
		t.Fatalf("旧项目失效回调误伤了管理员显式 ManualQuotaProject：pid=%q src=%q st=%q", pid, src, st)
	}

	// 2. 全局兜底项目报错 403 时，不得覆盖账号自身 tos_required 状态。
	cliGlobalID, _ := seedS58CLIAccount(t, svc, store, "S62全局故障护盾号", "s62-global-shield@example.invalid", "compute")
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)`,
		GlobalAsyncQuotaSettingKey, `"global-broken-proj01"`, formatISOUTC(now),
	); err != nil {
		t.Fatal(err)
	}
	tosRaw, _ := json.Marshal(entitlementCache{AsyncAPIStatus: AsyncQuotaStatusTOSRequired, AsyncAPIMessage: "需同意条款"})
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements = ? WHERE id = ?`, string(tosRaw), cliGlobalID); err != nil {
		t.Fatal(err)
	}
	svc.MarkAccountQuotaProjectStaleForProject(ctx, cliGlobalID, "global-broken-proj01", "全局项目 403")
	var rawAfter string
	if err := store.Reader().QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id = ?`, cliGlobalID).Scan(&rawAfter); err != nil {
		t.Fatal(err)
	}
	if got := decodeEntitlements(rawAfter).AsyncAPIStatus; got != AsyncQuotaStatusTOSRequired {
		t.Fatalf("全局兜底项目报错不应覆写账号自身 tos_required 状态，实际 %q", got)
	}
}

// TestS62CLIRefreshRestoreBackupFailureReportsErrorAndKeepsBackupDir 验证核心项 3（P2-08）：
// 终端原地刷新失败并触发 restoreBackup() 时，若回滚失败不得吞掉错误，必须保留 backupDir 并在错误消息中指明备份目录路径。
func TestS62CLIRefreshRestoreBackupFailureReportsErrorAndKeepsBackupDir(t *testing.T) {
	now := time.Date(2026, 12, 19, 17, 0, 0, 0, time.UTC)
	ctx := context.Background()
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	accID, envID := seedS58CLIAccount(t, svc, store, "S62回滚保护号", "s62-restore@example.invalid", "compute")
	_ = accID

	if err := os.MkdirAll(filepath.Join(svc.settings.DataDir, "cli_profiles", envID), 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := checkedCLIProfile(svc.settings.DataDir, envID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "original.cred"), []byte("FAKE-ORIG-CRED-TEST-ONLY"), 0o600); err != nil {
		t.Fatal(err)
	}
	stagingDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stagingDir, "new.cred"), []byte("FAKE-NEW-CRED-TEST-ONLY"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 劫持拷贝钩子：第 1 次备份原目录成功，第 2 次写入新凭据失败，第 3 次 restoreBackup 拷贝回滚也失败。
	origCopy := copyCLIProfileTreeFn
	t.Cleanup(func() { copyCLIProfileTreeFn = origCopy })
	var copyCall int
	var capturedBackupDir string
	copyCLIProfileTreeFn = func(src, dst string) error {
		copyCall++
		switch copyCall {
		case 1:
			capturedBackupDir = dst
			return origCopy(src, dst)
		case 2:
			return errors.New("模拟磁盘满导致写入新凭据失败")
		default:
			return errors.New("模拟权限拒绝导致回滚拷贝失败")
		}
	}

	_, refreshErr := finalizeRegisteredCLIRefreshAt(ctx, store, dir, stagingDir, envID, "s62-restore@example.invalid", now)
	if refreshErr == nil {
		t.Fatal("写入新凭据及回滚均失败时必须返回错误")
	}
	if capturedBackupDir == "" {
		t.Fatal("未捕获备份目录路径")
	}
	if !strings.Contains(refreshErr.Error(), capturedBackupDir) || !strings.Contains(refreshErr.Error(), "回滚失败") {
		t.Fatalf("回滚失败时返回错误未告知备份目录位置或吞掉了回滚错误：%v", refreshErr)
	}
	// 关键断言：backupDir 必须完整保留在磁盘上（不得被 defer os.RemoveAll 删除）且原凭据完好！
	gotBytes, readErr := os.ReadFile(filepath.Join(capturedBackupDir, "original.cred"))
	if readErr != nil || string(gotBytes) != "FAKE-ORIG-CRED-TEST-ONLY" {
		t.Fatalf("回滚失败后 backupDir 被提前删除或原凭据丢失：err=%v data=%q", readErr, string(gotBytes))
	}
	t.Cleanup(func() { _ = os.RemoveAll(capturedBackupDir) })
}

// TestS62ManualBatchPartialAndRebuiltGrantAccounting 验证核心项 4（P2-07 复合边界）：
// 1. 手工 +50 部分印证 +20 时 cu_total_granted 精准收敛为 120 且后续删该手工批回落 100；
// 2. 手工 +50 叠加误删原官批 -100 后同步 target=100，cu_total_granted 精确保持 100。
func TestS62ManualBatchPartialAndRebuiltGrantAccounting(t *testing.T) {
	t.Run("手工加批部分印证累计授信精确且删批不双减", func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 12, 19, 17, 30, 0, 0, time.UTC)
		curNow := t0
		upstream := &stagedSyncResponse{balance: 100.0, rate: 0}
		svc, store, _, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "S62部分印证授信", Email: "s62-partial-grant@example.invalid", Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{"access_token": "FAKE-S62-PG-TEST-ONLY", "expires_at": t0.Add(48 * time.Hour).Format(time.RFC3339)},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		mb, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 50, ValidDays: 90, Note: "提前补录"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		// 官方仅增额 20（100 -> 120），未印证 30 应从手工批与 cu_total_granted 同步撤回。
		curNow = t0.Add(15 * time.Minute)
		upstream.balance = 120.0
		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		var totalGranted, batchGranted, batchRem float64
		if err := store.Reader().QueryRow(`SELECT cu_total_granted FROM accounts WHERE id=?`, acc.ID).Scan(&totalGranted); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT granted_cu, remaining_cu FROM cu_batches WHERE id=?`, mb.ID).Scan(&batchGranted, &batchRem); err != nil {
			t.Fatal(err)
		}
		if totalGranted != 120 || batchGranted != 20 || batchRem != 20 {
			t.Fatalf("部分印证授信异常：totalGranted=%.4f batchGranted=%.4f batchRem=%.4f (want 120 / 20 / 20)", totalGranted, batchGranted, batchRem)
		}
		if _, err := svc.DeleteBatch(ctx, acc.ID, mb.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT cu_total_granted FROM accounts WHERE id=?`, acc.ID).Scan(&totalGranted); err != nil {
			t.Fatal(err)
		}
		if totalGranted != 100 {
			t.Fatalf("删除部分印证手工批后累计授信应回到 100，实际 %.4f", totalGranted)
		}
	})

	t.Run("手工加批叠加误删官批后同步重建累计授信守恒", func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)
		curNow := t0
		upstream := &stagedSyncResponse{balance: 100.0, rate: 0}
		svc, store, _, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "S62删官加手授信", Email: "s62-del-off@example.invalid", Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{"access_token": "FAKE-S62-DO-TEST-ONLY", "expires_at": t0.Add(48 * time.Hour).Format(time.RFC3339)},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		var officialBatchID string
		if err := store.Reader().QueryRow(`SELECT id FROM cu_batches WHERE account_id=? LIMIT 1`, acc.ID).Scan(&officialBatchID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 50, ValidDays: 90, Note: "手工批"}, "admin"); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.DeleteBatch(ctx, acc.ID, officialBatchID, "admin"); err != nil {
			t.Fatal(err)
		}
		curNow = t0.Add(15 * time.Minute)
		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		var bal, totalGranted float64
		if err := store.Reader().QueryRow(`SELECT cu_balance, cu_total_granted FROM accounts WHERE id=?`, acc.ID).Scan(&bal, &totalGranted); err != nil {
			t.Fatal(err)
		}
		if bal != 100 || totalGranted != 100 {
			t.Fatalf("加手删官重建后累计授信失真：bal=%.4f totalGranted=%.4f (want 100 / 100)", bal, totalGranted)
		}
	})
}

// TestS62TPUParticipatesWithPaidGPUWhileZeroCUT4Excluded 验证产品约定：
// 同账号同时存在付费 GPU、张量处理器（V6E1）与免费 T4（zero_cu_t4=1）时，
// 免费 T4 排除出燃速与实扣分摊，而 TPU 仍按既定产品约定参与燃速与实扣分摊。
func TestS62TPUParticipatesWithPaidGPUWhileZeroCUT4Excluded(t *testing.T) {
	// 包 A 权威费率权重：A100-40GB=11.77、V6E1=3.50，四位小数最大余额法精确分摊 21.08 => 16.2483 / 4.8317。
	got := DistributeOfficialBurnRate([]rateNode{
		{ID: "n-free-t4", GPUType: "T4-16GB", CUPerHour: 0, ZeroCUT4: true},
		{ID: "n-a100", GPUType: "A100-40GB", CUPerHour: 11.77, ZeroCUT4: false},
		{ID: "n-v6e1", GPUType: "V6E1", CUPerHour: 0, ZeroCUT4: false},
	}, 21.08)
	if got["n-free-t4"] != 0 || got["n-a100"] != 16.2483 || got["n-v6e1"] != 4.8317 {
		t.Fatalf("免费 T4 未排除或 TPU 未按约定参与燃速分摊：got=%+v want={n-free-t4:0 n-a100:16.2483 n-v6e1:4.8317}", got)
	}
}
