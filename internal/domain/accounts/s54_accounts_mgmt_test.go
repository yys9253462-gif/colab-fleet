package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestS54S53P224DeleteAccountBlocksSucceededUnfinishedRacerTask(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return fixedNow }))
	nowISO := formatISOUTC(fixedNow)

	winnerAcc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "胜卡号",
		Email:     "winner-s54@example.invalid",
		Role:      "compute",
		CUBalance: 100,
	}, "admin")
	if err != nil {
		t.Fatalf("创建胜卡账号失败: %v", err)
	}
	peerAcc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "待补查同伴号",
		Email:     "peer-s54@example.invalid",
		Role:      "compute",
		CUBalance: 100,
	}, "admin")
	if err != nil {
		t.Fatalf("创建同伴账号失败: %v", err)
	}

	// 写入一条胜卡已入池、但尚在收尾延迟补查中的抢卡任务（status='succeeded' 且 finished_at IS NULL）。
	reviewJSON := `{"Accounts":{"` + peerAcc.ID + `":{"Deferred":["late-check"]}}}`
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO racer_tasks (
			id, name, status, account_ids_json, mode,
			winner_account_id, review_json, created_at, finished_at
		) VALUES (
			'task-s54-224', '胜卡收尾补查任务', 'succeeded', ?, 'live',
			?, ?, ?, NULL
		)`, `["`+winnerAcc.ID+`","`+peerAcc.ID+`"]`, winnerAcc.ID, reviewJSON, nowISO); err != nil {
		t.Fatalf("写入收尾中抢卡任务失败: %v", err)
	}

	if err := svc.DeleteAccount(ctx, peerAcc.ID, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("胜卡入池但尚在延迟补查中时删号应返回 ErrConflict，实际: %v", err)
	}
	if err := svc.DeleteAccount(ctx, winnerAcc.ID, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("胜卡任务未结清时删除胜卡账号应返回 ErrConflict，实际: %v", err)
	}

	// 收尾补查完成后（finished_at 非空），允许安全删除账号。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET finished_at = ? WHERE id = 'task-s54-224'`, nowISO); err != nil {
		t.Fatalf("更新任务完成时间失败: %v", err)
	}
	if err := svc.DeleteAccount(ctx, peerAcc.ID, "admin"); err != nil {
		t.Fatalf("任务结清后应允许删除同伴账号，实际: %v", err)
	}
}

func TestS54P133UpdateRoleToStorageBlocksActiveOrPendingCloudCardsAndTasks(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return fixedNow }))
	nowISO := formatISOUTC(fixedNow)

	hybridAcc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "混合算力主号",
		Email:     "hybrid-p133@example.invalid",
		Role:      "hybrid",
		CUBalance: 120,
	}, "admin")
	if err != nil {
		t.Fatalf("创建混合账号失败: %v", err)
	}
	// 另建一个计算号绑定该混合号为存储号，确保后续从 hybrid 改 storage 时不会被存储引用误拦。
	if _, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:            "关联存储计算号",
		Email:            "compute-p133@example.invalid",
		Role:             "compute",
		CUBalance:        50,
		StorageAccountID: &hybridAcc.ID,
	}, "admin"); err != nil {
		t.Fatalf("创建关联计算号失败: %v", err)
	}

	storageRole := "storage"

	// 1. 名下存在运行中云端显卡时，禁止改为纯存储角色。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, note, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			colab_endpoint, keep_alive_enabled, keep_alive_interval_seconds, keep_alive_count,
			mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES (
			'node-p133-1', '在跑G4卡', '', 'colab', ?,
			'G4-Blackwell-96GB', 96.0, 0.0, 100.0, 0.0, 0.0, 12.35, 'running',
			'gpu-p133-1', 1, 300, 0,
			'live', 0, ?, ?, ?
		)`, hybridAcc.ID, nowISO, nowISO, nowISO); err != nil {
		t.Fatalf("写入运行中云卡失败: %v", err)
	}
	if _, err := svc.UpdateAccount(ctx, hybridAcc.ID, AccountUpdateInput{Role: &storageRole}, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("名下有运行中云卡时改为 storage 应返回 ErrConflict，实际: %v", err)
	}

	// 2. 停机但未通过复核（status='stopped' AND verified_stopped=0）同样禁止改为纯存储角色。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=0 WHERE id='node-p133-1'`); err != nil {
		t.Fatalf("更新未复核停机状态失败: %v", err)
	}
	if _, err := svc.UpdateAccount(ctx, hybridAcc.ID, AccountUpdateInput{Role: &storageRole}, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("名下有待复核停机云卡时改为 storage 应返回 ErrConflict，实际: %v", err)
	}

	// 3. 云卡已核实停机，但存在进行中或收尾中的抢卡任务引用，仍禁止改为纯存储角色。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='node-p133-1'`); err != nil {
		t.Fatalf("更新已复核停机状态失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO racer_tasks (
			id, name, status, account_ids_json, mode,
			winner_account_id, review_json, created_at, finished_at
		) VALUES (
			'task-p133-1', '在途抢卡任务', 'running', ?, 'live',
			NULL, '{}', ?, NULL
		)`, `["`+hybridAcc.ID+`"]`, nowISO); err != nil {
		t.Fatalf("写入在途抢卡任务失败: %v", err)
	}
	if _, err := svc.UpdateAccount(ctx, hybridAcc.ID, AccountUpdateInput{Role: &storageRole}, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("存在进行中抢卡任务时改为 storage 应返回 ErrConflict，实际: %v", err)
	}

	// 4. 抢卡任务已结清后，即使仍被其他计算号绑定为存储号，hybrid -> storage 应允许成功切换。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET status='succeeded', finished_at=? WHERE id='task-p133-1'`, nowISO); err != nil {
		t.Fatalf("结清抢卡任务失败: %v", err)
	}
	updated, err := svc.UpdateAccount(ctx, hybridAcc.ID, AccountUpdateInput{Role: &storageRole}, "admin")
	if err != nil {
		t.Fatalf("无在跑/待复核云卡且无在途任务时应允许 hybrid 切为 storage，实际: %v", err)
	}
	if updated.Role != "storage" {
		t.Fatalf("期望角色更新为 storage，实际: %s", updated.Role)
	}
}

