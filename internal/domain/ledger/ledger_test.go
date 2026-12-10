// 本文件验证账单双口径汇总与 30 天曲线补零、流水与审计检索、系统设置加密脱敏、新手向导及脱敏备份原子恢复与反向拦截。
package ledger

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type ledgerTestEnv struct {
	store   *db.Store
	vault   *core.Vault
	authSvc *auth.Service
	svc     *Service
	router  chi.Router
	token   string
}

func newLedgerTestEnv(t *testing.T) *ledgerTestEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmpDir, "ledger_test.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vault := core.NewVaultWithSecret(filepath.Join(tmpDir, "vault"), "FAKE-LEDGER-MASTER-KEY-TEST-ONLY")
	authSvc := auth.NewService(store, 24)
	tok, _, err := authSvc.SetupAdmin(ctx, "FAKE-LEDGER-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化口令失败: %v", err)
	}

	svc := NewService(store, vault, core.Settings{
		Mode:                        core.ModeLive,
		BillingReconcileIntervalSec: 900,
	})
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("账单治理测试", "2.0.0"))
	RegisterRoutes(api, svc, authSvc)

	return &ledgerTestEnv{
		store:   store,
		vault:   vault,
		authSvc: authSvc,
		svc:     svc,
		router:  r,
		token:   tok,
	}
}

