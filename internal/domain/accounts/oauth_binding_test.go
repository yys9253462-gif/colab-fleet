package accounts

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type bindingOAuthFixture struct {
	OAuthAPI
	email, subject, scope, token string
}

func (f *bindingOAuthFixture) BuildAuthURL(string, string, string) (string, error) {
	return "https://fixture.invalid/oauth", nil
}
func (f *bindingOAuthFixture) ExchangeCode(context.Context, string, string) (*colab.TokenResponse, error) {
	return &colab.TokenResponse{AccessToken: f.token, RefreshToken: "fixture-refresh", Scope: f.scope, ExpiresAt: time.Now().Add(time.Hour)}, nil
}
func (f *bindingOAuthFixture) FetchUserInfo(context.Context, string) (*colab.UserInfo, error) {
	return &colab.UserInfo{ID: f.subject, Email: f.email, VerifiedEmail: true}, nil
}

func TestWebsiteRequestsOnlyRoleScopes(t *testing.T) {
	cfg := colab.OAuthConfig{ClientID: "site-id", ClientSecret: "site-secret", RedirectURI: "https://fixture.invalid/callback"}
	svc, _, _, _ := newTestEnv(t, core.ModeLive, WithOAuthConfigOverride(cfg))
	for _, tc := range []struct {
		role string
		want []string
	}{
		{"compute", []string{colab.GoogleColabScope}},
		{"storage", []string{colab.GoogleDriveFileScope}},
		{"hybrid", []string{colab.GoogleColabScope, colab.GoogleDriveFileScope}},
	} {
		t.Run(tc.role, func(t *testing.T) {
			out, err := svc.StartOAuthPKCE(context.Background(), PKCEStartInputBody{Alias: "role-test", Role: tc.role}, "test")
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(out.AuthURL)
			if err != nil {
				t.Fatal(err)
			}
			want := append(strings.Fields(colab.GoogleIdentityScopes), tc.want...)
			if got := strings.Fields(u.Query().Get("scope")); !slices.Equal(got, want) {
				t.Fatalf("wrong scopes for %s: %v", tc.role, got)
			}
			for _, required := range tc.want {
				partial := strings.Join(slices.DeleteFunc(slices.Clone(want), func(v string) bool { return v == required }), " ")
				if !errors.Is(validateGrantedRoleScopes(tc.role, partial), ErrInvalidInput) {
					t.Fatal("partial consent was accepted")
				}
			}
		})
	}
}

func TestDirectedOAuthReauthorizationPreservesAccount(t *testing.T) {
	ctx := context.Background()
	f := &bindingOAuthFixture{email: "verified@example.invalid", subject: "subject-1", scope: colab.GoogleDriveFileScope, token: "fixture-one"}
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithOAuthConfigOverride(colab.OAuthConfig{ClientID: "fixture", ClientSecret: "fixture", RedirectURI: "https://site.invalid/callback"}),
		WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return f, nil }))
	begin := func(target string) *PKCEStartOutputBody {
		t.Helper()
		out, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "new-name", Role: "storage", ReauthorizeAccountID: target}, "test")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	exchange := func(out *PKCEStartOutputBody) (*PKCEExchangeOutputBody, error) {
		return svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: out.SessionID, State: out.State, Code: "https://site.invalid/callback?code=fixture-code&state=" + out.State}, "test")
	}
	first, err := exchange(begin(""))
	if err != nil {
		t.Fatal(err)
	}
	id := first.Account.ID
	if _, err := store.SQL.Exec(`UPDATE accounts SET alias='retained',note='retained',status='frozen',cu_balance=19,cu_total_granted=108,burn_rate_per_hour=3 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO cu_batches (id,account_id,granted_cu,remaining_cu,granted_at,expires_at,note) VALUES ('retained',?,19,19,?,?,'retained')`, id, formatISOUTC(svc.now()), formatISOUTC(svc.now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, err = exchange(begin("")); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate new grant: %v", err)
	}
	f.token = "fixture-two"
	done, err := exchange(begin(id))
	if err != nil {
		t.Fatal(err)
	}
	if done.Account.ID != id || done.Account.Alias != "retained" || done.Account.Status != "frozen" || done.Account.Note != "retained" || done.Account.CUBalance != 19 || done.Account.CUTotalGranted != 108 || done.Account.BurnRatePerHour != 3 || len(done.Account.Batches) != 1 {
		t.Fatal("reauthorization changed existing account data")
	}
	token, _, public, err := svc.EnsureAccountAccess(ctx, id)
	if err != nil || token != "fixture-two" || !public {
		t.Fatal("the replacement public API grant was not stored")
	}
	for _, tc := range []struct {
		email, sub string
		target     string
	}{
		{"another@example.invalid", "subject-1", id},
		{"verified@example.invalid", "subject-2", id},
		{"renamed@example.invalid", "subject-1", ""},
	} {
		f.email, f.subject = tc.email, tc.sub
		in := begin(tc.target)
		if _, err := exchange(in); !errors.Is(err, ErrConflict) {
			t.Fatal("conflicting Google identity was accepted")
		}
		var consumed int
		if err := store.SQL.QueryRow("SELECT consumed FROM oauth_pkce_sessions WHERE session_id=?", in.SessionID).Scan(&consumed); err != nil || consumed != 0 {
			t.Fatal("rejected session was consumed")
		}
	}
	f.email, f.subject = "verified@example.invalid", "subject-1"
	if _, err := store.SQL.Exec(`INSERT INTO accounts(id,alias,email,created_at,updated_at) VALUES('legacy-duplicate','other','VERIFIED@example.invalid',?,?)`, core.UTCNowISO(), core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	if _, err := exchange(begin(id)); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "多条") {
		t.Fatal("ambiguous historical accounts must not be merged")
	}
	if _, err := store.SQL.Exec(`INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"',?)`, core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "simulation", ReauthorizeAccountID: id}, "test"); !errors.Is(err, ErrConflict) {
		t.Fatal("simulation was allowed to replace a live grant")
	}
}

