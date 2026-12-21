// 本文件验证账号域四项核心修复：跨平台迁移白名单与空凭据拦截、系统默认出口代理回退、清批后新充值累计授信，以及手动命令行验证权限与安全环境透传。
package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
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

// seedSystemDefaultProxy 在系统设置表中写入加密后的系统默认出口代理。
func seedSystemDefaultProxy(t *testing.T, store *db.Store, vault *core.Vault, proxyURL string) {
	t.Helper()
	enc, err := vault.Encrypt(proxyURL)
	if err != nil {
		t.Fatalf("加密系统默认出口代理失败: %v", err)
	}
	raw, err := json.Marshal(enc)
	if err != nil {
		t.Fatalf("序列化系统默认代理配置失败: %v", err)
	}
	if _, err := store.SQL.Exec(
		`INSERT OR REPLACE INTO system_settings (key, value_json, updated_at) VALUES ('default_proxy_encrypted', ?, ?)`,
		string(raw), core.UTCNowISO(),
	); err != nil {
		t.Fatalf("写入系统默认代理配置失败: %v", err)
	}
}

// seedCustomCLIAccount 创建指定相对路径凭据文件的官方命令行账号，用于跨平台迁移与空凭据校验测试。
func seedCustomCLIAccount(t *testing.T, svc *Service, store *db.Store, dataDir, alias, email, cliID string, files map[string]string) string {
	t.Helper()
	ctx := context.Background()
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: alias, Email: email, Tier: "free"}, "test")
	if err != nil {
		t.Fatalf("创建测试账号失败: %v", err)
	}
	root, err := cliProfilesRoot(dataDir, true)
	if err != nil {
		t.Fatalf("创建命令行根目录失败: %v", err)
	}
	dir := filepath.Join(root, cliID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("创建命令行环境目录失败: %v", err)
	}
	for rel, body := range files {
		target := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatalf("创建父目录失败: %v", err)
		}
		if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
			t.Fatalf("写入测试文件失败: %v", err)
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("设置目录私有权限失败: %v", err)
	}
	if _, err := store.SQL.Exec(
		`INSERT INTO cli_account_environments (id, alias, expires_at, result_status, account_id) VALUES (?, ?, '2026-12-31T00:00:00Z', 'registered', ?)`,
		cliID, cliID, acc.ID,
	); err != nil {
		t.Fatalf("写入命令行环境登记记录失败: %v", err)
	}
	if _, err := store.SQL.Exec(`UPDATE accounts SET cli_profile_dir = ? WHERE id = ?`, cliID, acc.ID); err != nil {
		t.Fatalf("绑定命令行目录失败: %v", err)
	}
	return acc.ID
}

// TestSafeTransferPathCrossPlatformAndTraversal 验证跨平台受控白名单覆盖与路径穿越/非法字符严防。
func TestSafeTransferPathCrossPlatformAndTraversal(t *testing.T) {
	allowed := []string{
		"settings.json",
		"web-adc.json",
		".config/colab-cli/settings.json",
		".config/colab/settings.json",
		".local/share/python_keyring/keyring_pass.cfg",
		".local/share/Python Keyring/keyring_pass.cfg",
		".local/share/Python Keyring/Python Keyring/keyring_pass.cfg",
		".local/share/keyrings/keyring_pass.cfg",
		".config/python_keyring/keyring_pass.cfg",
		".python_keyring/keyring_pass.cfg",
		"AppData/Local/Python Keyring/keyring_pass.cfg",
		"AppData/Local/python_keyring/keyring_pass.cfg",
		"AppData/Roaming/Python Keyring/keyring_pass.cfg",
		"AppData/Local/colab-cli/settings.json",
		"Library/Application Support/python_keyring/keyring_pass.cfg",
		"Library/Application Support/Python Keyring/keyring_pass.cfg",
		"Library/Application Support/colab-cli/settings.json",
		"Library/Preferences/colab-cli/settings.json",
	}
	for _, p := range allowed {
		got, ok := safeTransferPath(p)
		if !ok || got != p {
			t.Errorf("跨平台合法路径应放行并保持原路径：%q -> got=%q ok=%v", p, got, ok)
		}
	}

	rejected := []string{
		"",
		".",
		"..",
		"../settings.json",
		"../../etc/passwd",
		".local/share/../share/python_keyring/keyring_pass.cfg",
		"AppData/Local/../../secret/keyring_pass.cfg",
		"Library/Application Support/python_keyring/../../settings.json",
		`AppData\Local\Python Keyring\keyring_pass.cfg`,
		"C:/AppData/Local/Python Keyring/keyring_pass.cfg",
		"/Library/Application Support/python_keyring/keyring_pass.cfg",
		"settings.json\x00",
		"settings.json\n",
		"sessions.json",
		"sessions.json.lock",
		".config/colab-cli/colab.log",
		".cache/python_keyring/keyring_pass.cfg",
		".local/share/other/keyring_pass.cfg",
		"AppData/Local/OtherApp/keyring_pass.cfg",
		"Library/Application Support/OtherApp/keyring_pass.cfg",
		"unrelated.txt",
	}
	for _, p := range rejected {
		if got, ok := safeTransferPath(p); ok {
			t.Errorf("不安全或越权路径必须拒绝：%q 却放行为 %q", p, got)
		}
	}
}

