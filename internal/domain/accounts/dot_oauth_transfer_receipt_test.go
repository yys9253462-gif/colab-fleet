package accounts

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestDotOAuthTransferConcurrentClients(t *testing.T) {
	t.Setenv("COLAB_NEXUS_GOOGLE_CLIENT_ID", "")
	t.Setenv("COLAB_NEXUS_GOOGLE_CLIENT_SECRET", "")
	svc, _, _ := transferEnv(t, "synthetic-vault-master-for-transfer-race")
	ctx := context.Background()
	start := make(chan struct{})
	type receipt struct {
		id, status string
		err        error
	}
	results := make(chan receipt, 8)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("fake-oauth-client-%d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			state, err := svc.adoptTransferOAuthClient(ctx, transferOAuthClient{ClientType: "web", ClientID: id, ClientSecret: "synthetic-only"})
			results <- receipt{id, state, err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	winner := ""
	var seen []receipt
	for r := range results {
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.status == "saved" {
			if winner != "" {
				t.Fatal("multiple clients claimed adoption")
			}
			winner = r.id
		}
		seen = append(seen, r)
	}
	if winner == "" || svc.resolveOAuthConfig(ctx).ClientID != winner {
		t.Fatal("winning client was overwritten")
	}
	for _, r := range seen {
		if r.id != winner && r.status != "different" {
			t.Fatalf("unexpected adoption state %s", r.status)
		}
	}
}

func TestDotOAuthTransferRetryRepairsPendingClientOnlyForMatchingCredential(t *testing.T) {
	t.Setenv("COLAB_NEXUS_GOOGLE_CLIENT_ID", "")
	t.Setenv("COLAB_NEXUS_GOOGLE_CLIENT_SECRET", "")
	ctx := context.Background()
	src, _, _ := transferEnv(t, "synthetic-source-vault-key-for-retry",
		WithOAuthConfigOverride(colab.OAuthConfig{ClientType: "web", ClientID: "fake-source-client", ClientSecret: "synthetic-secret-only"}))
	if _, err := src.CreateAccount(ctx, AccountCreateInput{Alias: "fixture", Email: "repair@example.invalid", CredentialsJSON: map[string]any{"refresh_token": "synthetic-matching-token"}}, "test"); err != nil {
		t.Fatal(err)
	}
	bundle, err := src.ExportCredentials(ctx, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	dst, db, _ := transferEnv(t, "synthetic-target-vault-key-for-retry")
	if _, err := db.SQL.Exec(`CREATE TRIGGER fail_oauth_adopt BEFORE INSERT ON system_settings WHEN NEW.key='google_oauth_client' BEGIN SELECT RAISE(FAIL,'synthetic failure'); END`); err != nil {
		t.Fatal(err)
	}
	res, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: bundle.Bundle}, "test")
	if err != nil || res.Created != 1 || res.OAuthClient != "pending" || len(res.Warnings) == 0 {
		t.Fatalf("expected partial result, got created=%d state=%s error=%v", res.Created, res.OAuthClient, err)
	}
	if _, err := db.SQL.Exec("DROP TRIGGER fail_oauth_adopt"); err != nil {
		t.Fatal(err)
	}
	res, err = dst.ImportCredentials(ctx, CredentialImportInput{Bundle: bundle.Bundle}, "test")
	if err != nil || res.Skipped != 1 || res.Created != 0 || res.OAuthClient != "saved" || dst.resolveOAuthConfig(ctx).ClientID != "fake-source-client" {
		t.Fatalf("retry did not repair pending client; state=%s skipped=%d error=%v", res.OAuthClient, res.Skipped, err)
	}
	again, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: bundle.Bundle}, "test")
	if err != nil || again.Created != 0 || again.OAuthClient != "same" {
		t.Fatalf("retry not idempotent: state=%s error=%v", again.OAuthClient, err)
	}

	unrelated, _, _ := transferEnv(t, "fixture-unrelated-local-vault-key")
	if _, err := unrelated.CreateAccount(ctx, AccountCreateInput{Alias: "fixture", Email: "repair@example.invalid", CredentialsJSON: map[string]any{"refresh_token": "synthetic-unrelated"}}, "test"); err != nil {
		t.Fatal(err)
	}
	res, err = unrelated.ImportCredentials(ctx, CredentialImportInput{Bundle: bundle.Bundle}, "test")
	if err != nil || res.Skipped != 1 || res.OAuthClient != "none" || unrelated.resolveOAuthConfig(ctx).ClientID != "" {
		t.Fatal("same email with unrelated credentials must not adopt client")
	}
}
