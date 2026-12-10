package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type webGrantFixture struct {
	consentFixture
	calls      atomic.Int32
	onExchange func()
}

func (f *webGrantFixture) BuildAuthURL(state, challenge, hint string) (string, error) {
	return "https://accounts.google.com/o/oauth2/v2/auth?" + url.Values{"state": {state}, "code_challenge": {challenge}}.Encode(), nil
}

func (f *webGrantFixture) ExchangeCode(ctx context.Context, code, verifier string) (*colab.TokenResponse, error) {
	f.calls.Add(1)
	if f.onExchange != nil {
		f.onExchange()
	}
	return f.consentFixture.ExchangeCode(ctx, code, verifier)
}

func TestCLIWebOAuthBrowserFlow(t *testing.T) {
	ctx := context.Background()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
	cfg := colab.OAuthConfig{ClientType: "web", ClientID: "fixture-id", ClientSecret: "fixture-secret", RedirectURI: "https://console.example.invalid/oauth/callback"}
	grant := &webGrantFixture{consentFixture: consentFixture{scope: colab.DefaultGoogleScopes, refresh: "fixture-refresh"}}
	s, store, _, _ := newTestEnv(t, core.ModeLive, WithOAuthConfigOverride(cfg), WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return grant, nil }))
	admin := auth.NewService(store, 24)
	token, _, err := admin.SetupAdmin(ctx, "FIXTURE-ONLY-ADMIN")
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	registerCLIWebOAuth(humachi.New(router, huma.DefaultConfig("cli web", "test")), s, admin)
	router.Get(colab.OAuthCallbackPath, s.OAuthCallback)
	post := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/accounts/cli/oauth/start", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("unrecognized"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous start=%d", rec.Code)
	}
	type browser struct {
		id, state string
		cookie    *http.Cookie
	}
	start := func() browser {
		t.Helper()
		rec := post(token)
		var out CLIWebOAuthStart
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("start=%d %s", rec.Code, rec.Body.String())
		}
		link, err := url.Parse(out.AuthURL)
		cookies := rec.Result().Cookies()
		if err != nil || link.Query().Get("code_challenge") == "" || len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteLaxMode || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("missing protected authorization")
		}
		return browser{out.SessionID, link.Query().Get("state"), cookies[0]}
	}
	callback := func(b browser, suffix string, cookie *http.Cookie) url.Values {
		t.Helper()
		req := httptest.NewRequest("GET", colab.OAuthCallbackPath+"?state="+url.QueryEscape(b.state)+"&"+suffix, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		location := rec.Header().Get("Location")
		if rec.Code != 303 || rec.Header().Get("Referrer-Policy") != "no-referrer" || rec.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(location, "/#/accounts?") || rec.Body.Len() != 0 || strings.Contains(location, "fixture-code") {
			t.Errorf("bad callback response %d %s", rec.Code, location)
			return nil
		}
		values, err := url.ParseQuery(strings.TrimPrefix(location, "/#/accounts?"))
		if err != nil {
			t.Error(err)
			return nil
		}
		return values
	}
	first := start()
	if out := callback(first, "code=fixture-code", nil); out.Get("cli_oauth") != "failed" || out.Has("cli_session") {
		t.Fatal("accepted foreign browser", out)
	}
	if _, err := s.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: first.id, State: first.state, Code: "fixture-code"}, "admin"); !errors.Is(err, ErrPKCEInvalid) {
		t.Fatal("generic exchange admitted web state", err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out := callback(first, "code=fixture-code", first.cookie)
			if out.Get("cli_oauth") != "registered" || out.Get("cli_session") != first.id {
				t.Errorf("parallel callback=%v", out)
			}
		}()
	}
	wg.Wait()
	if grant.calls.Load() != 1 {
		t.Fatalf("code exchanged %d times", grant.calls.Load())
	}
	list, err := s.ListAccounts(ctx)
	if err != nil || len(list.Items) != 1 {
		t.Fatal("account was not registered", err)
	}
	account := list.Items[0]
	if !account.CLIWebOAuth || !account.CLIManaged || account.CUBalanceReported || account.Alias != MaskEmail(account.Email) {
		t.Fatalf("wrong account view %+v", account)
	}
	profile, err := s.ManagedCLIProfile(ctx, account.ID)
	if err != nil || profile == "" {
		t.Fatal("missing CLI profile", err)
	}
	if native, err := s.NativeCLIProfile(ctx, account.ID); err != nil || native != "" {
		t.Fatal("web ADC incorrectly routed to legacy CLI", err)
	}
	if access, _, public, err := s.EnsureAccountAccess(ctx, account.ID); err != nil || access != "fixture-access" || !public {
		t.Fatal("missing website grant", err)
	}
	second := start()
	if out := callback(second, "code=fixture-code", first.cookie); out.Get("cli_oauth") != "failed" {
		t.Fatal("accepted another flow's cookie", out)
	}
	if out := callback(second, "code=fixture-code", second.cookie); out.Get("cli_oauth") != "already_registered" {
		t.Fatal("did not deduplicate", out)
	}
	denied := start()
	if out := callback(denied, "error=access_denied", denied.cookie); out.Get("cli_oauth") != "denied" {
		t.Fatal("denial lost", out)
	}
	if out := callback(denied, "code=fixture-code", denied.cookie); out.Get("cli_oauth") != "denied" {
		t.Fatal("denial replay consumed code", out)
	}
	expired := start()
	if _, err := store.SQL.Exec("UPDATE oauth_pkce_sessions SET expires_at='2000-01-01' WHERE session_id=?", expired.id); err != nil {
		t.Fatal(err)
	}
	if out := callback(expired, "code=fixture-code", expired.cookie); out.Get("cli_oauth") != "expired" {
		t.Fatal("accepted expired session", out)
	}
	rejected := start()
	grant.refresh = "fixture-bad-refresh"
	if out := callback(rejected, "code=fixture-code", rejected.cookie); out.Get("cli_oauth") != "failed" {
		t.Fatal("CLI rejected identity", out)
	}
	if out := callback(rejected, "code=fixture-code", rejected.cookie); out.Get("cli_oauth") != "failed" {
		t.Fatal("failed flow replay", out)
	}
	retry := start()
	grant.refresh = "fixture-refresh"
	if out := callback(retry, "code=fixture-code", retry.cookie); out.Get("cli_oauth") != "already_registered" {
		t.Fatal("could not retry failed registration", out)
	}
	revoked := start()
	grant.onExchange = func() {
		if _, err := store.SQL.Exec("UPDATE admin_sessions SET revoked=1 WHERE token_hash=?", core.HashToken(token)); err != nil {
			t.Error(err)
		}
	}
	if out := callback(revoked, "code=fixture-code", revoked.cookie); out.Get("cli_oauth") != "failed" {
		t.Fatal("revoked issuing administrator accepted", out)
	}
	if out := callback(first, "code=fixture-code", first.cookie); out.Get("cli_oauth") != "expired" {
		t.Fatal("revoked session read result", out)
	}
	if grant.calls.Load() != 5 {
		t.Fatalf("unexpected number of exchanges %d", grant.calls.Load())
	}
	root, err := os.ReadDir(filepath.Dir(profile))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range root {
		if entry.IsDir() && entry.Name() != filepath.Base(profile) {
			t.Fatalf("orphaned credential directory %s", entry.Name())
		}
	}
}
