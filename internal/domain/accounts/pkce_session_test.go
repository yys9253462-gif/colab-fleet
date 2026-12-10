package accounts

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestPKCERuntimeModeAndLegacySessions(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, edit string
		allow      bool
	}{
		{"current mode changed", `UPDATE system_settings SET value_json='"live"' WHERE key='runtime_mode'`, false},
		{"legacy evidence", `UPDATE oauth_pkce_sessions SET payload_json=json_remove(payload_json,'$.mode')`, true},
		{"bad expiry", `UPDATE oauth_pkce_sessions SET expires_at='invalid'`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, _, _ := newTestEnv(t, core.ModeSimulation)
			if _, err := store.SQL.Exec(`INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"',?)`, core.UTCNowISO()); err != nil {
				t.Fatal(err)
			}
			start, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "qa-mode"}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.SQL.Exec(tc.edit); err != nil {
				t.Fatal(err)
			}
			out, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: start.SessionID, State: start.State, Code: "test-only"}, "test")
			if tc.allow {
				if err != nil || out.Mode != string(core.ModeSimulation) {
					t.Fatalf("legacy exchange: %v", err)
				}
			} else if !errors.Is(err, ErrPKCEInvalid) {
				t.Fatalf("expected a session error, got %v", err)
			}
		})
	}
}

func TestLivePKCECannotCompleteAsSimulation(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithOAuthConfigOverride(colab.OAuthConfig{
		ClientID: "fixture-client", ClientSecret: "fixture-secret", RedirectURI: "https://panel.example.invalid/oauth/callback",
	}))
	start, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "live-binding"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"',?)`, core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	_, err = svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: start.SessionID, State: start.State, Code: "test-code"}, "test")
	if !errors.Is(err, ErrPKCEInvalid) {
		t.Fatalf("mode switch: %v", err)
	}
	var count int
	if err = store.SQL.QueryRow(`SELECT count(*) FROM accounts`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("mode switch inserted an account: %d, %v", count, err)
	}
}

type refreshFixture struct{ OAuthAPI }

type consentFixture struct {
	scope, refresh string
	OAuthAPI
}

func (f consentFixture) BuildAuthURL(string, string, string) (string, error) {
	return "https://fixture.example.invalid/auth", nil
}
func (f consentFixture) ExchangeCode(context.Context, string, string) (*colab.TokenResponse, error) {
	return &colab.TokenResponse{AccessToken: "fixture-access", RefreshToken: f.refresh, Scope: f.scope, ExpiresAt: time.Now().Add(time.Hour)}, nil
}
func (f consentFixture) FetchUserInfo(context.Context, string) (*colab.UserInfo, error) {
	return &colab.UserInfo{ID: "fixture-identity", Email: "fixture@example.invalid", VerifiedEmail: true}, nil
}

func TestNewAccountRequiresConsentForItsRole(t *testing.T) {
	for _, tc := range []struct {
		name, role, scope, refresh string
		valid                      bool
	}{
		{"missing offline grant", "compute", colab.DefaultGoogleScopes, "", false},
		{"partial consent", "compute", "openid https://www.googleapis.com/auth/userinfo.email", "fixture-refresh", false},
		{"granted with billing outage", "compute", colab.DefaultGoogleScopes, "fixture-refresh", true},
		{"storage skips billing", "storage", "openid https://www.googleapis.com/auth/drive.file", "fixture-refresh", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := colab.OAuthConfig{
				ClientID: "fixture", ClientSecret: "fixture", RedirectURI: "https://fixture.example.invalid/oauth/callback",
			}
			paymentLookups := 0
			svc, store, _, _ := newTestEnv(t, core.ModeLive, WithOAuthConfigOverride(cfg),
				WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) {
					return consentFixture{scope: tc.scope, refresh: tc.refresh}, nil
				}),
				WithColabClientFactory(func(string) (ColabAPI, error) {
					paymentLookups++
					return nil, errors.New("fixture billing unavailable")
				}),
			)
			start, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "fixture-consent", Role: tc.role}, "test")
			if err != nil {
				t.Fatal(err)
			}
			out, err := svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: start.SessionID, State: start.State, Code: "fixture-code"}, "test")
			var count int
			if dbErr := store.SQL.QueryRow(`SELECT COUNT(*) FROM accounts`).Scan(&count); dbErr != nil {
				t.Fatal(dbErr)
			}
			if tc.valid {
				if err != nil || count != 1 || strings.Contains(out.Message, "首次同步") != (tc.role == "compute") {
					t.Fatalf("missing billing feedback, accounts=%d err=%v", count, err)
				}
				if tc.role == "storage" && paymentLookups != 0 {
					t.Fatal("queried compute billing for a storage account")
				}
			} else if !errors.Is(err, ErrInvalidInput) || count != 0 {
				t.Fatalf("incomplete authorization accepted, accounts=%d err=%v", count, err)
			}
		})
	}
}

