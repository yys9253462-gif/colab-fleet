// 本文件验证账本域七项安全与一致性修复（掩码防篡改、自定义配方脱敏与复核、词元参数防误伤、备份设置与网关校验、书签上限与分类白名单、关系型数据库字节序排序、默认代理回环防线）。
package ledger

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestV45P1WebhookPlaceholderBypassBlocked 验证第一项高危缺陷：
// 在无账密告警回调脱敏掩码后追加查询参数、子路径、额外键或锚点时，保存与测试均须拦截且原加密地址完好无损。
func TestV45P1WebhookPlaceholderBypassBlocked(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()

	var targetHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	env.svc.SetAllowPrivateWebhooksForTest(true)

	pathURL := srv.URL + "/open-apis/bot/v2/hook/FAKE-FEISHU-SECRET-0001"
	queryURL := srv.URL + "?access_token=FAKE-DING-SECRET-0002"

	initHooks := []WebhookItem{
		{ID: "wh-path", Name: "路径通道", Channel: "feishu", URL: pathURL, Enabled: true, Events: []string{"*"}},
		{ID: "wh-query", Name: "查询通道", Channel: "dingtalk", URL: queryURL, Enabled: true, Events: []string{"*"}},
	}
	savedView, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{Webhooks: &initHooks}, "admin")
	if err != nil {
		t.Fatalf("初始化告警通道失败: %v", err)
	}
	if len(savedView.Webhooks) != 2 || savedView.Webhooks[0].URL != srv.URL+"/***" || savedView.Webhooks[1].URL != srv.URL+"?***" {
		t.Fatalf("初始化回显掩码异常: %+v", savedView.Webhooks)
	}

	// 1. 篡改无账密脱敏掩码：追加查询参数、子路径、锚点、额外查询键等，均须拦截。
	tamperedPathCases := []string{
		srv.URL + "/***?a=1",
		srv.URL + "/***/v2",
		srv.URL + "/***#frag",
		srv.URL + "/***?k=v#frag",
		"https://open.feishu.cn/***?a=1",
		"https://open.feishu.cn/***/v2",
		"https://open.feishu.cn/***#1",
	}
	for _, bad := range tamperedPathCases {
		attempt := []WebhookItem{
			{ID: "wh-path", Name: "路径通道", Channel: "feishu", URL: bad, Enabled: true, Events: []string{"*"}},
			savedView.Webhooks[1],
		}
		if _, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{Webhooks: &attempt}, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
			t.Errorf("篡改路径掩码 %q 竟允许保存，期望参数错误，实际=%v", bad, err)
		}
		if _, err := env.svc.TestWebhook(ctx, WebhookTestRequest{ID: "wh-path", URL: bad}, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
			t.Errorf("篡改路径掩码 %q 竟允许连通性测试，期望参数错误，实际=%v", bad, err)
		}
	}

	tamperedQueryCases := []string{
		srv.URL + "?***&k=v",
		srv.URL + "/?***&k=v",
		srv.URL + "?***#frag",
		"https://oapi.dingtalk.com?***&k=v",
		"https://oapi.dingtalk.com/?***&k=v",
		"https://oapi.dingtalk.com?***#1",
	}
	for _, bad := range tamperedQueryCases {
		attempt := []WebhookItem{
			savedView.Webhooks[0],
			{ID: "wh-query", Name: "查询通道", Channel: "dingtalk", URL: bad, Enabled: true, Events: []string{"*"}},
		}
		if _, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{Webhooks: &attempt}, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
			t.Errorf("篡改查询掩码 %q 竟允许保存，期望参数错误，实际=%v", bad, err)
		}
		if _, err := env.svc.TestWebhook(ctx, WebhookTestRequest{ID: "wh-query", URL: bad}, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
			t.Errorf("篡改查询掩码 %q 竟允许连通性测试，期望参数错误，实际=%v", bad, err)
		}
	}

	// 验证测试拦截期间未向本地靶机发出任何请求，且库内加密原地址完好未遭覆盖。
	if targetHits.Load() != 0 {
		t.Fatalf("被拦截的篡改掩码向靶机发出了 %d 次真实请求", targetHits.Load())
	}
	decrypted, err := env.svc.GetDecryptedWebhooks(ctx)
	if err != nil || len(decrypted) != 2 || decrypted[0].URL != pathURL || decrypted[1].URL != queryURL {
		t.Fatalf("拦截后原加密地址遭到破坏: decrypted=%+v err=%v", decrypted, err)
	}

	// 2. 正向验证：原样未改掩码允许改名并保留原址；路径中间合法包含星号的新地址仍可保存。
	renamed := []WebhookItem{
		{ID: "wh-path", Name: "路径通道改名", Channel: "feishu", URL: savedView.Webhooks[0].URL, Enabled: true, Events: []string{"*"}},
		{ID: "wh-query", Name: "查询通道改名", Channel: "dingtalk", URL: savedView.Webhooks[1].URL, Enabled: true, Events: []string{"*"}},
		{ID: "wh-mid-star", Name: "中间星号通道", Channel: "generic", URL: "https://notice.example.invalid/hook/abc***def/notify", Enabled: true, Events: []string{"*"}},
	}
	if _, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{Webhooks: &renamed}, "admin"); err != nil {
		t.Fatalf("原样掩码改名与合法中间星号新地址保存失败: %v", err)
	}
	decrypted, err = env.svc.GetDecryptedWebhooks(ctx)
	if err != nil || len(decrypted) != 3 || decrypted[0].URL != pathURL || decrypted[1].URL != queryURL {
		t.Fatalf("正向保存后原通道地址异常: decrypted=%+v err=%v", decrypted, err)
	}
}

