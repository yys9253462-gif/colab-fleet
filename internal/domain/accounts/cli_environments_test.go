package accounts

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// recordFixtureEnv 仅在测试夹具显式放置标记文件时记录子进程收到的关键环境变量，不影响既有测试。
func recordFixtureEnv(home string) {
	if _, err := os.Stat(filepath.Join(home, "fixture-record-env")); err != nil {
		return
	}
	keys := []string{
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "all_proxy", "no_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE", "WEBSOCKET_CLIENT_CA_BUNDLE",
		"SYSTEMROOT", "WINDIR", "PYTHONNOUSERSITE", "PYTHONSAFEPATH", "PYTHONUTF8",
		"GOOGLE_APPLICATION_CREDENTIALS", "LOCALAPPDATA", "APPDATA",
	}
	captured := make(map[string]string, len(keys))
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			captured[k] = v
		}
	}
	if raw, err := json.Marshal(captured); err == nil {
		_ = os.WriteFile(filepath.Join(home, "fixture-captured-env.json"), raw, 0600)
	}
}

// Use this package's test executable as a credential-free CLI fixture on both platforms.
func TestMain(m *testing.M) {
	if len(os.Args) >= 7 && os.Args[3] == "--auth" && os.Args[4] == "adc" && os.Args[len(os.Args)-1] == "whoami" {
		if len(os.Args) >= 3 && os.Args[1] == "--config" {
			recordFixtureEnv(filepath.Dir(os.Args[2]))
		}
		data, err := os.ReadFile(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"))
		if err != nil || !strings.Contains(string(data), "fixture-refresh") {
			os.Exit(1)
		}
		fmt.Println("Email: fixture@example.invalid\nScopes: openid https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/colaboratory")
		os.Exit(0)
	}
	if len(os.Args) == 4 && os.Args[1] == "--config" {
		home := filepath.Dir(os.Args[2])
		recordFixtureEnv(home)
		if os.Args[3] == "whoami" {
			if cfg, err := os.ReadFile(filepath.Join(home, "fixture-web-login")); err == nil {
				os.Exit(runAccountsWebLoginFixture(home, strings.TrimSpace(string(cfg))))
			}
		}
		payload, err := os.ReadFile(filepath.Join(home, "fixture-"+os.Args[3]))
		if err != nil {
			fmt.Fprintln(os.Stderr, "Enter the authorization code:")
			os.Exit(1)
		}
		fmt.Print(string(payload))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runAccountsWebLoginFixture(home, config string) int {
	// 配置格式：expectedCode|email 或 expectedCode|email|hold（换证阶段写入标记并阻塞等待释放或被终止）
	parts := strings.Split(config, "|")
	if len(parts) < 2 {
		return 2
	}
	expectedCode, email := parts[0], parts[1]
	hold := len(parts) >= 3 && parts[2] == "hold"
	authURL := "https://accounts.google.com/o/oauth2/auth?response_type=code&client_id=764086051850-accounts-fixture.apps.googleusercontent.com&redirect_uri=https%3A%2F%2Fsdk.cloud.google.com%2Fapplicationdefaultauthcode.html&scope=openid+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.email+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcolaboratory&state=acc-" + filepath.Base(home) + "&access_type=offline&code_challenge=abc123XYZ_fixture_challenge_value_01234567890&code_challenge_method=S256&token_usage=remote"
	fmt.Fprintln(os.Stderr, "Go to the following link in your browser:")
	fmt.Fprintln(os.Stderr, "    "+authURL)
	fmt.Fprint(os.Stderr, "Enter the authorization code: ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	code := strings.TrimSpace(line)
	if err != nil && code == "" {
		return 1
	}
	if code != expectedCode {
		fmt.Fprintln(os.Stderr, "invalid_grant: Malformed auth code")
		return 1
	}
	if hold {
		_ = os.WriteFile(filepath.Join(home, "fixture-submit-entered"), []byte("1"), 0600)
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if _, statErr := os.Stat(filepath.Join(home, "fixture-submit-release")); statErr == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if email == "timeout@example.invalid" {
		fmt.Fprintln(os.Stderr, "Connection to token service timed out (network timeout)")
		return 1
	}
	identity := fmt.Sprintf("Email: %s\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email\n", email)
	if writeErr := os.WriteFile(filepath.Join(home, "fixture-whoami"), []byte(identity), 0600); writeErr != nil {
		return 2
	}
	_ = os.Remove(filepath.Join(home, "fixture-web-login"))
	fmt.Print(identity)
	return 0
}

func writeCLIReply(t *testing.T, dir, command, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "fixture-"+command), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCLIEnvironmentRegistrationAndReconciliation(t *testing.T) {
	ctx := context.Background()
	s, store, _, _ := newTestEnv(t, core.ModeLive)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
	start, err := s.startCLIEnvironment(ctx, "new cli")
	if err != nil {
		t.Fatal(err)
	}
	retry, err := s.startCLIEnvironment(ctx, "new cli")
	if err != nil || retry != start {
		t.Fatalf("start retry = %+v, %v", retry, err)
	}
	checkStatus := func(want string, revision int) {
		t.Helper()
		got, err := s.cliEnvironmentStatus(ctx, start.EnvironmentID)
		if err != nil || got.Status != want || got.LoginRevision != revision || got.ExpiresAt != start.ExpiresAt {
			t.Fatalf("terminal status = %+v, %v; want %s revision %d", got, err, want, revision)
		}
	}
	checkStatus("pending", 0)
	out, err := s.completeCLIEnvironment(ctx, start.EnvironmentID)
	if err != nil || out.Status != "login_required" {
		t.Fatalf("pending = %+v, %v", out, err)
	}
	dir, finish, err := BeginCLIProfileLogin(ctx, store, s.settings.DataDir, start.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := BeginCLIProfileLogin(ctx, store, s.settings.DataDir, start.EnvironmentID); !errors.Is(err, ErrConflict) {
		t.Fatal("admitted another terminal", err)
	}
	checkStatus("authenticating", 1)
	identity := "Email: Test@example.test\nScopes:\n - https://www.googleapis.com/auth/colaboratory\n - https://www.googleapis.com/auth/userinfo.email"
	writeCLIReply(t, dir, "whoami", identity)
	writeCLIReply(t, dir, "usage", "Current balance: 42.15 compute units\nUsage rate: 1.96/hr\nActive assignments: 1")
	writeCLIReply(t, dir, "sessions", "[test-session] test-endpoint | Hardware: T4 | Shape: Normal | Variant: GPU")
	out, err = s.completeCLIEnvironment(ctx, start.EnvironmentID)
	if err != nil || out.Status != "login_required" {
		t.Fatalf("terminal still owns login = %+v, %v", out, err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	checkStatus("pending", 1)
	out, err = s.completeCLIEnvironment(ctx, start.EnvironmentID)
	if err != nil || out.Status != "registered" || !strings.Contains(out.Message, "已同步") {
		t.Fatalf("registered = %+v, %v", out, err)
	}
	checkStatus("registered", 1)
	acc, err := s.GetAccount(ctx, out.AccountID)
	if err != nil || !acc.CLIManaged || !acc.CUBalanceReported || !acc.HasCredentials || acc.CUBalance != 42.15 {
		t.Fatalf("account = %+v, %v", acc, err)
	}
	var encrypted, sessionName string
	if err := store.SQL.QueryRow("SELECT credentials_encrypted FROM accounts WHERE id=?", acc.ID).Scan(&encrypted); err != nil || encrypted != "" {
		t.Fatalf("unexpected managed account credentials, err=%v", err)
	}
	if err := store.SQL.QueryRow("SELECT cli_session_name FROM pool_nodes WHERE account_id=? AND colab_endpoint='test-endpoint'", acc.ID).Scan(&sessionName); err != nil || sessionName != "test-session" {
		t.Fatal(sessionName, err)
	}
	// S53-P2-31：已注册的原生 CLI 环境允许通过终端原地刷新登录态（保持 registered 状态并持租约互斥）。
	refreshDir, refreshFinish, err := BeginCLIProfileLogin(ctx, store, s.settings.DataDir, start.EnvironmentID)
	if err != nil || refreshDir != dir {
		t.Fatalf("已注册原生 CLI 环境应允许终端原地刷新: dir=%q err=%v", refreshDir, err)
	}
	if _, _, dupErr := BeginCLIProfileLogin(ctx, store, s.settings.DataDir, start.EnvironmentID); !errors.Is(dupErr, ErrConflict) {
		_ = refreshFinish()
		t.Fatalf("已注册原生 CLI 环境终端刷新并发二次进入应被租约锁拦截: %v", dupErr)
	}
	checkStatus("registered", 2)
	if err := refreshFinish(); err != nil {
		t.Fatal(err)
	}

	writeCLIReply(t, dir, "sessions", "[colab] No active sessions found on server.")
	if _, err := s.SyncAccount(ctx, acc.ID, "test"); err == nil {
		t.Fatal("accepted incomplete cloud list")
	}
	var count int
	if err := store.SQL.QueryRow("SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND status='running'", acc.ID).Scan(&count); err != nil || count != 1 {
		t.Fatal("active assignment removed", count, err)
	}
	writeCLIReply(t, dir, "usage", "Current balance: 42.15 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
	if _, err := store.SQL.Exec("UPDATE pool_nodes SET created_at='2000-01-01' WHERE account_id=?", acc.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if err := store.SQL.QueryRow("SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND status='stopped' AND verified_stopped=1", acc.ID).Scan(&count); err != nil || count != 1 {
		t.Fatal("verified disappearance not reconciled", count, err)
	}
	writeCLIReply(t, dir, "whoami", strings.Replace(identity, "Test@example.test", "foreign@example.test", 1))
	if _, err := s.SyncAccount(ctx, acc.ID, "test"); !errors.Is(err, ErrConflict) {
		t.Fatal("accepted different identity", err)
	}
}

func TestCLIEnvironmentConcurrentIdentityAndExpiry(t *testing.T) {
	ctx := context.Background()
	s, store, _, _ := newTestEnv(t, core.ModeLive)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
	ids := make([]string, 2)
	for i := range ids {
		start, err := s.startCLIEnvironment(ctx, fmt.Sprintf("new-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = start.EnvironmentID
		dir, err := checkedCLIProfile(s.settings.DataDir, ids[i])
		if err != nil {
			t.Fatal(err)
		}
		writeCLIReply(t, dir, "whoami", "Email: same@example.test\nScopes: https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email")
	}
	var wg sync.WaitGroup
	results := make([]CLIEnvironmentCompletion, len(ids))
	errs := make([]error, len(ids))
	for i := range ids {
		wg.Add(1)
		go func() { defer wg.Done(); results[i], errs[i] = s.completeCLIEnvironment(ctx, ids[i]) }()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || results[0].AccountID != results[1].AccountID || results[0].Status == results[1].Status || results[0].AccountID == "" {
		t.Fatalf("results=%+v err=%v", results, errs)
	}
	owner := results[0].AccountID
	dir, err := s.ManagedCLIProfile(ctx, owner)
	if err != nil || dir == "" {
		t.Fatal(dir, err)
	}
	// Old imports may have a cli_profile_dir value but still use their original authorization.
	legacy, err := s.CreateAccount(ctx, AccountCreateInput{Alias: "legacy", Email: "legacy@example.test", Tier: "free"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec("UPDATE accounts SET cli_profile_dir=? WHERE id=?", dir, legacy.ID); err != nil {
		t.Fatal(err)
	}
	got, err := s.ManagedCLIProfile(ctx, legacy.ID)
	if err != nil || got != "" {
		t.Fatal("legacy wrongly claimed", err)
	}
	expired, err := s.startCLIEnvironment(ctx, "expired")
	if err != nil {
		t.Fatal(err)
	}
	activeDir, finish, err := BeginCLIProfileLogin(ctx, store, s.settings.DataDir, expired.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	s.clock = func() time.Time { return time.Now().Add(time.Hour) }
	if _, err := s.completeCLIEnvironment(ctx, expired.EnvironmentID); !errors.Is(err, ErrConflict) {
		t.Fatal("expired environment accepted", err)
	}
	if _, err := os.Stat(activeDir); err != nil {
		t.Fatal("expired active terminal's home removed", err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	if err := s.cleanupCLIEnvironments(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.settings.DataDir, "cli_profiles", expired.EnvironmentID)); !os.IsNotExist(err) {
		t.Fatal("expired directory remains", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("registered account directory removed", err)
	}
	if _, _, err := BeginCLIProfileLogin(ctx, store, s.settings.DataDir, "../escape"); !errors.Is(err, ErrNotFound) {
		t.Fatal("accepted invalid id", err)
	}
}

func TestMissingCLIExplainsHowToFinishInstallation(t *testing.T) {
	t.Setenv("COLAB_NEXUS_CLI_BIN", filepath.Join(t.TempDir(), "missing-cli"))
	_, err := cliExecutable()
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("缺少可执行文件应报告输入错误，实际为 %v", err)
	}
	hints := []string{"COLAB_NEXUS_CLI_BIN"}
	switch runtime.GOOS {
	case "windows":
		hints = []string{"统一启动器", "自动", "WSL2"}
		if strings.Contains(err.Error(), "输入 W") || strings.Contains(err.Error(), "云卡.exe") {
			t.Fatal("仍然要求用户在控制台输入命令或切换到另一个程序")
		}
	case "linux":
		hints = []string{"colab-fleet --install-cli"}
	}
	for _, hint := range hints {
		if !strings.Contains(err.Error(), hint) {
			t.Fatalf("缺少适用于 %s 的恢复步骤 %q：%s", runtime.GOOS, hint, err)
		}
	}
}
