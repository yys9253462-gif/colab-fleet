// 本文件为 S62 账本与系统治理领域全量核验与修复回归测试（先红后绿）。
package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS62BackupSanitizeInlineAndKeysAndExtractedParamsValue 验证 PL-P1-01 与 AC2-P2-01：
// 1）行内赋值覆盖 access_key / private_key / cookie / api-key / auth_key / signing_key / master_key；
// 2）结构化键名规范化连字符变体（api-key、private-key、access-key）与非词元复数词段（service_tokens 等）；
// 3）extracted_params 的敏感键条目脱敏 value / sample / example 字段，且 RestoreBackup 拦截原始直存 value 与超长 model_repo。
func TestS62BackupSanitizeInlineAndKeysAndExtractedParamsValue(t *testing.T) {
	t.Run("行内赋值补齐access_key与private_key与cookie与连字符变体", func(t *testing.T) {
		raw := strings.Join([]string{
			`export AWS_ACCESS_KEY=FAKE-AWS-AK-0001`,
			`export SSH_PRIVATE_KEY="FAKE-PRIV-KEY-0002"`,
			`export COOKIE="sid=FAKE-COOKIE-0003; csrf=FAKE-CSRF-0004"`,
			`curl --api-key=FAKE-DASH-APIKEY-0005 https://example.invalid/run`,
			`export SIGNING_KEY=FAKE-SIGN-0006 MASTER_KEY=FAKE-MASTER-0007 AUTH_KEY=FAKE-AUTH-0008`,
		}, "\n")
		got, changed := sanitizeBackupString(raw)
		if !changed {
			t.Fatalf("应触发脱敏：got=%q", got)
		}
		for _, sec := range []string{
			"FAKE-AWS-AK-0001", "FAKE-PRIV-KEY-0002", "FAKE-COOKIE-0003", "FAKE-CSRF-0004",
			"FAKE-DASH-APIKEY-0005", "FAKE-SIGN-0006", "FAKE-MASTER-0007", "FAKE-AUTH-0008",
		} {
			if strings.Contains(got, sec) {
				t.Fatalf("行内赋值漏脱敏 %q\n输出:\n%s", sec, got)
			}
		}
	})

	t.Run("结构化敏感键覆盖连字符变体与非词元复数tokens", func(t *testing.T) {
		mustSensitive := []string{
			"api-key", "private-key", "access-key", "auth_key", "auth-key",
			"signing_key", "master_key", "service_tokens", "deploy_tokens",
			"registry_tokens", "gateway_tokens", "session_cookie",
		}
		for _, k := range mustSensitive {
			if !isSensitiveBackupKey(k) {
				t.Errorf("敏感键 %q 未被 isSensitiveBackupKey 识别", k)
			}
		}
		mustBenign := []string{
			"max_tokens", "max_new_tokens", "max_num_batched_tokens",
			"max_completion_tokens", "prompt_tokens", "input_tokens",
			"output_tokens", "total_tokens", "tokens_per_second",
			"skip_special_tokens", "tokenizer", "eos_token_id",
		}
		for _, k := range mustBenign {
			if isSensitiveBackupKey(k) {
				t.Errorf("正常词元配置键 %q 被误判为敏感键", k)
			}
		}
	})

	t.Run("提取参数敏感键脱敏value字段且RestoreBackup禁止原始直存value与超长model_repo", func(t *testing.T) {
		params := []any{
			map[string]any{
				"key":     "db_password",
				"label":   "数据库口令",
				"type":    "string",
				"default": "FAKE-DEFAULT-PASS-0001",
				"value":   "FAKE-VALUE-PASS-0002",
				"sample":  "FAKE-SAMPLE-PASS-0003",
				"example": "FAKE-EXAMPLE-PASS-0004",
			},
		}
		clean, changed := sanitizeBackupExtractedParams(params)
		if !changed {
			t.Fatal("提取参数含敏感值应触发脱敏")
		}
		rawOut, _ := json.Marshal(clean)
		for _, sec := range []string{"FAKE-DEFAULT-PASS-0001", "FAKE-VALUE-PASS-0002", "FAKE-SAMPLE-PASS-0003", "FAKE-EXAMPLE-PASS-0004"} {
			if strings.Contains(string(rawOut), sec) {
				t.Fatalf("sanitizeBackupExtractedParams 漏脱敏 %q：out=%s", sec, string(rawOut))
			}
		}

		// RestoreBackup 必须拦截超长 model_repo（>200 字节）与携带原始 value 字段的 ExtractedParams。
		env := newLedgerTestEnv(t)
		ctx := context.Background()
		longRepo := RedactedBackupSnapshot{
			Redacted: true,
			CustomRecipes: []BackupCustomRecipeItem{{
				ID:              "rec-long-repo",
				Name:            "超长仓库名配方",
				EstimatedVRAMGB: 16,
				EstimatedDiskGB: 32,
				ModelRepo:       "org/" + strings.Repeat("a", 210),
			}},
		}
		if _, err := env.svc.RestoreBackup(ctx, longRepo, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
			t.Fatalf("超长 model_repo 未被 RestoreBackup 拦截，实际 err=%v", err)
		}

		rawValueSnap := RedactedBackupSnapshot{
			Redacted: true,
			CustomRecipes: []BackupCustomRecipeItem{{
				ID:              "rec-raw-val",
				Name:            "携带value字段配方",
				EstimatedVRAMGB: 16,
				EstimatedDiskGB: 32,
				ExtractedParams: []any{
					map[string]any{
						"key":   "db_password",
						"label": "口令",
						"type":  "string",
						"value": "FAKE-INJECTED-RAW-VALUE-0099",
					},
				},
			}},
		}
		if _, err := env.svc.RestoreBackup(ctx, rawValueSnap, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
			t.Fatalf("RestoreBackup 必须拦截携带非法非白名单字段 value 的 ExtractedParams，实际 err=%v", err)
		}

		// ExtractedParams 超过 128 项也必须被拦截。
		overParams := make([]any, 129)
		for i := range overParams {
			overParams[i] = map[string]any{"key": "p", "type": "string"}
		}
		overSnap := RedactedBackupSnapshot{
			Redacted: true,
			CustomRecipes: []BackupCustomRecipeItem{{
				ID:              "rec-over-params",
				Name:            "超多提取参数配方",
				EstimatedVRAMGB: 16,
				EstimatedDiskGB: 32,
				ExtractedParams: overParams,
			}},
		}
		if _, err := env.svc.RestoreBackup(ctx, overSnap, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
			t.Fatalf("RestoreBackup 必须拦截超过 128 项的 ExtractedParams，实际 err=%v", err)
		}
	})
}

