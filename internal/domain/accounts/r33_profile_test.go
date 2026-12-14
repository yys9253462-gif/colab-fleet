package accounts

import (
	"errors"
	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestR33AccountGuards(t *testing.T) {
	ctx := t.Context()
	svc, d, _, _ := newTestEnv(t, core.ModeLive)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "test", Email: "abcde@example.invalid"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := validateStorageBindingTx(ctx, d.SQL, &acc.ID, "other"); err == nil {
		t.Error("纯算力账号被绑定为存储号")
	}
	if _, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "big", Email: "big@example.invalid", CUBalance: MaxSingleBatchGrantedCU + 1}, "test"); err == nil {
		t.Error("超限初始余额")
	}
	if err := svc.prepareTransferAccount(ctx, transferAccount{Alias: "big", Email: "big@example.invalid", CUBalance: MaxSingleBatchGrantedCU + 1}, &preparedTransferAccount{}); err == nil {
		t.Error("超限导入余额")
	}
	if MaskEmail(acc.Email) != "ab***@example.invalid" {
		t.Error("账号快照掩码不一致")
	}
	var status huma.StatusError
	if !errors.As(mapAccountError(colab.ErrOAuthExchangeFailed), &status) || status.GetStatus() != 401 {
		t.Error("授权错误状态")
	}
	if _, err := d.SQL.Exec("INSERT INTO racer_tasks(id,name,created_at) VALUES('r','test','')"); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteAccount(ctx, acc.ID, "test"); !errors.Is(err, ErrConflict) {
		t.Errorf("抢卡中删号 %v", err)
	}
}
func TestR33ProfileLeaseAndExport(t *testing.T) {
	dir := t.TempDir()
	for _, rel := range []string{".config/python_keyring/keyring_pass.cfg", ".local/share/python_keyring/keyring_pass.cfg"} {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	files, err := readCLIProfileFiles(dir)
	if err != nil || len(files) != 1 {
		t.Errorf("同目标重复导出 %d %v", len(files), err)
	}
	lease, ok, err := colab.TryCLIEnvironmentLease(filepath.Join(dir, ".nexus-operation.lock"))
	if err != nil || !ok {
		t.Fatal(err)
	}
	defer lease.Close()
	if _, err := readCLIProfileFiles(dir); err == nil {
		t.Error("占用中导出")
	}
}
func TestR33WebRefreshIsolation(t *testing.T) {
	ctx := t.Context()
	cfg := colab.OAuthConfig{ClientID: "fixture-id", ClientSecret: "fixture-current", ClientType: "web"}
	var seen colab.OAuthConfig
	svc, d, _, _ := newTestEnv(t, core.ModeLive, WithOAuthConfigOverride(cfg), WithOAuthClientFactory(func(c colab.OAuthConfig, _ string) (OAuthAPI, error) { seen = c; return refreshFixture{}, nil }))
	for _, id := range []string{"other", cfg.ClientID} {
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: id, Email: id + "@example.invalid", CredentialsJSON: map[string]any{"client_id": id, "refresh_token": "fixture-old", "expires_at": formatISOUTC(svc.now().Add(-time.Hour))}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if id == "other" {
			if _, _, _, err := svc.EnsureAccountAccess(ctx, acc.ID); err != nil {
				t.Fatal(err)
			}
			if seen.ClientSecret != "" || seen.ClientID != "" {
				t.Error("跨客户端注入站点配置")
			}
			continue
		}
		profile := "cli-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		dir := filepath.Join(svc.settings.DataDir, "cli_profiles", profile)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := colab.WriteCLIWebADC(dir, id, "fixture-previous", "fixture-old"); err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{"INSERT INTO cli_account_environments(id,alias,expires_at,result_status,account_id) VALUES('" + profile + "','x','','registered',?)", "UPDATE accounts SET cli_profile_dir='" + profile + "' WHERE id=?", "INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES(?,'live','fixture-id@example.invalid')"} {
			if _, err := d.SQL.Exec(q, acc.ID); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := svc.reauthorizationTarget(ctx, d.SQL, acc.ID, core.ModeLive, false); err != nil {
			t.Errorf("定向重授权 %v", err)
		}
		if _, _, _, err := svc.EnsureAccountAccess(ctx, acc.ID); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "web-adc.json"))
		if err != nil || !strings.Contains(string(b), "fixture-current") || !strings.Contains(string(b), "rotated-fixture") {
			t.Errorf("网页授权未刷新 %v", err)
		}
	}
}
func TestR33PendingAndProxy(t *testing.T) {
	ctx := t.Context()
	svc, d, _, _ := newTestEnv(t, core.ModeLive)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
	e, err := svc.startCLIEnvironment(ctx, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SQL.Exec("UPDATE cli_account_environments SET expires_at=? WHERE id=?", formatISOUTC(svc.now().Add(40*time.Second)), e.EnvironmentID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.StartCLIWebLogin(ctx, e.EnvironmentID, false); err == nil {
		t.Fatal("应要求重建")
	}
	next, err := svc.startCLIEnvironment(ctx, "fixture")
	if err != nil || next.EnvironmentID == e.EnvironmentID {
		t.Errorf("复用临期环境 %v", err)
	}
	dir := filepath.Join(svc.settings.DataDir, "cli_profiles", next.EnvironmentID)
	writeCLIReply(t, dir, "whoami", "Email: test@example.invalid\nScopes: https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email\n")
	t.Setenv("COLAB_NEXUS_CLI_PROFILE_DIR", dir)
	t.Setenv("HTTPS_PROXY", "bad-proxy")
	if st := svc.VerifyCLIProfile(ctx); st.Status != "unavailable" {
		t.Errorf("非法代理降级 %s", st.Status)
	}
}
