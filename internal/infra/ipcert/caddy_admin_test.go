package ipcert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
	// keepEmptyRoutes 模拟真实 Caddy 内存删除唯一路由后保留空数组 "routes": [] 的行为。
	keepEmptyRoutes bool
}

func (s *fakeCaddyServer) MarshalJSON() ([]byte, error) {
	if s.Routes != nil && len(s.Routes) == 0 && s.keepEmptyRoutes {
		return json.Marshal(struct {
			Listen []string         `json:"listen"`
			Routes []fakeCaddyRoute `json:"routes"`
		}{
			Listen: s.Listen,
			Routes: []fakeCaddyRoute{},
		})
	}
	type plain fakeCaddyServer
	return json.Marshal((*plain)(s))
}

type fakeCaddy struct {
	mu              sync.Mutex
	servers         map[string]*fakeCaddyServer
	admin           *httptest.Server
	httpSrv         *httptest.Server
	failDeleteCount int
	deleteCalls     []string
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
		if srv.Routes == nil && !srv.keepEmptyRoutes {
			http.Error(w, "routes key missing", http.StatusBadRequest)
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
		// 对齐真实 Caddy 管理接口契约：PUT 仅允许创建不存在的键，对已存在 routes（含空数组 []）返回 409 Conflict。
		if srv.Routes != nil || srv.keepEmptyRoutes {
			http.Error(w, "key already exists", http.StatusConflict)
			return
		}
		var routes []fakeCaddyRoute
		if err := json.NewDecoder(r.Body).Decode(&routes); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		srv.Routes = routes
		srv.keepEmptyRoutes = true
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
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/config/apps/http/servers/") && strings.HasSuffix(p, "/routes"):
		f.deleteCalls = append(f.deleteCalls, p)
		if f.failDeleteCount > 0 {
			f.failDeleteCount--
			http.Error(w, "simulated admin error", http.StatusInternalServerError)
			return
		}
		name := strings.TrimSuffix(strings.TrimPrefix(p, "/config/apps/http/servers/"), "/routes")
		srv, ok := f.servers[name]
		if !ok || (srv.Routes == nil && !srv.keepEmptyRoutes) {
			http.NotFound(w, r)
			return
		}
		srv.Routes = nil
		srv.keepEmptyRoutes = false
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/config/apps/http/servers/"):
		f.deleteCalls = append(f.deleteCalls, p)
		if f.failDeleteCount > 0 {
			f.failDeleteCount--
			http.Error(w, "simulated admin error", http.StatusInternalServerError)
			return
		}
		name := strings.TrimPrefix(p, "/config/apps/http/servers/")
		if _, ok := f.servers[name]; !ok {
			http.NotFound(w, r)
			return
		}
		delete(f.servers, name)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/id/"):
		f.deleteCalls = append(f.deleteCalls, p)
		if f.failDeleteCount > 0 {
			f.failDeleteCount--
			http.Error(w, "simulated admin error", http.StatusInternalServerError)
			return
		}
		id := strings.TrimPrefix(p, "/id/")
		removed := false
		for _, srv := range f.servers {
			next := make([]fakeCaddyRoute, 0, len(srv.Routes))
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
	if len(fc.servers) != 1 || fc.servers["srv0"] == nil {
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
	for name := range fc.servers {
		if isCaddyTempServerID(name) {
			t.Fatalf("CA 拒绝后仍残留临时 Caddy 验证服务：%s", name)
		}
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
		{"tcp4/0.0.0.0:80", 1},
		{"tcp6/[::]:80", 0},
		{"tcp6/:80", 0},
		{"TCP6/[::]:80", 0},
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

func TestS84Bug07FindCaddyHTTPServerSkipsTCP6OnlyServer(t *testing.T) {
	servers := map[string]caddyServerMeta{
		"srv0": {Listen: []string{"tcp6/[::]:80"}, Routes: []json.RawMessage{}},
		"srv1": {Listen: []string{"tcp4/0.0.0.0:80"}, Routes: []json.RawMessage{}},
	}
	name, hasRoutes := findCaddyHTTPServer(servers, testIP, "80")
	if name != "srv1" || !hasRoutes {
		t.Fatalf("BUG-07 findCaddyHTTPServer 应跳过纯 IPv6 的 tcp6/[::]:80（srv0）并选中 srv1，实际 name=%q hasRoutes=%v", name, hasRoutes)
	}

	onlyV6 := map[string]caddyServerMeta{
		"srv0": {Listen: []string{"tcp6/[::]:80"}, Routes: []json.RawMessage{}},
	}
	if name, _ := findCaddyHTTPServer(onlyV6, testIP, "80"); name != "" {
		t.Fatalf("仅存在纯 IPv6 监听服务时不应误选为 IPv4 通配服务，实际选中 %q", name)
	}
}

func TestCaddyAdminEmptyRoutesServerRemovesEmptyRoutesKey(t *testing.T) {
	// B09-06：空路由服务撤回时仅按随机 @id 删除本次临时验证路由，绝不发出无保护的 DELETE .../routes
	// 以消除删空竞态（保留空数组 []，且不含任何本工具临时路由）。
	fc := newFakeCaddy(t, map[string]*fakeCaddyServer{
		"srv0": {Listen: []string{":80"}},
	})
	target := caddyTarget{
		label:     "宿主机 Caddy",
		httpPort:  "80",
		adminBase: fc.admin.URL,
	}
	cleanup, err := target.inject(t.Context(), testIP, "tok-empty-12345678", "proof-empty")
	if err != nil {
		t.Fatalf("空路由服务挂载失败：%v", err)
	}
	cleanup()

	fc.mu.Lock()
	routes := append([]fakeCaddyRoute(nil), fc.servers["srv0"].Routes...)
	calls := append([]string(nil), fc.deleteCalls...)
	fc.mu.Unlock()
	if len(routes) != 0 {
		t.Fatalf("空路由服务撤回后仍残留路由：%+v", routes)
	}
	if strings.Contains(strings.Join(calls, ","), "/config/apps/http/servers/srv0/routes") {
		t.Fatalf("B09-06 禁止发无保护的 DELETE .../routes 以防删空竞态，实际删除请求：%v", calls)
	}
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "/id/"+caddyTempRouteID+"_") {
		t.Fatalf("期望仅删除带随机后缀的本次临时路由，实际删除请求：%v", calls)
	}
}

func TestCaddyAdminEmptyRoutesPreservesConcurrentUserRoute(t *testing.T) {
	fc := newFakeCaddy(t, map[string]*fakeCaddyServer{
		"srv0": {Listen: []string{":80"}},
	})
	target := caddyTarget{
		label:     "宿主机 Caddy",
		httpPort:  "80",
		adminBase: fc.admin.URL,
	}
	cleanup, err := target.inject(t.Context(), testIP, "tok-concurrent-1234", "proof-concurrent")
	if err != nil {
		t.Fatalf("空路由服务挂载失败：%v", err)
	}
	// 模拟验证窗口内管理员并发新增了一条业务路由：撤回时只删临时路由，绝不清空整个 routes。
	fc.mu.Lock()
	fc.servers["srv0"].Routes = append(fc.servers["srv0"].Routes, fakeCaddyRoute{ID: "user_route"})
	fc.mu.Unlock()
	cleanup()

	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.servers["srv0"].Routes) != 1 || fc.servers["srv0"].Routes[0].ID != "user_route" {
		t.Fatalf("并发新增的用户路由被误删：%+v", fc.servers["srv0"].Routes)
	}
}

func TestCaddyAdminCleanupRetriesAndWarnsOnPersistentFailure(t *testing.T) {
	origDelay := caddyCleanupRetryDelay
	origWarn := caddyWarnf
	caddyCleanupRetryDelay = time.Millisecond
	var warnings []string
	var warnMu sync.Mutex
	caddyWarnf = func(format string, args ...any) {
		warnMu.Lock()
		warnings = append(warnings, fmt.Sprintf(format, args...))
		warnMu.Unlock()
	}
	t.Cleanup(func() {
		caddyCleanupRetryDelay = origDelay
		caddyWarnf = origWarn
	})

	// 场景 1：首次删除报 500、第二次重试成功，应无告警且彻底撤回。
	fcRetry := newFakeCaddy(t, map[string]*fakeCaddyServer{
		"srv0": {Listen: []string{":443"}},
	})
	targetRetry := caddyTarget{label: "测试 Caddy", httpPort: "80", adminBase: fcRetry.admin.URL}
	cleanupRetry, err := targetRetry.inject(t.Context(), testIP, "tok-retry-12345678", "proof-retry")
	if err != nil {
		t.Fatal(err)
	}
	fcRetry.mu.Lock()
	fcRetry.failDeleteCount = 1
	fcRetry.mu.Unlock()
	cleanupRetry()
	fcRetry.mu.Lock()
	stillThere := false
	for name := range fcRetry.servers {
		if isCaddyTempServerID(name) {
			stillThere = true
			break
		}
	}
	retryCalls := len(fcRetry.deleteCalls)
	fcRetry.mu.Unlock()
	if stillThere || retryCalls != 2 {
		t.Fatalf("期望重试 1 次后成功撤回，stillThere=%v calls=%d", stillThere, retryCalls)
	}
	warnMu.Lock()
	if len(warnings) != 0 {
		t.Fatalf("重试成功后不应记录告警：%v", warnings)
	}
	warnMu.Unlock()

	// 场景 2：持续报 500 时重试耗尽，不得静默吞错，必须输出告警与重载指引。
	fcFail := newFakeCaddy(t, map[string]*fakeCaddyServer{
		"srv0": {Listen: []string{":443"}},
	})
	targetFail := caddyTarget{label: "测试 Caddy", httpPort: "80", adminBase: fcFail.admin.URL}
	cleanupFail, err := targetFail.inject(t.Context(), testIP, "tok-fail-12345678", "proof-fail")
	if err != nil {
		t.Fatal(err)
	}
	fcFail.mu.Lock()
	fcFail.failDeleteCount = 10
	fcFail.mu.Unlock()
	cleanupFail()
	fcFail.mu.Lock()
	failCalls := len(fcFail.deleteCalls)
	fcFail.mu.Unlock()
	if failCalls != 3 {
		t.Fatalf("期望撤回失败重试 3 次，实际 %d 次", failCalls)
	}
	warnMu.Lock()
	joined := strings.Join(warnings, "\n")
	warnMu.Unlock()
	if !strings.Contains(joined, "撤回") || !strings.Contains(joined, "systemctl reload caddy") {
		t.Fatalf("撤回持续失败未输出清晰告警与恢复指引：%q", joined)
	}
}

type trackedConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *trackedConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func TestDialWithCancelGuardClosesConnOnCancelRace(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	dialEntered := make(chan struct{})
	releaseDial := make(chan struct{})
	c1, c2 := net.Pipe()
	defer c2.Close()
	tc := &trackedConn{Conn: c1}

	done := make(chan error, 1)
	go func() {
		conn, err := dialWithCancelGuard(ctx, func(context.Context) (net.Conn, error) {
			close(dialEntered)
			<-releaseDial
			return tc, nil
		})
		if conn != nil {
			_ = conn.Close()
			done <- errors.New("上下文已取消后不应返回活动连接")
			return
		}
		done <- err
	}()

	<-dialEntered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("期望返回 context.Canceled，实际 %v", err)
	}
	close(releaseDial)

	deadline := time.Now().Add(2 * time.Second)
	for !tc.closed.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !tc.closed.Load() {
		t.Fatal("取消竞态下后台已建连接未被关闭，存在句柄泄漏")
	}
}
