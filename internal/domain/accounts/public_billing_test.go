package accounts

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestPublicSubscriptionWithoutCUDoesNotChargeOrClearExistingBalance(t *testing.T) {
	ctx := context.Background()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1beta/subscription":
			w.Write([]byte(`{"tier":"SUBSCRIPTION_TIER_PRO"}`))
		case "/v1beta/runtimes":
			w.Write([]byte(`{}`))
		default:
			t.Errorf("unexpected route: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	svc, store, _, _ := newTestEnv(t, core.ModeLive)
	svc.colabFactory = func(proxy string, public bool) (ColabAPI, error) {
		if !public {
			t.Fatal("web OAuth selected the legacy backend")
		}
		return colab.NewClient(colab.ClientOptions{PublicV1Beta: public, BaseURL: provider.URL, HTTPClient: provider.Client()})
	}
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "test", Email: "example@example.invalid", Role: "compute", Tier: "pro", CUBalance: 23, CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "colab_api": "public_v1beta"}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SQL.Exec(`INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES (?,'live','fixture')`, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := svc.SyncAccount(ctx, acc.ID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if !out.CCUInfo.BalanceUnavailable || out.Account.CUBalanceReported || out.Account.CUBalance != 23 || out.CCUInfo.LoggedCUConsumed != 0 {
		t.Fatal("missing CU data affected reporting or ledger")
	}
	all, err := svc.ListAccounts(ctx)
	if err != nil || len(all.Items) != 1 || all.Items[0].CUBalanceReported {
		t.Fatal("list lost public billing indication", err)
	}
	var count int
	if err := store.SQL.QueryRow(`SELECT count(*) FROM ledger_records WHERE account_id=?`, acc.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("unexpected bill record", err)
	}
}

func TestPublicRuntimeIDsRemainScopedToOwnerDuringReconciliation(t *testing.T) {
	ctx := context.Background()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1beta/subscription" {
			w.Write([]byte(`{"tier":"SUBSCRIPTION_TIER_PRO"}`))
			return
		}
		if r.URL.Path == "/v1beta/runtimes" {
			w.Write([]byte(`{"runtimes":[{"name":"runtimes/same-name","runtimeSpec":{"variant":"VARIANT_CPU","shape":"SHAPE_STANDARD"}}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer provider.Close()
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) {
		return colab.NewClient(colab.ClientOptions{PublicV1Beta: true, BaseURL: provider.URL, HTTPClient: provider.Client()})
	}))
	for _, alias := range []string{"one", "two"} {
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: alias, Email: alias + "@example.invalid", Role: "compute", Tier: "pro", CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "colab_api": "public_v1beta"}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		out, err := svc.SyncAccount(ctx, acc.ID, "test")
		if err != nil || len(out.SyncedNodes) != 1 || out.SyncedNodes[0].GPUType != "CPU" {
			t.Fatal("failed to sync owner notebook", err)
		}
	}
	var owners int
	if err := store.SQL.QueryRow(`SELECT count(DISTINCT account_id) FROM pool_nodes WHERE colab_endpoint='same-name' AND status='running'`).Scan(&owners); err != nil || owners != 2 {
		t.Fatalf("runtime ownership was collapsed: count %d err %v", owners, err)
	}
}

func TestPublicSyncRequiresIndividual404ToMarkNodeStopped(t *testing.T) {
	for _, tc := range []struct {
		name      string
		code      int
		stopped   bool
		wantError bool
	}{
		{"present but omitted", 200, false, false}, {"lookup fails", 503, false, true}, {"verified absent", 404, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var lookups int
			var insertDuringList func()
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fixture-owner" {
					http.Error(w, "wrong account", 401)
					return
				}
				switch r.URL.Path {
				case "/v1beta/subscription":
					w.Write([]byte(`{"tier":"SUBSCRIPTION_TIER_PRO"}`))
				case "/v1beta/runtimes":
					insertDuringList()
					w.Write([]byte(`{}`))
				case "/v1beta/runtimes/claimed":
					lookups++
					w.WriteHeader(tc.code)
					if tc.code == 200 {
						w.Write([]byte(`{"name":"runtimes/claimed","runtimeSpec":{"variant":"VARIANT_CPU","shape":"SHAPE_STANDARD"}}`))
					} else if tc.code == 404 {
						w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"missing fixture"}}`))
					} else {
						w.Write([]byte(`{"error":{"message":"fixture upstream"}}`))
					}
				default:
					t.Errorf("unexpected lookup %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer provider.Close()
			svc, store, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) {
				return colab.NewClient(colab.ClientOptions{PublicV1Beta: true, BaseURL: provider.URL, HTTPClient: provider.Client()})
			}))
			acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "owner", Email: "owner@example.invalid", Role: "compute", Tier: "pro", CredentialsJSON: map[string]any{"access_token": "fixture-owner", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "colab_api": "public_v1beta"}}, "test")
			if err != nil {
				t.Fatal(err)
			}
			addNode := func(id, ep, account, mode string) error {
				_, err := store.SQL.Exec(`INSERT INTO pool_nodes(id,name,source_type,account_id,gpu_type,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at) VALUES (?,?,'colab',?,'CPU','running',?,?,'2000-01-01T00:00:00Z','2000-01-01T00:00:00Z','2000-01-01T00:00:00Z')`, id, id, account, ep, mode)
				return err
			}
			if err := addNode("old", "claimed", acc.ID, "live"); err != nil {
				t.Fatal(err)
			}
			if err := addNode("other", "claimed", "another-owner", "live"); err != nil {
				t.Fatal(err)
			}
			if err := addNode("sim", "claimed", acc.ID, "simulation"); err != nil {
				t.Fatal(err)
			}
			_, err = store.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,status,mode,created_at) VALUES ('deploy','recipe','fixture','old','running','live','2000')`)
			if err != nil {
				t.Fatal(err)
			}
			// The worker reserved its timestamp before the list but only commits its new node during the HTTP call.
			insertDuringList = func() {
				if err := addNode("inserted-during-list", "new-node", acc.ID, "live"); err != nil {
					t.Error(err)
				}
			}
			out, err := svc.SyncAccount(ctx, acc.ID, "test")
			var stopped bool
			var deployment string
			var unrelated int
			if e := store.SQL.QueryRow("SELECT verified_stopped FROM pool_nodes WHERE id='old'").Scan(&stopped); e != nil {
				t.Fatal(e)
			}
			if e := store.SQL.QueryRow("SELECT status FROM recipe_deployments WHERE id='deploy'").Scan(&deployment); e != nil {
				t.Fatal(e)
			}
			if e := store.SQL.QueryRow("SELECT count(*) FROM pool_nodes WHERE id!='old' AND status='running' AND verified_stopped=0").Scan(&unrelated); e != nil {
				t.Fatal(e)
			}
			if lookups != 1 || stopped != tc.stopped || (deployment == "stopped") != tc.stopped || (err != nil) != tc.wantError || unrelated != 3 {
				t.Fatalf("GET=%d verified_stopped=%v deployment=%s unexpected-error=%v untouched nodes=%d", lookups, stopped, deployment, err != nil, unrelated)
			}
			if tc.code == 200 && out.CCUInfo.AssignmentsCount != 1 {
				t.Fatal("confirmed present runtime missing from cloud snapshot")
			}
		})
	}
}
