package colab

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPublicGetRequiresStructuredNotFound(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		absent     bool
	}{
		{"canonical", `{"error":{"code":404,"status":"NOT_FOUND"}}`, true},
		{"status only", `{"error":{"status":"NOT_FOUND"}}`, true},
		{"code only", `{"error":{"code":404}}`, true},
		{"proxy html", "<html>route not found</html>", false},
		{"empty body", "", false},
		{"mismatched status", `{"error":{"code":404,"status":"PERMISSION_DENIED"}}`, false},
		{"mismatched code", `{"error":{"code":403,"status":"NOT_FOUND"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte(tc.body))
			}))
			defer server.Close()
			client, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: server.URL, HTTPClient: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			item, err := client.GetAssignment(context.Background(), "fixture", "nexus-test")
			if item != nil || (err == nil) != tc.absent {
				t.Fatalf("item=%v err=%v, want absence confirmed=%v", item, err, tc.absent)
			}
		})
	}
}

func TestWebsiteGrantUsesOnlyDocumentedColabRuntimeResources(t *testing.T) {
	const token = "fixture-only"
	var requested, created, deleted string
	polls := 0
	eligible := true
	spec := publicRuntimeSpec{Variant: "VARIANT_GPU", Accelerator: "T4", Shape: "SHAPE_STANDARD"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get(HeaderColabClientAgent) != "" || r.Header.Get(HeaderColabXSRFToken) != "" || r.URL.Query().Has("authuser") {
			t.Error("unexpected credentials or client identity headers")
		}
		w.Header().Set("Content-Type", "application/json")
		record := map[string]any{"name": "runtimes/" + requested, "runtimeSpec": spec, "connectionInfo": map[string]any{"url": "https://runtime.example.invalid", "token": "short-lived-fixture", "expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339)}}
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1beta/subscription":
			json.NewEncoder(w).Encode(map[string]string{"name": "subscription", "tier": "SUBSCRIPTION_TIER_PRO"})
		case r.Method == "GET" && r.URL.Path == "/v1beta/runtimespecs":
			json.NewEncoder(w).Encode(map[string]any{"runtimeSpecs": []any{map[string]any{"key": spec, "eligible": eligible}}})
		case r.Method == "POST" && r.URL.Path == "/v1beta/runtimes":
			requested = r.URL.Query().Get("runtimeId")
			id, err := uuid.Parse(r.URL.Query().Get("requestId"))
			if err != nil || id.Version() != 4 || !strings.HasPrefix(requested, "nexus-") {
				t.Error("missing idempotency or runtime ID")
			}
			var payload struct{ RuntimeSpec publicRuntimeSpec }
			if json.NewDecoder(r.Body).Decode(&payload) != nil || payload.RuntimeSpec != spec {
				t.Error("incorrect create payload")
			}
			created = requested
			json.NewEncoder(w).Encode(map[string]string{"name": "operations/fixture"})
		case r.Method == "GET" && r.URL.Path == "/v1/operations/fixture":
			polls++
			json.NewEncoder(w).Encode(map[string]any{"name": "operations/fixture", "done": true})
		case r.Method == "GET" && requested != "" && r.URL.Path == "/v1beta/runtimes/"+requested:
			json.NewEncoder(w).Encode(record)
		case r.Method == "GET" && r.URL.Path == "/v1beta/runtimes":
			if requested == "" || deleted != "" {
				json.NewEncoder(w).Encode(map[string]any{})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"runtimes": []any{record}})
		case r.Method == "DELETE" && requested != "" && r.URL.Path == "/v1beta/runtimes/"+requested && r.URL.Query().Get("allowMissing") == "true":
			deleted = requested
			w.Write([]byte("{}"))
		default:
			t.Errorf("unexpected HTTP route %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, err := NewClient(ClientOptions{HTTPClient: server.Client(), BaseURL: server.URL, PublicV1Beta: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	info, err := client.GetCCUInfo(ctx, token)
	if err != nil || !info.BalanceUnavailable {
		t.Fatalf("unknown official CU balance: %+v, %v", info, err)
	}
	listed, err := client.ListAssignments(ctx, token)
	if err != nil || len(listed) != 0 {
		t.Fatal(listed, err)
	}
	options := AssignOptions{Variant: "GPU", Accelerator: "T4"}
	eligible = false
	if _, err := client.Assign(ctx, token, options); !errors.Is(err, ErrAcceleratorRejected) || created != "" {
		t.Fatalf("ineligible spec sent to create: %v", err)
	}
	eligible = true
	result, err := client.Assign(ctx, token, options)
	if err != nil || result.Endpoint != created || result.Accelerator != "T4" || polls != 1 {
		t.Fatalf("create failed: %v", err)
	}
	listed, err = client.ListAssignments(ctx, token)
	if err != nil || len(listed) != 1 || listed[0].Endpoint != created || listed[0].RuntimeProxyInfo.TokenExpiresInSeconds <= 0 {
		t.Fatal("runtime listing did not supply credentials", err)
	}
	if err := client.Unassign(ctx, token, "../another"); err == nil {
		t.Fatal("invalid resource id admitted")
	}
	if err := client.Unassign(ctx, token, created); err != nil || deleted != created {
		t.Fatal("DELETE verification failed", err)
	}
	listed, err = client.ListAssignments(ctx, token)
	if err != nil || len(listed) != 0 {
		t.Fatal("deleted runtime remains", err)
	}
}

func TestCancelAcceptedPublicCreateWaitsForOperationAndChecksDeletion(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var polls, deletes, existenceChecks atomic.Int32
	var runtimeID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1beta/runtimespecs":
			w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
		case r.Method == "POST" && r.URL.Path == "/v1beta/runtimes":
			runtimeID = r.URL.Query().Get("runtimeId")
			w.Write([]byte(`{"name":"operations/test"}`))
		case r.URL.Path == "/v1/operations/test":
			if polls.Add(1) == 1 {
				cancel()
				<-r.Context().Done()
				return
			}
			w.Write([]byte(`{"name":"operations/test","done":true}`))
		case r.URL.Path == "/v1beta/runtimes/"+runtimeID && r.Method == "DELETE":
			deletes.Add(1)
			w.Write([]byte("{}"))
		case r.URL.Path == "/v1beta/runtimes/"+runtimeID && r.Method == "GET":
			existenceChecks.Add(1)
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"status":"NOT_FOUND"}}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, err := NewClient(ClientOptions{PublicV1Beta: true, BaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Assign(ctx, "fixture", AssignOptions{Accelerator: "T4"})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) || polls.Load() != 2 || deletes.Load() != 1 || existenceChecks.Load() != 1 {
		t.Fatal("operation cancellation did not release its runtime", err)
	}
}

func TestPublicCPURuntimeIsNotCountedAsT4(t *testing.T) {
	runtime := publicRuntime{Name: "runtimes/cpu-user", Spec: publicRuntimeSpec{Variant: "VARIANT_CPU", Shape: "SHAPE_STANDARD"}}
	entry, err := runtime.assignment()
	if err != nil {
		t.Fatal(err)
	}
	spec := entry.PublicHardwareSpec()
	if spec.Label != "CPU" || spec.VRAMGB != 0 || spec.CUPerHour != 0 {
		t.Fatal("incorrect CPU hardware or CU rate", spec)
	}
}
