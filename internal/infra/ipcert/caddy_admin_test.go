package ipcert

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type fakeCaddyRoute struct {
	ID    string `json:"@id,omitempty"`
	Match []struct {
		Host   []string `json:"host"`
		Method []string `json:"method"`
		Path   []string `json:"path"`
	} `json:"match"`
	Handle []struct {
		Handler    string              `json:"handler"`
		StatusCode int                 `json:"status_code"`
		Headers    map[string][]string `json:"headers"`
		Body       string              `json:"body"`
	} `json:"handle"`
	Terminal bool `json:"terminal"`
}

type fakeCaddyServer struct {
	Listen []string         `json:"listen"`
	Routes []fakeCaddyRoute `json:"routes,omitempty"`
}

type fakeCaddy struct {
	mu      sync.Mutex
	servers map[string]*fakeCaddyServer
	admin   *httptest.Server
	httpSrv *httptest.Server
}

func newFakeCaddy(t *testing.T, initial map[string]*fakeCaddyServer) *fakeCaddy {
	t.Helper()
	fc := &fakeCaddy{servers: initial}
	fc.admin = httptest.NewServer(http.HandlerFunc(fc.handleAdmin))
	fc.httpSrv = httptest.NewServer(http.HandlerFunc(fc.handlePort80))
	t.Cleanup(fc.admin.Close)
	t.Cleanup(fc.httpSrv.Close)
	return fc
}

