package ipcert

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func TestValidateRelayListenRejectsUnsafeAddresses(t *testing.T) {
	locals := []netip.Addr{
		netip.MustParseAddr("127.0.0.1"),
		netip.MustParseAddr("172.18.0.1"),
		netip.MustParseAddr("10.0.0.5"),
	}
	for _, good := range []string{"127.0.0.1:18080", "172.18.0.1:18080", "10.0.0.5:28080"} {
		if err := validateRelayListenWithAddrs(good, locals); err != nil {
			t.Errorf("合法地址 %s 被误拒：%v", good, err)
		}
	}
	for _, bad := range []string{
		"", "127.0.0.1", "0.0.0.0:18080", "93.184.216.34:18080",
		"127.0.0.1:80", "127.0.0.1:443", "127.0.0.1:70000",
		"[::1]:18080", "192.168.99.99:18080",
	} {
		if err := validateRelayListenWithAddrs(bad, locals); err == nil {
			t.Errorf("非法监听地址 %s 必须被拦截", bad)
		}
	}
}

func TestRelayPrecheckIssueAndClose(t *testing.T) {
	// 先抢一个空闲回环端口供反代转发协作模式监听，模拟真实外部反代指向该端口。
	probeLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relayAddr := probeLn.Addr().String()
	probeLn.Close()

	targetURL, _ := url.Parse("http://" + relayAddr)
	rp := httputil.NewSingleHostReverseProxy(targetURL)
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
			rp.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	defer proxySrv.Close()

	i, ca := mockIssuer(t, "webroot")
	i.opts = Options{Method: "relay", RelayListen: relayAddr}
	i.listen = func(ctx context.Context, addr string) (net.Listener, error) {
		return new(net.ListenConfig).Listen(ctx, "tcp4", addr)
	}
	i.localSites = func(string) []localSite {
		return []localSite{{httpAddr: proxySrv.Listener.Addr().String()}}
	}
	ca.mu.Lock()
	ca.addr = proxySrv.Listener.Addr().String()
	ca.mu.Unlock()

	chain, err := i.issue(t.Context(), testIP, privateDir(t), testKey(t))
	if err != nil || len(chain) == 0 {
		t.Fatalf("反代转发协作模式签发失败：%v", err)
	}
	// 验证签发完成后临时监听端口已彻底关闭（可以立刻重新绑定）。
	checkLn, err := net.Listen("tcp4", relayAddr)
	if err != nil {
		t.Fatalf("签发结束后反代协作端口未关闭：%v", err)
	}
	checkLn.Close()
}

func TestRelayPrecheckFailureDoesNotOrderCert(t *testing.T) {
	probeLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relayAddr := probeLn.Addr().String()
	probeLn.Close()

	// 模拟反代尚未配置转发：80 端口直接返回 308 跳转。
	brokenProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "Caddy")
		http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusPermanentRedirect)
	}))
	defer brokenProxy.Close()

	i, ca := mockIssuer(t, "webroot")
	i.opts = Options{Method: "relay", RelayListen: relayAddr}
	i.listen = func(ctx context.Context, addr string) (net.Listener, error) {
		return new(net.ListenConfig).Listen(ctx, "tcp4", addr)
	}
	i.localSites = func(string) []localSite {
		return []localSite{{httpAddr: brokenProxy.Listener.Addr().String()}}
	}

	_, err = i.issue(t.Context(), testIP, privateDir(t), testKey(t))
	if err == nil || !strings.Contains(err.Error(), "反代转发预检未通过") || !strings.Contains(err.Error(), "308") {
		t.Fatalf("期望返回包含 308 诊断的预检失败，实际：%v", err)
	}
	ca.mu.Lock()
	defer ca.mu.Unlock()
	if ca.orders != 0 || ca.registrations != 0 {
		t.Fatalf("预检未通过不得向 CA 注册或下单，实际注册 %d、下单 %d", ca.registrations, ca.orders)
	}
}