// TestCredentialTransferCrossPlatformRoundTrip 验证 Windows 与 macOS 密钥环路径的导出导入完整往返。
func TestCredentialTransferCrossPlatformRoundTrip(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name        string
		cliID       string
		keyringPath string
		configPath  string
		tokenMarker string
	}{
		{
			name:        "Windows重定向数据目录",
			cliID:       "cli-11111111111111111111111111111111",
			keyringPath: ".local/share/Python Keyring/keyring_pass.cfg",
			configPath:  ".local/share/colab-cli/settings.json",
			tokenMarker: "FAKE-WIN-REDIRECT-KEYRING-TEST-ONLY",
		},
		{
			name:        "Windows标准AppData目录",
			cliID:       "cli-22222222222222222222222222222222",
			keyringPath: "AppData/Local/Python Keyring/keyring_pass.cfg",
			configPath:  "AppData/Local/colab-cli/settings.json",
			tokenMarker: "FAKE-WIN-APPDATA-KEYRING-TEST-ONLY",
		},
		{
			name:        "macOS应用支持目录",
			cliID:       "cli-33333333333333333333333333333333",
			keyringPath: "Library/Application Support/python_keyring/keyring_pass.cfg",
			configPath:  "Library/Application Support/colab-cli/settings.json",
			tokenMarker: "FAKE-MACOS-KEYRING-TEST-ONLY",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, srcStore, srcDir := transferEnv(t, "FAKE-CROSS-SRC-MASTER-TEST-ONLY-123456")
			seedCustomCLIAccount(t, src, srcStore, srcDir, tc.name, "cross@example.invalid", tc.cliID, map[string]string{
				tc.keyringPath: "[google_2Dcolab_2Dcli]\noauth_5ftoken = " + tc.tokenMarker + "\n",
				tc.configPath:  `{"use_public_api": false}`,
				"ignored.txt":  "无关文件不应带入迁移包",
			})

			exported, err := src.ExportCredentials(ctx, "", "admin")
			if err != nil {
				t.Fatalf("跨平台命令行账号导出失败: %v", err)
			}
			if exported.CLIAccounts != 1 {
				t.Fatalf("导出统计应包含 1 个命令行账号，实际=%d", exported.CLIAccounts)
			}

			dst, dstStore, _ := transferEnv(t, "FAKE-CROSS-DST-MASTER-TEST-ONLY-654321")
			imported, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: exported.Bundle}, "admin")
			if err != nil || imported.Created != 1 || imported.Failed != 0 {
				t.Fatalf("跨平台迁移导入失败: res=%+v err=%v", imported, err)
			}

			var accID string
			if err := dstStore.SQL.QueryRow(`SELECT id FROM accounts WHERE email = 'cross@example.invalid'`).Scan(&accID); err != nil {
				t.Fatalf("查询导入后账号失败: %v", err)
			}
			profileDir, err := dst.NativeCLIProfile(ctx, accID)
			if err != nil || profileDir == "" {
				t.Fatalf("导入后应保持为官方原生命令行账号而非降级为无凭据号: dir=%q err=%v", profileDir, err)
			}
			wantKeyring := targetTransferOSPath(tc.keyringPath)
			rawKeyring, err := os.ReadFile(filepath.Join(profileDir, filepath.FromSlash(wantKeyring)))
			if err != nil || !strings.Contains(string(rawKeyring), tc.tokenMarker) {
				t.Fatalf("导入后密钥环文件未重映射到目标平台路径 %q 或内容异常: err=%v body=%q", wantKeyring, err, string(rawKeyring))
			}
			if _, err := os.Stat(filepath.Join(profileDir, "ignored.txt")); !os.IsNotExist(err) {
				t.Fatalf("非白名单文件 ignored.txt 不应被迁移")
			}
		})
	}
}

