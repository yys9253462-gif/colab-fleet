package ledger

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRestoreAndExportLimits(t *testing.T) {
	e := newLedgerTestEnv(t)
	ctx := t.Context()
	if _, err := e.store.SQL.Exec("INSERT INTO accounts(id,alias,email,cli_profile_dir,created_at,updated_at) VALUES('a','acct','fixture@example.invalid','prof','2025','2025')"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec("INSERT INTO cli_account_environments(id,alias,expires_at,result_status,account_id) VALUES('prof','acct','2099','registered','a')"); err != nil {
		t.Fatal(err)
	}
	snap, err := e.svc.ExportBackup(ctx, "test")
	if err != nil || len(snap.AccountsSummary) != 1 || !snap.AccountsSummary[0].HasCredentials {
		t.Error("CLI 账号凭据标记丢失", err)
	}
	s := RedactedBackupSnapshot{Redacted: true, Settings: &BackupSettingsSection{SiteTitle: strings.Repeat("星", 61)}}
	if _, err := e.svc.RestoreBackup(ctx, s, "test"); !errors.Is(err, ErrInvalidLedgerInput) {
		t.Error("超长标题未拒绝", err)
	}
	s.Settings = nil
	rec := BackupCustomRecipeItem{ID: "r", Name: "fixture", EstimatedVRAMGB: 1, EstimatedDiskGB: 1}
	for i := 0; i < MaxBackupRecipes; i++ {
		rec.ID = fmt.Sprintf("r%d", i)
		s.CustomRecipes = append(s.CustomRecipes, rec)
	}
	if _, err := e.svc.RestoreBackup(ctx, s, "test"); err != nil {
		t.Fatal(err)
	}
	rec.ID = "overflow"
	s.CustomRecipes = []BackupCustomRecipeItem{rec}
	if _, err := e.svc.RestoreBackup(ctx, s, "test"); !errors.Is(err, ErrInvalidLedgerInput) {
		t.Error("合并超过上限未拒绝", err)
	}
}
func TestAlertLimitAndIndependentDelivery(t *testing.T) {
	e := newLedgerTestEnv(t)
	ctx := t.Context()
	hooks := make([]WebhookItem, 65)
	for i := range hooks {
		hooks[i] = WebhookItem{Name: fmt.Sprint("通道", i)}
	}
	if _, err := e.svc.encodeWebhooksForStorage(hooks, nil); !errors.Is(err, ErrInvalidLedgerInput) {
		t.Error("保存数量未限制")
	}
	var n atomic.Int32
	var timed atomic.Bool
	reached := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) == 2 {
			close(reached)
		}
		select {
		case <-reached:
		case <-time.After(time.Second):
			timed.Store(true)
		}
		w.WriteHeader(200)
	}))
	defer server.Close()
	e.svc.SetAllowPrivateWebhooksForTest(true)
	for i := range 2 {
		hooks[i].URL = server.URL
		hooks[i].Enabled = true
	}
	hooks = hooks[:2]
	if _, err := e.svc.UpdateSettings(ctx, UpdateSettingsRequest{Webhooks: &hooks}, "test"); err != nil {
		t.Fatal(err)
	}
	if sent := e.svc.DispatchAlert(ctx, "trial", "test", "test"); sent != 2 || timed.Load() {
		t.Fatalf("两通道未独立投递：%d", sent)
	}
}
func TestPreflightCooldownExpiryAndProxyPort(t *testing.T) {
	e := newLedgerTestEnv(t)
	now := time.Now().UTC()
	if _, err := e.store.SQL.Exec("INSERT INTO accounts(id,alias,email,status,created_at,updated_at) VALUES('a','a','a@example.invalid','cooldown','2025','2025')"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec("INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,expiry_confirmed) VALUES('b','a',25,25,'2025',?,1)", now.Add(time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if a, n, err := e.svc.preflightExpiry(t.Context(), now); err != nil || a != 25 || n != 1 {
		t.Errorf("漏计冷却账号：%g %d %v", a, n, err)
	}
	for _, url := range []string{"http://example.invalid:0", "http://example.invalid:65536", "http://example.invalid:", "http://example.invalid/\u0080"} {
		if validateProxyURL(url) == nil {
			t.Error("无效代理通过", url)
		}
	}
	for i, stamp := range []string{now.Format(time.DateOnly) + " 00:00:00", now.Format(time.DateOnly) + "T00:00:00.001Z"} {
		if _, err := e.store.SQL.Exec("INSERT INTO ledger_records(id,gpu_type,cu_consumed,mode,created_at) VALUES(?,'T4',1,'live',?)", i, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := e.svc.GetSummary(t.Context(), "live", 1); err != nil || out.TodayConsumedCU != 2 {
		t.Errorf("UTC 当天汇总：%g %v", out.TodayConsumedCU, err)
	}
}
