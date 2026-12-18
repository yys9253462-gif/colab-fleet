package racer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func eligibilityTransferEnv(t *testing.T) (*accounts.Service, *db.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := db.Open(t.Context(), filepath.Join(dir, "test.db"), "")
	if err != nil {
		t.Fatal("临时库失败")
	}
	b := bus.NewMemoryBus()
	t.Cleanup(func() { _ = st.Close(); _ = b.Close() })
	return accounts.NewService(st, core.NewVaultWithSecret(filepath.Join(dir, "vault"), strings.Repeat("t", 36)), b, core.Settings{Mode: core.ModeLive, DataDir: dir, BillingReconcileIntervalSec: 900}, accounts.WithOAuthConfigOverride(colab.OAuthConfig{ClientID: "qa.invalid"})), st, dir
}
func requireEligibilityTransfer(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("合成样例创建失败 %T", err)
	}
}

// 仅离线运行 loadEligibleAccounts 查询，无申请任务、网络客户端或模拟卡。
func TestQAClaudeTransferEligibility(t *testing.T) {
	for _, name := range []string{"known-zero", "public-cli", "public", "native-positive"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			src, srcdb, dir := eligibilityTransferEnv(t)
			dst, dstdb, _ := eligibilityTransferEnv(t)
			input := accounts.AccountCreateInput{Alias: "sample", Email: "a@example.invalid", Role: "compute", Tier: "free"}
			public := strings.HasPrefix(name, "public")
			if public {
				input.CredentialsJSON = map[string]any{"mode": "live", "google_email": input.Email, "colab_api": "public_v1beta"}
			}
			if name == "native-positive" {
				input.CUBalance = 100
			}
			a, err := src.CreateAccount(ctx, input, "test")
			requireEligibilityTransfer(t, err)
			if public {
				_, err = srcdb.SQL.Exec("INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES(?,'live',?)", a.ID, input.Email)
				requireEligibilityTransfer(t, err)
			}
			if name != "public" {
				id := "cli-" + strings.Repeat("3", 32)
				p := filepath.Join(dir, "cli_profiles", id)
				requireEligibilityTransfer(t, os.MkdirAll(p, 0700))
				requireEligibilityTransfer(t, os.Chmod(p, 0700))
				requireEligibilityTransfer(t, os.WriteFile(filepath.Join(p, "settings.json"), []byte("{}"), 0600))
				krDir := filepath.Join(p, ".local", "share", "python_keyring")
				requireEligibilityTransfer(t, os.MkdirAll(krDir, 0700))
				requireEligibilityTransfer(t, os.WriteFile(filepath.Join(krDir, "keyring_pass.cfg"), []byte("[colab]\ntoken = FAKE-KEYRING-TEST-ONLY\n"), 0600))
				_, err = srcdb.SQL.Exec("INSERT INTO cli_account_environments(id,alias,account_id,expires_at,result_status,balance_synced) VALUES(?,?,?,'2026-01-01','registered',?)", id, id, a.ID, !public)
				requireEligibilityTransfer(t, err)
				_, err = srcdb.SQL.Exec("UPDATE accounts SET cli_profile_dir=? WHERE id=?", id, a.ID)
				requireEligibilityTransfer(t, err)
			}
			exported, err := src.ExportCredentials(ctx, "", "test")
			requireEligibilityTransfer(t, err)
			restored, err := dst.ImportCredentials(ctx, accounts.CredentialImportInput{Bundle: exported.Bundle}, "test")
			requireEligibilityTransfer(t, err)
			if restored.Created != 1 {
				t.Fatal("恢复失败")
			}
			probe := func(st *db.Store, id string, all, zero bool) int {
				ids := []string{id}
				if all {
					ids = nil
				}
				accepted, _, err := (&Service{store: st}).loadEligibleAccounts(ctx, "live", ids, zero, new(int), nil, 1)
				requireEligibilityTransfer(t, err)
				return len(accepted)
			}
			check := func(label string, all, zero bool, want int) {
				before := probe(srcdb, a.ID, all, zero)
				after := probe(dstdb, restored.Items[0].AccountID, all, zero)
				if before != want || after != want {
					t.Errorf("迁移前后 %s 入选账号数 %d→%d", label, before, after)
				}
			}
			// 公开授权账号解除单选限制后同样参与普通全池，0 CU T4 仍严格限制为已同步 0 CU 的官方 CLI 账号。
			expect := map[string][3]int{
				"known-zero":      {0, 0, 1},
				"public-cli":      {1, 1, 0},
				"public":          {1, 1, 0},
				"native-positive": {1, 1, 0},
			}[name]
			check("普通全池", true, false, expect[0])
			check("单选", false, false, expect[1])
			check("0 CU T4", false, true, expect[2])
		})
	}
}
