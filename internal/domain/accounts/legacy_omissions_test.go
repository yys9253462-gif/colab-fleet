package accounts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestLegacySyncVerifiesOmittedNodes(t *testing.T) {
	for _, tc := range []struct {
		name                                   string
		count                                  int
		rate                                   float64
		reappears, concurrentPresence, stopped bool
	}{
		{"active account with omitted runtime", 1, 12.35, false, false, false},
		{"burn rate with empty list", 0, 12.35, false, false, false},
		{"runtime reappears during confirmation", 0, 0, true, false, false},
		{"new positive observation in same timestamp", 0, 0, false, true, false},
		{"stable empty inventory", 0, 0, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads int
			var addConcurrentNode func()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/tun/m/ccu-info":
					_ = json.NewEncoder(w).Encode(map[string]any{"currentBalance": 0, "assignmentsCount": tc.count, "consumptionRateHourly": tc.rate})
				case "/tun/m/assignments":
					reads++
					if reads == 1 && addConcurrentNode != nil {
						addConcurrentNode()
					}
					rows := []map[string]any{}
					if reads > 1 && tc.reappears {
						rows = append(rows, map[string]any{"endpoint": "old", "accelerator": "G4"})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"assignments": rows})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			svc, store, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) {
				return colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
			}))
			ctx := context.Background()
			acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "test", Email: "fixture@example.invalid", CredentialsJSON: map[string]any{
				"access_token": "fixture", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			}}, "test")
			if err != nil {
				t.Fatal(err)
			}
			add := func(id string) error {
				_, err := store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,colab_endpoint,source_type,mode,status,gpu_type,keep_alive_enabled,last_heartbeat_at,created_at,updated_at)
					VALUES(?,?,?,?,'colab','live','running','G4-Blackwell-96GB',1,'2000','2000','2000')`, id, id, acc.ID, id)
				return err
			}
			if err = add("old"); err != nil {
				t.Fatal(err)
			}
			if _, err = store.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,mode,status,created_at) VALUES('dep','recipe','fixture','old','live','running','2000')`); err != nil {
				t.Fatal(err)
			}
			addConcurrentNode = func() {
				if e := add("new"); e != nil {
					t.Error(e)
				}
				if tc.concurrentPresence {
					if _, e := store.SQL.Exec("UPDATE pool_nodes SET colab_presence_revision=colab_presence_revision+1 WHERE id='old'"); e != nil {
						t.Error(e)
					}
				}
			}
			_, err = svc.SyncAccount(ctx, acc.ID, "test")
			var verified, enabled bool
			var dep, newStatus string
			if e := store.SQL.QueryRow("SELECT verified_stopped,keep_alive_enabled FROM pool_nodes WHERE id='old'").Scan(&verified, &enabled); e != nil {
				t.Fatal(e)
			}
			if e := store.SQL.QueryRow("SELECT status FROM recipe_deployments WHERE id='dep'").Scan(&dep); e != nil {
				t.Fatal(e)
			}
			if e := store.SQL.QueryRow("SELECT status FROM pool_nodes WHERE id='new'").Scan(&newStatus); e != nil {
				t.Fatal(e)
			}
			if verified != tc.stopped || enabled == tc.stopped || (dep == "stopped") != tc.stopped || newStatus != "running" || (err == nil) != (tc.stopped || tc.concurrentPresence) {
				t.Fatalf("confirmed=%t keepalive=%t deployment=%s concurrent=%s sync error=%v", verified, enabled, dep, newStatus, err != nil)
			}
			if tc.stopped && reads != 2 {
				t.Fatalf("only %d inventory observations", reads)
			}
		})
	}
}

func TestLegacySyncKeepsOwnerOfNamesakeNode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			_, _ = w.Write([]byte(`{"currentBalance":100,"consumptionRateHourly":2,"assignmentsCount":2}`))
		case "/tun/m/assignments":
			_, _ = w.Write([]byte(`{"assignments":[{"endpoint":"shared","accelerator":"T4"},{"endpoint":"old-row-id","accelerator":"G4"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) {
		return colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
	}))
	ctx := context.Background()
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "fixture", Email: "owner@example.invalid", CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,colab_endpoint,source_type,mode,status,gpu_type,last_heartbeat_at,created_at,updated_at)
		VALUES('shared','untouched','other','shared','colab','live','running','G4','2000','2000','2000'),
		      ('sim','untouched',?,'shared','colab','simulation','running','G4','2000','2000','2000'),
		      ('ssh','untouched',?,'shared','ssh','live','running','G4','2000','2000','2000'),
		      ('old-row-id','compatible',?,NULL,'colab','live','running','G4','2000','2000','2000')`, acc.ID, acc.ID, acc.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatal(err)
	}
	var untouched, registered, compatible int
	if err := store.SQL.QueryRow("SELECT COUNT(*) FROM pool_nodes WHERE name='untouched' AND gpu_type='G4' AND updated_at='2000'").Scan(&untouched); err != nil {
		t.Fatal(err)
	}
	if err := store.SQL.QueryRow("SELECT COUNT(*) FROM pool_nodes WHERE colab_endpoint='shared' AND account_id=? AND source_type='colab' AND mode='live'", acc.ID).Scan(&registered); err != nil {
		t.Fatal(err)
	}
	if err := store.SQL.QueryRow("SELECT COUNT(*) FROM pool_nodes WHERE id='old-row-id' AND colab_endpoint=id AND account_id=?", acc.ID).Scan(&compatible); err != nil {
		t.Fatal(err)
	}
	if untouched != 3 || registered != 1 || compatible != 1 {
		t.Fatalf("unchanged=%d own=%d compatible=%d", untouched, registered, compatible)
	}
}