// TestCredentialTransferBlocksMissingEmptyOrSymlinkCLICredential 验证原生命令行账号缺失凭据、空凭据或仅符号链接时明确报错阻断，绝不静默降级。
func TestCredentialTransferBlocksMissingEmptyOrSymlinkCLICredential(t *testing.T) {
	ctx := context.Background()

	t.Run("目录无白名单文件时阻断导出", func(t *testing.T) {
		src, srcStore, srcDir := transferEnv(t, "FAKE-EMPTY-CLI-MASTER-TEST-ONLY-123456")
		seedCustomCLIAccount(t, src, srcStore, srcDir, "空目录命令行号", "empty-cli@example.invalid", "cli-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", map[string]string{
			"unrelated/custom.cfg": "不在白名单里的文件",
		})
		_, err := src.ExportCredentials(ctx, "", "admin")
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("缺少可迁移凭据文件时应返回 ErrConflict 明确阻断，实际=%v", err)
		}
		if !strings.Contains(err.Error(), "空目录命令行号") {
			t.Fatalf("报错信息应明确指出异常账号名称，实际=%q", err.Error())
		}
	})

	t.Run("仅有配置文件但缺失密钥环文件时阻断导出", func(t *testing.T) {
		src, srcStore, srcDir := transferEnv(t, "FAKE-NOKEY-CLI-MASTER-TEST-ONLY-123456")
		seedCustomCLIAccount(t, src, srcStore, srcDir, "缺密钥命令行号", "nokey-cli@example.invalid", "cli-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", map[string]string{
			".config/colab-cli/settings.json": `{"use_public_api": false}`,
		})
		_, err := src.ExportCredentials(ctx, "", "admin")
		if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "keyring_pass.cfg") {
			t.Fatalf("仅存在配置文件而缺少密钥环凭据时必须报错阻断，实际=%v", err)
		}
	})

	t.Run("密钥环文件为空白内容时阻断导出", func(t *testing.T) {
		src, srcStore, srcDir := transferEnv(t, "FAKE-BLANK-CLI-MASTER-TEST-ONLY-123456")
		seedCustomCLIAccount(t, src, srcStore, srcDir, "空密钥命令行号", "blank-cli@example.invalid", "cli-cccccccccccccccccccccccccccccccc", map[string]string{
			".local/share/python_keyring/keyring_pass.cfg": "   \n\t  ",
			".config/colab-cli/settings.json":              `{"use_public_api": false}`,
		})
		_, err := src.ExportCredentials(ctx, "", "admin")
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("空白密钥环文件必须报错阻断而非产出残缺包，实际=%v", err)
		}
	})

	t.Run("符号链接伪装密钥环必须跳过且阻断导出", func(t *testing.T) {
		src, srcStore, srcDir := transferEnv(t, "FAKE-SYM-CLI-MASTER-TEST-ONLY-123456")
		cliID := "cli-dddddddddddddddddddddddddddddddd"
		seedCustomCLIAccount(t, src, srcStore, srcDir, "符号链接测试号", "sym-cli@example.invalid", cliID, map[string]string{
			".config/colab-cli/settings.json": `{"use_public_api": false}`,
		})
		outsideSecret := filepath.Join(t.TempDir(), "outside-secret.txt")
		if err := os.WriteFile(outsideSecret, []byte("FAKE-OUTSIDE-SECRET-MUST-NOT-LEAK"), 0o600); err != nil {
			t.Fatal(err)
		}
		linkTarget := filepath.Join(srcDir, "cli_profiles", cliID, ".local", "share", "python_keyring", "keyring_pass.cfg")
		if err := os.MkdirAll(filepath.Dir(linkTarget), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSecret, linkTarget); err != nil {
			t.Skipf("当前运行环境无创建符号链接权限，跳过符号链接实测: %v", err)
		}
		files, err := readCLIProfileFiles(filepath.Join(srcDir, "cli_profiles", cliID))
		if err != nil {
			t.Fatalf("读取目录遇到符号链接应安全跳过而非崩溃: %v", err)
		}
		if _, exists := files[".local/share/python_keyring/keyring_pass.cfg"]; exists {
			t.Fatalf("绝不允许跟随符号链接读取目录外敏感文件")
		}
		if _, err := src.ExportCredentials(ctx, "", "admin"); !errors.Is(err, ErrConflict) {
			t.Fatalf("跳过符号链接后缺失真实凭据文件必须阻断导出，实际=%v", err)
		}
	})
}

