package accounts

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func qaTransferProfile(t *testing.T, s *Service, store *db.Store, dir string, a *AccountOut, synced bool) {
	t.Helper()
	root, err := cliProfilesRoot(dir, true)
	qaTransferCheck(t, err)
	id := "cli-" + strings.Repeat("1", 32)
	p := filepath.Join(root, id)
	qaTransferCheck(t, os.Mkdir(p, 0700))
	qaTransferCheck(t, os.Chmod(p, 0700))
	qaTransferCheck(t, os.WriteFile(filepath.Join(p, "settings.json"), []byte("{}"), 0600))
	// 补齐真实命令行环境的非空假凭据占位文件，确保与生产导出关键凭据校验一致。
	keyringPath := filepath.Join(p, ".local", "share", "python_keyring", "keyring_pass.cfg")
	qaTransferCheck(t, os.MkdirAll(filepath.Dir(keyringPath), 0700))
	qaTransferCheck(t, os.WriteFile(keyringPath, []byte("[google_2Dcolab_2Dcli]\noauth_5ftoken = FAKE-QA-TRANSFER-TOKEN-TEST-ONLY\n"), 0600))
	_, err = store.SQL.Exec("INSERT INTO cli_account_environments (id, alias, expires_at, result_status, account_id, balance_synced) VALUES (?,?,?,'registered',?,?)", id, id, formatISOUTC(s.now()), a.ID, synced)
	qaTransferCheck(t, err)
	_, err = store.SQL.Exec("UPDATE accounts SET cli_profile_dir=? WHERE id=?", id, a.ID)
	qaTransferCheck(t, err)
}

func TestQAClaudeTransferOAuthOrigin(t *testing.T) {
	for _, cli := range []bool{false, true} {
		name := "web"
		if cli {
			name = "web-cli"
		}
		t.Run(name, func(t *testing.T) {
			src, store, dir := qaTransferEnv(t)
			dst, dest, _ := qaTransferEnv(t)
			a, err := src.CreateAccount(t.Context(), AccountCreateInput{Alias: "compute", Email: "compute@example.invalid", Role: "compute", CredentialsJSON: map[string]any{"google_email": "compute@example.invalid", "colab_api": "public_v1beta", "mode": "live"}}, "test")
			qaTransferCheck(t, err)
			if cli {
				qaTransferProfile(t, src, store, dir, a, false)
			}
			tx, err := store.SQL.Begin()
			qaTransferCheck(t, err)
			defer tx.Rollback()
			qaTransferCheck(t, (&oauthBinding{mode: core.ModeLive, subject: "synthetic-identity"}).register(t.Context(), tx, a.ID, a.Email))
			qaTransferCheck(t, tx.Commit())
			old, err := src.GetAccount(t.Context(), a.ID)
			qaTransferCheck(t, err)
			oldNative, err := src.NativeCLIProfile(t.Context(), old.ID)
			qaTransferCheck(t, err)
			e, err := src.ExportCredentials(t.Context(), "", "test")
			qaTransferCheck(t, err)
			if !e.IncludesOAuthClient {
				t.Error("迁移网页授权账号时应同时包含本站 OAuth 客户端")
			}
			got := qaTransferRestore(t, dst, CredentialImportInput{Bundle: e.Bundle})
			var mode, key, identity string
			err = dest.Reader().QueryRow("SELECT mode,email_key,google_subject_hash FROM google_account_bindings WHERE account_id=?", got.ID).Scan(&mode, &key, &identity)
			if err != nil || mode != "live" || key != a.Email || identity != (&oauthBinding{subject: "synthetic-identity"}).subjectHash() {
				t.Error("原网页授权身份未随账号恢复")
			}
			newNative, err := dst.NativeCLIProfile(t.Context(), got.ID)
			qaTransferCheck(t, err)
			if old.CLIWebOAuth != got.CLIWebOAuth || old.CUBalanceReported != got.CUBalanceReported || (oldNative != "") != (newNative != "") {
				t.Errorf("CLI网页授权 %t→%t，原生CLI %t→%t，已上报余额 %t→%t", old.CLIWebOAuth, got.CLIWebOAuth, oldNative != "", newNative != "", old.CUBalanceReported, got.CUBalanceReported)
			}
		})
	}
}

func TestQAClaudeTransferKnownZero(t *testing.T) {
	src, store, dir := qaTransferEnv(t)
	dst, _, _ := qaTransferEnv(t)
	a := qaTransferCreate(t, src, "compute", 0, nil)
	qaTransferProfile(t, src, store, dir, a, true)
	tx, err := store.SQL.Begin()
	qaTransferCheck(t, err)
	defer tx.Rollback()
	_, err = reconcileLiveCUBalanceTx(t.Context(), tx, a.ID, 0, 0, false, src.now())
	qaTransferCheck(t, err)
	qaTransferCheck(t, tx.Commit())
	old, err := src.GetAccount(t.Context(), a.ID)
	qaTransferCheck(t, err)
	got := qaTransferRestore(t, dst, qaTransferExport(t, src))
	if !old.CUBalanceReported || old.CUBalanceObserved == nil || old.CUBalanceObservedAt == nil {
		t.Fatal("原账号未记录已同步的 0 CU")
	}
	if !got.CUBalanceReported || got.CUBalanceObserved == nil || *got.CUBalanceObserved != 0 || got.CUBalanceObservedAt == nil || *old.CUBalanceObservedAt != *got.CUBalanceObservedAt {
		t.Errorf("余额 %.2f→%.2f，已上报 %t→%t，存在官方观测 %t→%t", old.CUBalance, got.CUBalance, old.CUBalanceReported, got.CUBalanceReported, old.CUBalanceObserved != nil, got.CUBalanceObserved != nil)
	}
}

