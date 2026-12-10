package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestPublicRuntimeReleaseEvidence(t *testing.T) {
	const id = "nexus-owned-fixture"
	const runtimeJSON = `{"name":"runtimes/nexus-owned-fixture","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"T4"}}`
	tests := []struct {
		name                                            string
		deleteStatus, getStatus, listStatus             int
		listsTarget, doubleCheck, wantVerified, wantErr bool
	}{
		{"delete denied while list omits target", 403, 200, 200, false, true, false, true},
		{"target still readable while list omits it", 200, 200, 200, false, true, false, true},
		{"target read failed while list omits it", 200, 503, 200, false, true, false, true},
		{"target absent but still in list", 200, 404, 200, true, true, false, true},
		{"target absent but list failed", 200, 404, 503, false, true, false, true},
		{"target absent in both views", 200, 404, 200, false, true, true, false},
		{"unchecked successful delete", 200, 200, 200, false, false, false, false},
		{"unchecked failed delete", 403, 404, 200, false, false, false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("DELETE /v1beta/runtimes/"+id, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("allowMissing") != "true" {
					t.Errorf("missing idempotent delete option")
				}
				w.WriteHeader(tc.deleteStatus)
				fmt.Fprint(w, "{}")
			})
			mux.HandleFunc("GET /v1beta/runtimes/"+id, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.getStatus)
				if tc.getStatus == http.StatusOK {
					fmt.Fprint(w, runtimeJSON)
				} else {
					fmt.Fprint(w, `{"error":{"code":`, tc.getStatus, `}}`)
				}
			})
			mux.HandleFunc("GET /v1beta/runtimes", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.listStatus)
				if tc.listsTarget {
					fmt.Fprintf(w, `{"runtimes":[%s]}`, runtimeJSON)
				} else {
					fmt.Fprint(w, "{}")
				}
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			client, err := colab.NewClient(colab.ClientOptions{PublicV1Beta: true, BaseURL: server.URL, HTTPClient: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			verified, err := releaseAssignedRuntime(context.Background(), client, "fixture-token", id, tc.doubleCheck)
			if verified != tc.wantVerified || (err != nil) != tc.wantErr {
				t.Fatalf("verified=%t err=%v, want verified=%t error=%t", verified, err, tc.wantVerified, tc.wantErr)
			}
		})
	}
}