// TestV45P1ExportBackupRedactsCustomRecipeTextAndRechecksLength 验证第二项高危缺陷：
// 导出自定义配方须同步脱敏名称、说明与来源链接中的凭据，并在脱敏后复核单行长度上限，确保快照零明文且必然可恢复。
func TestV45P1ExportBackupRedactsCustomRecipeTextAndRechecksLength(t *testing.T) {
	src, dst := newLedgerTestEnv(t), newLedgerTestEnv(t)
	ctx := t.Context()

	nameSecret := "FAKENAMETOKEN9988"
	descKey := "sk-FAKEDESCRIPTIONKEY7766"
	descPass := "FAKEURLPASS5544"
	urlHF := "hf_FAKESOURCEURLTOKEN3322"
	urlAPI := "sk-FAKESOURCEAPIKEY1100"

	// 配方一：名称、说明与来源链接均含明文凭据，脱敏后仍合法可恢复。
	if _, err := src.store.SQL.ExecContext(ctx, `
		INSERT INTO recipes (id, name, category, description, builtin, estimated_vram_gb, estimated_disk_gb, source_url, workflow_json, extracted_params_json, created_at, updated_at)
		VALUES ('rec-text-secret', ?, 'llm', ?, 0, 16, 32, ?, '{"port":8000}', '[]', '', '')`,
		"私仓配方 token="+nameSecret,
		fmt.Sprintf("拉取密钥 %s 代理 https://u:%s@proxy.example.invalid/file", descKey, descPass),
		fmt.Sprintf("https://huggingface.co/org/private-model?token=%s&api_key=%s", urlHF, urlAPI),
	); err != nil {
		t.Fatal(err)
	}

	// 配方二：脱敏前来源链接正好 2046 字节（合法），替换四字符密钥为占位文案后胀至 2053 字节（超 2048 上限），导出须复核并跳过。
	prefix := "https://huggingface.co/org/repo?p="
	suffix := "&token=abcd"
	longURL := prefix + strings.Repeat("a", maxBackupRecipeSourceURLLen-2-len(prefix)-len(suffix)) + suffix
	if len(longURL) != maxBackupRecipeSourceURLLen-2 {
		t.Fatalf("构造边界来源链接长度异常: %d", len(longURL))
	}
	if _, err := src.store.SQL.ExecContext(ctx, `
		INSERT INTO recipes (id, name, category, description, builtin, estimated_vram_gb, estimated_disk_gb, source_url, workflow_json, extracted_params_json, created_at, updated_at)
		VALUES ('rec-overflow-after-redact', '脱敏后超长配方', 'llm', '边界测试', 0, 16, 32, ?, '{"port":8000}', '[]', '', '')`,
		longURL,
	); err != nil {
		t.Fatal(err)
	}

	snap, err := src.svc.ExportBackup(ctx, "admin")
	if err != nil {
		t.Fatalf("导出脱敏备份失败: %v", err)
	}
	rawJSON, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	body := string(rawJSON)
	for _, secret := range []string{nameSecret, descKey, descPass, urlHF, urlAPI} {
		if strings.Contains(body, secret) {
			t.Fatalf("脱敏快照外泄自定义配方文本字段凭据原文: %s", secret)
		}
	}

	if len(snap.CustomRecipes) != 1 || snap.CustomRecipes[0].ID != "rec-text-secret" {
		t.Fatalf("应仅保留脱敏后合法的配方一并跳过超长的配方二，实际=%+v warnings=%v", snap.CustomRecipes, snap.Warnings)
	}
	got := snap.CustomRecipes[0]
	if !strings.Contains(got.Name, "[已脱敏]") || !strings.Contains(got.Description, "[已脱敏]") || !strings.Contains(got.SourceURL, "[已脱敏]") {
		t.Fatalf("配方一文本字段脱敏不完整: name=%q desc=%q url=%q", got.Name, got.Description, got.SourceURL)
	}
	var hasRedactWarn, hasOverflowWarn bool
	for _, w := range snap.Warnings {
		if strings.Contains(w, "rec-text-secret") && strings.Contains(w, "脱敏") {
			hasRedactWarn = true
		}
		if strings.Contains(w, "rec-overflow-after-redact") && strings.Contains(w, "已跳过") {
			hasOverflowWarn = true
		}
	}
	if !hasRedactWarn || !hasOverflowWarn {
		t.Fatalf("缺少脱敏提醒或脱敏后超长跳过告警: warnings=%v", snap.Warnings)
	}

	// 导出的整份快照必须在目标实例无报错原子恢复。
	res, err := dst.svc.RestoreBackup(ctx, snap, "admin")
	if err != nil || res.RestoredRecipesCount != 1 {
		t.Fatalf("导出快照无法完整恢复: res=%+v err=%v", res, err)
	}
}