// 旧版 v1 文件没有绑定表和观测元数据，不能单凭余额是 0 就标记为已同步。
func TestCredentialTransferLegacyOrigin(t *testing.T) {
	for _, name := range []string{"网页命令行", "原生命令行", "演练网页"} {
		t.Run(name, func(t *testing.T) {
			dst, db, _ := qaTransferEnv(t)
			a := transferAccount{Alias: name, Email: "legacy@example.invalid", Role: "compute", Tier: "free", Status: "active"}
			if name == "演练网页" {
				a.Credentials = map[string]any{"type": "simulation_oauth_pkce", "mode": "simulation"}
			} else {
				if name == "网页命令行" {
					a.CLIFiles = map[string]string{
						"settings.json": "e30=",
						"web-adc.json":  base64.StdEncoding.EncodeToString([]byte(`{"type":"authorized_user","refresh_token":"FAKE-LEGACY-WEB-TEST-ONLY"}`)),
					}
					a.Credentials = map[string]any{"colab_api": "public_v1beta", "mode": "live", "google_email": a.Email}
				} else {
					a.CLIFiles = map[string]string{
						"settings.json":                                "e30=",
						".local/share/python_keyring/keyring_pass.cfg": base64.StdEncoding.EncodeToString([]byte("[google_2Dcolab_2Dcli]\noauth_5ftoken = FAKE-LEGACY-NATIVE-TEST-ONLY\n")),
					}
				}
			}
			raw, err := plainTransfer(transferPayload{Accounts: []transferAccount{a}}, dst.now())
			qaTransferCheck(t, err)
			got := qaTransferRestore(t, dst, CredentialImportInput{Bundle: string(raw)})
			if name == "演练网页" {
				var mode string
				qaTransferCheck(t, db.Reader().QueryRow("SELECT mode FROM google_account_bindings WHERE account_id=?", got.ID).Scan(&mode))
				if mode != "simulation" || got.CLIManaged {
					t.Fatal("演练账号来源不符")
				}
				return
			}
			if !got.CLIManaged || got.CLIWebOAuth != (name == "网页命令行") || got.CUBalanceReported || got.CUBalanceObserved != nil {
				t.Fatal("旧文件的授权来源或未公开余额被错误恢复")
			}
		})
	}
}

func TestCredentialTransferConflictingIdentityRollback(t *testing.T) {
	dst, store, _ := qaTransferEnv(t)
	auth := transferOrigin{BindingMode: "live", SubjectHash: (&oauthBinding{subject: "synthetic"}).subjectHash()}
	a := transferAccount{Alias: "甲", Email: "same-a@example.invalid", Role: "compute", Tier: "free", Status: "active", transferOrigin: auth}
	first, err := plainTransfer(transferPayload{Accounts: []transferAccount{a}}, dst.now())
	qaTransferCheck(t, err)
	qaTransferRestore(t, dst, CredentialImportInput{Bundle: string(first)})
	a.Email = "same-b@example.invalid"
	a.Alias = "乙"
	raw, err := plainTransfer(transferPayload{Accounts: []transferAccount{a}}, dst.now())
	qaTransferCheck(t, err)
	out, err := dst.ImportCredentials(t.Context(), CredentialImportInput{Bundle: string(raw)}, "test")
	if err == nil && (out.Failed != 1 || out.Created != 0) {
		t.Error("另一个邮箱不能重复导入已绑定的 Google 身份")
	}
	var count int
	qaTransferCheck(t, store.Reader().QueryRow("SELECT count(*) FROM accounts").Scan(&count))
	if count != 1 {
		t.Errorf("绑定冲突后残留了 %d 条账号", count-1)
	}
}

// 历史官方余额和手工调整后的本地对账基准互相独立。
func TestCredentialTransferObservationBaseline(t *testing.T) {
	src, db, _ := qaTransferEnv(t)
	dst, store, _ := qaTransferEnv(t)
	a := qaTransferCreate(t, src, "compute", 12.125, nil)
	stamp := formatISOUTC(src.now())
	_, err := db.SQL.Exec(`UPDATE accounts SET last_cu_observed_at=?,last_cu_observed_balance=11.125,last_cu_observed_rate=1.5,
        last_cu_official_snapshot='{"current_balance":12.125,"observed_stop_ids":["sample-stop"]}' WHERE id=?`, stamp, a.ID)
	qaTransferCheck(t, err)
	in := qaTransferExport(t, src)
	if strings.Contains(in.Bundle, "sample-stop") {
		t.Fatal("迁移文件不应携带原服务器的停机流水")
	}
	got := qaTransferRestore(t, dst, in)
	if got.CUBalanceObserved == nil || *got.CUBalanceObserved != 12.125 || got.CUBalanceObservedAt == nil || *got.CUBalanceObservedAt != stamp {
		t.Fatal("历史官方快照金额或采样时刻不一致")
	}
	tx, err := store.Reader().Begin()
	qaTransferCheck(t, err)
	defer tx.Rollback()
	previous, err := previousBalanceObservation(t.Context(), tx, got.ID)
	qaTransferCheck(t, err)
	if previous.balance != 11.125 || previous.rate != 1.5 || len(previous.observedStopIDs) != 0 {
		t.Fatal("对账基准被官方快照覆盖，或混入旧服务器的停机流水")
	}
}
