package ledger

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestOnboardingReadsProgressWhileWriterIsBusy(t *testing.T) {
	e := newLedgerTestEnv(t)
	steps := []string{"account"}
	step := 2
	if _, err := e.svc.UpdateOnboarding(t.Context(), UpdateOnboardingRequest{CurrentStep: &step, CompletedSteps: &steps}, "test"); err != nil {
		t.Fatal(err)
	}
	tx, err := e.store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE system_settings SET value_json='{}' WHERE key='onboarding_state'"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/settings/onboarding", nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	var state OnboardingStateOut
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &state) != nil || state.CurrentStep != step ||
		len(state.CompletedSteps) != 1 || state.CompletedSteps[0] != steps[0] {
		t.Fatalf("写入期间读取已保存进度，HTTP %d，步骤 %d，勾选数 %d", w.Code, state.CurrentStep, len(state.CompletedSteps))
	}
}

func TestOnboardingPreservesUnreadableProgress(t *testing.T) {
	for _, raw := range []string{"{", "null"} {
		t.Run(raw, func(t *testing.T) {
			e := newLedgerTestEnv(t)
			ctx := t.Context()
			if _, err := e.store.SQL.Exec("INSERT INTO system_settings(key,value_json,updated_at) VALUES('onboarding_state',?,'2026-12-11')", raw); err != nil {
				t.Fatal(err)
			}
			if _, err := e.svc.GetOnboarding(ctx); err == nil {
				t.Error("损坏的已有进度被当作新的清单")
			}
			dismiss := true
			if _, err := e.svc.UpdateOnboarding(ctx, UpdateOnboardingRequest{Dismissed: &dismiss}, "test"); err == nil {
				t.Error("读取失败后仍保存了默认清单")
			}
			var after string
			if err := e.store.Reader().QueryRow("SELECT value_json FROM system_settings WHERE key='onboarding_state'").Scan(&after); err != nil || after != raw {
				t.Fatalf("无法读取的原始记录已被改变：%v", err)
			}
		})
	}
}
