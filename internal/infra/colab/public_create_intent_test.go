package colab

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestPublicCreateIntentPrecedesPOSTAndSurvivesUnknownResponse(t *testing.T) {
	for _, tt := range []struct {
		name         string
		status       int
		body         string
		wantPending  bool
		rejectIntent bool
		wantPOST     bool
	}{
		{"accepted response lost", http.StatusOK, "", true, false, true},
		{"definite rejection", http.StatusBadRequest, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"bad fixture"}}`, false, false, true},
		{"intent persistence failure", http.StatusOK, "", false, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var id string
			var pending, posted bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/v1beta/runtimespecs":
					_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
				case r.URL.Path == "/v1beta/runtimes" && r.Method == http.MethodPost:
					mu.Lock()
					posted = true
					if !pending || id == "" || r.URL.Query().Get("runtimeId") != id {
						t.Error("provider POST escaped durable intent gate")
					}
					mu.Unlock()
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(tt.body))
				default:
					t.Errorf("unexpected fixture request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			client, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			receipt := &AllocationReceipt{
				RecordClaim: func(string, string) error { return nil },
				PublicCreateIntent: func(runtime string, active bool) error {
					mu.Lock()
					defer mu.Unlock()
					if tt.rejectIntent && active {
						return errors.New("fixture DB failure")
					}
					id, pending = runtime, active
					return nil
				},
			}
			_, err = client.Assign(t.Context(), "fixture-token", AssignOptions{Accelerator: "T4", Receipt: receipt})
			if err == nil {
				t.Fatal("fixture should fail creation")
			}
			mu.Lock()
			defer mu.Unlock()
			if pending != tt.wantPending || posted != tt.wantPOST {
				t.Fatalf("pending=%v posted=%v err=%v", pending, posted, err)
			}
			if tt.wantPending && !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
				t.Fatalf("unknown create missing uncertainty: %v", err)
			}
		})
	}
}
