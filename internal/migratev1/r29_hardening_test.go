// 本文件针对 v2.2.29 一代迁移器加固项（C-05 与 CORE-P2-6）执行真实行为回归验证。
package migratev1

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func setupR29V1Base(t *testing.T) (v1Dir string, v1Vault *core.Vault, v1Store *db.Store, v2Store *db.Store, v2Vault *core.Vault) {
	t.Helper()
	ctx := context.Background()
	v1Dir = t.TempDir()
	v1Secret := "FAKE-R29-V1-MASTER-SECRET-TEST-ONLY"
	v1Vault = core.NewVaultWithSecret(filepath.Join(v1Dir, "vault"), v1Secret)
	if err := os.MkdirAll(filepath.Join(v1Dir, "vault"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v1Dir, "vault", "master.key"), []byte(v1Secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	v1Store, err = db.Open(ctx, filepath.Join(v1Dir, "nexus.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	v2Dir := t.TempDir()
	v2Store, err = db.Open(ctx, filepath.Join(v2Dir, "nexus_v2.db"), "")
	if err != nil {
		_ = v1Store.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v2Store.Close() })
	v2Vault = core.NewVaultWithSecret(filepath.Join(v2Dir, "vault"), "FAKE-R29-V2-MASTER-SECRET-TEST-ONLY")
	return v1Dir, v1Vault, v1Store, v2Store, v2Vault
}

func TestR29C05KeyringDoesNotOverwriteNewerDBTokens(t *testing.T) {
	ctx := context.Background()
	v1Dir, v1Vault, v1Store, v2Store, v2Vault := setupR29V1Base(t)
	now := core.UTCNowISO()

	dbCredCipher, err := v1Vault.EncryptFernet(`{"refresh_token":"FAKE-NEWER-DB-REFRESH","access_token":"FAKE-NEWER-DB-ACCESS"}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v1Store.SQL.ExecContext(ctx,
		`INSERT INTO accounts (id, alias, email, tier, role, status, credentials_encrypted, created_at, updated_at)
		 VALUES ('acc-fresh', 'Fresh', 'fresh@example.test', 'pro', 'compute', 'active', ?, ?, ?)`,
		dbCredCipher, now, now,
	); err != nil {
		t.Fatal(err)
	}
	_ = v1Store.Close()

	// 磁盘残留旧版 keyring_pass.cfg，包含旧 refresh_token 以及库内缺失的 client_id。
	krDir := filepath.Join(v1Dir, "cli_profiles", "acc-fresh", ".local", "share", "python_keyring")
	if err := os.MkdirAll(krDir, 0o700); err != nil {
		t.Fatal(err)
	}
	staleJSON := `{"refresh_token":"FAKE-STALE-DISK-REFRESH","access_token":"FAKE-STALE-DISK-ACCESS","client_id":"FAKE-MISSING-CID"}`
	b64 := base64.StdEncoding.EncodeToString([]byte(staleJSON))
	if err := os.WriteFile(filepath.Join(krDir, "keyring_pass.cfg"), []byte("[google-colab-cli]\noauth_token = "+b64+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rep, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir})
	if err != nil || !rep.IntegrityOK {
		t.Fatalf("迁移失败: rep=%+v err=%v", rep, err)
	}

	var gotCipher string
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT credentials_encrypted FROM accounts WHERE id='acc-fresh'`).Scan(&gotCipher); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := v2Vault.DecryptJSON(gotCipher, &got); err != nil {
		t.Fatalf("解密迁移后账号凭据失败: %v", err)
	}
	if got["refresh_token"] != "FAKE-NEWER-DB-REFRESH" {
		t.Fatalf("旧磁盘 keyring 覆写了库内较新 refresh_token: got=%v", got["refresh_token"])
	}
	if got["access_token"] != "FAKE-NEWER-DB-ACCESS" {
		t.Fatalf("旧磁盘 keyring 覆写了库内较新 access_token: got=%v", got["access_token"])
	}
	if got["client_id"] != "FAKE-MISSING-CID" {
		t.Fatalf("库内缺失的 client_id 应从 keyring 补缺，实际 got=%v", got["client_id"])
	}
}

func TestR29C05PreferCLIProfileDirAndBlockSanitizedCollision(t *testing.T) {
	ctx := context.Background()

	t.Run("优先使用 cli_profile_dir 读取隔离钥匙串", func(t *testing.T) {
		v1Dir, v1Vault, v1Store, v2Store, v2Vault := setupR29V1Base(t)
		now := core.UTCNowISO()
		if _, err := v1Store.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, cli_profile_dir, created_at, updated_at)
			 VALUES ('acc-custom', 'Custom', 'custom@example.test', 'pro', 'compute', 'active', 'custom-profile-99', ?, ?)`,
			now, now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store.Close()

		// 在 cli_profile_dir 写入真实令牌，在 sanitizeIdent(id) 目录写入干扰令牌。
		realDir := filepath.Join(v1Dir, "cli_profiles", "custom-profile-99")
		decoyDir := filepath.Join(v1Dir, "cli_profiles", "acc-custom")
		_ = os.MkdirAll(realDir, 0o700)
		_ = os.MkdirAll(decoyDir, 0o700)
		realEnc, _ := v1Vault.EncryptFernet(`{"google-colab-cli\u001foauth_token":"{\"refresh_token\":\"FAKE-FROM-CLI-PROFILE-DIR\"}"}`)
		decoyEnc, _ := v1Vault.EncryptFernet(`{"google-colab-cli\u001foauth_token":"{\"refresh_token\":\"FAKE-WRONG-DECOY-TOKEN\"}"}`)
		_ = os.WriteFile(filepath.Join(realDir, "keyring.enc"), []byte(realEnc+"\n"), 0o600)
		_ = os.WriteFile(filepath.Join(decoyDir, "keyring.enc"), []byte(decoyEnc+"\n"), 0o600)

		if _, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir}); err != nil {
			t.Fatalf("迁移失败: %v", err)
		}
		var gotCipher string
		if err := v2Store.SQL.QueryRowContext(ctx, `SELECT credentials_encrypted FROM accounts WHERE id='acc-custom'`).Scan(&gotCipher); err != nil {
			t.Fatal(err)
		}
		plain, err := v2Vault.Decrypt(gotCipher)
		if err != nil || !strings.Contains(plain, "FAKE-FROM-CLI-PROFILE-DIR") || strings.Contains(plain, "FAKE-WRONG-DECOY-TOKEN") {
			t.Fatalf("未优先读取 cli_profile_dir，实际还原=%q err=%v", plain, err)
		}
	})

	t.Run("清洗后同名的两个账号冲突必须拦截严防目录串号", func(t *testing.T) {
		v1Dir, v1Vault, v1Store, v2Store, v2Vault := setupR29V1Base(t)
		now := core.UTCNowISO()
		if _, err := v1Store.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, created_at, updated_at)
			 VALUES ('ab', 'AB', 'ab@example.test', 'pro', 'compute', 'active', ?, ?),
			        ('a.b', 'ADotB', 'adb@example.test', 'pro', 'compute', 'active', ?, ?)`,
			now, now, now, now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store.Close()

		sharedDir := filepath.Join(v1Dir, "cli_profiles", "ab")
		_ = os.MkdirAll(sharedDir, 0o700)
		sharedEnc, _ := v1Vault.EncryptFernet(`{"google-colab-cli\u001foauth_token":"{\"refresh_token\":\"FAKE-COLLIDING-TOKEN\"}"}`)
		_ = os.WriteFile(filepath.Join(sharedDir, "keyring.enc"), []byte(sharedEnc+"\n"), 0o600)

		if _, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir}); err == nil {
			t.Fatal("安全断言失败：ab 与 a.b 清洗后碰撞到同一外部目录 cli_profiles/ab，必须报错阻断串号")
		}
	})
}