func TestConcurrentOAuthEmailClaimsKeepOneAccountAndOneGrant(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _ := newTestEnv(t, core.ModeSimulation)
	const workers = 6
	inputs := make([]PKCEExchangeInputBody, workers)
	for i := range inputs {
		email := "same@example.invalid"
		if i%2 == 0 {
			email = "SAME@example.invalid"
		}
		out, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "initial", Email: email}, "test")
		if err != nil {
			t.Fatal(err)
		}
		inputs[i] = PKCEExchangeInputBody{SessionID: out.SessionID, State: out.State, Code: "fixture"}
	}
	release := make(chan struct{})
	results := make(chan error, workers)
	var wg sync.WaitGroup
	for _, input := range inputs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-release
			_, err := svc.ExchangeOAuthPKCE(ctx, input, "test")
			results <- err
		}()
	}
	close(release)
	wg.Wait()
	close(results)
	ok, conflicts := 0, 0
	for err := range results {
		if err == nil {
			ok++
		} else if errors.Is(err, ErrConflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if ok != 1 || conflicts != workers-1 {
		t.Fatalf("success=%d conflict=%d", ok, conflicts)
	}
	var accounts, bindings, batches, consumed int
	if err := store.SQL.QueryRow(`SELECT (SELECT COUNT(*) FROM accounts),(SELECT COUNT(*) FROM google_account_bindings),(SELECT COUNT(*) FROM cu_batches),(SELECT SUM(consumed) FROM oauth_pkce_sessions)`).Scan(&accounts, &bindings, &batches, &consumed); err != nil {
		t.Fatal(err)
	}
	if accounts != 1 || bindings != 1 || batches != 1 || consumed != 1 {
		t.Fatalf("accounts=%d identities=%d batches=%d consumed=%d", accounts, bindings, batches, consumed)
	}
}

func TestLegacyOAuthAccountRequiresExplicitMatchingReauthorization(t *testing.T) {
	ctx := context.Background()
	f := &bindingOAuthFixture{email: "legacy@example.invalid", subject: "legacy-owner", scope: colab.GoogleDriveFileScope, token: "new-fixture"}
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithOAuthConfigOverride(colab.OAuthConfig{ClientID: "fixture", ClientSecret: "fixture", RedirectURI: "https://site.invalid/callback"}),
		WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return f, nil }))
	legacy, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "legacy", Email: f.email, Role: "storage", CUBalance: 7, CredentialsJSON: map[string]any{"google_email": f.email, "type": "google_oauth_pkce", "mode": "live", "access_token": "old-fixture"}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	initial, _, public, err := svc.EnsureAccountAccess(ctx, legacy.ID)
	if err != nil || initial != "old-fixture" || public {
		t.Fatal("legacy grant was silently switched to public API")
	}
	start, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "ignored", ReauthorizeAccountID: legacy.ID}, "test")
	if err != nil {
		t.Fatal(err)
	}
	req := PKCEExchangeInputBody{SessionID: start.SessionID, State: start.State, Code: "test-code"}
	f.subject = ""
	if _, err := svc.ExchangeOAuthPKCE(ctx, req, "test"); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("accepted a live Google identity with no immutable ID")
	}
	f.subject = "legacy-owner"
	r, err := svc.ExchangeOAuthPKCE(ctx, req, "test")
	if err != nil {
		t.Fatal(err)
	}
	if r.Account.ID != legacy.ID || len(r.Account.Batches) != 1 || r.Account.CUTotalGranted != 7 {
		t.Fatal("legacy accounting records did not survive enrollment")
	}
	var n int
	if err := store.SQL.QueryRow("SELECT COUNT(*) FROM google_account_bindings WHERE account_id=? AND google_subject_hash IS NOT NULL", legacy.ID).Scan(&n); err != nil || n != 1 {
		t.Fatal("legacy identity was not bound")
	}
}