func (refreshFixture) RefreshToken(context.Context, string, string, string, string) (*colab.TokenResponse, error) {
	return &colab.TokenResponse{AccessToken: "refreshed-fixture", RefreshToken: "rotated-fixture", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func TestRefreshRequiresDurableCurrentCredentials(t *testing.T) {
	ctx := context.Background()
	svc, store, vault, _ := newTestEnv(t, core.ModeLive, WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return refreshFixture{}, nil }))
	user, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "refresh-check", Email: "fixture@example.invalid", CredentialsJSON: map[string]any{"access_token": "expired-fixture", "refresh_token": "old-fixture", "expires_at": formatISOUTC(svc.now().Add(-time.Hour))}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	var old string
	if err = store.SQL.QueryRow(`SELECT credentials_encrypted FROM accounts WHERE id=?`, user.ID).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if _, err = store.SQL.Exec(`CREATE TRIGGER block_refresh BEFORE UPDATE OF credentials_encrypted ON accounts BEGIN SELECT RAISE(FAIL,'fixture write failure'); END;`); err != nil {
		t.Fatal(err)
	}
	if token, err := svc.ensureValidAccessToken(ctx, user.ID, old, ""); err == nil || token != "" {
		t.Fatal("reported success despite write failure")
	}
	if _, err = store.SQL.Exec(`DROP TRIGGER block_refresh`); err != nil {
		t.Fatal(err)
	}
	replacement, err := vault.EncryptJSON(map[string]any{"access_token": "current-fixture", "expires_at": formatISOUTC(svc.now().Add(time.Hour))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.SQL.Exec(`UPDATE accounts SET credentials_encrypted=? WHERE id=?`, replacement, user.ID); err != nil {
		t.Fatal(err)
	}
	if token, err := svc.ensureValidAccessToken(ctx, user.ID, old, ""); err != nil || token != "current-fixture" {
		t.Fatalf("did not use current authorization: %v", err)
	}
	var current string
	if err = store.SQL.QueryRow(`SELECT credentials_encrypted FROM accounts WHERE id=?`, user.ID).Scan(&current); err != nil || current != replacement {
		t.Fatal("stale refresh replaced a newer authorization")
	}
}

func TestPKCEAccountCommitAndConsumptionAreAtomic(t *testing.T) {
	ctx := context.Background()
	svc, store, vault, _ := newTestEnv(t, core.ModeSimulation)
	start, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "qa-retry"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	in := PKCEExchangeInputBody{SessionID: start.SessionID, State: start.State, Code: "test-only"}
	if _, err := store.SQL.Exec(`CREATE TRIGGER reject_qa_account BEFORE INSERT ON accounts BEGIN SELECT RAISE(FAIL,'fixture unavailable'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ExchangeOAuthPKCE(ctx, in, "test"); err == nil {
		t.Fatal("expected a write failure")
	}
	var consumed, count int
	if err := store.SQL.QueryRow(`SELECT consumed, (SELECT count(*) FROM accounts) FROM oauth_pkce_sessions WHERE session_id=?`, start.SessionID).Scan(&consumed, &count); err != nil || consumed != 0 || count != 0 {
		t.Fatalf("after rollback: consumed=%d accounts=%d err=%v", consumed, count, err)
	}
	if _, err := store.SQL.Exec(`DROP TRIGGER reject_qa_account`); err != nil {
		t.Fatal(err)
	}
	out, err := svc.ExchangeOAuthPKCE(ctx, in, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.ExchangeOAuthPKCE(ctx, in, "test"); !errors.Is(err, ErrPKCEInvalid) {
		t.Fatalf("second submission: %v", err)
	}
	var enc string
	if err := store.SQL.QueryRow(`SELECT credentials_encrypted FROM accounts WHERE id=?`, out.Account.ID).Scan(&enc); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := vault.DecryptJSON(enc, &body); err != nil || body["mode"] != "simulation" {
		t.Fatalf("unexpected account mode: %v", err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"live"',?)`, core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	if tok, err := svc.ensureValidAccessToken(ctx, out.Account.ID, enc, ""); tok != "" || !errors.Is(err, colab.ErrAuth) {
		t.Fatal("live mode accepted a simulation credential")
	}
}
