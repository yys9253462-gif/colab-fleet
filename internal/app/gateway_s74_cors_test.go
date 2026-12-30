package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestS74ImageJobCORSContract(t *testing.T) {
	a := &Application{}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	h := a.v1InvalidKeyRateLimitMiddleware(next)
	for _, path := range []string{
		"/v1/images/jobs/fake", "/v1/images/jobs/fake/events", "/v1/images/jobs/fake/ws", "/v1/images/files/fake.png",
		"/v1/videos/jobs/fake", "/v1/videos/jobs/fake/events", "/v1/videos/files/fake.mp4",
	} {
		req := httptest.NewRequest(http.MethodOptions, path, nil)
		req.Header.Set("Origin", "https://example.invalid")
		req.Header.Set("Access-Control-Request-Method", "GET")
		req.Header.Set("Access-Control-Request-Headers", "Authorization")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 204 || !strings.Contains(w.Header().Get("Access-Control-Allow-Methods"), "GET") {
			t.Fatalf("preflight %s: %d %v", path, w.Code, w.Header())
		}
		w = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Origin", "https://example.invalid")
		h.ServeHTTP(w, req)
		if w.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("actual CORS %s: %v", path, w.Header())
		}
	}
	if got := v1AllowedMethodsForPath("/v1/images/jobs/fake/cancel"); got != "POST, OPTIONS" {
		t.Fatal(got)
	}
	if got := v1AllowedMethodsForPath("/v1/videos/jobs/fake/cancel"); got != "POST, OPTIONS" {
		t.Fatal(got)
	}
}
