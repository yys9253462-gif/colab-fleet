package accounts

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestR35VerifyLoginAndReclaim(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "https_proxy", "http_proxy", "all_proxy"} {
		t.Setenv(k, "")
	}
	svc, store, _, _ := newTestEnv(t, core.ModeLive)
	ctx := t.Context()
	for i, name := range []string{"pending", "authenticating", "stale"} {
		e, err := svc.startCLIEnvironment(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(svc.settings.DataDir, "cli_profiles", e.EnvironmentID)
		if i == 0 {
			t.Setenv("COLAB_NEXUS_CLI_PROFILE_DIR", dir)
			if st := svc.VerifyCLIProfile(ctx); st.Status != "login_required" {
				t.Errorf("缺登录态 %v", st.Status)
			}
		}
		status := "pending"
		if i > 0 {
			status = "authenticating"
		}
		if _, err := store.SQL.Exec("UPDATE cli_account_environments SET result_status=?,expires_at=? WHERE id=?", status, formatISOUTC(svc.now().Add(30*time.Second)), e.EnvironmentID); err != nil {
			t.Fatal(err)
		}
		if i == 2 {
			if _, err := svc.StartCLIWebLogin(ctx, e.EnvironmentID, false); !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
		}
		next, err := svc.startCLIEnvironment(ctx, name)
		if err != nil || next.EnvironmentID == e.EnvironmentID {
			t.Errorf("临期环境重复使用 %s %v", name, err)
		}
	}
}

func TestR35StorageRoleAndAllPoolDeletion(t *testing.T) {
	ctx := t.Context()
	svc, d, _, _ := newTestEnv(t, core.ModeLive)
	makeAcc := func(alias, role string, storage *string) *AccountOut {
		a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: alias, Email: alias + "@example.invalid", Role: role, StorageAccountID: storage}, "test")
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	storage := makeAcc("shared", "storage", nil)
	makeAcc("linked", "compute", &storage.ID)
	role := "compute"
	if _, err := svc.UpdateAccount(ctx, storage.ID, AccountUpdateInput{Role: &role}, "test"); !errors.Is(err, ErrConflict) {
		t.Errorf("未阻断有引用的降级 %v", err)
	}
	if _, err := d.SQL.Exec("INSERT INTO racer_tasks(id,name,created_at,mode) VALUES('fixture','test','','simulation')"); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteAccount(ctx, makeAcc("unrelated", "compute", nil).ID, "test"); err != nil {
		t.Error("其他模式误拦", err)
	}
	if _, err := d.SQL.Exec("UPDATE racer_tasks SET mode='live'"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"storage", "frozen", "paused", "expired"} {
		r := "compute"
		if name == "storage" {
			r = "storage"
		}
		a := makeAcc(name, r, nil)
		if name != "storage" {
			if _, err := d.SQL.Exec("UPDATE accounts SET status=? WHERE id=?", name, a.ID); err != nil {
				t.Fatal(err)
			}
		}
		if err := svc.DeleteAccount(ctx, a.ID, "test"); err != nil {
			t.Errorf("误拦 %s %v", name, err)
		}
	}
	if err := svc.DeleteAccount(ctx, makeAcc("busy", "compute", nil).ID, "test"); !errors.Is(err, ErrConflict) {
		t.Error("漏拦抢卡号", err)
	}
}

func TestR35TransferMultipleBatches(t *testing.T) {
	s, d, _, _ := newTestEnv(t, core.ModeLive)
	b := transferBatch{GrantedCU: 800000, RemainingCU: 700000, GrantedAt: formatISOUTC(s.now()), ExpiresAt: formatISOUTC(s.now().Add(time.Hour))}
	a := transferAccount{Alias: "many", Email: "many@example.invalid", Role: "compute", CUBalance: 1400000, CUTotalGranted: 1600000, Batches: []transferBatch{b, b}}
	out, _, err := s.importTransferRows(t.Context(), []transferAccount{a})
	if err != nil || out.Created != 1 {
		t.Fatalf("多批次合法余额导入失败 %v %+v", err, out)
	}
	var balance, granted float64
	if err := d.SQL.QueryRow("SELECT cu_balance,cu_total_granted FROM accounts WHERE email=?", a.Email).Scan(&balance, &granted); err != nil || balance != a.CUBalance || granted != a.CUTotalGranted {
		t.Fatal("累计额错误")
	}
	a.Batches[0].GrantedCU = MaxSingleBatchGrantedCU + 1
	if err := s.prepareTransferAccount(t.Context(), a, &preparedTransferAccount{}); err == nil {
		t.Error("超限单批被放行")
	}
}

