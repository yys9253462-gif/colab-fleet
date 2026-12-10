package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestUnconfirmedPublicCreateStopsAllAcceleratorAttempts(t *testing.T) {
	for _, priority := range [][]string{{"T4-16GB"}, {"T4-16GB", "L4-24GB"}} {
		t.Run(strings.Join(priority, "-"), func(t *testing.T) {
			var ids []string
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fixture" {
					t.Error("provider received a different account")
					w.WriteHeader(401)
					return
				}
				switch {
				case r.URL.Path == "/v1beta/runtimespecs":
					w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true},{"key":{"variant":"VARIANT_GPU","accelerator":"L4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
				case r.URL.Path == "/v1beta/runtimes" && r.Method == "POST":
					ids = append(ids, r.URL.Query().Get("runtimeId"))
					if len(ids) == 1 {
						http.Error(w, `{"error":{"code":503,"status":"UNAVAILABLE"}}`, 503)
						return
					}
					w.Write([]byte(`{"done":true}`))
				case r.Method == "DELETE":
					w.Write([]byte(`{}`)) // Async creation is still unresolved even if DELETE is accepted.
				case r.Method == "GET" && len(ids) > 1:
					json.NewEncoder(w).Encode(map[string]any{"name": "runtimes/" + ids[1], "runtimeSpec": map[string]string{"variant": "VARIANT_GPU", "accelerator": "L4", "shape": "SHAPE_STANDARD"}, "connectionInfo": map[string]string{"url": "https://runtime.invalid", "token": "fixture", "expireTime": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}})
				default:
					http.NotFound(w, r)
				}
			}))
			defer provider.Close()
			cli, err := colab.NewClient(colab.ClientOptions{PublicV1Beta: true, BaseURL: provider.URL, HTTPClient: provider.Client()})
			if err != nil {
				t.Fatal(err)
			}
			res, err := allocateWithColabClient(context.Background(), cli, "fixture", racer.AllocateRequest{AccountID: "one", GPUPriority: priority, IsDirect: true})
			if len(ids) != 1 || res != nil || !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || !strings.Contains(err.Error(), "runtimes/"+ids[0]) {
				t.Fatalf("after uncertain creation: POST count=%d success=%t carries uncertainty=%t", len(ids), res != nil, errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed))
			}
		})
	}
}
