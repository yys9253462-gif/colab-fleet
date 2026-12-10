package gateway_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestVideoSchedulerMinimumBeforeForward(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	key := createTestAPIKey(t, h)
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		io.WriteString(w, `{"data":[{"url":"https://media.example.test/example.mp4"}]}`)
	}))
	defer up.Close()
	h.seedDeployment(t, "h3-node", "GPU", up.URL, "MiniMaxAI/MiniMax-H3", "openai-video", "live", "{}", 1, 1)
	h.seedDeployment(t, "other-node", "GPU", up.URL, "test/other-video", "openai-video", "live", "{}", 1, 1)
	api := httptest.NewServer(h.router)
	defer api.Close()
	for _, tc := range []struct {
		model, steps string
		status       int
	}{
		{"MiniMax-H3", `"steps":1`, 422}, {"MiniMaxAI/MiniMax-H3", `"num_inference_steps":1`, 422},
		{"MiniMax-H3", `"steps":2`, 200}, {"MiniMax-H3", `"steps":1,"num_inference_steps":2`, 200},
		{"other-video", `"steps":1`, 200},
	} {
		body := fmt.Sprintf(`{"model":%q,"prompt":"a blue ball",%s}`, tc.model, tc.steps)
		req, _ := http.NewRequest(http.MethodPost, api.URL+"/v1/videos/generations", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		before := hits.Load()
		resp, err := api.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		out, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != tc.status {
			t.Fatalf("%s %s HTTP %d: %s", tc.model, tc.steps, resp.StatusCode, out)
		}
		if tc.status == 422 && (hits.Load() != before || !strings.Contains(string(out), "2")) {
			t.Fatal("invalid H3 steps reached GPU or lacked an actionable error")
		}
		if tc.status == 200 && hits.Load() != before+1 {
			t.Fatal("successful request did not reach upstream")
		}
	}
}

// Exercise the gateway and its upstream over separate loopback sockets, including EOF at an event boundary.
func TestGatewayHTTPCompletionContracts(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		for _, tc := range []struct {
			name       string
			stream     bool
			mediaType  string
			body       string
			wantStatus int
			wantText   string
		}{
			{"unary", false, "application/json", `{"choices":[{"message":{"role":"assistant","content":"eight"}}]}`, 200, "eight"},
			{"missing-answer", false, "application/json", `{"status":"ok"}`, 502, "error"},
			{"wrong-stream-type", true, "application/json", `{"status":"ok"}`, 502, "error"},
			{"complete", true, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"eight\"}}]}\n\ndata: [DONE]\n\n", 200, "eight"},
			{"truncated", true, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"ei\"}}]}\n\n", 200, "error"},
			{"upstream-error-event", true, "text/event-stream", "data: {\"error\":{\"message\":\"fail\"}}\n\n", 200, "error"},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				h := newGatewayHarness(t, core.ModeLive)
				key := createTestAPIKey(t, h)
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1/chat/completions" {
						t.Errorf("unexpected upstream path %s", r.URL.Path)
					}
					var payload map[string]any
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload["model"] != "test/arithmetic" {
						t.Error("upstream did not receive deployed model")
					}
					w.Header().Set("Content-Type", tc.mediaType)
					io.WriteString(w, tc.body)
				}))
				defer up.Close()
				h.seedDeployment(t, "test-node", "test-gpu", up.URL, "test/arithmetic", "openai-chat", "live", "{}", 1, 100)
				api := httptest.NewServer(h.router)
				defer api.Close()
				payload, _ := json.Marshal(map[string]any{"model": "arithmetic", "stream": tc.stream, "max_tokens": 8, "messages": []map[string]string{{"role": "user", "content": "What is 4+4?"}}})
				req, _ := http.NewRequest(http.MethodPost, api.URL+path, strings.NewReader(string(payload)))
				req.Header.Set("Content-Type", "application/json")
				if path == "/v1/messages" {
					req.Header.Set("x-api-key", key)
					req.Header.Set("anthropic-version", "2023-06-01")
				} else {
					req.Header.Set("Authorization", "Bearer "+key)
				}
				resp, err := api.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != tc.wantStatus || !strings.Contains(string(body), tc.wantText) {
					t.Fatalf("HTTP %d body=%s err=%v", resp.StatusCode, body, err)
				}
				terminator := "data: [DONE]\n\n"
				if path == "/v1/messages" && resp.StatusCode >= 400 {
					var envelope struct {
						Type  string
						Error struct{ Type string }
					}
					if err := json.Unmarshal(body, &envelope); err != nil || envelope.Type != "error" || envelope.Error.Type != "api_error" {
						t.Fatalf("invalid Anthropic error envelope: %s", body)
					}
				}
				if path == "/v1/messages" {
					terminator = "event: message_stop"
				}
				if tc.stream && strings.Contains(string(body), terminator) != (tc.name == "complete") {
					t.Fatalf("incorrect completion marker: %s", body)
				}
				if tc.name == "truncated" || tc.name == "upstream-error-event" {
					var status int
					if err := h.store.SQL.QueryRow("SELECT status_code FROM gateway_requests ORDER BY rowid DESC LIMIT 1").Scan(&status); err != nil || status != http.StatusBadGateway {
						t.Fatalf("logged status=%d err=%v", status, err)
					}
				}
			})
		}
	}
}