// TestPKCEExchangeFallsBackToSystemDefaultProxyWithoutPersisting 验证 PKCE 换证（含网页 CLI 与定向重授权）代理优先级与默认回退，且不污染账号独立代理。
func TestPKCEExchangeFallsBackToSystemDefaultProxyWithoutPersisting(t *testing.T) {
	ctx := context.Background()
	const sysProxy = "http://198.51.100.77:7890"
	const accProxy = "socks5://198.51.100.78:1080"

	var capturedProxies []string
	grant := &bindingOAuthFixture{
		email:   "pkce-proxy@example.invalid",
		subject: "sub-pkce-proxy-1",
		scope:   colab.GoogleDriveFileScope,
		token:   "FAKE-ACCESS-PKCE-PROXY-TEST-ONLY",
	}
	cfg := colab.OAuthConfig{
		ClientType:   "web",
		ClientID:     "fixture-client-id",
		ClientSecret: "FAKE-CLIENT-SECRET-TEST-ONLY",
		RedirectURI:  "https://panel.example.invalid/oauth/callback",
	}
	svc, store, vault, _ := newTestEnv(
		t,
		core.ModeLive,
		WithOAuthConfigOverride(cfg),
		WithOAuthClientFactory(func(_ colab.OAuthConfig, proxyURL string) (OAuthAPI, error) {
			capturedProxies = append(capturedProxies, proxyURL)
			return grant, nil
		}),
	)
	seedSystemDefaultProxy(t, store, vault, sysProxy)

	// 1. 新建无独立代理账号：换证必须自动回退使用系统默认出口代理，但入库账号独立代理列必须为空。
	start1, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "回退默认代理号", Role: "storage"}, "admin")
	if err != nil {
		t.Fatalf("启动无独立代理 PKCE 失败: %v", err)
	}
	capturedProxies = nil
	ex1, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: start1.SessionID, State: start1.State, Code: "fixture-code-1"}, "admin")
	if err != nil {
		t.Fatalf("无独立代理 PKCE 换证失败: %v", err)
	}
	if len(capturedProxies) != 1 || capturedProxies[0] != sysProxy {
		t.Fatalf("无独立代理换证必须回退系统默认出口代理 %q，实际=%v", sysProxy, capturedProxies)
	}
	var storedProxyEnc string
	if err := store.SQL.QueryRow(`SELECT COALESCE(proxy_encrypted, '') FROM accounts WHERE id = ?`, ex1.Account.ID).Scan(&storedProxyEnc); err != nil {
		t.Fatal(err)
	}
	if storedProxyEnc != "" || ex1.Account.ProxyURLMasked != nil {
		t.Fatalf("系统默认代理绝不能被错写进新账号的独立代理字段: enc=%q masked=%v", storedProxyEnc, ex1.Account.ProxyURLMasked)
	}

	// 2. 定向重授权该无独立代理账号：仍回退系统默认代理。
	startReauth1, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "ignored", Role: "storage", ReauthorizeAccountID: ex1.Account.ID}, "admin")
	if err != nil {
		t.Fatalf("启动定向重授权失败: %v", err)
	}
	capturedProxies = nil
	if _, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: startReauth1.SessionID, State: startReauth1.State, Code: "fixture-code-reauth-1"}, "admin"); err != nil {
		t.Fatalf("定向重授权换证失败: %v", err)
	}
	if len(capturedProxies) != 1 || capturedProxies[0] != sysProxy {
		t.Fatalf("无独立代理账号重授权应回退系统默认代理 %q，实际=%v", sysProxy, capturedProxies)
	}

	// 3. 新建显式带独立代理账号：优先使用账号独立代理，且定向重授权该账号时继续沿用其独立代理。
	grant.email = "pkce-dedicated@example.invalid"
	grant.subject = "sub-pkce-proxy-2"
	dedicated := accProxy
	start2, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "独立代理号", Role: "storage", ProxyURL: &dedicated}, "admin")
	if err != nil {
		t.Fatalf("启动带独立代理 PKCE 失败: %v", err)
	}
	capturedProxies = nil
	ex2, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: start2.SessionID, State: start2.State, Code: "fixture-code-2"}, "admin")
	if err != nil {
		t.Fatalf("带独立代理 PKCE 换证失败: %v", err)
	}
	if len(capturedProxies) != 1 || capturedProxies[0] != accProxy {
		t.Fatalf("显式配置独立代理时应优先使用 %q，实际=%v", accProxy, capturedProxies)
	}
	startReauth2, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "ignored", Role: "storage", ReauthorizeAccountID: ex2.Account.ID}, "admin")
	if err != nil {
		t.Fatalf("启动带独立代理账号重授权失败: %v", err)
	}
	capturedProxies = nil
	if _, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: startReauth2.SessionID, State: startReauth2.State, Code: "fixture-code-reauth-2"}, "admin"); err != nil {
		t.Fatalf("带独立代理账号重授权失败: %v", err)
	}
	if len(capturedProxies) != 1 || capturedProxies[0] != accProxy {
		t.Fatalf("带独立代理账号重授权应沿用其独立代理 %q，实际=%v", accProxy, capturedProxies)
	}

	// 4. 网页 CLI 绑定流程（无独立代理参数）：回调换证同样必须回退系统默认出口代理。
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
	grant.email = "fixture@example.invalid"
	grant.subject = "sub-pkce-web-cli"
	grant.scope = colab.DefaultGoogleScopes
	adminSvc := auth.NewService(store, 24)
	adminTok, _, err := adminSvc.SetupAdmin(ctx, "FAKE-PKCE-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	registerCLIWebOAuth(humachi.New(router, huma.DefaultConfig("网页命令行代理测试", "test")), svc, adminSvc)
	router.Get(colab.OAuthCallbackPath, svc.OAuthCallback)

	reqStart := httptest.NewRequest(http.MethodPost, "/api/accounts/cli/oauth/start", strings.NewReader(`{"alias":"网页命令行默认代理号"}`))
	reqStart.Header.Set("Content-Type", "application/json")
	reqStart.Header.Set("Authorization", "Bearer "+adminTok)
	recStart := httptest.NewRecorder()
	router.ServeHTTP(recStart, reqStart)
	if recStart.Code != http.StatusOK {
		t.Fatalf("启动网页 CLI 授权失败: %d %s", recStart.Code, recStart.Body.String())
	}
	var startOut CLIWebOAuthStart
	if err := json.Unmarshal(recStart.Body.Bytes(), &startOut); err != nil {
		t.Fatal(err)
	}
	cookies := recStart.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("期望下发 1 个绑定安全 Cookie，实际=%d", len(cookies))
	}
	var state string
	if err := store.SQL.QueryRow(`SELECT state FROM oauth_pkce_sessions WHERE session_id = ?`, startOut.SessionID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	capturedProxies = nil
	cbReq := httptest.NewRequest(http.MethodGet, colab.OAuthCallbackPath+"?state="+url.QueryEscape(state)+"&code=fixture-web-cli-code", nil)
	cbReq.AddCookie(cookies[0])
	cbRec := httptest.NewRecorder()
	router.ServeHTTP(cbRec, cbReq)
	if loc := cbRec.Header().Get("Location"); !strings.Contains(loc, "cli_oauth=registered") {
		t.Fatalf("网页 CLI 回调绑定失败: status=%d location=%q", cbRec.Code, loc)
	}
	if len(capturedProxies) != 1 || capturedProxies[0] != sysProxy {
		t.Fatalf("网页 CLI 回调换证应自动回退系统默认出口代理 %q，实际=%v", sysProxy, capturedProxies)
	}
}

