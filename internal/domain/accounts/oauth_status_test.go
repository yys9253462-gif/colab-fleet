package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestOAuthConfigPreflight(t *testing.T) {
	const clientID, secret = "fixture-id", "fixture-secret"
	const public, local = "https://panel.example.org/registered", "http://localhost:3000/oauth/callback"
	tests := []struct {
		name, kind, id, secret, redirect string
		want                             []string
	}{
		{"empty_web", "", "", "", "", []string{"missing_client_id", "missing_client_secret", "missing_redirect_uri"}},
		{"id_missing", "", "", secret, public, []string{"missing_client_id"}},
		{"secret_missing", "", clientID, "", public, []string{"missing_client_secret"}},
		{"callback_missing", "", clientID, secret, "", []string{"missing_redirect_uri"}},
		{"registered_public_path", "", clientID, secret, public, nil},
		{"public_http", "", clientID, secret, "http://panel.example.org/callback", []string{"invalid_redirect_uri"}},
		{"nonloopback_ip", "", clientID, secret, "https://192.0.2.8/callback", []string{"invalid_redirect_uri"}},
		{"malformed_callback", "", clientID, secret, "://broken", []string{"invalid_redirect_uri"}},
		{"fragment", "", clientID, secret, public + "#part", []string{"invalid_redirect_uri"}},
		{"userinfo", "", clientID, secret, "https://fixture@panel.example.org/cb", []string{"invalid_redirect_uri"}},
		{"bad_port", "", clientID, secret, "http://localhost:65536/cb", []string{"invalid_redirect_uri"}},
		{"web_development", "web", clientID, secret, local, nil},
		{"web_development_needs_secret", "", clientID, "", local, []string{"missing_client_secret"}},
		{"public_desktop_loopback", "desktop", clientID, "", "http://127.0.0.1:9321/cb", nil},
		{"public_desktop_ipv6", "desktop", clientID, "", "http://[::1]:9321/cb", nil},
		{"desktop_nonloopback", "desktop", clientID, "", public, []string{"invalid_redirect_uri"}},
		{"desktop_https", "desktop", clientID, "", "https://localhost/cb", []string{"invalid_redirect_uri"}},
		{"unsupported_client_type", "other", clientID, secret, public, []string{"invalid_client_type"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := colab.OAuthConfig{ClientType: tc.kind, ClientID: tc.id, ClientSecret: tc.secret, RedirectURI: tc.redirect}
			status := assessOAuthConfig(core.ModeLive, cfg)
			if status.Ready != (len(tc.want) == 0) || status.Mode != core.ModeLive || !slices.Equal(status.Issues, tc.want) {
				t.Fatalf("ready=%t, mode=%s, issues=%v", status.Ready, status.Mode, status.Issues)
			}
			payload, err := json.Marshal(status)
			if err != nil || status.Message == "" || status.Issues == nil {
				t.Fatal("preflight response is incomplete")
			}
			for _, value := range []string{tc.id, tc.secret, tc.redirect} {
				if value != "" && strings.Contains(string(payload), value) {
					t.Fatal("preflight included an OAuth configuration value")
				}
			}
		})
	}
}

func TestOAuthPreflightMatchesStartAndExchange(t *testing.T) {
	ctx := context.Background()
	for _, key := range []string{"CLIENT_TYPE", "CLIENT_ID", "CLIENT_SECRET", "REDIRECT_URI"} {
		t.Setenv("COLAB_NEXUS_GOOGLE_"+key, "")
	}
	t.Setenv("COLAB_NEXUS_PUBLIC_BASE_URL", "")
	svc, store, vault, _ := newTestEnv(t, core.ModeLive)
	if status := svc.OAuthConfigStatus(ctx); status.Ready || len(status.Issues) != 3 {
		t.Fatalf("empty configuration issues: %v", status.Issues)
	}
	if _, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "preflight"}, "test"); !errors.Is(err, ErrOAuthConfigMissing) {
		t.Fatal("incomplete start accepted")
	}
	assertUnconsumed := func(want int) {
		t.Helper()
		var n int
		if err := store.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM oauth_pkce_sessions WHERE consumed=0").Scan(&n); err != nil || n != want {
			t.Fatalf("unexpected unconsumed session count: %d, expected %d", n, want)
		}
	}
	assertUnconsumed(0)
	encrypted, err := vault.Encrypt("project-fixture-secret")
	if err != nil {
		t.Fatal(err)
	}
	const registered = "https://example.org/project-registered-callback"
	dbConfig := map[string]string{"client_id": "project-fixture-id", "client_type": "web",
		"redirect_uri": registered, "client_secret_encrypted": encrypted}
	payload, err := json.Marshal(dbConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.SQL.ExecContext(ctx, "INSERT INTO system_settings(key,value_json,updated_at) VALUES('google_oauth_client',?,?)", string(payload), core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	if status := svc.OAuthConfigStatus(ctx); !status.Ready || len(status.Issues) != 0 {
		t.Fatalf("project database configuration issues: %v", status.Issues)
	}
	assertUnconsumed(0)
	start, err := svc.StartOAuthPKCE(ctx, PKCEStartInputBody{Alias: "preflight"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	authURL, err := url.Parse(start.AuthURL)
	if err != nil || authURL.Query().Get("redirect_uri") != registered || authURL.Query().Get("client_id") != dbConfig["client_id"] {
		t.Fatal("start did not use the approved project configuration")
	}
	t.Setenv("COLAB_NEXUS_GOOGLE_CLIENT_ID", "environment-fixture-id")
	t.Setenv("COLAB_NEXUS_PUBLIC_BASE_URL", "https://example.org")
	if status := svc.OAuthConfigStatus(ctx); !slices.Equal(status.Issues, []string{"missing_client_secret"}) {
		t.Fatalf("environment override issues: %v", status.Issues)
	}
	_, err = svc.ExchangeOAuthPKCE(ctx, PKCEExchangeInputBody{SessionID: start.SessionID, State: start.State, Code: "fixture-code"}, "test")
	if !errors.Is(err, ErrOAuthConfigMissing) {
		t.Fatal("exchange did not reject the incomplete active configuration")
	}
	assertUnconsumed(1)
}
