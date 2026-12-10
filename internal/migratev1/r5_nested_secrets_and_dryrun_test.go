// 本文件验证一代迁移器对 system_settings 嵌套密文重加密、二代内置模型配方防倒退保护及零目标库干跑演练。
package migratev1

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestR5MigrateV1NestedSystemSettingsSecretsBuiltinGuardAndNilDstDryRun(t *testing.T) {
	ctx := context.Background()
	v1Dir := t.TempDir()
	v1Secret := "FAKE-V1-NESTED-KEY-TEST-ONLY-2026"
	v1Vault := core.NewVaultWithSecret(filepath.Join(v1Dir, "vault"), v1Secret)

	if err := os.MkdirAll(filepath.Join(v1Dir, "vault"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v1Dir, "vault", "master.key"), []byte(v1Secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	v1DBPath := filepath.Join(v1Dir, "nexus.db")
	v1Store, err := db.Open(ctx, v1DBPath, "")
	if err != nil {
		t.Fatalf("创建一代测试库失败: %v", err)
	}
	v1Closed := false
	defer func() {
		if !v1Closed {
			_ = v1Store.Close()
		}
	}()

	now := core.UTCNowISO()
	proxyPlain := "socks5://fake-user:fake-pass@127.0.0.1:10808"
	webhookURLPlain := "https://hooks.example.test/services/FAKE-WEBHOOK-TOKEN"
	webhookSecretPlain := "FAKE-WEBHOOK-HMAC-SECRET-TEST-ONLY"

	proxyEnc, err := v1Vault.EncryptFernet(proxyPlain)
	if err != nil {
		t.Fatal(err)
	}
	whURLEnc, err := v1Vault.EncryptFernet(webhookURLPlain)
	if err != nil {
		t.Fatal(err)
	}
	whSecretEnc, err := v1Vault.EncryptFernet(webhookSecretPlain)
	if err != nil {
		t.Fatal(err)
	}

	// 写入一代 system_settings 嵌套密文（含默认代理与告警通道 URL/密钥）
	proxyEncJSON, _ := json.Marshal(proxyEnc)
	if _, err := v1Store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)`,
		"default_proxy_encrypted", string(proxyEncJSON), now,
	); err != nil {
		t.Fatal(err)
	}
	webhooksPayload, _ := json.Marshal([]map[string]any{
		{
			"id":               "wh-v1-1",
			"name":             "一代告警群",
			"channel":          "feishu",
			"url_encrypted":    whURLEnc,
			"secret_encrypted": whSecretEnc,
			"enabled":          true,
		},
	})
	if _, err := v1Store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)`,
		"webhooks", string(webhooksPayload), now,
	); err != nil {
		t.Fatal(err)
	}

	// 写入一代旧版内置模型配方（builtin=1）与用户自定义配方（builtin=0）
	if _, err := v1Store.SQL.ExecContext(ctx,
		`INSERT INTO recipes (id, name, category, description, builtin, model_repo, created_at, updated_at)
		 VALUES ('vllm-qwen-builtin', '一代旧版内置模型', 'llm', '一代旧描述', 1, 'old-v1-model', ?, ?),
		        ('user-custom-1', '老大自定义配方', 'custom', '用户自建', 0, 'custom-org/my-model', ?, ?)`,
		now, now, now, now,
	); err != nil {
		t.Fatal(err)
	}
	_ = v1Store.Close()
	v1Closed = true

	// 1. 验证 DryRun 在 dstStore=nil, dstVault=nil 下可零触盘完成演练
	dryReport, err := Run(ctx, nil, nil, Options{
		SourceDataDir: v1Dir,
		DryRun:        true,
	})
	if err != nil || !dryReport.IntegrityOK {
		t.Fatalf("零目标库 DryRun 演练失败: report=%+v err=%v", dryReport, err)
	}

	// 2. 准备二代库：预先放入二代新版内置模型（同 id = 'vllm-qwen-builtin'），验证迁移绝不覆写二代内置配方
	v2Dir := t.TempDir()
	v2Store, err := db.Open(ctx, filepath.Join(v2Dir, "nexus_v2.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer v2Store.Close()
	v2Vault := core.NewVaultWithSecret(filepath.Join(v2Dir, "vault"), "FAKE-V2-BRAND-NEW-SECRET-TEST-ONLY")

	if _, err := v2Store.SQL.ExecContext(ctx,
		`INSERT INTO recipes (id, name, category, description, builtin, model_repo, created_at, updated_at)
		 VALUES ('vllm-qwen-builtin', '二代 55 款新版内置模型', 'llm', '二代新版描述', 1, 'new-v2-model', ?, ?)`,
		now, now,
	); err != nil {
		t.Fatal(err)
	}

	rep, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir})
	if err != nil || !rep.IntegrityOK {
		t.Fatalf("正式迁移失败: report=%+v err=%v", rep, err)
	}

	// 校验 1：default_proxy_encrypted 必须能用二代新主密钥解密还原明文，且已非一代原密文
	var gotProxyEncJSON string
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'default_proxy_encrypted'`).Scan(&gotProxyEncJSON); err != nil {
		t.Fatalf("读取二代 default_proxy_encrypted 失败: %v", err)
	}
	var gotProxyEnc string
	if err := json.Unmarshal([]byte(gotProxyEncJSON), &gotProxyEnc); err != nil {
		t.Fatalf("解析二代 default_proxy_encrypted JSON 失败: %v", err)
	}
	if gotProxyEnc == proxyEnc {
		t.Fatal("default_proxy_encrypted 仍是一代原密文，未用二代主密钥重加密")
	}
	gotProxyPlain, err := v2Vault.Decrypt(gotProxyEnc)
	if err != nil || gotProxyPlain != proxyPlain {
		t.Fatalf("二代主密钥无法还原 default_proxy_encrypted: plain=%q err=%v", gotProxyPlain, err)
	}

	// 校验 2：webhooks JSON 内嵌的 url_encrypted 与 secret_encrypted 必须均被二代新主密钥重加密且可还原明文
	var gotWebhooksJSON string
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'webhooks'`).Scan(&gotWebhooksJSON); err != nil {
		t.Fatalf("读取二代 webhooks 失败: %v", err)
	}
	var gotWebhooks []map[string]any
	if err := json.Unmarshal([]byte(gotWebhooksJSON), &gotWebhooks); err != nil || len(gotWebhooks) != 1 {
		t.Fatalf("解析二代 webhooks 失败: raw=%s err=%v", gotWebhooksJSON, err)
	}
	gotWhURLPlain, err := v2Vault.Decrypt(gotWebhooks[0]["url_encrypted"].(string))
	if err != nil || gotWhURLPlain != webhookURLPlain {
		t.Fatalf("二代主密钥无法还原 webhooks[0].url_encrypted: plain=%q err=%v", gotWhURLPlain, err)
	}
	gotWhSecPlain, err := v2Vault.Decrypt(gotWebhooks[0]["secret_encrypted"].(string))
	if err != nil || gotWhSecPlain != webhookSecretPlain {
		t.Fatalf("二代主密钥无法还原 webhooks[0].secret_encrypted: plain=%q err=%v", gotWhSecPlain, err)
	}

	// 校验 3：二代内置模型配方未被一代旧数据覆写，用户自定义配方成功迁入
	var builtinName string
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT name FROM recipes WHERE id = 'vllm-qwen-builtin'`).Scan(&builtinName); err != nil {
		t.Fatalf("查询二代内置配方失败: %v", err)
	}
	if builtinName != "二代 55 款新版内置模型" {
		t.Fatalf("一代旧内置配方覆写了二代内置模型: got=%q", builtinName)
	}
	var customName string
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT name FROM recipes WHERE id = 'user-custom-1'`).Scan(&customName); err != nil {
		t.Fatalf("一代用户自定义配方未迁移: %v", err)
	}
	if customName != "老大自定义配方" {
		t.Fatalf("自定义配方名称异常: got=%q", customName)
	}
}