func TestR29C05GatewayKeysEncryptedColumnReencrypted(t *testing.T) {
	ctx := context.Background()
	v1Dir, v1Vault, v1Store, v2Store, v2Vault := setupR29V1Base(t)
	now := core.UTCNowISO()

	rawAPIKey := "sk-nexus-FAKE-GATEWAY-KEY-TEST-ONLY"
	v1KeyEnc, err := v1Vault.EncryptFernet(rawAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v1Store.SQL.ExecContext(ctx,
		`INSERT INTO gateway_keys (id, name, key_hash, key_prefix, key_encrypted, scopes_json, rate_limit_rpm, enabled, created_at)
		 VALUES ('gk-1', '测试密钥', ?, 'sk-nexus-FAKE...ONLY', ?, '["chat"]', 60, 1, ?)`,
		core.HashToken(rawAPIKey), v1KeyEnc, now,
	); err != nil {
		t.Fatal(err)
	}
	_ = v1Store.Close()

	rep, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir})
	if err != nil || !rep.IntegrityOK {
		t.Fatalf("迁移 gateway_keys 失败: rep=%+v err=%v", rep, err)
	}
	var gotEnc string
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT key_encrypted FROM gateway_keys WHERE id='gk-1'`).Scan(&gotEnc); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(gotEnc, "v2gcm:") {
		t.Fatalf("gateway_keys.key_encrypted 未转为二代 v2gcm 密文: %q", gotEnc)
	}
	plain, err := v2Vault.Decrypt(gotEnc)
	if err != nil || plain != rawAPIKey {
		t.Fatalf("二代主密钥无法解密迁移后的 gateway_keys.key_encrypted: plain=%q err=%v", plain, err)
	}
}

func TestR29C05MalformedNestedSystemSettingsSecretsMustFail(t *testing.T) {
	ctx := context.Background()

	t.Run("default_proxy_encrypted 非 JSON 裸密文严禁静默透传", func(t *testing.T) {
		v1Dir, v1Vault, v1Store, v2Store, v2Vault := setupR29V1Base(t)
		now := core.UTCNowISO()
		bareFernet, err := v1Vault.EncryptFernet("socks5://user:pass@127.0.0.1:10808")
		if err != nil {
			t.Fatal(err)
		}
		// 故意写入未加 JSON 引号的裸 Fernet 密文。
		if _, err := v1Store.SQL.ExecContext(ctx,
			`INSERT INTO system_settings (key, value_json, updated_at) VALUES ('default_proxy_encrypted', ?, ?)`,
			bareFernet, now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store.Close()

		if rep, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir}); err == nil {
			t.Fatalf("安全断言失败：损坏/非 JSON 的 default_proxy_encrypted 严禁静默透传并报 IntegrityOK=%v", rep.IntegrityOK)
		}
	})

	t.Run("webhooks 对象封装或损坏 JSON 严禁静默透传", func(t *testing.T) {
		v1Dir, v1Vault, v1Store, v2Store, v2Vault := setupR29V1Base(t)
		now := core.UTCNowISO()
		whEnc, err := v1Vault.EncryptFernet("https://hooks.example.test/FAKE-WEBHOOK")
		if err != nil {
			t.Fatal(err)
		}
		wrapped, _ := json.Marshal(map[string]any{"items": []map[string]any{{"url_encrypted": whEnc}}})
		if _, err := v1Store.SQL.ExecContext(ctx,
			`INSERT INTO system_settings (key, value_json, updated_at) VALUES ('webhooks', ?, ?)`,
			string(wrapped), now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store.Close()

		if rep, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir}); err == nil {
			t.Fatalf("安全断言失败：异常结构的 webhooks 严禁静默透传并报 IntegrityOK=%v", rep.IntegrityOK)
		}
	})
}

func TestR29CoreP26EmptyColumnIntersectionMarksIntegrityFalseAndDryRunSkipsEncrypt(t *testing.T) {
	ctx := context.Background()

	t.Run("源表与目标表无公共列必须显式告警且 IntegrityOK 为 false", func(t *testing.T) {
		v1Dir := t.TempDir()
		srcDBPath := filepath.Join(v1Dir, "nexus.db")
		srcDB, err := sql.Open("sqlite", srcDBPath)
		if err != nil {
			t.Fatal(err)
		}
		// 构造与二代 workbench_snippets 完全无交集列的源表。
		if _, err := srcDB.ExecContext(ctx, `CREATE TABLE workbench_snippets (legacy_only_col TEXT PRIMARY KEY); INSERT INTO workbench_snippets VALUES ('row-1')`); err != nil {
			t.Fatal(err)
		}
		_ = srcDB.Close()

		v2Dir := t.TempDir()
		v2Store, err := db.Open(ctx, filepath.Join(v2Dir, "nexus_v2.db"), "")
		if err != nil {
			t.Fatal(err)
		}
		defer v2Store.Close()
		v2Vault := core.NewVaultWithSecret(filepath.Join(v2Dir, "vault"), "FAKE-V2-EMPTY-INTERSECT-KEY")

		rep, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir, DryRun: true})
		if err != nil {
			t.Fatalf("演练不应崩溃，应返回完整性告警报告: %v", err)
		}
		if rep.IntegrityOK {
			t.Fatalf("存在空交集源表时 IntegrityOK 必须为 false，实际 true: %+v", rep)
		}
		if len(rep.Warnings) == 0 {
			t.Fatalf("空交集源表必须在 report.Warnings 中输出显式告警: %+v", rep)
		}
		foundSnippet := false
		for _, tr := range rep.Tables {
			if tr.Table == "workbench_snippets" && tr.SourcePresent && tr.SourceRows == 1 && tr.Warning != "" {
				foundSnippet = true
			}
		}
		if !foundSnippet {
			t.Fatalf("空交集源表未带告警记录在 report.Tables 中: %+v", rep.Tables)
		}
	})

	t.Run("干跑模式即使传入非空 dstVault 也不应调用加密", func(t *testing.T) {
		v1Dir, v1Vault, v1Store, v2Store, _ := setupR29V1Base(t)
		now := core.UTCNowISO()
		if _, err := v1Store.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, created_at, updated_at)
			 VALUES ('acc-dry', 'Dry', 'dry@example.test', 'pro', 'compute', 'active', ?, ?)`,
			now, now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store.Close()

		krDir := filepath.Join(v1Dir, "cli_profiles", "acc-dry")
		_ = os.MkdirAll(krDir, 0o700)
		krEnc, _ := v1Vault.EncryptFernet(`{"google-colab-cli\u001foauth_token":"{\"access_token\":\"FAKE-DRY-TOK\"}"}`)
		_ = os.WriteFile(filepath.Join(krDir, "keyring.enc"), []byte(krEnc+"\n"), 0o600)

		// 传入空主密钥 dstVault（在 CORE-P2-3 修复后任何 Encrypt 必报错），以此证明 DryRun 真正短路了加密调用。
		emptyDstVault := core.NewVaultWithSecret(t.TempDir(), "")
		rep, err := Run(ctx, v2Store, emptyDstVault, Options{SourceDataDir: v1Dir, DryRun: true})
		if err != nil || !rep.IntegrityOK || rep.KeyringTokensRecovered != 1 {
			t.Fatalf("DryRun 不应调用 dstVault 加密: rep=%+v err=%v", rep, err)
		}
	})
}
