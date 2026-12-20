// 本文件为 CL64 账本备份脱敏、环境变量空默认展开与系统设置锁序/体检缓存回归测试（B09-02/03/04）。
package ledger

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCL64B0902ExportBackupSanitizesBeforeValidationAndCoversAllFields(t *testing.T) {
	src := newLedgerTestEnv(t)
	dst := newLedgerTestEnv(t)
	ctx := t.Context()

	// 1. 抢卡预设名称与说明包含敏感令牌，导出时应脱敏而非明文泄出。
	if _, err := src.store.SQL.ExecContext(ctx, `
		INSERT INTO racer_presets (id, name, description, gpu_tiers_json, account_ids_json, min_vram_gb, poll_interval_seconds, max_rounds, continuous, created_at, updated_at)
		VALUES ('preset-cl64', '抢卡预设 hf_FAKEPRESETTOK0001', 'API_KEY=FAKE-PRESET-DESC-0002', '["A100-40GB"]', '[]', 24, 5, 10, 0, '2026-12-19T00:00:00Z', '2026-12-19T00:00:00Z')
	`); err != nil {
		t.Fatal(err)
	}

	// 2. 自定义配方：
	//    - SourceURL 含内嵌账密（历史脏数据，旧版在校验前未剥离会被直接丢弃）；
	//    - ExtractedParams 含扩展键 value/sample/example/initial 与敏感值（旧版白名单先拦死导致整条配方被跳过）；
	//    - DefaultGPU / LicenseName / ReleaseLabel 含敏感凭据文本（旧版未纳入脱敏列表）。
	paramsJSON := `[{"key":"api_key","label":"接口密钥","type":"string","default":"FAKE-EP-DEF-0003","value":"FAKE-EP-VAL-0004","sample":"FAKE-EP-SMP-0005","example":"FAKE-EP-EXP-0006","initial":"FAKE-EP-INI-0007"}]`
	if _, err := src.store.SQL.ExecContext(ctx, `
		INSERT INTO recipes (id, name, category, description, builtin, default_gpu, estimated_vram_gb, estimated_disk_gb, model_repo, license_name, params_b, default_quant, release_label, source_url, workflow_json, extracted_params_json, created_at, updated_at)
		VALUES (
			'rec-cl64-b0902', '自定义配方', 'llm', '含历史脏字段', 0,
			'A100 api_key=FAKE-GPU-KEY-0008', 24, 40, 'org/demo',
			'MIT secret=FAKE-LIC-SEC-0009', 7, 'fp16',
			'v1 password=FAKE-REL-PASS-0010',
			'https://alice:FAKE-URL-PASS-0011@example.invalid/repo?token=FAKE-URL-QRY-0012',
			'{"port":8000}', ?, '2026-12-19T00:00:00Z', '2026-12-19T00:00:00Z'
		)
	`, paramsJSON); err != nil {
		t.Fatal(err)
	}

	snap, err := src.svc.ExportBackup(ctx, "admin")
	if err != nil {
		t.Fatalf("ExportBackup 失败: %v", err)
	}
	if len(snap.RacerPresets) != 1 || snap.RacerPresets[0].ID != "preset-cl64" {
		t.Fatalf("B09-02 抢卡预设应保留导出，实际: %+v", snap.RacerPresets)
	}
	if len(snap.CustomRecipes) != 1 || snap.CustomRecipes[0].ID != "rec-cl64-b0902" {
		t.Fatalf("B09-02 含历史账密链接与扩展参数的自定义配方应先脱敏清洗后保留，不应被静默丢弃，warnings=%v", snap.Warnings)
	}

	rawSnapBytes, _ := json.Marshal(snap)
	rawSnap := string(rawSnapBytes)
	for _, secret := range []string{
		"hf_FAKEPRESETTOK0001",
		"FAKE-PRESET-DESC-0002",
		"FAKE-EP-DEF-0003",
		"FAKE-EP-VAL-0004",
		"FAKE-EP-SMP-0005",
		"FAKE-EP-EXP-0006",
		"FAKE-EP-INI-0007",
		"FAKE-GPU-KEY-0008",
		"FAKE-LIC-SEC-0009",
		"FAKE-REL-PASS-0010",
		"FAKE-URL-PASS-0011",
		"FAKE-URL-QRY-0012",
		"alice:",
	} {
		if strings.Contains(rawSnap, secret) {
			t.Fatalf("B09-02 导出快照残留明文凭据 %q\n快照: %s", secret, rawSnap)
		}
	}
	if !strings.HasPrefix(snap.CustomRecipes[0].SourceURL, "https://example.invalid/repo") {
		t.Fatalf("B09-02 SourceURL 剥离内嵌账密后应保留合法主体链接，实际: %q", snap.CustomRecipes[0].SourceURL)
	}

	// 验证导出的快照可被另一实例无错恢复（100% 满足恢复校验）。
	res, err := dst.svc.RestoreBackup(ctx, snap, "admin")
	if err != nil {
		t.Fatalf("B09-02 导出脱敏快照恢复失败: %v", err)
	}
	if res.RestoredPresetsCount != 1 || res.RestoredRecipesCount != 1 {
		t.Fatalf("B09-02 恢复计数不符: %+v", res)
	}
}

