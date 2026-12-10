package mcp_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
)

func TestMCPSnippetUsesActualRequestAuthority(t *testing.T) {
	store, _, token, _, _ := setupMCPTest(t)
	authSvc := auth.NewService(store, 24)
	tests := []struct {
		name, publicURL, forwardedHost, forwardedProto, wantOrigin string
		trustProxy, tls                                            bool
	}{
		{name: "http_direct"},
		{name: "https_direct", tls: true},
		{name: "trusted_direct", trustProxy: true},
		{name: "configured_origin", publicURL: "https://console.test", wantOrigin: "https://console.test"},
		{name: "trusted_configured_origin", trustProxy: true, publicURL: "https://console.test", wantOrigin: "https://console.test"},
		{name: "forwarded_origin", trustProxy: true, publicURL: "https://console.test", forwardedHost: "panel.test:8443", forwardedProto: "https", wantOrigin: "https://panel.test:8443"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := chi.NewRouter()
			api := humachi.New(r, huma.DefaultConfig("MCP 接入地址测试", "test"))
			mcp.RegisterRoutes(api, mcp.NewService(store, mcp.WithTrustProxyHeaders(tt.trustProxy)), authSvc, tt.publicURL)
			var server *httptest.Server
			if tt.tls {
				server = httptest.NewTLSServer(r)
			} else {
				server = httptest.NewServer(r)
			}
			t.Cleanup(server.Close)
			req, err := http.NewRequest(http.MethodGet, server.URL+"/api/mcp/snippet", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			if tt.forwardedHost != "" {
				req.Header.Set("X-Forwarded-Host", tt.forwardedHost)
				req.Header.Set("X-Forwarded-Proto", tt.forwardedProto)
			}
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Fatalf("读取接入配置返回 HTTP %d", res.StatusCode)
			}
			var snippet struct {
				Endpoint     string `json:"endpoint"`
				ClientConfig struct {
					Servers map[string]struct{ URL string } `json:"mcpServers"`
				} `json:"client_config"`
			}
			if err := json.NewDecoder(res.Body).Decode(&snippet); err != nil {
				t.Fatal(err)
			}
			origin := tt.wantOrigin
			if origin == "" {
				origin = server.URL
			}
			want := origin + "/mcp"
			url := snippet.ClientConfig.Servers["colab-nexus"].URL
			if snippet.Endpoint != want || url != want {
				t.Errorf("声明地址 %q、客户端地址 %q，均应为 %q", snippet.Endpoint, url, want)
			}
		})
	}
}
