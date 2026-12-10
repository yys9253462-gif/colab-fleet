package migratev1

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestMigrateV1LosslessReencryptionAndRollbackOnBadKey(t *testing.T) {
	ctx := context.Background()
	v1Dir := t.TempDir()
	v1MasterSecret := "FAKE-V1-MASTER-SECRET-TEST-ONLY-2026"
	v1Vault := core.NewVaultWithSecret(filepath.Join(v1Dir, "vault"), v1MasterSecret)

	// 1. 构造一代真实结构库（包含全部 22 张表与 Fernet 密文 + 独立保险箱 + 隔离钥匙串）
	if err := os.MkdirAll(filepath.Join(v1Dir, "vault"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v1Dir, "vault", "master.key"), []byte(v1MasterSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	v1DBPath := filepath.Join(v1Dir, "nexus.db")
	v1Store, err := db.Open(ctx, v1DBPath, "")
	if err != nil {
		t.Fatalf("构造一代测试库失败: %v", err)
	}

	pwdHash, pwdSalt, err := core.HashPassword("V1-Admin-Pass-Fake!", "")
	if err != nil {
		t.Fatal(err)
	}
	now := core.UTCNowISO()
	_, err = v1Store.SQL.ExecContext(ctx, `INSERT INTO admin_auth (id, password_hash, password_salt, using_default_password, updated_at) VALUES (1, ?, ?, 0, ?)`, pwdHash, pwdSalt, now)
	if err != nil {
		t.Fatal(err)
	}

	acc1CredCipher, err := v1Vault.EncryptFernet(`{"refresh_token":"FAKE-DB-TOKEN-1","email":"a1@example.com"}`)
	if err != nil {
		t.Fatal(err)
	}
	acc1ProxyCipher, err := v1Vault.EncryptFernet(`socks5://fakeuser:fakepass@127.0.0.1:10808`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = v1Store.SQL.ExecContext(ctx,
		`INSERT INTO accounts (id, alias, email, tier, role, status, proxy_encrypted, credentials_encrypted, cu_balance, burn_rate_per_hour, created_at, updated_at)
		 VALUES ('acc-1', 'A1', 'a1@example.com', 'pro_plus', 'compute', 'active', ?, ?, 1234.56, 12.35, ?, ?),
		        ('acc-2', 'A2', 'a2@example.com', 'pro', 'compute', 'active', '', '', 88.88, 0.0, ?, ?)`,
		acc1ProxyCipher, acc1CredCipher, now, now, now, now,
	)
	if err != nil {
		t.Fatal(err)
	}

	subURLCipher, _ := v1Vault.EncryptFernet(`https://sub.example.com/fake-sub?token=TEST-ONLY`)
	_, err = v1Store.SQL.ExecContext(ctx,
		`INSERT INTO proxy_subscriptions (id, name, source_type, url_encrypted, node_count, region_count, enabled, created_at, updated_at)
		 VALUES ('sub-1', '测试订阅', 'url', ?, 1, 1, 1, ?, ?)`,
		subURLCipher, now, now,
	)
	if err != nil {
		t.Fatal(err)
	}

	// 写入一代外部 keyring.enc（给 acc-1 补充刷新令牌）与原生 keyring_pass.cfg（给 acc-2 恢复 OAuth）
	p1Dir := filepath.Join(v1Dir, "cli_profiles", "acc-1")
	_ = os.MkdirAll(p1Dir, 0o700)
	krEnc, _ := v1Vault.EncryptFernet(`{"google-colab-cli\u001foauth_token":"{\"access_token\":\"FAKE-KEYRING-1\"}"}`)
	_ = os.WriteFile(filepath.Join(p1Dir, "keyring.enc"), []byte(krEnc+"\n"), 0o600)

	p2Dir := filepath.Join(v1Dir, "cli_profiles", "acc-2", ".local", "share", "python_keyring")
	_ = os.MkdirAll(p2Dir, 0o700)
	b64Tok := base64.StdEncoding.EncodeToString([]byte(`{"refresh_token":"FAKE-NATIVE-KEYRING-2","client_id":"fake-cid","client_secret":"fake-csec"}`))
	// 故意采用真实生产环境中的大写 _2D、下划线 _5f 转义与 configparser 多行缩进折行格式验证无损还原
	folded := b64Tok[:16] + "\n\t" + b64Tok[16:36] + "\n    " + b64Tok[36:]
	_ = os.WriteFile(filepath.Join(p2Dir, "keyring_pass.cfg"), []byte("[google_2Dcolab_2Dcli]\noauth_5ftoken = "+folded+"\n"), 0o600)
	_ = v1Store.Close()

	// 2. 创建二代目标库与独立新主密钥
	v2Dir := t.TempDir()
	v2Store, err := db.Open(ctx, filepath.Join(v2Dir, "nexus_v2.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer v2Store.Close()
	v2Vault := core.NewVaultWithSecret(filepath.Join(v2Dir, "vault"), "FAKE-V2-NEW-MASTER-KEY-TEST-ONLY")

	// 3. 反向破坏验证：传入错误一代主密钥必须拒绝迁移且二代目标库保持零污染回滚
	if _, badErr := Run(ctx, v2Store, v2Vault, Options{
		SourceDataDir: v1Dir,
		V1MasterKey:   "FAKE-WRONG-V1-KEY-TEST-ONLY",
	}); badErr == nil {
		t.Fatal("错误一代主密钥竟然迁移成功，安全与完整性检验失效")
	}
	var leakedAccounts int
	_ = v2Store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM accounts`).Scan(&leakedAccounts)
	if leakedAccounts != 0 {
		t.Fatalf("迁移失败后未原子回滚，残留账号行数=%d", leakedAccounts)
	}

	// 4. 先演练模式校验，确认不落库
	dryReport, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir, DryRun: true})
	if err != nil || !dryReport.IntegrityOK || dryReport.TablesMigrated != 22 {
		t.Fatalf("演练迁移异常: report=%+v err=%v", dryReport, err)
	}
	_ = v2Store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM accounts`).Scan(&leakedAccounts)
	if leakedAccounts != 0 {
		t.Fatalf("dry-run 模式错误写入了目标库: %d", leakedAccounts)
	}

	// 5. 正式无损迁移并验证转加密、密钥环恢复与老密码直登
	report, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir})
	if err != nil {
		t.Fatalf("正式一代无损迁移失败: %v", err)
	}
	if !report.IntegrityOK || report.TablesMigrated != 22 || report.KeyringTokensRecovered != 2 {
		t.Fatalf("迁移统计不符预期: %+v", report)
	}

	// 验证一代管理员密码直接在新版 auth.Service 登录成功
	authSvc := auth.NewService(v2Store, 24)
	tok, _, _, loginErr := authSvc.Login(ctx, "V1-Admin-Pass-Fake!", "127.0.0.1")
	if loginErr != nil || tok == "" {
		t.Fatalf("迁移后一代管理员密码登录失败: %v", loginErr)
	}

	// 验证 acc-1 与 acc-2 均转为二代 v2gcm 密文且可正确还原
	var c1, c2 string
	_ = v2Store.SQL.QueryRowContext(ctx, `SELECT credentials_encrypted FROM accounts WHERE id='acc-1'`).Scan(&c1)
	_ = v2Store.SQL.QueryRowContext(ctx, `SELECT credentials_encrypted FROM accounts WHERE id='acc-2'`).Scan(&c2)
	if !strings.HasPrefix(c1, "v2gcm:") || !strings.HasPrefix(c2, "v2gcm:") {
		t.Fatalf("密文未转加密为二代 v2gcm 格式: c1=%q c2=%q", c1, c2)
	}
	p1, err := v2Vault.Decrypt(c1)
	if err != nil || !strings.Contains(p1, "FAKE-DB-TOKEN-1") || !strings.Contains(p1, "FAKE-KEYRING-1") {
		t.Fatalf("acc-1 还原凭据缺失: %q err=%v", p1, err)
	}
	p2, err := v2Vault.Decrypt(c2)
	if err != nil || !strings.Contains(p2, "FAKE-NATIVE-KEYRING-2") {
		t.Fatalf("acc-2 原生钥匙串还原失败: %q err=%v", p2, err)
	}
}