func TestS54P238UpdateStatusToActiveClearsCooldownUntil(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return fixedNow }))

	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "冷却恢复测试号",
		Email:     "cooldown-p238@example.invalid",
		Role:      "compute",
		CUBalance: 100,
	}, "admin")
	if err != nil {
		t.Fatalf("创建测试账号失败: %v", err)
	}
	futureCooldown := formatISOUTC(fixedNow.Add(30 * time.Minute))
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET status='cooldown', cooldown_until=? WHERE id=?`, futureCooldown, acc.ID); err != nil {
		t.Fatalf("置入冷却态失败: %v", err)
	}

	// 1. 仅更新备注（不改 status）不应误清冷却态。
	note := "仅修改备注"
	keep, err := svc.UpdateAccount(ctx, acc.ID, AccountUpdateInput{Note: &note}, "admin")
	if err != nil {
		t.Fatalf("仅更新备注失败: %v", err)
	}
	if keep.Status != "cooldown" || keep.CooldownUntil == nil || *keep.CooldownUntil != futureCooldown {
		t.Fatalf("仅改备注不应清理冷却时间: status=%s cooldown=%v", keep.Status, keep.CooldownUntil)
	}

	// 2. 局部更新仅传入 status="active"（未传 clear_cooldown）时，必须同步清空 cooldown_until。
	active := "active"
	restored, err := svc.UpdateAccount(ctx, acc.ID, AccountUpdateInput{Status: &active}, "admin")
	if err != nil {
		t.Fatalf("手动恢复活跃失败: %v", err)
	}
	if restored.Status != "active" || restored.CooldownUntil != nil {
		t.Fatalf("手动恢复 status=active 后必须同步清空 cooldown_until，实际 status=%s cooldown=%v", restored.Status, restored.CooldownUntil)
	}
}

func TestS54P235ReauthorizeAuditAtomicAndWithoutCancel(t *testing.T) {
	baseCtx := context.Background()
	fixedNow := time.Date(2026, 12, 17, 10, 0, 0, 123456789, time.UTC)
	f := &bindingOAuthFixture{
		email:   "reauth-p235@example.invalid",
		subject: "p235-owner",
		scope:   colab.GoogleColabScope,
		token:   "FAKE-P235-TOKEN-TEST-ONLY",
	}
	svc, store, _, _ := newTestEnv(
		t,
		core.ModeLive,
		WithClock(func() time.Time { return fixedNow }),
		WithOAuthConfigOverride(colab.OAuthConfig{ClientID: "fixture-id", ClientSecret: "fixture-secret", RedirectURI: "https://site.invalid/callback"}),
		WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return f, nil }),
	)
	acc, err := svc.CreateAccount(baseCtx, AccountCreateInput{
		Alias: "重授权审计测试号",
		Email: f.email,
		Role:  "compute",
		CredentialsJSON: map[string]any{
			"google_email": f.email,
			"type":         "google_oauth_pkce",
			"mode":         "live",
			"access_token": "FAKE-P235-OLD-TEST-ONLY",
		},
	}, "admin")
	if err != nil {
		t.Fatalf("创建测试账号失败: %v", err)
	}
	start, err := svc.StartOAuthPKCE(baseCtx, PKCEStartInputBody{Alias: acc.Alias, ReauthorizeAccountID: acc.ID}, "admin")
	if err != nil {
		t.Fatalf("发起定向重授权失败: %v", err)
	}

	reqCtx, cancelReq := context.WithCancel(baseCtx)
	defer cancelReq()
	var sawAuditAtNotify int
	svc.SetOnAccountMutated(func(id string) {
		if id != acc.ID {
			return
		}
		// 模拟事务提交后毫秒级窗口内客户端断连取消上下文。
		_ = store.Reader().QueryRowContext(baseCtx, `SELECT COUNT(*) FROM audit_logs WHERE resource=? AND action='account.reauthorize'`, acc.ID).Scan(&sawAuditAtNotify)
		cancelReq()
	})

	if _, err := svc.ExchangeOAuthPKCE(reqCtx, PKCEExchangeInputBody{
		SessionID: start.SessionID,
		State:     start.State,
		Code:      "FAKE-P235-CODE-TEST-ONLY",
	}, "admin"); err != nil {
		t.Fatalf("执行重授权换证失败: %v", err)
	}
	if sawAuditAtNotify != 1 {
		t.Fatalf("account.reauthorize 审计必须在换证事务提交时原子落盘（触发通知前即已可见），实际 count=%d", sawAuditAtNotify)
	}
	var createdAt string
	if err := store.Reader().QueryRowContext(baseCtx, `SELECT created_at FROM audit_logs WHERE resource=? AND action='account.reauthorize'`, acc.ID).Scan(&createdAt); err != nil {
		t.Fatalf("换证事务提交后即使客户端取消上下文，account.reauthorize 审计也不得丢失: %v", err)
	}
	if len(createdAt) != len("2006-01-02T15:04:05.000000000Z") || !strings.Contains(createdAt, ".") || !strings.HasSuffix(createdAt, "Z") {
		t.Fatalf("account.reauthorize 审计时间应采用固定 9 位小数 UTC 格式保序，实际: %q", createdAt)
	}

	// 验证事务外 writeAuditLog 即使传入已取消上下文也能经 WithoutCancel 安全落盘。
	canceledCtx, cancel := context.WithCancel(baseCtx)
	cancel()
	svc.writeAuditLog(canceledCtx, "admin", "account.update", acc.ID, "ok", "取消上下文后的审计防丢验证", nil)
	var postCount int
	if err := store.Reader().QueryRowContext(baseCtx, `SELECT COUNT(*) FROM audit_logs WHERE resource=? AND action='account.update'`, acc.ID).Scan(&postCount); err != nil || postCount != 1 {
		t.Fatalf("writeAuditLog 应使用 WithoutCancel 防止提交后取消上下文丢审计，实际 count=%d err=%v", postCount, err)
	}
}

func TestS54P236EntitlementTransientFailureUsesOneHourBackoff(t *testing.T) {
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)

	// 1. 稳定订阅态下若上次成功获取硬件，第 12 小时常规刷新（probe=false）遇上游瞬时失败（info=nil）必须按 1 小时退避重试，不能拉长至 12 小时。
	for _, subStatus := range []string{"ok", "api_disabled", "permission_denied"} {
		t.Run("瞬时失败1小时退避_"+subStatus, func(t *testing.T) {
			initial := &colab.CCUInfo{
				Hardware:           &colab.HardwareEligibility{EligibleGPUs: []string{"T4", "A100"}},
				SubscriptionTier:   "pro",
				SubscriptionStatus: subStatus,
			}
			c := decodeEntitlements(entitlementCache{}.observe(initial, now, true))
			t12 := now.Add(12 * time.Hour)
			failed := decodeEntitlements(c.observe(nil, t12, false))
			if failed.HardwareStatus != "unavailable" || failed.SubscriptionStatus != subStatus {
				t.Fatalf("瞬时失败后状态异常: hw=%s sub=%s", failed.HardwareStatus, failed.SubscriptionStatus)
			}
			if failed.refreshDue(t12.Add(30 * time.Minute)) {
				t.Fatalf("瞬时失败后 30 分钟内不应立即重刷")
			}
			if !failed.refreshDue(t12.Add(time.Hour)) {
				t.Fatalf("瞬时失败后满 1 小时应触发快速重试，实际被误拉长退避: %+v", failed)
			}
		})
	}

	// 2. 对比：上游成功返回（info!=nil）但不提供硬件字段（如公开 v1beta）且订阅态稳定时，仍保持 12 小时静默周期。
	noHardware := decodeEntitlements(entitlementCache{}.observe(&colab.CCUInfo{
		BalanceUnavailable: true,
		SubscriptionTier:   "pro",
		SubscriptionStatus: "ok",
	}, now, true))
	if noHardware.refreshDue(now.Add(2*time.Hour)) || noHardware.refreshDue(now.Add(12*time.Hour-time.Second)) || !noHardware.refreshDue(now.Add(12*time.Hour)) {
		t.Fatalf("上游明确不提供硬件字段且订阅稳定时应保持 12 小时刷新周期: %+v", noHardware)
	}

	// 3. 端到端验证：refreshDueEntitlements 遇瞬时失败后，2 小时后再次巡检能自动恢复硬件资格。
	clockNow := now
	failNext := false
	provider := &entitlementProvider{get: func() (*colab.CCUInfo, error) {
		if failNext {
			return nil, errors.New("代理瞬时超时")
		}
		return &colab.CCUInfo{
			CurrentBalance:     300,
			Hardware:           &colab.HardwareEligibility{EligibleGPUs: []string{"G4", "A100", "T4"}},
			SubscriptionStatus: "api_disabled",
		}, nil
	}}
	svc, _, _, _ := newTestEnv(
		t,
		core.ModeLive,
		WithClock(func() time.Time { return clockNow }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return provider, nil }),
	)
	acc, err := svc.CreateAccount(t.Context(), AccountCreateInput{
		Alias:           "权益瞬时失败自愈号",
		Email:           "p236-e2e@example.invalid",
		Role:            "compute",
		CUBalance:       300,
		CredentialsJSON: map[string]any{"access_token": "FAKE-P236-TEST-ONLY", "expires_at": now.Add(72 * time.Hour).Format(time.RFC3339)},
	}, "admin")
	if err != nil {
		t.Fatalf("创建账号失败: %v", err)
	}
	if err := svc.refreshDueEntitlements(t.Context()); err != nil {
		t.Fatalf("首次刷新权益失败: %v", err)
	}
	// 第 12 小时常规刷新遇代理瞬时失败。
	clockNow = now.Add(12 * time.Hour)
	failNext = true
	if err := svc.refreshDueEntitlements(t.Context()); err != nil {
		t.Fatalf("第 12 小时刷新调用异常: %v", err)
	}
	afterFail, err := svc.GetAccount(t.Context(), acc.ID)
	if err != nil || afterFail.Entitlements.HardwareStatus != "unavailable" || afterFail.Entitlements.HardwareFresh {
		t.Fatalf("瞬时失败后应将硬件状态置为 unavailable 且不新鲜: %+v err=%v", afterFail.Entitlements, err)
	}
	// 推进 1 小时后代理恢复，巡检应立即重试并恢复硬件清单。
	clockNow = clockNow.Add(time.Hour)
	failNext = false
	if err := svc.refreshDueEntitlements(t.Context()); err != nil {
		t.Fatalf("失败 1 小时后重试刷新异常: %v", err)
	}
	recovered, err := svc.GetAccount(t.Context(), acc.ID)
	if err != nil || recovered.Entitlements.HardwareStatus != "ok" || !recovered.Entitlements.HardwareFresh {
		t.Fatalf("瞬时失败 1 小时后应自动恢复硬件资格，实际: %+v err=%v", recovered.Entitlements, err)
	}
}

func TestS54S53P228CLIManagedRecommendationAndZeroBalanceGuard(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	// 1. 高余额原生命令行账号（建档 tier="free"）在 2~12 小时常规刷新窗（HardwareFresh=false）不应退化为 T4-16GB。
	staleRaw := entitlementCache{}.observe(&colab.CCUInfo{
		Hardware: &colab.HardwareEligibility{EligibleGPUs: []string{"G4", "A100", "L4", "T4"}},
	}, now.Add(-3*time.Hour), false)

	_, baseRec := ComputeRunwayMetrics(2000, "free", "compute")
	cliStale := AccountOut{
		Role:           "compute",
		Tier:           "free",
		CLIManaged:     true,
		CUBalance:      2000,
		RecommendedGPU: baseRec,
	}
	cliStale.applyEntitlements("live", staleRaw, "", now)
	if cliStale.RecommendedGPU == nil || *cliStale.RecommendedGPU != "G4-Blackwell-96GB" {
		t.Fatalf("高余额 CLI 账号在 2~12 小时刷新窗不应退化为 T4-16GB，期望 G4-Blackwell-96GB，实际: %v", cliStale.RecommendedGPU)
	}

	// 2. 高余额 CLI 账号在 2 小时内但上游仅返回排除清单（EligibleGPUs=nil, IneligibleGPUs=["H100"]），不应退化为 T4-16GB。
	denyOnlyRaw := entitlementCache{}.observe(&colab.CCUInfo{
		Hardware: &colab.HardwareEligibility{IneligibleGPUs: []string{"H100"}},
	}, now.Add(-10*time.Minute), false)
	_, baseRec2 := ComputeRunwayMetrics(2000, "free", "compute")
	cliDenyOnly := AccountOut{
		Role:           "compute",
		Tier:           "free",
		CLIManaged:     true,
		CUBalance:      2000,
		RecommendedGPU: baseRec2,
	}
	cliDenyOnly.applyEntitlements("live", denyOnlyRaw, "", now)
	if cliDenyOnly.RecommendedGPU == nil || *cliDenyOnly.RecommendedGPU != "G4-Blackwell-96GB" {
		t.Fatalf("高余额 CLI 账号在仅排除清单下不应退化为 T4-16GB，期望 G4-Blackwell-96GB，实际: %v", cliDenyOnly.RecommendedGPU)
	}

	// 3. 零余额账号在 2 小时内仅返回含付费卡的部分可用清单（EligibleGPUs=["G4"]，不含 T4）时，绝不得误推付费高阶卡。
	partialG4Raw := entitlementCache{}.observe(&colab.CCUInfo{
		Hardware: &colab.HardwareEligibility{EligibleGPUs: []string{"G4"}},
	}, now.Add(-10*time.Minute), false)
	_, baseZero := ComputeRunwayMetrics(0, "free", "compute")
	zeroAcc := AccountOut{
		Role:           "compute",
		Tier:           "free",
		CLIManaged:     true,
		CUBalance:      0,
		RecommendedGPU: baseZero,
	}
	zeroAcc.applyEntitlements("live", partialG4Raw, "", now)
	if zeroAcc.RecommendedGPU != nil {
		t.Fatalf("零余额账号在不含 T4 的部分可用清单下不得误推付费卡，实际推荐: %s", *zeroAcc.RecommendedGPU)
	}

	// 4. 零余额账号若清单包含 T4，应正常推荐 T4-16GB。
	partialT4Raw := entitlementCache{}.observe(&colab.CCUInfo{
		Hardware: &colab.HardwareEligibility{EligibleGPUs: []string{"T4", "G4"}},
	}, now.Add(-10*time.Minute), false)
	zeroWithT4 := AccountOut{
		Role:           "compute",
		Tier:           "free",
		CLIManaged:     true,
		CUBalance:      0,
		RecommendedGPU: baseZero,
	}
	zeroWithT4.applyEntitlements("live", partialT4Raw, "", now)
	if zeroWithT4.RecommendedGPU == nil || *zeroWithT4.RecommendedGPU != "T4-16GB" {
		t.Fatalf("零余额账号清单含 T4 时应推荐 T4-16GB，实际: %v", zeroWithT4.RecommendedGPU)
	}
}

func TestS54S53P229ManualPlanContractInSimulationAndVerifyOwner(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	// 1. 演练模式下手动标注套餐，必须返回 plan_confidence="manual" 与 plan_status="manual"。
	simAcc := AccountOut{Role: "compute"}
	simAcc.applyEntitlements("simulation", "{}", "ultra_20x", now)
	if simAcc.Entitlements.GoogleAISource != "manual" ||
		simAcc.Entitlements.PlanConfidence != "manual" ||
		simAcc.Entitlements.PlanStatus != "manual" ||
		simAcc.Entitlements.MonthlyCU != 2000 ||
		strings.TrimSpace(simAcc.Entitlements.PlanReason) == "" {
		t.Fatalf("演练模式手动套餐契约异常: %+v", simAcc.Entitlements)
	}

	// 2. 真实模式下处于 verify_owner=true 且手动标注套餐，必须保留 manual 可信度与状态，同时提示身份待核对且不预测下次到账。
	liveVerify := AccountOut{Role: "compute"}
	liveVerify.applyEntitlements("live", `{"verify_owner":true,"recent_grants":[{"observed_at":"2026-11-17T00:00:00Z","net_cu":2000,"estimated_cu":2000},{"observed_at":"2026-10-17T00:00:00Z","net_cu":2000,"estimated_cu":2000}]}`, "ultra_20x", now)
	if liveVerify.Entitlements.GoogleAISource != "manual" ||
		liveVerify.Entitlements.PlanConfidence != "manual" ||
		liveVerify.Entitlements.PlanStatus != "manual" ||
		liveVerify.Entitlements.NextGrantAt != "" ||
		liveVerify.Entitlements.NextGrantCU != 0 ||
		!strings.Contains(liveVerify.Entitlements.PlanReason, "待核对") {
		t.Fatalf("待核验身份态手动套餐契约异常: %+v", liveVerify.Entitlements)
	}

	// 3. 对比：真实模式 verify_owner=true 且未手动标注时，保持 unknown / insufficient。
	liveAutoVerify := AccountOut{Role: "compute"}
	liveAutoVerify.applyEntitlements("live", `{"verify_owner":true}`, "", now)
	if liveAutoVerify.Entitlements.PlanConfidence != "unknown" || liveAutoVerify.Entitlements.PlanStatus != "insufficient" {
		t.Fatalf("待核验身份态自动识别异常: %+v", liveAutoVerify.Entitlements)
	}
}

func TestS54S53P225MapAccountErrorPreservesUpstreamAndInventoryDiagnostics(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantSubstr string
	}{
		{
			name:       "上游地域风控",
			err:        &colab.APIError{StatusCode: 403, Method: "GET", Endpoint: "/tun/m/ccu-info", Message: colab.ErrGeoRestricted.Error(), Err: colab.ErrGeoRestricted},
			wantStatus: http.StatusForbidden,
			wantSubstr: "国家或地区",
		},
		{
			name:       "上游账单风控",
			err:        &colab.APIError{StatusCode: 403, Method: "GET", Endpoint: "/tun/m/ccu-info", Message: colab.ErrBillingRestricted.Error(), Err: colab.ErrBillingRestricted},
			wantStatus: http.StatusForbidden,
			wantSubstr: "账单冻结",
		},
		{
			name:       "通用上游协议异常",
			err:        &colab.APIError{StatusCode: 503, Method: "GET", Endpoint: "/tun/m/ccu-info", Message: "谷歌协作笔记本上游服务暂不可用"},
			wantStatus: http.StatusBadGateway,
			wantSubstr: "上游服务暂不可用",
		},
		{
			name:       "未定位计费清单冲突",
			err:        fmt.Errorf("上次核对（2026-12-17T10:00:00Z）官方报告 1 个实例，其中 1 个未定位，账号费率 2.00 CU/时。无法自动定位，请人工终止不需要的会话。 %w", errors.New("Colab 账号活跃实例数或燃速与清单不一致，暂时无法确认实例已释放")),
			wantStatus: http.StatusConflict,
			wantSubstr: "无法自动定位",
		},
		{
			name:       "真实内部数据库异常仍脱敏返回500",
			err:        errors.New("sqlite3: database disk image is malformed"),
			wantStatus: http.StatusInternalServerError,
			wantSubstr: "内部异常",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mapped := mapAccountError(tc.err)
			var statusErr huma.StatusError
			if !errors.As(mapped, &statusErr) {
				t.Fatalf("未返回 huma.StatusError: %T %v", mapped, mapped)
			}
			if statusErr.GetStatus() != tc.wantStatus {
				t.Fatalf("期望状态码 %d，实际 %d，消息=%q", tc.wantStatus, statusErr.GetStatus(), mapped.Error())
			}
			if !strings.Contains(mapped.Error(), tc.wantSubstr) {
				t.Fatalf("期望消息包含 %q，实际=%q", tc.wantSubstr, mapped.Error())
			}
			if tc.wantStatus == http.StatusInternalServerError && strings.Contains(mapped.Error(), "sqlite3") {
				t.Fatalf("内部数据库错误不得泄漏原始报错: %q", mapped.Error())
			}
		})
	}

	// 端到端 HTTP 验证：POST /api/accounts/{id}/sync 遇未定位计费会话时返回 409 与完整中文提示，而非泛化 500。
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	provider := &entitlementProvider{
		get: func() (*colab.CCUInfo, error) {
			return &colab.CCUInfo{CurrentBalance: 100, ConsumptionRateHourly: 2.0, AssignmentsCount: 1}, nil
		},
	}
	svc, store, _, _ := newTestEnv(
		t,
		core.ModeLive,
		WithClock(func() time.Time { return now }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return provider, nil }),
	)
	authSvc := auth.NewService(store, 24)
	tok, _, err := authSvc.SetupAdmin(t.Context(), "FAKE-S54-P225-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化管理员口令失败: %v", err)
	}
	acc, err := svc.CreateAccount(t.Context(), AccountCreateInput{
		Alias:           "同步错映号",
		Email:           "p225@example.invalid",
		Role:            "compute",
		CUBalance:       100,
		CredentialsJSON: map[string]any{"access_token": "FAKE-P225-TEST-ONLY", "expires_at": now.Add(24 * time.Hour).Format(time.RFC3339)},
	}, "admin")
	if err != nil {
		t.Fatalf("创建测试账号失败: %v", err)
	}
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("S54 错误映射测试", "2.0.0"))
	RegisterRoutes(api, svc, authSvc)

	req := httptest.NewRequest(http.MethodPost, "/api/accounts/"+acc.ID+"/sync", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "无法自动定位") {
		t.Fatalf("未定位计费会话单号同步应返回 409 与诊断文案，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

func TestS54REV206MapAccountErrorStripsInventoryRecordDBTailAcrossBranches(t *testing.T) {
	dbErr := errors.New("pq: relation \"pool_nodes\" locked (SQLITE_BUSY: database is locked)")
	joinRecordErr := func(cause error) error {
		return errors.Join(cause, fmt.Errorf("记录实例复核结果失败: %w", dbErr))
	}

	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantSubstr string
	}{
		{
			name:       "未定位实例数冲突剥离写库尾注",
			err:        joinRecordErr(fmt.Errorf("官方报告活跃实例数高于清单：%w", colab.ErrUnlocatedCount)),
			wantStatus: http.StatusConflict,
			wantSubstr: "官方报告活跃实例数高于清单",
		},
		{
			name:       "未定位燃速冲突剥离写库尾注",
			err:        joinRecordErr(fmt.Errorf("官方报告燃速高于清单：%w", colab.ErrUnlocatedRate)),
			wantStatus: http.StatusConflict,
			wantSubstr: "官方报告燃速高于清单",
		},
		{
			name:       "通用冲突剥离写库尾注",
			err:        joinRecordErr(fmt.Errorf("%w：账号状态冲突", ErrConflict)),
			wantStatus: http.StatusConflict,
			wantSubstr: "账号状态冲突",
		},
		{
			name:       "鉴权失效剥离写库尾注",
			err:        joinRecordErr(fmt.Errorf("官方会话已过期：%w", colab.ErrAuth)),
			wantStatus: http.StatusUnauthorized,
			wantSubstr: "官方会话已过期",
		},
		{
			name:       "地域风控剥离写库尾注",
			err:        joinRecordErr(fmt.Errorf("同步受限：%w", colab.ErrGeoRestricted)),
			wantStatus: http.StatusForbidden,
			wantSubstr: "国家或地区",
		},
		{
			name:       "账单风控剥离写库尾注",
			err:        joinRecordErr(fmt.Errorf("同步受限：%w", colab.ErrBillingRestricted)),
			wantStatus: http.StatusForbidden,
			wantSubstr: "账单冻结",
		},
		{
			name:       "限流错误剥离写库尾注",
			err:        joinRecordErr(fmt.Errorf("上游限流：%w", colab.ErrRateLimit)),
			wantStatus: http.StatusTooManyRequests,
			wantSubstr: "上游限流",
		},
		{
			name:       "CLI用量读取失败剥离写库尾注",
			err:        joinRecordErr(fmt.Errorf("读取官方用量失败：%w", colab.ErrCLIUsageRead)),
			wantStatus: http.StatusBadGateway,
			wantSubstr: "读取官方用量失败",
		},
		{
			name:       "CLI网络失败剥离写库尾注",
			err:        joinRecordErr(fmt.Errorf("出口网络异常：%w", colab.ErrCLILoginNetwork)),
			wantStatus: http.StatusBadGateway,
			wantSubstr: "出口网络异常",
		},
		{
			name:       "上游API错误剥离写库尾注",
			err:        joinRecordErr(&colab.APIError{StatusCode: 503, Method: "GET", Endpoint: "/tun/m/ccu-info", Message: "谷歌控制面暂不可用"}),
			wantStatus: http.StatusBadGateway,
			wantSubstr: "谷歌控制面暂不可用",
		},
		{
			name:       "纯文本未定位清单冲突剥离写库尾注",
			err:        joinRecordErr(errors.New("无法核实实例清单，请稍后重试")),
			wantStatus: http.StatusConflict,
			wantSubstr: "无法核实实例清单",
		},
		{
			name:       "无业务匹配分支仍走500脱敏",
			err:        fmt.Errorf("记录实例复核结果失败: %w", dbErr),
			wantStatus: http.StatusInternalServerError,
			wantSubstr: "数据库当前正忙",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mapped := mapAccountError(tc.err)
			var statusErr huma.StatusError
			if !errors.As(mapped, &statusErr) {
				t.Fatalf("未返回 huma.StatusError: %T %v", mapped, mapped)
			}
			if statusErr.GetStatus() != tc.wantStatus {
				t.Fatalf("期望状态码 %d，实际 %d，消息=%q", tc.wantStatus, statusErr.GetStatus(), mapped.Error())
			}
			msg := mapped.Error()
			if !strings.Contains(msg, tc.wantSubstr) {
				t.Fatalf("期望消息包含 %q，实际=%q", tc.wantSubstr, msg)
			}
			for _, forbidden := range []string{"记录实例复核结果失败", "SQLITE_BUSY", "database is locked", "pq: relation"} {
				if strings.Contains(msg, forbidden) {
					t.Fatalf("响应消息泄露底层数据库写库报错 %q: %q", forbidden, msg)
				}
			}
		})
	}
}

func TestS54S53P226ListAccountsRunwayMatchesNumeratorAndMode(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	nowISO := formatISOUTC(fixedNow)

	t.Run("实机模式仅公开v1beta账号跑卡不误报耗尽且混合跑卡分母同口径", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return fixedNow }))
		pubAcc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "公开授权号",
			Email:     "pub-p226@example.invalid",
			Role:      "compute",
			CUBalance: 0,
		}, "admin")
		if err != nil {
			t.Fatalf("创建公开账号失败: %v", err)
		}
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES(?,'live',?)`, pubAcc.ID, pubAcc.Email); err != nil {
			t.Fatalf("写入公开绑定失败: %v", err)
		}
		knownAcc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "已知余额号",
			Email:     "known-p226@example.invalid",
			Role:      "compute",
			CUBalance: 0,
		}, "admin")
		if err != nil {
			t.Fatalf("创建已知余额号失败: %v", err)
		}
		// 仅公开账号正在跑卡，其余已知余额号为 0 CU。
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES ('node-pub-226', '公开卡', 'colab', ?, 'T4-16GB', 1.96, 'running', 'live', ?, ?, ?)`,
			pubAcc.ID, nowISO, nowISO, nowISO); err != nil {
			t.Fatalf("写入公开卡失败: %v", err)
		}
		list1, err := svc.ListAccounts(ctx)
		if err != nil {
			t.Fatalf("ListAccounts 失败: %v", err)
		}
		if list1.PoolRunwayHoursAtCurrentBurn != nil || strings.Contains(list1.BurnForecastText, "已耗尽") {
			t.Fatalf("仅公开 v1beta 账号跑卡时不得误报可用余额已耗尽: runway=%v text=%q", list1.PoolRunwayHoursAtCurrentBurn, list1.BurnForecastText)
		}

		// 已知余额号充值 20 CU 并运行 2.0 CU/h 卡，同时公开号跑 1.96 CU/h 卡：续航分母应仅计入已知余额号的 2.0 CU/h -> 10.0 小时。
		if _, err := svc.AddBatch(ctx, knownAcc.ID, AddBatchInput{GrantedCU: 20, ValidDays: 90, Note: "测试余额"}, "admin"); err != nil {
			t.Fatalf("加批次失败: %v", err)
		}
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES ('node-known-226', '已知卡', 'colab', ?, 'L4-24GB', 2.0, 'running', 'live', ?, ?, ?)`,
			knownAcc.ID, nowISO, nowISO, nowISO); err != nil {
			t.Fatalf("写入已知账号卡失败: %v", err)
		}
		list2, err := svc.ListAccounts(ctx)
		if err != nil {
			t.Fatalf("混合场景 ListAccounts 失败: %v", err)
		}
		if list2.PoolRunwayHoursAtCurrentBurn == nil || *list2.PoolRunwayHoursAtCurrentBurn != 10.0 {
			t.Fatalf("混合场景续航分母应仅统计已上报余额算力号燃速(20/2.0=10.0h)，实际 runway=%v text=%q", list2.PoolRunwayHoursAtCurrentBurn, list2.BurnForecastText)
		}
	})

	t.Run("演练模式虚拟卡不与真实零余额混算报耗尽", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeSimulation, WithClock(func() time.Time { return fixedNow }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "演练零余额号",
			Email:     "sim-p226@example.invalid",
			Role:      "compute",
			CUBalance: 0,
		}, "admin")
		if err != nil {
			t.Fatalf("创建演练账号失败: %v", err)
		}
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES ('node-sim-226', '演练虚拟卡', 'colab', ?, 'G4-Blackwell-96GB', 12.35, 'running', 'simulation', ?, ?, ?)`,
			acc.ID, nowISO, nowISO, nowISO); err != nil {
			t.Fatalf("写入演练卡失败: %v", err)
		}
		list, err := svc.ListAccounts(ctx)
		if err != nil {
			t.Fatalf("演练模式 ListAccounts 失败: %v", err)
		}
		if list.PoolRunwayHoursAtCurrentBurn != nil || strings.Contains(list.BurnForecastText, "已耗尽") {
			t.Fatalf("演练模式不得按实机余额折算续航或误报已耗尽: runway=%v text=%q", list.PoolRunwayHoursAtCurrentBurn, list.BurnForecastText)
		}
	})
}

type p230ColabProvider struct {
	info        *colab.CCUInfo
	assignments []colab.ListedAssignment
}

func (p *p230ColabProvider) GetCCUInfo(context.Context, string) (*colab.CCUInfo, error) {
	return p.info, nil
}
func (p *p230ColabProvider) ListAssignments(context.Context, string) ([]colab.ListedAssignment, error) {
	return p.assignments, nil
}

func TestS54S53P230TransferPreservesManualBatchDeltaAndIDs(t *testing.T) {
	ctx := context.Background()
	baseNow := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	runningAssignment := []colab.ListedAssignment{{Endpoint: "ep-p230", Accelerator: "A100", Variant: 1}}

	setupSyncedSource := func(t *testing.T) (*Service, *AccountOut) {
		t.Helper()
		provider := &p230ColabProvider{
			info:        &colab.CCUInfo{CurrentBalance: 100, ConsumptionRateHourly: 10, AssignmentsCount: 1},
			assignments: runningAssignment,
		}
		src, _, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return baseNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return provider, nil }),
		)
		acc, err := src.CreateAccount(ctx, AccountCreateInput{
			Alias:           "迁移手工批基线号",
			Email:           "transfer-p230@example.invalid",
			Role:            "compute",
			CUBalance:       100,
			CredentialsJSON: map[string]any{"access_token": "FAKE-P230-TEST-ONLY", "expires_at": baseNow.Add(10 * 24 * time.Hour).Format(time.RFC3339)},
		}, "admin")
		if err != nil {
			t.Fatalf("创建源账号失败: %v", err)
		}
		if _, err := src.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatalf("源账号首次同步建立官方快照失败: %v", err)
		}
		return src, acc
	}

	readLedgerDrop := func(t *testing.T, store *db.Store, accountID string) (consumed, adjustment float64) {
		t.Helper()
		if err := store.Reader().QueryRowContext(ctx, `SELECT COALESCE(SUM(cu_consumed),0), COALESCE(SUM(balance_adjustment_cu),0) FROM ledger_records WHERE account_id=? AND mode='live'`, accountID).Scan(&consumed, &adjustment); err != nil {
			t.Fatalf("查询目标库账本流水失败: %v", err)
		}
		return consumed, adjustment
	}

	t.Run("手工加批后迁移再首次官方同步不误记虚假实扣", func(t *testing.T) {
		src, acc := setupSyncedSource(t)
		if _, err := src.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 50, ValidDays: 2, Note: "手工补录测试批"}, "admin"); err != nil {
			t.Fatalf("源库手工加批失败: %v", err)
		}
		exp, err := src.ExportCredentials(ctx, "", "admin")
		if err != nil {
			t.Fatalf("导出凭证失败: %v", err)
		}

		dstNow := baseNow.Add(time.Hour)
		dstProvider := &p230ColabProvider{
			// 真实官方消耗 10 CU（100 -> 90）。
			info:        &colab.CCUInfo{CurrentBalance: 90, ConsumptionRateHourly: 10, AssignmentsCount: 1},
			assignments: runningAssignment,
		}
		dst, dstStore, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return dstNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return dstProvider, nil }),
		)
		imp, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: exp.Bundle}, "admin")
		if err != nil || imp.Created != 1 {
			t.Fatalf("导入凭证失败: out=%+v err=%v", imp, err)
		}
		dstAccID := imp.Items[0].AccountID
		if _, err := dst.SyncAccount(ctx, dstAccID, "admin"); err != nil {
			t.Fatalf("目标库首次同步失败: %v", err)
		}
		consumed, adjust := readLedgerDrop(t, dstStore, dstAccID)
		if round4(consumed-adjust) != 10 {
			t.Fatalf("迁移保留 manual_batch_delta_cu 后首次同步应仅记真实降幅 10 CU（而非把手工 50 CU 计成 60 CU），实际 consumed=%.4f adjustment=%.4f", consumed, adjust)
		}
	})

	t.Run("手工加批迁移后在首次同步前到期通过重映射manual_batch_ids抵减不吞真实扣费", func(t *testing.T) {
		src, acc := setupSyncedSource(t)
		if _, err := src.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 50, ValidDays: 2, Note: "短期手工批"}, "admin"); err != nil {
			t.Fatalf("源库手工加批失败: %v", err)
		}
		exp, err := src.ExportCredentials(ctx, "", "admin")
		if err != nil {
			t.Fatalf("导出凭证失败: %v", err)
		}

		dstNow := baseNow.Add(time.Hour)
		dstProvider := &p230ColabProvider{
			info:        &colab.CCUInfo{CurrentBalance: 90, ConsumptionRateHourly: 10, AssignmentsCount: 1},
			assignments: runningAssignment,
		}
		dst, dstStore, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return dstNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return dstProvider, nil }),
		)
		imp, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: exp.Bundle}, "admin")
		if err != nil || imp.Created != 1 {
			t.Fatalf("导入凭证失败: out=%+v err=%v", imp, err)
		}
		dstAccID := imp.Items[0].AccountID

		// 核验导入后目标库快照中的 manual_batch_ids 已重映射为目标库新批次编号。
		var snapRaw string
		if err := dstStore.Reader().QueryRowContext(ctx, `SELECT COALESCE(last_cu_official_snapshot,'') FROM accounts WHERE id=?`, dstAccID).Scan(&snapRaw); err != nil {
			t.Fatalf("读取目标快照失败: %v", err)
		}
		var snap officialBalanceSnapshot
		if err := json.Unmarshal([]byte(snapRaw), &snap); err != nil || snap.ManualBatchDeltaCU != 50 || len(snap.ManualBatchIDs) != 1 {
			t.Fatalf("目标库快照未正确还原 manual_batch_delta_cu 与 manual_batch_ids: raw=%s err=%v", snapRaw, err)
		}
		var exists int
		if err := dstStore.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM cu_batches WHERE id=? AND account_id=?`, snap.ManualBatchIDs[0], dstAccID).Scan(&exists); err != nil || exists != 1 {
			t.Fatalf("目标库快照 manual_batch_ids=%v 未重映射到目标库实际批次编号", snap.ManualBatchIDs)
		}

		// 推进 3 天使该手工批到期，再执行首次官方同步（官方余额 90 CU，实耗 10 CU）。
		dstNow = baseNow.AddDate(0, 0, 3)
		if _, err := dst.SyncAccount(ctx, dstAccID, "admin"); err != nil {
			t.Fatalf("到期后目标库首次同步失败: %v", err)
		}
		consumed, adjust := readLedgerDrop(t, dstStore, dstAccID)
		if round4(consumed-adjust) != 10 {
			t.Fatalf("导入手工批到期后应抵减手工净变动并准确记录 10 CU 真实降幅，实际 consumed=%.4f adjustment=%.4f", consumed, adjust)
		}
	})

	t.Run("手工删批负净变动迁移后不吞掉真实扣费且拒绝非有限值", func(t *testing.T) {
		src, acc := setupSyncedSource(t)
		batches, err := src.ListBatches(ctx, acc.ID)
		if err != nil || len(batches.Items) == 0 {
			t.Fatalf("查询源批次失败: %v", err)
		}
		if _, err := src.DeleteBatch(ctx, acc.ID, batches.Items[0].ID, "admin"); err != nil {
			t.Fatalf("删除源批次失败: %v", err)
		}
		if _, err := src.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 70, ValidDays: 90, Note: "补回70"}, "admin"); err != nil {
			t.Fatalf("补回批次失败: %v", err)
		}
		exp, err := src.ExportCredentials(ctx, "", "admin")
		if err != nil {
			t.Fatalf("导出凭证失败: %v", err)
		}
		dstProvider := &p230ColabProvider{
			info:        &colab.CCUInfo{CurrentBalance: 90, ConsumptionRateHourly: 10, AssignmentsCount: 1},
			assignments: runningAssignment,
		}
		dst, dstStore, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return baseNow.Add(time.Hour) }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return dstProvider, nil }),
		)
		imp, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: exp.Bundle}, "admin")
		if err != nil || imp.Created != 1 {
			t.Fatalf("导入凭证失败: out=%+v err=%v", imp, err)
		}
		dstAccID := imp.Items[0].AccountID
		if _, err := dst.SyncAccount(ctx, dstAccID, "admin"); err != nil {
			t.Fatalf("目标库同步失败: %v", err)
		}
		consumed, adjust := readLedgerDrop(t, dstStore, dstAccID)
		if round4(consumed-adjust) != 10 {
			t.Fatalf("负净变动迁移后首次同步应准确记入 10 CU 真实降幅，实际 consumed=%.4f adjustment=%.4f", consumed, adjust)
		}

		// 验证非有限数值被 restoreTransferOrigin 拦截。
		amt := 100.0
		for _, badVal := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
			bad := transferAccount{
				transferOrigin: transferOrigin{
					ObservedAt:       formatISOUTC(baseNow),
					ObservedBalance:  100,
					OfficialSnapshot: transferOfficialSnapshot{Amount: &amt, ManualBatchDeltaCU: badVal},
				},
			}
			if err := bad.restoreTransferOrigin(ctx, nil, "acc-bad", "bad@example.invalid", nil); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("非有限 manual_batch_delta_cu=%v 应返回 ErrInvalidInput，实际: %v", badVal, err)
			}
		}
	})
}
