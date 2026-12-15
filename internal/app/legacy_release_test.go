package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestLegacyReleaseFailureCanBeRetriedDespiteListOmission(t *testing.T) {
	var attempts, lists int
	running := true
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-owner" {
			t.Error("unexpected account")
			http.Error(w, "owner mismatch", http.StatusForbidden)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /tun/m/unassign/owned-t4":
			fmt.Fprint(w, `{"token":"test-release"}`)
		case "POST /tun/m/unassign/owned-t4":
			attempts++
			if attempts == 1 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			running = false
			fmt.Fprint(w, "{}")
		case "GET /tun/m/assignments":
			lists++
			fmt.Fprint(w, `{"assignments":[]}`)
		case "GET /tun/m/ccu-info":
			fmt.Fprint(w, `{"currentBalance":10,"consumptionRateHourly":0,"assignmentsCount":0}`)
		default:
			t.Errorf("unexpected provider operation %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	cli, err := colab.NewClient(colab.ClientOptions{BaseURL: provider.URL, HTTPClient: provider.Client()})
	if err != nil {
		t.Fatal(err)
	}
	stop := func() (bool, error) {
		return releaseAssignedRuntime(context.Background(), cli, "test-owner", "owned-t4", true)
	}
	if verified, err := stop(); verified || err == nil || !running || lists != 0 {
		t.Fatalf("failed POST treated as released: verified=%v err=%v running=%v lists=%d", verified, err, running, lists)
	}
	if verified, err := stop(); !verified || err != nil || running || lists != 2 || attempts != 2 {
		t.Fatalf("successful retry not confirmed: verified=%v err=%v running=%v lists=%d attempts=%d", verified, err, running, lists, attempts)
	}
}

func TestLegacyReleaseRequiresConsistentOwnerInventory(t *testing.T) {
	const g4 = `{"assignments":[{"endpoint":"concurrent-g4","accelerator":"G4"}]}`
	const t4 = `{"assignments":[{"endpoint":"owned-t4","accelerator":"T4"}]}`
	for _, tc := range []struct {
		name, first, second string
		verified            bool
	}{
		{"missing entry but one reported billable runtime", `{"assignments":[]}`, "", false},
		{"different G4 remains in both lists", g4, g4, true},
		{"requested T4 is still present", t4, "", false},
		{"T4 reappears in second list", g4, t4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lists, stops int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /tun/m/unassign/owned-t4":
					fmt.Fprint(w, `{"token":"test-release"}`)
				case "POST /tun/m/unassign/owned-t4":
					stops++
					fmt.Fprint(w, "{}")
				case "GET /tun/m/ccu-info":
					fmt.Fprint(w, `{"currentBalance":10,"consumptionRateHourly":1,"assignmentsCount":1}`)
				case "GET /tun/m/assignments":
					lists++
					if lists == 1 {
						fmt.Fprint(w, tc.first)
					} else {
						fmt.Fprint(w, tc.second)
					}
				default:
					t.Errorf("unexpected provider operation %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			cli, err := colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			verified, err := releaseAssignedRuntime(context.Background(), cli, "test-owner", "owned-t4", true)
			if verified != tc.verified || (err == nil) != tc.verified || stops != 1 {
				t.Fatalf("verified=%v err=%v stops=%d", verified, err, stops)
			}
		})
	}
}

func TestLegacyUnownedOrUnknownAssignmentReturnsNoReleaseHandle(t *testing.T) {
	for _, tc := range []struct {
		name, preflight, post string
		ambiguous, truncated  bool
	}{
		{"reused G4", `{"endpoint":"external-g4","runtimeProxyInfo":{"url":"https://example.invalid"}}`, "", false, false},
		{"T4 response missing endpoint", `{"token":"test-assign"}`, `{}`, true, false},
		{"lost T4 response body", `{"token":"test-assign"}`, `{}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/tun/m/assign" {
					t.Errorf("unrelated runtime operation %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				switch r.Method {
				case http.MethodGet:
					fmt.Fprint(w, tc.preflight)
				case http.MethodPost:
					if tc.post == "" {
						t.Error("unexpected create on an existing endpoint")
					}
					if tc.truncated {
						w.Header().Set("Content-Length", "100")
					}
					fmt.Fprint(w, tc.post)
				}
			}))
			defer provider.Close()
			cli, err := colab.NewClient(colab.ClientOptions{BaseURL: provider.URL, HTTPClient: provider.Client()})
			if err != nil {
				t.Fatal(err)
			}
			res, err := allocateWithColabClient(context.Background(), cli, "test-owner", racer.AllocateRequest{AccountID: "owner", GPUPriority: []string{"T4-16GB"}})
			if err == nil || res != nil || errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) != tc.ambiguous {
				t.Fatalf("ownership result=%v err=%v expected ambiguous=%t", res, err, tc.ambiguous)
			}
		})
	}
}

func TestLegacyGatewayAfterAllocationStopsBeforeSecondTier(t *testing.T) {
	for _, tc := range []struct {
		status, expectedPosts int
		uncertain             bool
	}{{500, 1, true}, {501, 1, true}, {502, 1, true}, {504, 1, true}, {599, 1, true}, {503, 2, false}} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			posts := 0
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts++
					w.WriteHeader(tc.status)
					return
				}
				fmt.Fprint(w, `{"token":"only-a-test"}`)
			}))
			defer provider.Close()
			cli, err := colab.NewClient(colab.ClientOptions{BaseURL: provider.URL, HTTPClient: provider.Client()})
			if err != nil {
				t.Fatal(err)
			}
			got, err := allocateWithColabClient(context.Background(), cli, "test-owner", racer.AllocateRequest{AccountID: "fixture", GPUPriority: []string{"T4", "L4"}})
			if got != nil || err == nil || errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) != tc.uncertain || posts != tc.expectedPosts {
				t.Fatalf("上游返回 %d 后发出了 %d 次创建，结果=%v，错误=%v", tc.status, posts, got, err)
			}
		})
	}
}
