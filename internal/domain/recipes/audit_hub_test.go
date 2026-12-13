package recipes

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAuditHubMirrorNoAuthorization(t *testing.T) {
	t.Setenv("HF_TOKEN", "synthetic")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("镜像收到官方认证头")
		}
		if r.URL.Path == "/api/models" {
			_, _ = w.Write([]byte("[]"))
		} else {
			_, _ = w.Write([]byte("{}"))
		}
	}))
	defer srv.Close()
	s := &Service{hubMirrorURL: srv.URL, hubClient: srv.Client()}
	_, _ = s.SearchHubModels(t.Context(), "example", "", "", 2, true)
	_, _ = s.fetchSingleHubModel(t.Context(), srv.URL, "org/test")
}