// TestCLIWebLoginAndCompleteEnvironmentInjectSystemDefaultProxy 验证原生 CLI 网页登录与登记核验子进程均收到系统默认出口代理。
func TestCLIWebLoginAndCompleteEnvironmentInjectSystemDefaultProxy(t *testing.T) {
	ctx := context.Background()
	const sysProxy = "http://198.51.100.88:8888"

	svc, store, vault, _ := newTestEnv(t, core.ModeLive)
	t.Cleanup(svc.Shutdown)
	seedSystemDefaultProxy(t, store, vault, sysProxy)

	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	// 1. 验证 StartCLIWebLogin 子进程注入系统默认出口代理。
	envLogin, err := svc.startCLIEnvironment(ctx, "原生网页登录代理验证")
	if err != nil {
		t.Fatalf("创建登录环境失败: %v", err)
	}
	dirLogin, err := checkedCLIProfile(svc.settings.DataDir, envLogin.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, dirLogin, "record-env", "1")
	writeCLIReply(t, dirLogin, "web-login", "proxy-code-1|weblogin-proxy@example.invalid")
	writeCLIReply(t, dirLogin, "usage", "Current balance: 15.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
	writeCLIReply(t, dirLogin, "sessions", "[colab] No active sessions found on server.")

	started, err := svc.StartCLIWebLogin(ctx, envLogin.EnvironmentID, false)
	if err != nil || started.Status != "awaiting_code" {
		t.Fatalf("启动原生 CLI 网页登录失败: out=%+v err=%v", started, err)
	}
	capturedLogin := readCapturedFixtureEnv(t, dirLogin)
	if capturedLogin["HTTPS_PROXY"] != sysProxy || capturedLogin["HTTP_PROXY"] != sysProxy || capturedLogin["ALL_PROXY"] != sysProxy {
		t.Fatalf("StartCLIWebLogin 子进程未收到系统默认出口代理 %q，实际=%+v", sysProxy, capturedLogin)
	}
	if _, err := svc.CancelCLIWebLogin(ctx, envLogin.EnvironmentID); err != nil {
		t.Fatal(err)
	}

	// 2. 验证 completeCLIEnvironment 登记核验（WhoAmI）子进程注入系统默认出口代理。
	envComplete, err := svc.startCLIEnvironment(ctx, "登记核验代理验证")
	if err != nil {
		t.Fatalf("创建登记核验环境失败: %v", err)
	}
	dirComplete, err := checkedCLIProfile(svc.settings.DataDir, envComplete.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, dirComplete, "record-env", "1")
	writeCLIReply(t, dirComplete, "whoami", "Email: complete-proxy@example.invalid\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email\n")
	writeCLIReply(t, dirComplete, "usage", "Current balance: 20.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
	writeCLIReply(t, dirComplete, "sessions", "[colab] No active sessions found on server.")

	completed, err := svc.completeCLIEnvironment(ctx, envComplete.EnvironmentID)
	if err != nil || completed.Status != "registered" {
		t.Fatalf("登记核验 CLI 环境失败: out=%+v err=%v", completed, err)
	}
	capturedComplete := readCapturedFixtureEnv(t, dirComplete)
	if capturedComplete["HTTPS_PROXY"] != sysProxy || capturedComplete["HTTP_PROXY"] != sysProxy || capturedComplete["ALL_PROXY"] != sysProxy {
		t.Fatalf("completeCLIEnvironment 身份核验子进程未收到系统默认出口代理 %q，实际=%+v", sysProxy, capturedComplete)
	}
}

func readCapturedFixtureEnv(t *testing.T, dir string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "fixture-captured-env.json"))
	if err != nil {
		t.Fatalf("读取子进程捕获环境变量文件失败: %v", err)
	}
	var env map[string]string
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("解析捕获环境变量失败: %v", err)
	}
	return env
}

