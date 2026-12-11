package ledger

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func seedSettingsSnapshot(t *testing.T, env *ledgerTestEnv) {
	t.Helper()
	if _, err := env.store.SQL.Exec(`INSERT INTO system_settings(key,value_json,updated_at) VALUES
		('runtime_mode','{"mode":"simulation"}','2026-01-02T00:00:00Z'),
		('mode','"live"','2026-01-02T00:00:00Z'),
		('site_title','"已提交站点"','2026-01-02T00:00:00Z')
		ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json, updated_at=excluded.updated_at`); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsReadCommittedViewWhileWriterIsBusy(t *testing.T) {
	env := newLedgerTestEnv(t)
	seedSettingsSnapshot(t, env)
	tx, err := env.store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE system_settings SET value_json=CASE key WHEN 'runtime_mode' THEN '"live"' ELSE '"未提交站点"' END
		WHERE key IN ('runtime_mode','site_title')`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/settings", nil)
	req.Header.Set("Authorization", "Bearer "+env.token)
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("已有后台写事务时读取设置返回 HTTP %d", rec.Code)
	}
	var settings SystemSettingsOut
	if err := json.Unmarshal(rec.Body.Bytes(), &settings); err != nil {
		t.Fatal(err)
	}
	if settings.Mode != "simulation" || settings.SiteTitle != "已提交站点" {
		t.Errorf("读取到了未提交的数据或错误模式：模式=%s，站点=%s", settings.Mode, settings.SiteTitle)
	}
}

func TestSettingsModeAndFieldsShareSnapshot(t *testing.T) {
	env := newLedgerTestEnv(t)
	seedSettingsSnapshot(t, env)
	// 原实现先查模式，再取时间并扫描其余设置；此处让一次完整提交落在两次读取之间。
	env.svc.SetNowFunc(func() time.Time {
		if _, err := env.store.SQL.Exec(`UPDATE system_settings SET value_json=CASE key WHEN 'runtime_mode' THEN '"live"' ELSE '"新站点"' END
			WHERE key IN ('runtime_mode','site_title')`); err != nil {
			t.Fatal(err)
		}
		return time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	})
	got, err := env.svc.GetSettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !((got.Mode == "simulation" && got.SiteTitle == "已提交站点") || (got.Mode == "live" && got.SiteTitle == "新站点")) {
		t.Errorf("返回混合了两次提交的设置，模式=%s，站点=%s", got.Mode, got.SiteTitle)
	}
}

func TestSettingsReadFailureDoesNotReportFallbackMode(t *testing.T) {
	env := newLedgerTestEnv(t)
	seedSettingsSnapshot(t, env)
	if err := env.store.ReadSQL.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := env.svc.GetSettings(t.Context()); err == nil {
		t.Fatalf("只读数据库不可用，却成功返回了模式 %q，真实已保存模式为 simulation", got.Mode)
	}
}

func TestSettingsRetainsRuntimeModeFormats(t *testing.T) {
	env := newLedgerTestEnv(t)
	for _, tc := range []struct {
		primary, legacy string
		fallback, want  core.RuntimeMode
	}{
		{`{"mode":"simulation"}`, `"live"`, core.ModeLive, core.ModeSimulation},
		{`"live"`, "simulation", core.ModeSimulation, core.ModeLive},
		{"invalid", `{"mode":"simulation"}`, core.ModeLive, core.ModeSimulation},
		{"", "simulation", core.ModeLive, core.ModeSimulation},
		{"", "", core.ModeSimulation, core.ModeSimulation},
		{"", "invalid", "", core.ModeLive},
	} {
		if _, err := env.store.SQL.Exec("DELETE FROM system_settings WHERE key IN ('runtime_mode','mode')"); err != nil {
			t.Fatal(err)
		}
		for k, v := range map[string]string{"runtime_mode": tc.primary, "mode": tc.legacy} {
			if v != "" {
				if _, err := env.store.SQL.Exec("INSERT INTO system_settings(key,value_json,updated_at) VALUES(?,?,'')", k, v); err != nil {
					t.Fatal(err)
				}
			}
		}
		env.svc.settings.Mode = tc.fallback
		got, err := env.svc.GetSettings(t.Context())
		if err != nil || got.Mode != string(tc.want) {
			t.Errorf("当前值=%q，旧键=%q，默认=%q，得到模式=%q，错误=%v", tc.primary, tc.legacy, tc.fallback, got.Mode, err)
		}
	}
}