// TestS62BackupLargeBodyAllowedAndHFTokenSettingsHardening 验证：
// 1）PL-P2-04：POST /api/system/backup 放行合法 >1 MiB（例如 5 条 240 KiB 自定义配方 ≈ 1.2 MiB）大快照恢复；
// 2）PL-P2-01 / R2-PL-P2-02 / R2-PL-EXT-OPT-02：拦截 hf_token 掩码回传覆写、MaskHFToken 按 rune 切片无 UTF-8 乱码、解密失败与 vault==nil 显式状态一致；
// 3）PL-P2-02：脱敏备份包含脱敏 hf_token_masked 标记且恢复警告提醒重新填写 HF 令牌。
func TestS62BackupLargeBodyAllowedAndHFTokenSettingsHardening(t *testing.T) {
	t.Run("合法超过1MiB的备份快照经HTTP路由恢复不被默认413拦截", func(t *testing.T) {
		env := newLedgerTestEnv(t)
		bigScript := strings.Repeat("echo ok\n", 28*1024) // 约 224 KiB，单条低于 256 KiB 上限
		recipes := make([]BackupCustomRecipeItem, 0, 5)
		for i := 0; i < 5; i++ {
			recipes = append(recipes, BackupCustomRecipeItem{
				ID:              "rec-big-" + string(rune('a'+i)),
				Name:            "大工作流配方",
				Category:        "custom",
				EstimatedVRAMGB: 16,
				EstimatedDiskGB: 32,
				Workflow: map[string]any{
					"port":           8000,
					"install_script": bigScript,
				},
			})
		}
		snap := RedactedBackupSnapshot{
			SchemaVersion: "v2",
			Redacted:      true,
			CustomRecipes: recipes,
		}
		rec := env.doJSON(t, http.MethodPost, "/api/system/backup", snap, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("合法约 1.1 MiB 备份快照经 POST /api/system/backup 应返回 200，实际 %d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("HF令牌掩码防覆写与UTF8按字符脱敏与备份提醒与解密失败显式标记", func(t *testing.T) {
		env := newLedgerTestEnv(t)
		ctx := context.Background()

		// 1. MaskHFToken 多字节中文不得产生非法 UTF-8。
		maskedCN := MaskHFToken("令牌测试一二三四五六")
		if !utf8.ValidString(maskedCN) || maskedCN != "令牌测****三四五六" {
			t.Fatalf("MaskHFToken 多字节切片异常：got=%q validUTF8=%v", maskedCN, utf8.ValidString(maskedCN))
		}

		// 2. 保存真实（假值占位）令牌后，回传掩码必须被拒绝且原令牌完好。
		realTok := "hf_FAKE_REAL_TOKEN_VALUE_9876"
		st, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{HFToken: &realTok}, "admin")
		if err != nil {
			t.Fatalf("保存 HF 令牌失败: %v", err)
		}
		for _, badMask := range []string{st.HFTokenMasked, "***", "****", "[已脱敏]"} {
			m := badMask
			if _, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{HFToken: &m}, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
				t.Fatalf("回传脱敏掩码 %q 未被拦截，实际 err=%v", badMask, err)
			}
		}

		// 3. 导出快照必须含脱敏 hf_token_masked 且恢复警告含 HuggingFace 重新填写提示，全文不含明文与密文。
		var rawDB string
		if err := env.store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key='hf_token_encrypted'`).Scan(&rawDB); err != nil {
			t.Fatal(err)
		}
		snap, err := env.svc.ExportBackup(ctx, "admin")
		if err != nil {
			t.Fatal(err)
		}
		rawSnap, _ := json.Marshal(snap)
		if strings.Contains(string(rawSnap), realTok) || strings.Contains(string(rawSnap), rawDB) {
			t.Fatalf("导出快照意外泄露 HF 令牌明文或密文")
		}
		var snapMap map[string]any
		_ = json.Unmarshal(rawSnap, &snapMap)
		settingsMap, _ := snapMap["settings"].(map[string]any)
		if masked, _ := settingsMap["hf_token_masked"].(string); masked != "hf_****9876" {
			t.Fatalf("备份设置分节缺失脱敏 hf_token_masked 标记: settings=%+v", settingsMap)
		}
		if hasHF, _ := settingsMap["has_hf_token"].(bool); !hasHF {
			t.Fatalf("备份设置分节缺失 has_hf_token=true 标记: settings=%+v", settingsMap)
		}
		restoreRes, err := env.svc.RestoreBackup(ctx, snap, "admin")
		if err != nil {
			t.Fatal(err)
		}
		hasHFWarn := false
		for _, w := range restoreRes.Warnings {
			if strings.Contains(w, "HuggingFace") {
				hasHFWarn = true
				break
			}
		}
		if !hasHFWarn {
			t.Fatalf("恢复含 HF 令牌原站快照时缺失重新填写提醒: warnings=%v", restoreRes.Warnings)
		}

		// 4. 换一把新主密钥导致解密失败时，GetSettings 必须统一给出解密失败标记，Preflight 必须报出告警项。
		otherVault := core.NewVaultWithSecret(t.TempDir(), "FAKE-OTHER-MASTER-KEY-TEST-ONLY")
		badSvc := NewService(env.store, otherVault, env.svc.settings)
		proxy := "http://proxyu:FAKE-PASS@proxy.example.com:8080"
		if _, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{DefaultProxyURL: &proxy}, "admin"); err != nil {
			t.Fatal(err)
		}
		stBad, err := badSvc.GetSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rawBad, _ := json.Marshal(stBad)
		var stBadMap map[string]any
		_ = json.Unmarshal(rawBad, &stBadMap)
		hfFail, _ := stBadMap["hf_token_decrypt_failed"].(bool)
		pxFail, _ := stBadMap["default_proxy_decrypt_failed"].(bool)
		if !hfFail || !pxFail || stBad.HFTokenMasked != "***" || stBad.DefaultProxyMasked != "***" {
			t.Fatalf("主密钥漂移解密失败状态未显式暴露或两键不一致: map=%+v struct=%+v", stBadMap, stBad)
		}
		pf, err := badSvc.GetPreflightWithFresh(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		foundCryptoWarn := false
		for _, ck := range pf.Checks {
			if ck.Key == "crypto_settings" && ck.Status == "warn" {
				foundCryptoWarn = true
				break
			}
		}
		if !foundCryptoWarn {
			t.Fatalf("主密钥无法解密核心密文时，系统体检未给出 crypto_settings 警告项: %+v", pf.Checks)
		}
	})
}

// TestS62PreflightDateFloorDoesNotMissSpaceTimestampAndProxyCtxCancel 验证：
// 1）R3-P2-1：Preflight 近 7 天失败登录在追加日期下界预过滤后，仍精准计入同日空格分隔规范行与 T 分隔规范行，不漏计不误计；
// 2）PL-P2-07：validateProxyURLContext 响应外层请求上下文取消，不阻塞 400ms。
func TestS62PreflightDateFloorDoesNotMissSpaceTimestampAndProxyCtxCancel(t *testing.T) {
	env := newLedgerTestEnv(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return now })
	ctx := context.Background()

	// 插入 7 天前整点同日的空格分隔规范行、近 1 小时 T 分隔行、8 天前过期行。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, created_at)
		VALUES
			('lf-space', 'admin', 'auth.login_failed', 'src1', 'failed', '测试', '2026-12-12 12:00:00'),
			('lf-iso',   'admin', 'auth.login_failed', 'src2', 'failed', '测试', '2026-12-19T11:00:00Z'),
			('lf-old',   'admin', 'auth.login_failed', 'src3', 'failed', '测试', '2026-12-11T10:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	pf, err := env.svc.GetPreflightWithFresh(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if pf.RecentFailedLogins != 2 {
		t.Fatalf("近 7 天失败登录统计异常（含空格分隔同日边界行）：期望 2 实际 %d", pf.RecentFailedLogins)
	}

	// 验证 PL-P2-07：请求 ctx 取消后 UpdateSettings 默认代理预检必须收到取消的 ctx。
	origLookup := lookupDefaultProxyHostIPs
	t.Cleanup(func() { lookupDefaultProxyHostIPs = origLookup })
	gotCanceled := false
	lookupDefaultProxyHostIPs = func(lCtx context.Context, _ string) ([]netip.Addr, error) {
		if lCtx.Err() != nil {
			gotCanceled = true
			return nil, lCtx.Err()
		}
		return nil, nil
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	raw := "http://proxy.corp.internal:8080"
	_, _ = env.svc.UpdateSettings(cancelCtx, UpdateSettingsRequest{DefaultProxyURL: &raw}, "admin")
	if !gotCanceled {
		t.Fatal("UpdateSettings 校验默认代理域名时未将请求 ctx 透传至 lookupDefaultProxyHostIPs")
	}
}