// TestReconcileAfterDeleteExpiredBatchesAccumulatesTotalGranted 验证清理过期或已耗尽批次使批次表为空后再同步新充值，累计授信准确累加且历史裸余额不重复翻倍。
func TestReconcileAfterDeleteExpiredBatchesAccumulatesTotalGranted(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))

	reconcile := func(accountID string, liveBal float64, at time.Time) {
		t.Helper()
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := reconcileLiveCUBalanceTx(ctx, tx, accountID, liveBal, 0, true, at); err != nil {
			t.Fatalf("对账同步余额 %.4f 失败: %v", liveBal, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	readTotals := func(accountID string) (bal, totalGranted float64, batchCount int) {
		t.Helper()
		if err := store.SQL.QueryRow(
			`SELECT cu_balance, cu_total_granted, (SELECT COUNT(*) FROM cu_batches WHERE account_id = accounts.id) FROM accounts WHERE id = ?`,
			accountID,
		).Scan(&bal, &totalGranted, &batchCount); err != nil {
			t.Fatal(err)
		}
		return bal, totalGranted, batchCount
	}

	// 1. 首次同步 100 CU -> 93 天后过期 -> 清理过期批次清空 cu_batches -> 同步新充值 30 CU -> 累计授信应为 130。
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "清批续充测试号", Email: "prune-topup@example.invalid"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	reconcile(acc.ID, 100, now)
	if bal, granted, cnt := readTotals(acc.ID); bal != 100 || granted != 100 || cnt != 1 {
		t.Fatalf("首次同步后状态异常: bal=%.4f granted=%.4f batches=%d", bal, granted, cnt)
	}

	// 标记已确认到期日，验证管理员清理已确认到期批并续充后累计授信正常累加。
	if _, err := store.SQL.Exec(`UPDATE cu_batches SET expiry_confirmed = 1 WHERE account_id = ?`, acc.ID); err != nil {
		t.Fatal(err)
	}
	now = now.AddDate(0, 0, 93)
	deleted, err := svc.DeleteExpiredBatches(ctx, acc.ID, "admin")
	if err != nil || deleted != 1 {
		t.Fatalf("清理过期批次应删除 1 笔，实际 deleted=%d err=%v", deleted, err)
	}
	if bal, granted, cnt := readTotals(acc.ID); bal != 0 || granted != 100 || cnt != 0 {
		t.Fatalf("清批后应为空批次零余额且保留累计授信 100: bal=%.4f granted=%.4f batches=%d", bal, granted, cnt)
	}

	reconcile(acc.ID, 30, now.Add(time.Minute))
	if bal, granted, cnt := readTotals(acc.ID); bal != 30 || granted != 130 || cnt != 1 {
		t.Fatalf("清批后新充值 30 CU 应累计授信至 130，实际 bal=%.4f granted=%.4f batches=%d", bal, granted, cnt)
	}

	// 2. 第二轮再次确认到期、清批并新充 20.5 CU -> 累计授信应继续准确累加至 150.5。
	if _, err := store.SQL.Exec(`UPDATE cu_batches SET expiry_confirmed = 1 WHERE account_id = ?`, acc.ID); err != nil {
		t.Fatal(err)
	}
	now = now.AddDate(0, 0, 93)
	deleted, err = svc.DeleteExpiredBatches(ctx, acc.ID, "admin")
	if err != nil || deleted != 1 {
		t.Fatalf("第二轮清理过期批次失败: deleted=%d err=%v", deleted, err)
	}
	reconcile(acc.ID, 20.5, now.Add(time.Minute))
	if bal, granted, cnt := readTotals(acc.ID); bal != 20.5 || granted != 150.5 || cnt != 1 {
		t.Fatalf("二轮清批后新充值 20.5 CU 应累计授信至 150.5，实际 bal=%.4f granted=%.4f batches=%d", bal, granted, cnt)
	}

	// 3. 历史未拆批继承裸余额（cu_batches 为空但原余额为 100、累计授信 100）：同步 100 不得翻倍成 200，同步 125 应记为 125。
	legacy, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "历史裸余额号", Email: "legacy-bare@example.invalid"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`UPDATE accounts SET cu_balance = 100, cu_total_granted = 100 WHERE id = ?`, legacy.ID); err != nil {
		t.Fatal(err)
	}
	reconcile(legacy.ID, 100, now)
	if bal, granted, cnt := readTotals(legacy.ID); bal != 100 || granted != 100 || cnt != 1 {
		t.Fatalf("历史继承裸余额首次同步不应重复累加累计授信: bal=%.4f granted=%.4f batches=%d", bal, granted, cnt)
	}

	legacyTopup, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "历史裸余额增额号", Email: "legacy-bare-up@example.invalid"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`UPDATE accounts SET cu_balance = 100, cu_total_granted = 100 WHERE id = ?`, legacyTopup.ID); err != nil {
		t.Fatal(err)
	}
	reconcile(legacyTopup.ID, 125, now)
	if bal, granted, cnt := readTotals(legacyTopup.ID); bal != 125 || granted != 125 || cnt != 1 {
		t.Fatalf("历史继承裸余额增额 25 CU 后累计授信应为 125: bal=%.4f granted=%.4f batches=%d", bal, granted, cnt)
	}

	// 4. 批次额度耗尽为 0 后被清批再新充 45.25 CU：累计授信应准确累加。
	exhausted, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "耗尽清批续充号", Email: "exhausted-topup@example.invalid"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	reconcile(exhausted.ID, 60, now)
	if _, err := store.SQL.Exec(`UPDATE cu_batches SET remaining_cu = 0 WHERE account_id = ?`, exhausted.ID); err != nil {
		t.Fatal(err)
	}
	if deleted, err := svc.DeleteExpiredBatches(ctx, exhausted.ID, "admin"); err != nil || deleted != 1 {
		t.Fatalf("清理已耗尽批次失败: deleted=%d err=%v", deleted, err)
	}
	reconcile(exhausted.ID, 45.25, now.Add(time.Minute))
	if bal, granted, cnt := readTotals(exhausted.ID); bal != 45.25 || granted != 105.25 || cnt != 1 {
		t.Fatalf("耗尽清批后新充 45.25 CU 应累计授信至 105.25，实际 bal=%.4f granted=%.4f batches=%d", bal, granted, cnt)
	}

	// 显式核对事务外无残留空句柄
	var zero sql.NullFloat64
	if err := store.SQL.QueryRow(`SELECT SUM(remaining_cu) FROM cu_batches WHERE account_id = ?`, acc.ID).Scan(&zero); err != nil || !zero.Valid || zero.Float64 != 20.5 {
		t.Fatalf("批次余额汇总异常: val=%+v err=%v", zero, err)
	}
}