// TestV45P2SensitiveBackupKeyDoesNotCorruptLLMTokenParams 验证第三项缺陷：
// 大语言模型常见词元计数与分词器配置键不得被误判为敏感凭据，数值类型与原值须完整保留且不误报脱敏警告。
func TestV45P2SensitiveBackupKeyDoesNotCorruptLLMTokenParams(t *testing.T) {
	nonSensitive := []string{
		"max_tokens", "max_new_tokens", "max_num_batched_tokens",
		"max_completion_tokens", "maxTokens", "max-tokens",
		"tokenizer", "tokenizer_mode", "tokenizer_revision", "hf_tokenizer",
		"token_limit", "token_count", "max_token", "max_token_len",
		"eos_token_id", "skip_special_tokens", "tokens_per_second",
	}
	for _, k := range nonSensitive {
		if isSensitiveBackupKey(k) {
			t.Errorf("非凭据模型配置键 %q 被误判为敏感键", k)
		}
	}

	sensitive := []string{
		"token", "hf_token", "access_token", "accessToken", "refresh_token",
		"api_token", "auth_tokens", "api_tokens", "hf_tokens", "id_token",
		"tokenizer_token", "tokenizer_api_key", "secret", "password", "api_key",
	}
	for _, k := range sensitive {
		if !isSensitiveBackupKey(k) {
			t.Errorf("真实凭据键 %q 未被识别为敏感键", k)
		}
	}

	src, dst := newLedgerTestEnv(t), newLedgerTestEnv(t)
	ctx := t.Context()

	wf := map[string]any{
		"port":                   8000,
		"max_tokens":             4096,
		"max_new_tokens":         2048,
		"max_num_batched_tokens": 8192,
		"token_limit":            16384,
		"tokenizer":              "Qwen/Qwen3-14B",
		"tokenizer_mode":         "auto",
		"start_command":          "vllm serve Qwen/Qwen3-14B --max_token=4096 --tokenizer=auto",
	}
	params := []map[string]any{
		{"key": "max_tokens", "label": "最大输出词元", "type": "number", "default": 4096},
		{"key": "max_num_batched_tokens", "label": "批处理词元上限", "type": "number", "default": 8192},
		{"key": "tokenizer_mode", "label": "分词器模式", "type": "string", "default": "auto"},
	}
	wfRaw, _ := json.Marshal(wf)
	epRaw, _ := json.Marshal(params)
	if _, err := src.store.SQL.ExecContext(ctx, `
		INSERT INTO recipes (id, name, category, description, builtin, estimated_vram_gb, estimated_disk_gb, workflow_json, extracted_params_json, created_at, updated_at)
		VALUES ('rec-llm-tokens', '模型词元参数配方', 'llm', '正常配置', 0, 24, 40, ?, ?, '', '')`,
		string(wfRaw), string(epRaw),
	); err != nil {
		t.Fatal(err)
	}

	snap, err := src.svc.ExportBackup(ctx, "admin")
	if err != nil {
		t.Fatalf("导出备份失败: %v", err)
	}
	if len(snap.Warnings) != 0 {
		t.Fatalf("合法大模型词元参数不应触发脱敏告警，实际 warnings=%v", snap.Warnings)
	}
	if len(snap.CustomRecipes) != 1 {
		t.Fatalf("期望导出 1 条配方，实际 %d", len(snap.CustomRecipes))
	}
	gotWF := snap.CustomRecipes[0].Workflow
	if gotWF["max_tokens"] != float64(4096) || gotWF["max_new_tokens"] != float64(2048) ||
		gotWF["max_num_batched_tokens"] != float64(8192) || gotWF["tokenizer"] != "Qwen/Qwen3-14B" ||
		gotWF["tokenizer_mode"] != "auto" {
		t.Fatalf("词元参数或分词器字段遭到篡改: %+v", gotWF)
	}
	if cmd, _ := gotWF["start_command"].(string); !strings.Contains(cmd, "--max_token=4096") {
		t.Fatalf("启动命令中的 --max_token=4096 被误脱敏: %q", cmd)
	}
	firstParam, _ := snap.CustomRecipes[0].ExtractedParams[0].(map[string]any)
	if firstParam["default"] != float64(4096) {
		t.Fatalf("提取参数 max_tokens 默认数值被篡改: %+v", firstParam)
	}

	if _, err := dst.svc.RestoreBackup(ctx, snap, "admin"); err != nil {
		t.Fatalf("恢复含词元参数的快照失败: %v", err)
	}
}

