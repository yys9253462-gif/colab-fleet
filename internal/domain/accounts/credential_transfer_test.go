package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func transferEnv(t *testing.T, master string, opts ...ServiceOption) (*Service, *db.Store, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := db.Open(context.Background(), filepath.Join(dir, "t.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	vault := core.NewVaultWithSecret(filepath.Join(dir, "vault"), master)
	b := bus.NewMemoryBus()
	t.Cleanup(func() { _ = b.Close() })
	return NewService(store, vault, b, core.Settings{Mode: core.ModeLive, DataDir: dir, BillingReconcileIntervalSec: 900}, opts...), store, dir
}

// 造一个官方 CLI 账号：CLI 环境目录 + 已登记的环境记录。
func seedCLIAccount(t *testing.T, svc *Service, store *db.Store, dataDir, email string) string {
	t.Helper()
	ctx := context.Background()
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "命令行号", Email: email, Tier: "free"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	root, err := cliProfilesRoot(dataDir, true)
	if err != nil {
		t.Fatal(err)
	}
	id := "cli-0123456789abcdef0123456789abcdef"
	files := map[string]string{
		".local/share/python_keyring/keyring_pass.cfg": "[google_2Dcolab_2Dcli]\noauth_5ftoken = FAKE-TOKEN-TEST-ONLY\n",
		".config/colab-cli/settings.json":              `{"use_public_api": false}`,
		".config/colab-cli/colab.log":                  "很大的日志",
		".config/colab-cli/history/s1.jsonl":           "历史",
		"sessions.json":                                `{"nexus-running":{"endpoint":"gpu-x"}}`,
		"sessions.json.lock":                           "",
	}
	for rel, body := range files {
		p := filepath.Join(root, id, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(root, id), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO cli_account_environments (id, alias, expires_at, result_status, account_id) VALUES (?, ?, '2026-12-12T00:00:00Z', 'registered', ?)`, id, id, acc.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`UPDATE accounts SET cli_profile_dir = ? WHERE id = ?`, id, acc.ID); err != nil {
		t.Fatal(err)
	}
	return acc.ID
}

func TestCredentialTransferRoundTrip(t *testing.T) {
	t.Setenv("COLAB_NEXUS_GOOGLE_CLIENT_ID", "")
	t.Setenv("COLAB_NEXUS_GOOGLE_CLIENT_SECRET", "")
	ctx := context.Background()
	src, srcStore, srcDir := transferEnv(t, "FAKE-SOURCE-MASTER-KEY-TEST-ONLY-123456",
		WithOAuthConfigOverride(colab.OAuthConfig{ClientType: "web", ClientID: "fake-client.apps.example", ClientSecret: "FAKE-SECRET-TEST-ONLY"}))
	proxy := "http://user:pass@proxy.example.test:8080"
	web, err := src.CreateAccount(ctx, AccountCreateInput{Alias: "网页号", Email: "web@example.invalid", Tier: "pro", CUBalance: 100, ProxyURL: &proxy,
		CredentialsJSON: map[string]any{"access_token": "FAKE-AT-TEST-ONLY", "refresh_token": "FAKE-RT-TEST-ONLY"}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	_ = seedCLIAccount(t, src, srcStore, srcDir, "cli@example.invalid")
	if _, err := src.ExportCredentials(ctx, "short", "test"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("过短的迁移口令应拒绝: %v", err)
	}
	// 默认不设口令：导出明文文件，可直接导入。
	plain, err := src.ExportCredentials(ctx, "", "test")
	if err != nil || plain.Encrypted || !strings.Contains(plain.Bundle, "FAKE-RT-TEST-ONLY") {
		t.Fatalf("不设口令应导出明文文件: encrypted=%v err=%v", plain.Encrypted, err)
	}
	plainDst, plainStore, _ := transferEnv(t, "FAKE-PLAIN-TARGET-MASTER-KEY-TEST-ONLY")
	plainRes, err := plainDst.ImportCredentials(ctx, CredentialImportInput{Bundle: plain.Bundle}, "test")
	if err != nil || plainRes.Created != 2 {
		t.Fatalf("明文文件导入失败: %+v %v", plainRes, err)
	}
	var plainCreds string
	_ = plainStore.SQL.QueryRow(`SELECT credentials_encrypted FROM accounts WHERE email = 'web@example.invalid'`).Scan(&plainCreds)
	if strings.Contains(plainCreds, "FAKE-RT-TEST-ONLY") {
		t.Fatal("导入后数据库里的令牌必须用本机主密钥加密")
	}
	const pass = "correct horse battery staple"
	exp, err := src.ExportCredentials(ctx, pass, "test")
	if err != nil {
		t.Fatal(err)
	}
	if exp.Accounts != 2 || exp.CLIAccounts != 1 || !exp.IncludesOAuthClient || !exp.Encrypted {
		t.Fatalf("导出统计异常: %+v", exp)
	}
	for _, secret := range []string{"FAKE-AT-TEST-ONLY", "FAKE-RT-TEST-ONLY", "FAKE-TOKEN-TEST-ONLY", "FAKE-SECRET-TEST-ONLY", "user:pass", "web@example.invalid"} {
		if strings.Contains(exp.Bundle, secret) {
			t.Fatalf("迁移文件里出现了明文 %q", secret)
		}
	}

	dst, dstStore, dstDir := transferEnv(t, "FAKE-TARGET-MASTER-KEY-TEST-ONLY-654321")
	if _, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: exp.Bundle, Passphrase: "wrong passphrase!!"}, "test"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("错误口令应拒绝: %v", err)
	}
	if _, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: exp.Bundle}, "test"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("加密文件不给口令应拒绝: %v", err)
	}
	var env map[string]any
	_ = json.Unmarshal([]byte(exp.Bundle), &env)
	ct := env["ciphertext"].(string)
	env["ciphertext"] = ct[:len(ct)-6] + "AAAAAA"
	tampered, _ := json.Marshal(env)
	if _, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: string(tampered), Passphrase: pass}, "test"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("被篡改的文件应拒绝: %v", err)
	}

	res, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: exp.Bundle, Passphrase: pass}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if res.Created != 2 || res.Skipped != 0 || res.Failed != 0 || res.OAuthClient != "saved" {
		t.Fatalf("导入结果异常: %+v", res)
	}
	// 网页号：令牌与代理在新服务器用新主密钥重新加密，余额与批次保留。
	var credsEnc, proxyEnc, status string
	var balance float64
	if err := dstStore.SQL.QueryRow(`SELECT credentials_encrypted, proxy_encrypted, status, cu_balance FROM accounts WHERE email = 'web@example.invalid'`).Scan(&credsEnc, &proxyEnc, &status, &balance); err != nil {
		t.Fatal(err)
	}
	var creds map[string]any
	if err := dst.vault.DecryptJSON(credsEnc, &creds); err != nil || creds["refresh_token"] != "FAKE-RT-TEST-ONLY" {
		t.Fatalf("新服务器解不开令牌: %v %v", err, creds)
	}
	if p, err := dst.vault.Decrypt(proxyEnc); err != nil || p != proxy {
		t.Fatalf("代理迁移异常: %v %q", err, p)
	}
	var batches int
	_ = dstStore.SQL.QueryRow(`SELECT COUNT(*) FROM cu_batches b JOIN accounts a ON a.id = b.account_id WHERE a.email = 'web@example.invalid'`).Scan(&batches)
	if status != "active" || balance != 100 || batches != 1 {
		t.Fatalf("状态/余额/批次异常: %s %v %d", status, balance, batches)
	}
	if cfg := dst.resolveOAuthConfig(ctx); cfg.ClientID != "fake-client.apps.example" || cfg.ClientSecret != "FAKE-SECRET-TEST-ONLY" {
		t.Fatalf("本机未配置时应保存迁移文件中的 OAuth 客户端: %+v", cfg)
	}
	// 命令行号：环境已登记，凭证与设置迁移，日志、历史、锁不迁移，会话清单为空。
	// 两个账号同一秒创建时导出顺序按编号排列，不能按下标取。
	var cliAccountID string
	if err := dstStore.SQL.QueryRow(`SELECT id FROM accounts WHERE email = 'cli@example.invalid'`).Scan(&cliAccountID); err != nil {
		t.Fatal(err)
	}
	cliID, err := dst.NativeCLIProfile(ctx, cliAccountID)
	if err != nil || cliID == "" {
		t.Fatalf("导入的命令行账号未登记为官方 CLI 环境: %q %v", cliID, err)
	}
	read := func(rel string) string {
		b, _ := os.ReadFile(filepath.Join(cliID, filepath.FromSlash(rel)))
		return string(b)
	}
	wantKeyring := targetTransferOSPath(".local/share/python_keyring/keyring_pass.cfg")
	wantSettings := targetTransferOSPath(".config/colab-cli/settings.json")
	if !strings.Contains(read(wantKeyring), "FAKE-TOKEN-TEST-ONLY") || read(wantSettings) == "" {
		t.Fatalf("命令行凭证或设置未按目标系统权威路径迁移: keyring=%q settings=%q", wantKeyring, wantSettings)
	}
	if read("sessions.json") != "{}" {
		t.Fatalf("会话清单应为空，实际 %q", read("sessions.json"))
	}
	for _, rel := range []string{".config/colab-cli/colab.log", ".config/colab-cli/history/s1.jsonl", "sessions.json.lock"} {
		if _, err := os.Stat(filepath.Join(cliID, filepath.FromSlash(rel))); !os.IsNotExist(err) {
			t.Fatalf("%s 不应迁移", rel)
		}
	}
	if !strings.HasPrefix(cliID, filepath.Join(dstDir, "cli_profiles")) {
		t.Fatalf("CLI 环境不在本机数据目录: %s", cliID)
	}
	// 再导入一次：邮箱已存在，全部跳过。
	again, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: exp.Bundle, Passphrase: pass}, "test")
	if err != nil || again.Created != 0 || again.Skipped != 2 {
		t.Fatalf("重复导入应全部跳过: %+v %v", again, err)
	}
	_ = web
}

func TestCredentialTransferRejectsUnsafeCLIPaths(t *testing.T) {
	for _, bad := range []string{"../escape", "/etc/passwd", "a/../../b", "C:\\x", "sessions.json", "x/colab.log"} {
		if _, ok := safeTransferPath(bad); ok {
			t.Fatalf("应拒绝路径 %q", bad)
		}
	}
	if p, ok := safeTransferPath(".config/colab-cli/settings.json"); !ok || p != ".config/colab-cli/settings.json" {
		t.Fatal("正常路径被拒绝")
	}
}

func TestCredentialTransferKeepsDifferentLocalClient(t *testing.T) {
	ctx := context.Background()
	src, _, _ := transferEnv(t, "FAKE-SOURCE-MASTER-KEY-TEST-ONLY-123456",
		WithOAuthConfigOverride(colab.OAuthConfig{ClientID: "source-client", ClientSecret: "s"}))
	if _, err := src.CreateAccount(ctx, AccountCreateInput{Alias: "网页号", Email: "web2@example.invalid", CredentialsJSON: map[string]any{"refresh_token": "FAKE"}}, "test"); err != nil {
		t.Fatal(err)
	}
	exp, err := src.ExportCredentials(ctx, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	dst, _, _ := transferEnv(t, "FAKE-TARGET-MASTER-KEY-TEST-ONLY-654321",
		WithOAuthConfigOverride(colab.OAuthConfig{ClientID: "target-client", ClientSecret: "t"}))
	res, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: exp.Bundle}, "test")
	if err != nil || res.OAuthClient != "different" || len(res.Warnings) < 2 {
		t.Fatalf("本机客户端不同时应保留本机配置并提示: %+v %v", res, err)
	}
}
