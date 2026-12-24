package accounts

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

func TestDotCUConfirmExpiryRequiresExplicitAuthenticatedAccountDate(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	ctx := t.Context()
	svc, store, _, _ := newTestEnv(t, core.ModeSimulation, WithClock(func() time.Time { return now }))
	a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "legacy", Email: "dot-old@example.invalid", Role: "compute", CUBalance: 30}, "test")
	if err != nil {
		t.Fatal(err)
	}
	other, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "other", Email: "dot-other@example.invalid", Role: "compute"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	expiry := now.Add(24 * time.Hour).Format(time.RFC3339)
	var batch string
	if err := store.Reader().QueryRow("SELECT id FROM cu_batches WHERE account_id=?", a.ID).Scan(&batch); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec("UPDATE cu_batches SET expires_at=?,expiry_confirmed=0 WHERE id=?", expiry, batch); err != nil {
		t.Fatal(err)
	}
	now = now.Add(48 * time.Hour)
	if _, err := svc.ListBatches(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	dotAssertCU(t, store, a.ID, 30, 30)
	authSvc := auth.NewService(store, 24)
	token, _, err := authSvc.SetupAdmin(ctx, "FAKE-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	api := humachi.New(router, huma.DefaultConfig("CU expiry fixture", "test"))
	RegisterRoutes(api, svc, authSvc)
	post := func(account, date, authToken string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]string{"expires_at": date})
		req := httptest.NewRequest(http.MethodPost, "/api/accounts/"+account+"/batches/"+batch+"/confirm-expiry", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if authToken != "" {
			req.Header.Set("Authorization", "Bearer "+authToken)
		}
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		return out
	}
	if r := post(a.ID, expiry, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("auth=%d", r.Code)
	}
	if r := post(other.ID, expiry, token); r.Code != http.StatusNotFound {
		t.Fatalf("ownership=%d", r.Code)
	}
	if r := post(a.ID, "2026-12-20T01:00:00Z", token); r.Code < 400 {
		t.Fatalf("earlier date accepted: %d", r.Code)
	}
	if r := post(a.ID, "2026-12-21", token); r.Code < 400 {
		t.Fatalf("missing zone accepted: %d", r.Code)
	}
	dotAssertCU(t, store, a.ID, 30, 30)
	for i := 0; i < 2; i++ {
		if r := post(a.ID, expiry, token); r.Code != http.StatusOK {
			t.Fatalf("confirmation %d: %d %s", i, r.Code, r.Body.String())
		}
	}
	dotAssertCU(t, store, a.ID, 0, 30)
	if r := post(a.ID, now.Add(time.Hour).Format(time.RFC3339), token); r.Code != http.StatusConflict {
		t.Fatalf("overwriting confirmed expiry=%d", r.Code)
	}
	var n int
	if err := store.Reader().QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action='account.batch_expiry_confirmed' AND resource=?", a.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("confirmation written %d times", n)
	}
	// A manually confirmed deadline is a local attribution boundary, not
	// independent evidence of a provider grant or expiry.
	_, markers, _, err := svc.planAudit(ctx, a.ID, now.Add(-time.Second), now.Add(time.Second), false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, marker := range markers {
		if marker.uncertain && marker.at.Equal(now) {
			found = true
		}
	}
	if !found {
		t.Fatal("manual expiry confirmation missing from uncertain balance interval evidence")
	}

}