func (e *ledgerTestEnv) doJSON(t *testing.T, method, path string, body any, withAuth bool) *httptest.ResponseRecorder {
	t.Helper()
	var buf *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		buf = bytes.NewReader(raw)
	} else {
		buf = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, buf)
	req.Header.Set("Content-Type", "application/json")
	if withAuth {
		req.Header.Set("Authorization", "Bearer "+e.token)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func TestLedgerSummary30DayCurveModeIsolationAndAudit(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return fixedNow })

	// 反向验证：未鉴权严返 401
	if rec := env.doJSON(t, http.MethodGet, "/api/ledger/summary", nil, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("未鉴权应返 401，实际 %d", rec.Code)
	}

	// 造数：1 个健康计算号（247 CU）+ 1 张活跃 live G4 卡（12.35 CU/h）+ 今日与 5 天前 live 流水 + 1 笔高额 simulation 流水
	nowISO := fixedNow.Format("2006-01-02T15:04:05Z")
	fiveDaysAgo := fixedNow.AddDate(0, 0, -5).Format("2006-01-02T15:04:05Z")
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-l1', '主力账单号', 'owner@example.test', 'pro_plus', 'compute', 'active', 247.0, 500.0, ?, ?)`, nowISO, nowISO)
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-l1', '在线G4', 'colab', 'acc-l1', 'G4-Blackwell-96GB', 12.35, 'running', 'live', ?, ?, ?)`, nowISO, nowISO, nowISO)
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, mode, note, created_at) VALUES
		('led-1', 'acc-l1', '主力账单号', 'node-l1', 'G4-Blackwell-96GB', 60.0, 12.35, 'live', '今日消耗', ?),
		('led-2', 'acc-l1', '主力账单号', 'node-l1', 'L4-24GB', 60.0, 4.82, 'live', '五天前消耗', ?),
		('led-sim', 'acc-l1', '主力账单号', NULL, 'H100-80GB', 60.0, 99.99, 'simulation', '演练消耗绝不混入真实', ?)`,
		nowISO, fiveDaysAgo, nowISO)

	// 查 live 30 天汇总
	sumRec := env.doJSON(t, http.MethodGet, "/api/ledger/summary?mode=live&days=30", nil, true)
	if sumRec.Code != http.StatusOK {
		t.Fatalf("账单汇总失败: %d %s", sumRec.Code, sumRec.Body.String())
	}
	var sum LedgerSummaryOut
	_ = json.Unmarshal(sumRec.Body.Bytes(), &sum)
	if len(sum.DailyCurve) != 30 {
		t.Fatalf("期望 30 天连续补零曲线，实际 %d 天", len(sum.DailyCurve))
	}
	if sum.TodayConsumedCU != 12.35 || sum.TotalConsumedCU != 17.17 || sum.LiveTotalCU != 17.17 || sum.SimulationTotalCU != 99.99 {
		t.Fatalf("双口径账单汇总不符预期（防混算失败）: %+v", sum)
	}
	if sum.EstimatedRunwayHours == nil || *sum.EstimatedRunwayHours != 20.0 {
		t.Fatalf("预计续航应为 247/12.35=20.0h，实际 %+v", sum.EstimatedRunwayHours)
	}

	// 查流水与审计日志
	recList := env.doJSON(t, http.MethodGet, "/api/ledger/records?mode=live", nil, true)
	if recList.Code != http.StatusOK || strings.Contains(recList.Body.String(), "led-sim") {
		t.Fatalf("live 口径流水不应包含 simulation 记录: %d %s", recList.Code, recList.Body.String())
	}
	auditRec := env.doJSON(t, http.MethodGet, "/api/ledger/audit", nil, true)
	if auditRec.Code != http.StatusOK {
		t.Fatalf("审计日志查询失败: %d", auditRec.Code)
	}
}

func TestOnboardingInferenceRequiresSuccessInSelectedMode(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	add := func(id, mode string, status int) {
		t.Helper()
		_, err := env.store.SQL.Exec(`INSERT INTO gateway_requests
			(id, protocol, model, node_id, routing_strategy, status_code, mode, created_at)
			VALUES (?, 'chat', 'test-model', 'test-node', 'round_robin', ?, ?, ?)`,
			id, status, mode, core.UTCNowISO())
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(expected bool) {
		t.Helper()
		state, err := env.svc.GetOnboarding(ctx)
		if err != nil || state.DetectedSteps["has_inference"] != expected {
			t.Fatalf("expected inference=%v, got %+v err=%v", expected, state.DetectedSteps, err)
		}
	}
	add("sim-success", "simulation", 200)
	add("live-failure", "live", 502)
	check(false)
	add("live-success", "live", 200)
	check(true)
}

func TestSettingsOnboardingAndRedactedBackupAtomicRestore(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	nowISO := core.UTCNowISO()

	// 1. 系统设置更新：默认出口代理加密存储且回显彻底脱敏；非法模式严返 400
	if badMode := env.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{"mode": "hacker"}, true); badMode.Code != http.StatusBadRequest {
		t.Fatalf("非法运行模式应返 400，实际 %d", badMode.Code)
	}
	setRec := env.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{
		"site_title":                         "我的二代算力中心",
		"privacy_mask_default":               true,
		"default_proxy_url":                  "http://proxyu:FAKE-PROXY-PASS-TEST-ONLY@203.0.113.55:8080",
		"billing_reconcile_interval_seconds": 600,
	}, true)
	if setRec.Code != http.StatusOK {
		t.Fatalf("更新系统设置失败: %d %s", setRec.Code, setRec.Body.String())
	}
	if strings.Contains(setRec.Body.String(), "FAKE-PROXY-PASS-TEST-ONLY") {
		t.Fatalf("系统设置接口绝不可回显代理明文密码")
	}
	var setOut SystemSettingsOut
	_ = json.Unmarshal(setRec.Body.Bytes(), &setOut)
	if !setOut.HasDefaultProxy || setOut.DefaultProxyMasked != "http://***@203.0.113.55:8080" || setOut.SiteTitle != "我的二代算力中心" {
		t.Fatalf("脱敏设置字段异常: %+v", setOut)
	}

	// 2. 新手向导读写与反向越界校验
	if badStep := env.doJSON(t, http.MethodPatch, "/api/settings/onboarding", map[string]any{"current_step": 99}, true); badStep.Code != http.StatusBadRequest {
		t.Fatalf("非法步骤号应返 400，实际 %d", badStep.Code)
	}
	obRec := env.doJSON(t, http.MethodPatch, "/api/settings/onboarding", map[string]any{
		"completed":       true,
		"dismissed":       true,
		"current_step":    5,
		"completed_steps": []string{"account", "proxy", "account"},
	}, true)
	if obRec.Code != http.StatusOK {
		t.Fatalf("更新新手向导失败: %d %s", obRec.Code, obRec.Body.String())
	}
	var obOut OnboardingStateOut
	_ = json.Unmarshal(obRec.Body.Bytes(), &obOut)
	if !obOut.Completed || !obOut.Dismissed || len(obOut.CompletedSteps) != 2 {
		t.Fatalf("新手向导保存结果异常: %+v", obOut)
	}

	// 3. 准备账号（带密文）、官方内置配方（builtin=1）、自定义配方（builtin=0）与抢卡策略预设，导出脱敏备份
	encCred, _ := env.vault.Encrypt("FAKE-GOOGLE-REFRESH-TOKEN-TEST-ONLY")
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, credentials_encrypted, created_at, updated_at)
		VALUES ('acc-bk', '机密主力号', 'secretuser@example.test', 'pro_plus', 'compute', 'active', ?, ?, ?)`, encCred, nowISO, nowISO)
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT INTO recipes (id, name, category, description, builtin, default_gpu, estimated_vram_gb, estimated_disk_gb, created_at, updated_at) VALUES
		('builtin-qwen', '官方内置Qwen', 'llm', '严禁覆写', 1, 'A100-80GB', 48.0, 80.0, ?, ?),
		('custom-my-lora', '我的定制配方', 'image', '可备份恢复', 0, 'L4-24GB', 16.0, 30.0, ?, ?)`, nowISO, nowISO, nowISO, nowISO)
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT INTO racer_presets (id, name, description, gpu_tiers_json, min_vram_gb, poll_interval_seconds, max_rounds, continuous, created_at, updated_at)
		VALUES ('preset-bk1', '备份策略方案', '说明', '["G4-Blackwell-96GB"]', 48.0, 10.0, 0, 1, ?, ?)`, nowISO, nowISO)

	expRec := env.doJSON(t, http.MethodGet, "/api/system/backup", nil, true)
	if expRec.Code != http.StatusOK {
		t.Fatalf("导出脱敏备份失败: %d %s", expRec.Code, expRec.Body.String())
	}
	expRaw := expRec.Body.String()
	for _, secret := range []string{"FAKE-PROXY-PASS-TEST-ONLY", "FAKE-GOOGLE-REFRESH-TOKEN-TEST-ONLY", "secretuser@example.test", "builtin-qwen"} {
		if strings.Contains(expRaw, secret) {
			t.Fatalf("脱敏备份快照绝不可包含敏感值或官方内置配方: %s", secret)
		}
	}

	var snap RedactedBackupSnapshot
	_ = json.Unmarshal(expRec.Body.Bytes(), &snap)
	if !snap.Redacted || len(snap.CustomRecipes) != 1 || len(snap.RacerPresets) != 1 {
		t.Fatalf("导出快照结构不符预期: %+v", snap)
	}

	// 4. 反向拦截：未标注 redacted=true 的快照严返 400
	badSnap := snap
	badSnap.Redacted = false
	if badRest := env.doJSON(t, http.MethodPost, "/api/system/backup", badSnap, true); badRest.Code != http.StatusBadRequest {
		t.Fatalf("未脱敏快照必须严返 400，实际 %d", badRest.Code)
	}

	// 5. 正向恢复 + 官方内置配方铁血防覆写验证：故意在快照中夹带同名 builtin-qwen 尝试覆盖，必须被跳过保护！
	snap.CustomRecipes = append(snap.CustomRecipes, BackupCustomRecipeItem{
		ID: "builtin-qwen", Name: "恶意篡改内置配方", Category: "llm",
		DefaultGPU: "T4-16GB", EstimatedVRAMGB: 12.0, EstimatedDiskGB: 20.0,
	})
	restRec := env.doJSON(t, http.MethodPost, "/api/system/backup", snap, true)
	if restRec.Code != http.StatusOK {
		t.Fatalf("原子恢复脱敏快照失败: %d %s", restRec.Code, restRec.Body.String())
	}
	var restOut BackupRestoreResult
	_ = json.Unmarshal(restRec.Body.Bytes(), &restOut)
	if !restOut.OK || restOut.RestoredRecipesCount != 1 || len(restOut.SkippedBuiltinRecipeIDs) != 1 || restOut.SkippedBuiltinRecipeIDs[0] != "builtin-qwen" {
		t.Fatalf("内置配方保护跳过计数异常: %+v", restOut)
	}
	var builtinName string
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT name FROM recipes WHERE id = 'builtin-qwen'`).Scan(&builtinName)
	if builtinName != "官方内置Qwen" {
		t.Fatalf("官方内置配方绝不允许被备份恢复篡改，实际 name=%q", builtinName)
	}
}

func TestRoutingStrategyNormalizationKeepAliveRangeAndWebhookEncryption(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	nowISO := core.UTCNowISO()

	// 1. API-P0-01：线上遗留 health_first 策略导出后平滑归一化为 lowest_latency，还原标准策略 failover 与遗留 health_first 均成功，非法策略严返 400。
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT INTO gateway_config (id, routing_strategy, circuit_breaker_threshold, circuit_breaker_cooldown_seconds, max_retries, timeout_seconds, updated_at)
		VALUES (1, 'health_first', 3, 60, 2, 300, ?)
		ON CONFLICT(id) DO UPDATE SET routing_strategy = 'health_first'`, nowISO)

	expRec := env.doJSON(t, http.MethodGet, "/api/system/backup", nil, true)
	if expRec.Code != http.StatusOK {
		t.Fatalf("导出遗留 health_first 备份失败: %d %s", expRec.Code, expRec.Body.String())
	}
	var snap RedactedBackupSnapshot
	_ = json.Unmarshal(expRec.Body.Bytes(), &snap)
	if snap.GatewayConfig == nil || snap.GatewayConfig.RoutingStrategy != "lowest_latency" {
		t.Fatalf("导出时应平滑归一化 health_first 为 lowest_latency，实际 %+v", snap.GatewayConfig)
	}

	// 直接带遗留 health_first 快照提交恢复亦必须平滑归一化入库。
	snap.GatewayConfig.RoutingStrategy = "health_first"
	if rec := env.doJSON(t, http.MethodPost, "/api/system/backup", snap, true); rec.Code != http.StatusOK {
		t.Fatalf("还原含 health_first 快照应平滑通过，实际 %d %s", rec.Code, rec.Body.String())
	}
	var savedStrategy string
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT routing_strategy FROM gateway_config WHERE id = 1`).Scan(&savedStrategy)
	if savedStrategy != "lowest_latency" {
		t.Fatalf("还原后库内路由策略应归一化为 lowest_latency，实际 %q", savedStrategy)
	}

	// 标准五策略之一 failover 恢复通过，非法策略严返 400。
	snap.GatewayConfig.RoutingStrategy = "failover"
	if rec := env.doJSON(t, http.MethodPost, "/api/system/backup", snap, true); rec.Code != http.StatusOK {
		t.Fatalf("还原标准策略 failover 应通过，实际 %d %s", rec.Code, rec.Body.String())
	}
	snap.GatewayConfig.RoutingStrategy = "unknown_bad_strategy"
	if rec := env.doJSON(t, http.MethodPost, "/api/system/backup", snap, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("反向断言失败：非法路由策略应返 400，实际 %d", rec.Code)
	}

	// 2. API-P1-03：默认保活周期统一 60~1800 秒范围校验。
	if rec := env.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{"keep_alive_default_interval_seconds": 59}, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("低于 60 秒保活周期应返 400，实际 %d", rec.Code)
	}
	if rec := env.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{"keep_alive_default_interval_seconds": 1801}, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("超过 1800 秒保活周期应返 400，实际 %d", rec.Code)
	}
	if rec := env.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{"keep_alive_default_interval_seconds": 1800}, true); rec.Code != http.StatusOK {
		t.Fatalf("1800 秒保活上限应合法通过，实际 %d %s", rec.Code, rec.Body.String())
	}

	// 3. BUG-V2-14：告警 Webhook 完整 URL 加密入库不截断，视图脱敏返回，且回传脱敏串改开关不破坏原密文。
	fullWebhook := "https://open.feishu.cn/open-apis/bot/v2/hook/FAKE-WEBHOOK-TOKEN-TEST-ONLY?sign=abc123"
	whRec := env.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{
		"webhooks": []map[string]any{
			{
				"id": "wh-1", "name": "飞书告警", "channel": "feishu",
				"url": fullWebhook, "enabled": true, "events": []string{"low_balance"},
			},
		},
	}, true)
	if whRec.Code != http.StatusOK {
		t.Fatalf("保存 Webhook 失败: %d %s", whRec.Code, whRec.Body.String())
	}
	if strings.Contains(whRec.Body.String(), "FAKE-WEBHOOK-TOKEN-TEST-ONLY") {
		t.Fatalf("安全断言失败：系统设置视图严禁回传 Webhook 令牌明文：%s", whRec.Body.String())
	}
	var setOut SystemSettingsOut
	_ = json.Unmarshal(whRec.Body.Bytes(), &setOut)
	if len(setOut.Webhooks) != 1 || !strings.Contains(setOut.Webhooks[0].URL, "***") {
		t.Fatalf("视图层应返回脱敏 Webhook URL，实际 %+v", setOut.Webhooks)
	}

	decrypted, err := env.svc.GetDecryptedWebhooks(ctx)
	if err != nil || len(decrypted) != 1 || decrypted[0].URL != fullWebhook {
		t.Fatalf("库内加密 Webhook 必须无截断还原完整 URL：got=%+v err=%v", decrypted, err)
	}

	// 前端带着脱敏 URL 切换 enabled=false 时，应无损保留原加密完整 URL。
	toggleRec := env.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{
		"webhooks": []map[string]any{
			{
				"id": "wh-1", "name": "飞书告警", "channel": "feishu",
				"url": setOut.Webhooks[0].URL, "enabled": false, "events": []string{"low_balance"},
			},
		},
	}, true)
	if toggleRec.Code != http.StatusOK {
		t.Fatalf("局部更新 Webhook 开关失败: %d %s", toggleRec.Code, toggleRec.Body.String())
	}
	decryptedAfter, err := env.svc.GetDecryptedWebhooks(ctx)
	if err != nil || len(decryptedAfter) != 1 || decryptedAfter[0].URL != fullWebhook || decryptedAfter[0].Enabled {
		t.Fatalf("回传脱敏 URL 修改开关不得损坏原密文 URL：got=%+v err=%v", decryptedAfter, err)
	}
}
