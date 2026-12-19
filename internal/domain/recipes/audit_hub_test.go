package recipes

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAuditHubMirrorNoAuthorization(t *testing.T) {
	t.Setenv("HF_TOKEN", "synthetic")
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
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
	if _, err := s.SearchHubModels(t.Context(), "example", "", "", 2, true); err != nil {
		t.Fatalf("镜像搜索意外失败: %v", err)
	}
	if _, err := s.fetchSingleHubModel(t.Context(), srv.URL, "org/test"); err != nil {
		t.Fatalf("镜像单仓查询意外失败: %v", err)
	}
	if hits != 2 {
		t.Fatalf("镜像服务应实际收到 2 次请求，实际 %d 次", hits)
	}
}
