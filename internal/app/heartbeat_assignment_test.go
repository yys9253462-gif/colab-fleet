package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestLegacyHeartbeatRechecksCloudOmissions(t *testing.T) {
	for _, tc := range []struct {
		name        string
		count       int
		rate        float64
		lists       [][]string
		gone, found bool
	}{
		{"omitted with nonzero count", 1, 12.35, [][]string{{}}, false, false},
		{"free or delayed billing with active rate", 0, 12.35, [][]string{{}}, false, false},
		{"inventory changes between reads", 1, 2, [][]string{{"other"}, {"mine"}}, false, false},
		{"stable complete list excludes mine", 1, 2, [][]string{{"other"}, {"other"}}, true, false},
		{"no cloud assignment remains", 0, 0, [][]string{{}, {}}, true, false},
		{"positive match needs no additional read", 1, 2, [][]string{{"mine"}}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/tun/m/assignments":
					if reads >= len(tc.lists) {
						http.Error(w, "unexpected read", 500)
						return
					}
					list := []map[string]string{}
					for _, ep := range tc.lists[reads] {
						list = append(list, map[string]string{"endpoint": ep, "accelerator": "G4"})
					}
					reads++
					_ = json.NewEncoder(w).Encode(map[string]any{"assignments": list})
				case "/tun/m/ccu-info":
					_ = json.NewEncoder(w).Encode(map[string]any{"currentBalance": 0, "assignmentsCount": tc.count, "consumptionRateHourly": tc.rate})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			client, err := colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			item, err := confirmedAssignment(context.Background(), client, "fixture", "mine")
			if (err == nil && item == nil) != tc.gone || (err == nil && item != nil) != tc.found || reads != len(tc.lists) {
				t.Fatalf("found=%t verified absent=%t reads=%d", err == nil && item != nil, err == nil && item == nil, reads)
			}
		})
	}
}