func TestCL64B0903BackupSanitizeAllowsEmptyDefaultExpansionAndRedactsShortSecrets(t *testing.T) {
	// 1. Shell 空默认值展开 ${VAR:-} / ${VAR-} 不得被误脱敏破坏脚本。
	benignCases := []string{
		`export HF_TOKEN="${HF_TOKEN:-}" && python serve.py`,
		`export API_KEY=${API_KEY-} && ./run.sh`,
		`export PASSWORD="${DB_PASS:-}" && export SECRET=${APP_SECRET-}`,
	}
	for _, tc := range benignCases {
		got, changed := sanitizeBackupString(tc)
		if changed || got != tc {
			t.Fatalf("B09-03 误脱敏合法空默认值展开:\n原文: %s\n结果: %s", tc, got)
		}
	}

	// 2. 带非空默认值的展开与 3 字符无引号短密钥必须被脱敏，不得放行。
	secretCases := []struct {
		input     string
		forbidden string
	}{
		{`export HF_TOKEN="${HF_TOKEN:-hf_FAKEFALLBACK0001}"`, "hf_FAKEFALLBACK0001"},
		{`export API_KEY=abc && echo done`, "=abc"},
		{`export PASSWORD=123 && echo done`, "=123"},
		{`export TOKEN=xyz`, "=xyz"},
	}
	for _, tc := range secretCases {
		got, changed := sanitizeBackupString(tc.input)
		if !changed || strings.Contains(got, tc.forbidden) {
			t.Fatalf("B09-03 漏脱敏 %q\n输入: %s\n输出: %s", tc.forbidden, tc.input, got)
		}
	}
}

func TestCL64B0904SettingsWebhookLockOrderAndPreflightModeSwitchCache(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()

	// 1. 同事务同时更新字典序小于 "webhooks" 的键（site_title、runtime_mode）与 webhooks，应全部原子生效且修订号正确推进。
	modeLive := "live"
	title := "星穹测试站"
	hooks := []WebhookItem{
		{Name: "主告警", URL: "https://hooks.example.invalid/cl64", Enabled: true, Events: []string{"node.orphan"}},
	}
	saved, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{
		Mode:      &modeLive,
		SiteTitle: &title,
		Webhooks:  &hooks,
	}, "admin")
	if err != nil {
		t.Fatalf("B09-04 合并更新设置与告警通道失败: %v", err)
	}
	if saved.Mode != "live" || saved.SiteTitle != title || len(saved.Webhooks) != 1 || saved.WebhooksRevision == "" {
		t.Fatalf("B09-04 更新回执异常: %+v", saved)
	}

	// 2. 体检缓存核对模式并在模式切换后立即失效（使用真实时钟命中 5 秒微缓存，验证切模式后 1ms 内立即反映新模式）。
	env.svc.customNow = false
	r1, err := env.svc.GetPreflightWithFresh(ctx, false)
	if err != nil {
		t.Fatalf("首次体检失败: %v", err)
	}
	if r1.Mode != "live" {
		t.Fatalf("预期体检模式 live，实际 %q", r1.Mode)
	}
	modeSim := "simulation"
	if _, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{Mode: &modeSim}, "admin"); err != nil {
		t.Fatalf("切换至演练模式失败: %v", err)
	}
	r2, err := env.svc.GetPreflightWithFresh(ctx, false)
	if err != nil {
		t.Fatalf("切换模式后体检失败: %v", err)
	}
	if r2.Mode != "simulation" {
		t.Fatalf("B09-04 模式切换后体检缓存未失效，仍返回旧模式 %q", r2.Mode)
	}
}