func (f *fakeCaddy) handleAdmin(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	switch {
	case r.Method == http.MethodGet && p == "/config/apps/http/servers":
		_ = json.NewEncoder(w).Encode(f.servers)
	case r.Method == http.MethodPut && strings.HasPrefix(p, "/config/apps/http/servers/") && strings.HasSuffix(p, "/routes/0"):
		name := strings.TrimSuffix(strings.TrimPrefix(p, "/config/apps/http/servers/"), "/routes/0")
		srv, ok := f.servers[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		var route fakeCaddyRoute
		if err := json.NewDecoder(r.Body).Decode(&route); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		srv.Routes = append([]fakeCaddyRoute{route}, srv.Routes...)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPut && strings.HasPrefix(p, "/config/apps/http/servers/") && strings.HasSuffix(p, "/routes"):
		name := strings.TrimSuffix(strings.TrimPrefix(p, "/config/apps/http/servers/"), "/routes")
		srv, ok := f.servers[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		var routes []fakeCaddyRoute
		if err := json.NewDecoder(r.Body).Decode(&routes); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		srv.Routes = routes
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPut && strings.HasPrefix(p, "/config/apps/http/servers/"):
		name := strings.TrimPrefix(p, "/config/apps/http/servers/")
		var srv fakeCaddyServer
		if err := json.NewDecoder(r.Body).Decode(&srv); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.servers[name] = &srv
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/config/apps/http/servers/"):
		name := strings.TrimPrefix(p, "/config/apps/http/servers/")
		if _, ok := f.servers[name]; !ok {
			http.NotFound(w, r)
			return
		}
		delete(f.servers, name)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/id/"):
		id := strings.TrimPrefix(p, "/id/")
		removed := false
		for _, srv := range f.servers {
			next := srv.Routes[:0]
			for _, rt := range srv.Routes {
				if rt.ID == id {
					removed = true
					continue
				}
				next = append(next, rt)
			}
			srv.Routes = next
		}
		if !removed {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeCaddy) handlePort80(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	var routes []fakeCaddyRoute
	hasHTTP := false
	for _, srv := range f.servers {
		for _, l := range srv.Listen {
			if matchCaddyListenPort(l, testIP, "80") > 0 {
				hasHTTP = true
				routes = append(routes, srv.Routes...)
				break
			}
		}
	}
	f.mu.Unlock()
	for _, rt := range routes {
		if f.matchRoute(rt, r) {
			if len(rt.Handle) > 0 && rt.Handle[0].Handler == "static_response" {
				h := rt.Handle[0]
				for k, vals := range h.Headers {
					for _, v := range vals {
						w.Header().Add(k, v)
					}
				}
				code := h.StatusCode
				if code == 0 {
					code = http.StatusOK
				}
				w.WriteHeader(code)
				_, _ = io.WriteString(w, h.Body)
				return
			}
		}
	}
	// 无显式 80 服务时模拟 Caddy 自动跳转（如纯反代容器）；已挂载临时 80 服务时未命中验证路径返回 404。
	if !hasHTTP && r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
		http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusPermanentRedirect)
		return
	}
	http.NotFound(w, r)
}

func (f *fakeCaddy) matchRoute(rt fakeCaddyRoute, r *http.Request) bool {
	if len(rt.Match) == 0 {
		return true
	}
	for _, m := range rt.Match {
		if len(m.Host) > 0 {
			ok := false
			for _, h := range m.Host {
				if h == r.Host {
					ok = true
					break
				}
			}
			if !ok {
				continue
			}
		}
		if len(m.Method) > 0 {
			ok := false
			for _, meth := range m.Method {
				if meth == r.Method {
					ok = true
					break
				}
			}
			if !ok {
				continue
			}
		}
		if len(m.Path) > 0 {
			ok := false
			for _, p := range m.Path {
				if p == r.URL.Path {
					ok = true
					break
				}
			}
			if !ok {
				continue
			}
		}
		return true
	}
	return false
}

func TestCaddyAdminOnly443ServerIssueAndCleanRollback(t *testing.T) {
	// 复现纯 HTTPS 反向代理容器架构：仅有 srv0 监听 :443，无任何静态网站目录。
	fc := newFakeCaddy(t, map[string]*fakeCaddyServer{
		"srv0": {Listen: []string{":443"}},
	})
	i, ca := mockIssuer(t, "webroot")
	i.opts = Options{Method: "auto"}
	i.listen = func(context.Context, string) (net.Listener, error) { return nil, errors.New("端口被占用") }
	i.discover = func(context.Context, string, []string) (*localSite, error) {
		return nil, errors.New("未找到静态目录")
	}
	sites := []localSite{{httpAddr: fc.httpSrv.Listener.Addr().String()}}
	i.localSites = func(string) []localSite { return sites }
	i.caddyDiscover = func(ctx context.Context, ip string, _ []dockerContainerInfo) (*caddyBridge, error) {
		return discoverCaddyWithTargets(ctx, ip, []caddyTarget{{
			label:     "Docker 容器 edge-caddy",
			httpPort:  "80",
			adminBase: fc.admin.URL,
		}}, sites)
	}
	ca.mu.Lock()
	ca.addr = fc.httpSrv.Listener.Addr().String()
	ca.mu.Unlock()

	chain, err := i.issue(t.Context(), testIP, privateDir(t), testKey(t))
	if err != nil || len(chain) == 0 {
		t.Fatalf("仅监听 443 的 Caddy 自动协作签发失败：%v", err)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.servers) != 1 || fc.servers["srv0"] == nil || fc.servers[caddyTempServerID] != nil {
		t.Fatalf("签发结束后临时服务未无痕撤回：%v", fc.servers)
	}
}

func TestCaddyAdminExisting80ServerInsertsAtHeadAndCleansUp(t *testing.T) {
	existingRoute := fakeCaddyRoute{
		Handle: []struct {
			Handler    string              `json:"handler"`
			StatusCode int                 `json:"status_code"`
			Headers    map[string][]string `json:"headers"`
			Body       string              `json:"body"`
		}{{Handler: "static_response", StatusCode: 404, Body: "existing-catchall"}},
	}
	fc := newFakeCaddy(t, map[string]*fakeCaddyServer{
		"srv0": {Listen: []string{":80"}, Routes: []fakeCaddyRoute{existingRoute}},
	})
	i, ca := mockIssuer(t, "webroot")
	i.opts = Options{Method: "caddy"}
	sites := []localSite{{httpAddr: fc.httpSrv.Listener.Addr().String()}}
	i.localSites = func(string) []localSite { return sites }
	i.caddyDiscover = func(ctx context.Context, ip string, _ []dockerContainerInfo) (*caddyBridge, error) {
		return discoverCaddyWithTargets(ctx, ip, []caddyTarget{{
			label:     "宿主机 Caddy",
			httpPort:  "80",
			adminBase: fc.admin.URL,
		}}, sites)
	}
	ca.mu.Lock()
	ca.addr = fc.httpSrv.Listener.Addr().String()
	ca.mu.Unlock()

	chain, err := i.issue(t.Context(), testIP, privateDir(t), testKey(t))
	if err != nil || len(chain) == 0 {
		t.Fatalf("已有 80 服务的 Caddy 首位插路由签发失败：%v", err)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.servers["srv0"].Routes) != 1 || fc.servers["srv0"].Routes[0].ID != "" {
		t.Fatalf("已有 80 服务路由未恢复原状：%+v", fc.servers["srv0"].Routes)
	}
}

func TestCaddyAdminCleansUpOnCAFailure(t *testing.T) {
	fc := newFakeCaddy(t, map[string]*fakeCaddyServer{
		"srv0": {Listen: []string{":443"}},
	})
	i, ca := mockIssuer(t, "webroot-denied")
	i.opts = Options{Method: "caddy"}
	sites := []localSite{{httpAddr: fc.httpSrv.Listener.Addr().String()}}
	i.localSites = func(string) []localSite { return sites }
	i.caddyDiscover = func(ctx context.Context, ip string, _ []dockerContainerInfo) (*caddyBridge, error) {
		return discoverCaddyWithTargets(ctx, ip, []caddyTarget{{
			label:     "Docker 容器 caddy",
			httpPort:  "80",
			adminBase: fc.admin.URL,
		}}, sites)
	}
	ca.mu.Lock()
	ca.addr = fc.httpSrv.Listener.Addr().String()
	ca.mu.Unlock()

	if _, err := i.issue(t.Context(), testIP, privateDir(t), testKey(t)); err == nil {
		t.Fatal("CA 拒绝挑战时必须返回错误")
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if _, exists := fc.servers[caddyTempServerID]; exists {
		t.Fatal("CA 拒绝后仍残留临时 Caddy 验证服务")
	}
}

func TestMatchCaddyListenPort(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{testIP + ":80", 2},
		{"tcp4/" + testIP + ":80", 2},
		{":80", 1},
		{"0.0.0.0:80", 1},
		{"[::]:80", 1},
		{"tcp/:80", 1},
		{"127.0.0.1:80", 0},
		{":443", 0},
		{"1.2.3.4:80", 0},
	}
	for _, tc := range cases {
		if got := matchCaddyListenPort(tc.raw, testIP, "80"); got != tc.want {
			t.Errorf("监听地址 %q 期望 %d，实际 %d", tc.raw, tc.want, got)
		}
	}
}