// TestV45P2ExportBackupValidatesGatewayAndSettingsAndClampsReconcileDefault 验证第四项缺陷：
// 对账周期默认兜底收紧为 60~86400；导出须对网关策略与系统设置执行恢复同口径校验并跳过脏项记告警，确保快照整份可恢复。
func TestV45P2ExportBackupValidatesGatewayAndSettingsAndClampsReconcileDefault(t *testing.T) {
	// 1. 对账周期配置值落在 1~59 或大于 86400 时，读取设置与导出备份均回落至默认 900 秒。
	for _, badDefault := range []int{-10, 0, 30, 59, 86401} {
		env := newLedgerTestEnv(t)
		env.svc.settings.BillingReconcileIntervalSec = badDefault
		gotSet, err := env.svc.GetSettings(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if gotSet.BillingReconcileIntervalSeconds != 900 {
			t.Fatalf("对账周期默认配置=%d 时应兜底为 900，实际=%d", badDefault, gotSet.BillingReconcileIntervalSeconds)
		}
		snap, err := env.svc.ExportBackup(t.Context(), "admin")
		if err != nil || snap.Settings == nil || snap.Settings.BillingReconcileIntervalSeconds != 900 {
			t.Fatalf("对账周期默认配置=%d 导出异常: snap=%+v err=%v", badDefault, snap.Settings, err)
		}
	}

	// 2. 库内脏 gateway_config 与脏 system_settings.site_title：导出跳过脏项记告警且不泄露原脏值，快照可在另一实例完整恢复。
	dirtyCases := []struct {
		name      string
		setupSQL  string
		setupArgs []any
		leakMark  string
		wantGwNil bool
		wantTitle string
	}{
		{
			name:      "非法网关路由策略",
			setupSQL:  `INSERT INTO gateway_config (id, routing_strategy, circuit_breaker_threshold, circuit_breaker_cooldown_seconds, max_retries, timeout_seconds, updated_at) VALUES (1, ?, 3, 60, 2, 300, '') ON CONFLICT(id) DO UPDATE SET routing_strategy=excluded.routing_strategy`,
			setupArgs: []any{"bogus_secret_strategy"},
			leakMark:  "bogus_secret_strategy",
			wantGwNil: true,
			wantTitle: "星穹算力台",
		},
		{
			name:      "越界网关超时参数",
			setupSQL:  `INSERT INTO gateway_config (id, routing_strategy, circuit_breaker_threshold, circuit_breaker_cooldown_seconds, max_retries, timeout_seconds, updated_at) VALUES (1, 'lowest_latency', 999, 60, 2, 1, '') ON CONFLICT(id) DO UPDATE SET circuit_breaker_threshold=excluded.circuit_breaker_threshold, timeout_seconds=excluded.timeout_seconds`,
			wantGwNil: true,
			wantTitle: "星穹算力台",
		},
		{
			name:      "站点标题含控制字符",
			setupSQL:  `INSERT INTO system_settings (key, value_json, updated_at) VALUES ('site_title', ?, '') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`,
			setupArgs: []any{`"脏标题\u0000隐秘标记"`},
			leakMark:  "隐秘标记",
			wantGwNil: false,
			wantTitle: "",
		},
		{
			name:      "站点标题超60字",
			setupSQL:  `INSERT INTO system_settings (key, value_json, updated_at) VALUES ('site_title', ?, '') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`,
			setupArgs: []any{`"` + strings.Repeat("星", 61) + `"`},
			leakMark:  strings.Repeat("星", 61),
			wantGwNil: false,
			wantTitle: "",
		},
	}

	for _, tc := range dirtyCases {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := newLedgerTestEnv(t), newLedgerTestEnv(t)
			ctx := t.Context()
			if _, err := src.store.SQL.ExecContext(ctx, tc.setupSQL, tc.setupArgs...); err != nil {
				t.Fatal(err)
			}
			// 同时放入一条健康书签，确认脏分节不会阻断健康分节迁移。
			if _, err := src.store.SQL.ExecContext(ctx, `INSERT INTO workbench_snippets (id, title, command, category, description, created_at, updated_at) VALUES ('ok-sn', '正常书签', 'nvidia-smi', 'gpu', '', '', '')`); err != nil {
				t.Fatal(err)
			}

			snap, err := src.svc.ExportBackup(ctx, "admin")
			if err != nil {
				t.Fatalf("导出失败: %v", err)
			}
			if (snap.GatewayConfig == nil) != tc.wantGwNil {
				t.Fatalf("网关配置跳过状态不符: got=%+v wantNil=%v", snap.GatewayConfig, tc.wantGwNil)
			}
			if snap.Settings == nil || snap.Settings.SiteTitle != tc.wantTitle {
				t.Fatalf("站点标题处理不符: got=%+v wantTitle=%q", snap.Settings, tc.wantTitle)
			}
			if len(snap.Warnings) == 0 {
				t.Fatalf("跳过脏配置项必须写入告警")
			}
			rawSnap, _ := json.Marshal(snap)
			if tc.leakMark != "" && strings.Contains(string(rawSnap), tc.leakMark) {
				t.Fatalf("脏字段原文不应出现在快照或告警中")
			}

			res, err := dst.svc.RestoreBackup(ctx, snap, "admin")
			if err != nil || !res.OK || res.RestoredSnippetsCount != 1 {
				t.Fatalf("导出快照应在目标库成功恢复其余健康分节，实际 res=%+v err=%v", res, err)
			}
		})
	}
}

