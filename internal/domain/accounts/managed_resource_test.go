package accounts

import (
	"context"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type managedAccountFixture struct{ stagedSyncResponse }

func (managedAccountFixture) GetAssignment(context.Context, string, string) (*colab.ListedAssignment, error) {
	return nil, nil
}
func managedAccount(t *testing.T, svc *Service, alias string) string {
	t.Helper()
	acc, err := svc.CreateAccount(t.Context(), AccountCreateInput{Alias: alias, Email: alias + "@example.invalid", Role: "compute", Tier: "pro", CUBalance: 120, CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "colab_api": "public_v1beta"}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return acc.ID
}
func TestSyncPreservesMeasuredA100AndUnchangedToken(t *testing.T) {
	api := &managedAccountFixture{stagedSyncResponse{unavailable: true, nodes: []colab.ListedAssignment{{Endpoint: "kept", Accelerator: "A100"}}}}
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) { return api, nil }))
	id := managedAccount(t, svc, "test")
	for _, ep := range []string{"kept", "gone"} {
		if _, err := store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,source_type,gpu_type,vram_total_gb,cu_per_hour,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at,proxy_token_expires_at)
 VALUES(?,?,?,'colab','A100-80GB',79.18,13.08,'running',?,'live','2024-01-01','2024-01-01','2024-01-01','2026-01-01')`, ep, ep, id, ep); err != nil {
			t.Fatal(err)
		}
	}
	var invalidated []string
	svc.SetOnNodeInvalidated(func(id string) { invalidated = append(invalidated, id) })
	if _, err := svc.SyncAccount(t.Context(), id, "test"); err != nil {
		t.Fatal(err)
	}
	var gpu, expiry string
	var vram, rate float64
	if err := store.Reader().QueryRow("SELECT gpu_type,vram_total_gb,COALESCE(proxy_token_expires_at,''),(SELECT burn_rate_per_hour FROM accounts WHERE id=?) FROM pool_nodes WHERE id='kept'", id).Scan(&gpu, &vram, &expiry, &rate); err != nil {
		t.Fatal(err)
	}
	if gpu != "A100-80GB" || vram != 79.18 || expiry != "2026-01-01" {
		t.Errorf("已测型号、显存或过期时间被覆盖：%s %.2f %s", gpu, vram, expiry)
	}
	if rate != 13.08 {
		t.Errorf("余额不可用时未重算燃速 %f", rate)
	}
	if len(invalidated) != 1 || invalidated[0] != "gone" {
		t.Errorf("未在提交后清理消失节点 %v", invalidated)
	}
}
func TestDeleteAccountProtectsBillingAndCleansOwnedResources(t *testing.T) {
	svc, store, _, _ := newTestEnv(t, core.ModeLive)
	id, other := managedAccount(t, svc, "owner"), managedAccount(t, svc, "other")
	profile := "cli-" + strings.Repeat("a", 32)
	dir := filepath.Join(svc.settings.DataDir, "cli_profiles", profile)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []struct {
		sql  string
		args []any
	}{
		{"UPDATE accounts SET cli_profile_dir=? WHERE id=?", []any{profile, id}},
		{"INSERT INTO cli_account_environments(id,alias,expires_at,result_status,account_id) VALUES(?,'owner','2099','registered',?)", []any{profile, id}},
		{"UPDATE accounts SET storage_account_id=? WHERE id=?", []any{id, other}},
		{"INSERT INTO pool_nodes(id,name,account_id,source_type,gpu_type,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at) VALUES('active','active',?,'colab','T4-16GB','running','ep','live','2024','2024','2024')", []any{id}},
	} {
		if _, err := store.SQL.Exec(cmd.sql, cmd.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.DeleteAccount(t.Context(), id, "test"); !errors.Is(err, ErrConflict) {
		t.Errorf("存在活跃显卡仍可删除账号：%v", err)
	}
	if _, err := store.SQL.Exec("UPDATE pool_nodes SET status='stopped',verified_stopped=1"); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteAccount(t.Context(), id, "test"); !errors.Is(err, ErrConflict) {
		t.Fatalf("存储引用未拦截 %v", err)
	}
	if _, err := store.SQL.Exec("UPDATE accounts SET storage_account_id=NULL WHERE id=?", other); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteAccount(t.Context(), id, "test"); err != nil && !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("已注销的独占 CLI 环境未清理")
	}
	var n int
	if err := store.Reader().QueryRow("SELECT COUNT(*) FROM accounts WHERE storage_account_id=?", id).Scan(&n); err != nil || n != 0 {
		t.Errorf("残留存储账号引用 %d %v", n, err)
	}
}