func TestR35ManagedWebRepair(t *testing.T) {
	ctx := t.Context()
	cfg := colab.OAuthConfig{ClientID: "fixture-id", ClientSecret: "fixture-current", ClientType: "web", RedirectURI: "https://site.invalid/callback"}
	f := &bindingOAuthFixture{email: "web@example.invalid", subject: "fixture-subject", scope: colab.DefaultGoogleScopes, token: "fixture-access"}
	svc, d, _, _ := newTestEnv(t, core.ModeLive, WithOAuthConfigOverride(cfg), WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return f, nil }))
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "managed", Email: f.email, CredentialsJSON: map[string]any{"client_id": cfg.ClientID, "access_token": "fixture-valid", "refresh_token": "fixture-old", "expires_at": formatISOUTC(svc.now().Add(time.Hour))}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	profile := "cli-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	dir := filepath.Join(svc.settings.DataDir, "cli_profiles", profile)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := colab.WriteCLIWebADC(dir, cfg.ClientID, "fixture-previous", "fixture-old"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"INSERT INTO cli_account_environments(id,alias,expires_at,result_status,account_id) VALUES('" + profile + "','x','','registered',?)", "UPDATE accounts SET cli_profile_dir='" + profile + "' WHERE id=?", "INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES(?,'live','web@example.invalid')"} {
		if _, err := d.SQL.Exec(q, acc.ID); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		b, err := os.ReadFile(filepath.Join(dir, "web-adc.json"))
		if err != nil || !strings.Contains(string(b), want) {
			t.Errorf("网页凭据未自动修复 %v", err)
		}
	}
	if _, _, _, err := svc.EnsureAccountAccess(ctx, acc.ID); err != nil {
		t.Fatal(err)
	}
	check(cfg.ClientSecret)
	// 目录被命令行读操作占用时，若凭据已经一致，读取访问令牌不需要重写 ADC。
	readLease, gotLease, err := colab.TryCLIEnvironmentLease(filepath.Join(dir, ".nexus-operation.lock"))
	if err != nil || !gotLease {
		t.Fatal(err)
	}
	if _, _, _, err := svc.EnsureAccountAccess(ctx, acc.ID); err != nil {
		t.Errorf("凭据一致却仍请求独占写锁 %v", err)
	}
	readLease.Close()
	svc.oauthConfigOverride.ClientSecret = "fixture-next"
	if _, err := svc.ManagedCLIProfile(ctx, acc.ID); err != nil {
		t.Fatal(err)
	}
	check("fixture-next")
	start, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{ReauthorizeAccountID: acc.ID}, "test")
	if err != nil {
		t.Fatal(err)
	}
	lease, ok, err := colab.TryCLIEnvironmentLease(filepath.Join(dir, ".nexus-operation.lock"))
	if err != nil || !ok {
		t.Fatal(err)
	}
	defer lease.Close()
	result, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: start.SessionID, State: start.State, Code: "https://site.invalid/callback?code=fixture-code&state=" + start.State}, "test")
	if err != nil || result == nil || !result.OK || !strings.Contains(result.Message, "自动重试") {
		t.Fatalf("授权已保存时应提示自动重试 %v", err)
	}
	lease.Close()
	if _, _, _, err := svc.EnsureAccountAccess(ctx, acc.ID); err != nil {
		t.Fatal(err)
	}
	check("fixture-refresh")
	svc.oauthConfigOverride.ClientType = "desktop"
	svc.oauthConfigOverride.ClientSecret = ""
	svc.oauthConfigOverride.RedirectURI = "http://127.0.0.1:8099/callback"
	if _, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{ReauthorizeAccountID: acc.ID}, "test"); !errors.Is(err, ErrOAuthConfigMissing) {
		t.Errorf("未拦截网页账号使用桌面客户端 %v", err)
	}
}
