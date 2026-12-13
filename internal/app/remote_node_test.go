package app

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestRemoteModelSlugMustResolveExactlyOnce(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeLive)
	b := &colabRuntimeBridge{store: a.Store}
	check := func(slugs, want []string) {
		t.Helper()
		got, err := b.resolveObservedModels(t.Context(), slugs)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("只读云端模型期望 %v，实际 %v", want, got)
		}
	}
	check([]string{"MiniMaxAI_MiniMax-H3", "unknown"}, []string{"MiniMaxAI/MiniMax-H3"})
	_, err := a.Store.SQL.Exec(`INSERT INTO recipes(id, name,category,description,model_repo,created_at,updated_at) VALUES
 ('uniq','合成','chat','','Fixture/Model',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
 ('dup','重复','chat','','Fixture/Model',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
 ('shared-a','同目录甲','chat','','Unit_Test/Model',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
 ('shared-b','同目录乙','chat','','Unit/Test_Model',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	if err != nil {
		t.Fatal(err)
	}
	check([]string{"Fixture_Model", "Fixture_Model", "Unit_Test_Model", "Fixture_Model_mismatch"}, []string{"Fixture/Model"})
}

func TestRemoteObservationUsesManagedWebADCWithMatchingIdentity(t *testing.T) {
	ctx := t.Context()
	a := newTestApp(t, core.RoleAll, core.ModeLive)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
	const id = "web-account"
	const env = "cli-0000000000000000000000000000000b"
	dir := filepath.Join(a.Settings.DataDir, "cli_profiles", env)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []string{"web-adc.json", "fixture-sessions", "fixture-command-log"} {
		if err := os.WriteFile(filepath.Join(dir, fixture), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	_, err = a.Store.SQL.ExecContext(ctx, `INSERT INTO accounts (id,alias,email,tier,role,status,cli_profile_dir,created_at,updated_at)
 VALUES (?, '网页登录','cli-fixture@example.invalid','pro','compute','active',?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`, id, env)
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.Store.SQL.ExecContext(ctx, `INSERT INTO cli_account_environments(id,alias,account_id,result_status,balance_synced,expires_at)
 VALUES (?,'网页登录',?,'registered',1,'2099-01-01T00:00:00Z')`, env, id)
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.Store.SQL.ExecContext(ctx, `INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES (?,'live','cli-fixture@example.invalid')`, id)
	if err != nil {
		t.Fatal(err)
	}
	b := newColabRuntimeBridge(a.Store, a.Vault, a.Accounts, a.Tunnels)
	if native, err := b.accountCLI(ctx, id); err != nil || native != nil {
		t.Fatal("网页授权不能走原生命令行操作")
	}
	profile, err := b.observationCLI(ctx, id)
	if err != nil || profile == nil || !profile.UsesWebADC() {
		t.Fatalf("网页授权未进入受管只读路径：%v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture-email"), []byte("different@example.invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if other, err := b.observationCLI(ctx, id); err == nil || other != nil {
		t.Fatal("身份不符时仍允许查询异地实例")
	}
	trace, err := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
	if err != nil || string(trace) != "whoami\nwhoami\n" {
		t.Fatal("网页授权应按当前登录身份逐次核对")
	}
}