// TestVerifyCLIProfilePrivatePermissionAndSecureEnvPassthrough 验证手动 CLI 环境验证的 0700 目录权限校验以及证书与代理安全透传。
func TestVerifyCLIProfilePrivatePermissionAndSecureEnvPassthrough(t *testing.T) {
	ctx := context.Background()

	// 1. 跨平台私有目录权限纯规则断言（覆盖 Linux / macOS 的 0700 强约束与符号链接拦截）。
	for _, tc := range []struct {
		name string
		goos string
		mode fs.FileMode
		want bool
	}{
		{"Linux 0700 私有目录放行", "linux", fs.ModeDir | 0o700, true},
		{"Linux 0755 过宽目录拒绝", "linux", fs.ModeDir | 0o755, false},
		{"Linux 0750 同组可读目录拒绝", "linux", fs.ModeDir | 0o750, false},
		{"Linux 0705 其他人可读目录拒绝", "linux", fs.ModeDir | 0o705, false},
		{"macOS 0700 私有目录放行", "darwin", fs.ModeDir | 0o700, true},
		{"macOS 0770 过宽目录拒绝", "darwin", fs.ModeDir | 0o770, false},
		{"Linux 符号链接拒绝", "linux", fs.ModeSymlink | fs.ModeDir | 0o700, false},
		{"普通文件拒绝", "linux", 0o600, false},
		{"Windows 真实目录放行", "windows", fs.ModeDir | 0o755, true},
		{"Windows 符号链接拒绝", "windows", fs.ModeSymlink | 0o700, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPrivateCLIProfileMode(tc.goos, tc.mode); got != tc.want {
				t.Fatalf("isPrivateCLIProfileMode(%s, %v) = %v，期望 %v", tc.goos, tc.mode, got, tc.want)
			}
		})
	}

	// 2. 环境变量构造行为测试：证书按需透传、系统默认代理优先于宿主机代理、过滤云元数据与非法控制字符。
	envToMap := func(items []string) map[string]string {
		m := make(map[string]string, len(items))
		for _, kv := range items {
			if k, v, ok := strings.Cut(kv, "="); ok {
				m[k] = v
			}
		}
		return m
	}
	hostEnv := map[string]string{
		"PATH":                       "/usr/bin",
		"SYSTEMROOT":                 `C:\Windows`,
		"WINDIR":                     `C:\Windows`,
		"SSL_CERT_FILE":              "/etc/ssl/custom-ca.pem",
		"SSL_CERT_DIR":               "/etc/ssl/certs",
		"REQUESTS_CA_BUNDLE":         "/etc/ssl/custom-ca.pem",
		"WEBSOCKET_CLIENT_CA_BUNDLE": "/etc/ssl/ws-ca.pem",
		"HTTP_PROXY":                 "http://169.254.169.254:80",
		"HTTPS_PROXY":                "http://host-proxy.example.invalid:3128",
		"NO_PROXY":                   "internal.example.invalid",
	}
	lookup := func(k string) (string, bool) {
		v, ok := hostEnv[k]
		return v, ok
	}

	// 2a. 有面板系统默认代理时：优先注入系统默认代理并保留证书与 Python 沙箱变量。
	withSysProxy := envToMap(buildCLIProfileVerifyEnv("/tmp/cli-prof", "", "http://panel-sys.proxy.invalid:7890", lookup))
	if withSysProxy["HTTPS_PROXY"] != "http://panel-sys.proxy.invalid:7890" || withSysProxy["HTTP_PROXY"] != "http://panel-sys.proxy.invalid:7890" {
		t.Fatalf("存在系统默认代理时必须覆盖注入系统默认代理: %+v", withSysProxy)
	}
	if withSysProxy["SSL_CERT_FILE"] != "/etc/ssl/custom-ca.pem" || withSysProxy["REQUESTS_CA_BUNDLE"] != "/etc/ssl/custom-ca.pem" ||
		withSysProxy["WEBSOCKET_CLIENT_CA_BUNDLE"] != "/etc/ssl/ws-ca.pem" || withSysProxy["SYSTEMROOT"] != `C:\Windows` {
		t.Fatalf("系统基础与证书环境变量未按需透传: %+v", withSysProxy)
	}
	if withSysProxy["PYTHONNOUSERSITE"] != "1" || withSysProxy["PYTHONSAFEPATH"] != "1" || withSysProxy["PYTHONUTF8"] != "1" {
		t.Fatalf("Python 沙箱隔离变量缺失: %+v", withSysProxy)
	}

	// 2b. 无面板系统默认代理时：合法宿主机代理透传，指向云厂商元数据地址的脏代理必须被拦截。
	withoutSysProxy := envToMap(buildCLIProfileVerifyEnv("/tmp/cli-prof", "", "", lookup))
	if withoutSysProxy["HTTPS_PROXY"] != "http://host-proxy.example.invalid:3128" || withoutSysProxy["NO_PROXY"] != "internal.example.invalid" {
		t.Fatalf("无系统默认代理时应安全透传合法宿主机代理配置: %+v", withoutSysProxy)
	}
	if _, leakedMeta := withoutSysProxy["HTTP_PROXY"]; leakedMeta {
		t.Fatalf("指向云元数据 169.254.169.254 的宿主机代理必须被拦截，实际=%q", withoutSysProxy["HTTP_PROXY"])
	}

	// 3. 真实子进程端到端验证 VerifyCLIProfile：证书透传、面板默认代理注入、以及保留 missing_scope 等精细分类。
	svc, store, vault, _ := newTestEnv(t, core.ModeLive)
	const sysProxy = "http://198.51.100.77:9090"
	seedSystemDefaultProxy(t, store, vault, sysProxy)

	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	profileDir := filepath.Join(t.TempDir(), "manual-cli-profile")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, profileDir, "record-env", "1")
	writeCLIReply(t, profileDir, "whoami", "Email: verify@example.invalid\nScopes: https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email\n")

	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
	t.Setenv("COLAB_NEXUS_CLI_PROFILE_DIR", profileDir)
	t.Setenv("SSL_CERT_FILE", "/custom/ca/cert.pem")
	t.Setenv("REQUESTS_CA_BUNDLE", "/custom/ca/bundle.pem")

	got := svc.VerifyCLIProfile(ctx)
	if got.Status != "authorized" {
		t.Fatalf("合法 0700 私有目录与完整权限应返回 authorized，实际=%+v", got)
	}
	captured := readCapturedFixtureEnv(t, profileDir)
	if captured["HTTPS_PROXY"] != sysProxy || captured["HTTP_PROXY"] != sysProxy ||
		captured["SSL_CERT_FILE"] != "/custom/ca/cert.pem" || captured["REQUESTS_CA_BUNDLE"] != "/custom/ca/bundle.pem" ||
		captured["PYTHONNOUSERSITE"] != "1" || captured["PYTHONSAFEPATH"] != "1" {
		t.Fatalf("VerifyCLIProfile 子进程未正确收到安全透传的代理、证书与隔离变量: %+v", captured)
	}

	// 3b. 缺少权限时仍必须精确返回 missing_scope（不退化为模糊 unavailable）。
	writeCLIReply(t, profileDir, "whoami", "Email: verify@example.invalid\nScopes: https://www.googleapis.com/auth/userinfo.email\n")
	if missing := svc.VerifyCLIProfile(ctx); missing.Status != "missing_scope" {
		t.Fatalf("缺少 Colab 权限时应精确返回 missing_scope，实际=%+v", missing)
	}

	// 3c. 类 Unix 系统上真实 0755 权限目录必须被拦截并提示 0700。
	if runtime.GOOS != "windows" {
		if err := os.Chmod(profileDir, 0o755); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(profileDir, 0o700)
		wide := svc.VerifyCLIProfile(ctx)
		if wide.Status != "unavailable" || !strings.Contains(wide.Message, "0700") {
			t.Fatalf("0755 过宽权限目录必须被拦截并提示 0700，实际=%+v", wide)
		}
	}

	// 3d. 相对路径目录必须返回 unavailable。
	t.Setenv("COLAB_NEXUS_CLI_PROFILE_DIR", "relative/profile")
	if rel := svc.VerifyCLIProfile(ctx); rel.Status != "unavailable" {
		t.Fatalf("相对路径目录必须返回 unavailable，实际=%+v", rel)
	}
}