// TestV45P2BackupSnippetValidationLengthAndCategoryWhitelist 验证第五项缺陷：
// 书签恢复校验须补齐标题 80 字、命令 4096 字、说明 240 字上限及合法分类白名单，并仅写入归一化分类标识。
func TestV45P2BackupSnippetValidationLengthAndCategoryWhitelist(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()

	rejected := []struct {
		name string
		item BackupSnippetItem
	}{
		{"标题超过80字符", BackupSnippetItem{ID: "s1", Title: strings.Repeat("标", 81), Command: "pwd", Category: "general"}},
		{"命令超过4096字符", BackupSnippetItem{ID: "s2", Title: "正常", Command: strings.Repeat("a", 4097), Category: "general"}},
		{"说明超过240字符", BackupSnippetItem{ID: "s3", Title: "正常", Command: "pwd", Category: "general", Description: strings.Repeat("说", 241)}},
		{"非法英文分类", BackupSnippetItem{ID: "s4", Title: "正常", Command: "pwd", Category: "bogus"}},
		{"未归一化中文分类别名", BackupSnippetItem{ID: "s5", Title: "正常", Command: "pwd", Category: "显卡监控"}},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			snap := RedactedBackupSnapshot{Redacted: true, WorkbenchSnippets: []BackupSnippetItem{tc.item}}
			if _, err := env.svc.RestoreBackup(ctx, snap, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
				t.Fatalf("%s 应被拦截返回参数错误，实际=%v", tc.name, err)
			}
		})
	}

	// 边界合法值与大小写/空分类归一化恢复验证。
	validSnap := RedactedBackupSnapshot{
		Redacted: true,
		WorkbenchSnippets: []BackupSnippetItem{
			{ID: "ok-empty-cat", Title: strings.Repeat("标", 80), Command: strings.Repeat("c", 4096), Category: "", Description: strings.Repeat("说", 240)},
			{ID: "ok-upper-cat", Title: "显存检查", Command: "nvidia-smi", Category: "  GPU  ", Description: "大写分类归一化"},
		},
	}
	res, err := env.svc.RestoreBackup(ctx, validSnap, "admin")
	if err != nil || res.RestoredSnippetsCount != 2 {
		t.Fatalf("合法边界书签恢复失败: res=%+v err=%v", res, err)
	}
	var cat1, cat2 string
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT category FROM workbench_snippets WHERE id='ok-empty-cat'`).Scan(&cat1); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT category FROM workbench_snippets WHERE id='ok-upper-cat'`).Scan(&cat2); err != nil {
		t.Fatal(err)
	}
	if cat1 != "general" || cat2 != "gpu" {
		t.Fatalf("落库分类未归一化为合法白名单标识: cat1=%q cat2=%q", cat1, cat2)
	}

	// 导出路径跳过库内非法分类与超长书签，保证导出快照仍可恢复。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO workbench_snippets (id, title, command, category, description, created_at, updated_at) VALUES
			('dirty-cat', '非法分类行', 'pwd', 'bogus', '', '', ''),
			('dirty-long', ?, 'pwd', 'general', '', '', '')`,
		strings.Repeat("超", 81),
	); err != nil {
		t.Fatal(err)
	}
	exported, err := env.svc.ExportBackup(ctx, "admin")
	if err != nil {
		t.Fatalf("导出失败: %v", err)
	}
	if len(exported.WorkbenchSnippets) != 2 || len(exported.Warnings) != 2 {
		t.Fatalf("应跳过 2 条非法书签并记录 2 条告警，实际保留=%d warnings=%v", len(exported.WorkbenchSnippets), exported.Warnings)
	}
}

// recordingPGConnector 记录在关系型数据库方言下 GetSummary 实际发出的查询语句，验证字节序排序规则与方言兼容性。
type recordingPGConnector struct {
	mu      sync.Mutex
	queries []string
}

func (c *recordingPGConnector) Connect(context.Context) (driver.Conn, error) {
	return &recordingPGConn{parent: c}, nil
}

func (c *recordingPGConnector) Driver() driver.Driver { return nil }

type recordingPGConn struct{ parent *recordingPGConnector }

func (c *recordingPGConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("未实现") }
func (c *recordingPGConn) Close() error                        { return nil }
func (c *recordingPGConn) Begin() (driver.Tx, error)           { return &recordingPGTx{}, nil }
func (c *recordingPGConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &recordingPGTx{}, nil
}

func (c *recordingPGConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.parent.mu.Lock()
	c.parent.queries = append(c.parent.queries, query)
	c.parent.mu.Unlock()
	// 针对标量检测查询返回单行单列零值，列表查询返回空行集以走完快路径全部查询语句。
	if strings.Contains(query, "CASE WHEN EXISTS(") {
		return &singleValRows{cols: []string{"has_non_canonical"}, val: int64(0)}, nil
	}
	if strings.Contains(query, "COALESCE(SUM(pool_nodes.cu_per_hour)") {
		return &multiValRows{
			cols: []string{"active_cnt", "total_burn", "runway_cnt", "runway_burn"},
			vals: []driver.Value{int64(0), float64(0), int64(0), float64(0)},
		}, nil
	}
	if strings.Contains(query, "COALESCE(SUM(cu_per_hour)") {
		return &singleValRows{cols: []string{"burn"}, val: float64(0)}, nil
	}
	return &emptyRows{}, nil
}

type recordingPGTx struct{}

func (*recordingPGTx) Commit() error   { return nil }
func (*recordingPGTx) Rollback() error { return nil }

type emptyRows struct{}

func (*emptyRows) Columns() []string           { return []string{"c1"} }
func (*emptyRows) Close() error                { return nil }
func (*emptyRows) Next(_ []driver.Value) error { return io.EOF }

type singleValRows struct {
	cols []string
	val  driver.Value
	done bool
}

func (r *singleValRows) Columns() []string { return r.cols }
func (r *singleValRows) Close() error      { return nil }
func (r *singleValRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.val
	return nil
}

type multiValRows struct {
	cols []string
	vals []driver.Value
	done bool
}

func (r *multiValRows) Columns() []string { return r.cols }
func (r *multiValRows) Close() error      { return nil }
func (r *multiValRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	copy(dest, r.vals)
	return nil
}

// TestV45P2GetSummaryPostgresCollateCParity 验证第六项缺陷：
// 账单汇总快路径在关系型数据库方言下三处排序均补齐 COLLATE "C"，且全部语句通过方言兼容性检查。
func TestV45P2GetSummaryPostgresCollateCParity(t *testing.T) {
	rec := &recordingPGConnector{}
	pgSQL := sql.OpenDB(rec)
	defer pgSQL.Close()

	store := &db.Store{SQL: pgSQL, ReadSQL: pgSQL, Dialect: db.DialectPostgres}
	svc := NewService(store, nil, core.Settings{Mode: core.ModeLive, BillingReconcileIntervalSec: 900})
	svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC) })

	if _, err := svc.GetSummary(t.Context(), "live", 7); err != nil {
		t.Fatalf("在模拟关系型数据库下执行 GetSummary 快路径失败: %v", err)
	}

	var byAccountSQL, legacyOffsetSQL string
	for _, q := range rec.queries {
		if err := db.ValidateDialectCompatibility(db.DialectPostgres, q); err != nil {
			t.Errorf("GetSummary 语句不兼容关系型数据库方言: %v\nSQL: %s", err, q)
		}
		if strings.Contains(q, "WITH spend AS") {
			byAccountSQL = q
		}
		if strings.Contains(q, "CASE WHEN cu_consumed>0 THEN 0 ELSE 1 END") {
			legacyOffsetSQL = q
		}
	}
	if byAccountSQL == "" || legacyOffsetSQL == "" {
		t.Fatalf("未能捕获快路径目标 SQL，已捕获 %d 条", len(rec.queries))
	}
	if !strings.Contains(byAccountSQL, `h.id COLLATE "C" DESC LIMIT 1`) {
		t.Errorf("已删账号历史别名回退子查询缺少 h.id 字节序排序规则:\n%s", byAccountSQL)
	}
	if !strings.Contains(byAccountSQL, `ORDER BY s.consumed DESC, s.account_key COLLATE "C", s.legacy_alias COLLATE "C"`) {
		t.Errorf("按账号分布并列排序缺少字节序排序规则:\n%s", byAccountSQL)
	}
	if !strings.Contains(legacyOffsetSQL, `ORDER BY account_id COLLATE "C",`) || !strings.Contains(legacyOffsetSQL, `id COLLATE "C"`) {
		t.Errorf("旧版停机估算冲回匹配排序缺少 account_id 与 id 字节序排序规则:\n%s", legacyOffsetSQL)
	}

	// 同秒大小写混排实库验证：轻量本地库快路径与精确路径结果严格一致。
	env := newLedgerTestEnv(t)
	ctx := t.Context()
	env.svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC) })
	seed := []struct {
		id, acc, alias, gpu, note string
		cu                        float64
		ts                        string
	}{
		// 同秒大小写混排：字节序下 rec-a > rec-B，故别名回退选中 rec-a 的别名；
		// 冲回栈先入 rec-B (T4) 后入 rec-a (A100)，冲回优先抵扣栈顶 A100。
		{"rec-B", "acc-del", "旧别名大写", "T4-16GB", "节点停机估算补记", 5.0, "2026-12-15T10:00:00Z"},
		{"rec-a", "acc-del", "新别名小写", "A100-80GB", "节点停机估算补记", 5.0, "2026-12-15T10:00:00Z"},
		{"rec-off", "acc-del", "", "", "停机估算冲回", -4.0, "2026-12-15T10:00:00Z"},
		// 同消耗大小写混排账号：字节序下 acc-B 排在 acc-a 前面。
		{"rec-t1", "acc-a", "小写号", "L4-24GB", "正常消费", 2.0, "2026-12-15T09:00:00Z"},
		{"rec-t2", "acc-B", "大写号", "L4-24GB", "正常消费", 2.0, "2026-12-15T09:00:00Z"},
	}
	for _, r := range seed {
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO ledger_records (id, account_id, account_alias, gpu_type, cu_consumed, mode, note, created_at)
			VALUES (?, ?, ?, ?, ?, 'live', ?, ?)`,
			r.id, r.acc, r.alias, r.gpu, r.cu, r.note, r.ts,
		); err != nil {
			t.Fatal(err)
		}
	}
	fastSum, err := env.svc.GetSummary(ctx, "live", 7)
	if err != nil {
		t.Fatal(err)
	}
	// 插入一条窗口外的非零偏移行，强迫 GetSummary 走精确路径以校验与快路径 100% 勾稽。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records (id, account_id, account_alias, gpu_type, cu_consumed, mode, note, created_at)
		VALUES ('rec-out-tz', 'acc-out', '窗外', 'T4-16GB', 1.0, 'live', '窗外触发精确路径', '2026-11-01T00:00:00+08:00')`); err != nil {
		t.Fatal(err)
	}
	preciseSum, err := env.svc.GetSummary(ctx, "live", 7)
	if err != nil {
		t.Fatal(err)
	}
	fastAccJSON, _ := json.Marshal(fastSum.ByAccount)
	preciseAccJSON, _ := json.Marshal(preciseSum.ByAccount)
	fastGPUJSON, _ := json.Marshal(fastSum.ByGPU)
	preciseGPUJSON, _ := json.Marshal(preciseSum.ByGPU)
	if string(fastAccJSON) != string(preciseAccJSON) || string(fastGPUJSON) != string(preciseGPUJSON) {
		t.Fatalf("快路径与精确路径字节序勾稽不一致:\nfastAcc=%s\nprecAcc=%s\nfastGPU=%s\nprecGPU=%s",
			fastAccJSON, preciseAccJSON, fastGPUJSON, preciseGPUJSON)
	}
}

// TestV45P2DefaultProxyAlignsAccountLoopbackPolicy 验证第七项缺陷（#175）：
// 系统默认出口代理校验须对齐账号代理防线：回环地址强制显式非特权端口（>=1024），禁止非标准回环与回环别名。
func TestV45P2DefaultProxyAlignsAccountLoopbackPolicy(t *testing.T) {
	blocked := []string{
		"http://127.0.0.1:22",
		"http://127.0.0.1:80",
		"http://127.0.0.1:443",
		"http://127.0.0.1:1023",
		"http://127.0.0.1",
		"http://[::1]:22",
		"http://[::1]:80",
		"http://[::1]:1023",
		"http://[::1]",
		"http://localhost:22",
		"http://localhost:80",
		"http://localhost:1023",
		"http://localhost",
		"https://localhost",
		"http://127.0.0.2:7890",
		"http://127.255.255.254:7890",
		"http://[::ffff:127.0.0.1]:7890",
		"http://[0:0:0:0:0:0:0:1]:7890",
		"http://foo.localhost:7890",
		"http://sub.a.localhost:7890",
		"http://localhost.localdomain:7890",
		"http://foo.localdomain:7890",
		"http://ip6-localhost:7890",
		"http://ip6-loopback:7890",
	}
	for _, raw := range blocked {
		if err := validateProxyURL(raw); err == nil {
			t.Errorf("系统默认代理校验漏放危险回环地址或特权端口: %s", raw)
		}
	}

	allowed := []string{
		"http://127.0.0.1:1024",
		"http://127.0.0.1:7890",
		"http://[::1]:1024",
		"http://[::1]:7890",
		"http://localhost:1024",
		"http://localhost:7890",
		"socks5://192.168.1.10:1080",
		"socks5h://proxy.example.com:1080",
	}
	for _, raw := range allowed {
		if err := validateProxyURL(raw); err != nil {
			t.Errorf("合法出口代理 %s 被误拦: %v", raw, err)
		}
	}

	// 验证普通域名解析预检拦截指向本机回环与云元数据的域名，同时放行正常公网解析结果。
	origLookup := lookupDefaultProxyHostIPs
	t.Cleanup(func() { lookupDefaultProxyHostIPs = origLookup })
	lookupDefaultProxyHostIPs = func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "loopback-alias.corp.local":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		case "meta-alias.corp.local":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		case "public-proxy.corp.local":
			return []netip.Addr{netip.MustParseAddr("203.0.113.88")}, nil
		default:
			return nil, nil
		}
	}
	if err := validateProxyURL("http://loopback-alias.corp.local:7890"); !errors.Is(err, ErrInvalidLedgerInput) {
		t.Fatalf("解析至本机回环的域名代理应被拦截，实际=%v", err)
	}
	if err := validateProxyURL("http://meta-alias.corp.local:7890"); !errors.Is(err, ErrInvalidLedgerInput) {
		t.Fatalf("解析至云元数据的域名代理应被拦截，实际=%v", err)
	}
	if err := validateProxyURL("http://public-proxy.corp.local:7890"); err != nil {
		t.Fatalf("解析至正常公网地址的域名代理不应被误拦: %v", err)
	}

	// 端到端通过 UpdateSettings 核验拒绝特权回环端口且不写入默认代理。
	env := newLedgerTestEnv(t)
	badProxy := "http://127.0.0.1:22"
	if _, err := env.svc.UpdateSettings(t.Context(), UpdateSettingsRequest{DefaultProxyURL: &badProxy}, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
		t.Fatalf("保存特权端口回环默认代理应返回参数错误，实际=%v", err)
	}
	gotSet, err := env.svc.GetSettings(t.Context())
	if err != nil || gotSet.HasDefaultProxy {
		t.Fatalf("拒绝非法代理后不应落库默认代理: settings=%+v err=%v", gotSet, err)
	}
}
