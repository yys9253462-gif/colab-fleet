package colab

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestR33Origin(t *testing.T) {
	for _, s := range []string{"http://example.colab.dev", "wss://example.colab.dev", "https://example.invalid", "https://example.colab.dev:8080", "https://user@example.colab.dev"} {
		if _, err := BuildSSHWSURL(s, ""); err == nil {
			t.Error("非官方加密端点未拦截")
		}
	}
	for _, s := range []string{"https://example.prod.colab.dev", "https://test.googleusercontent.com:443"} {
		if u, err := BuildSSHWSURL(s, ""); err != nil || !strings.HasPrefix(u, "wss://") {
			t.Error("正常端点失败")
		}
	}
}
func TestR33ManagerClosed(t *testing.T) {
	m := NewTunnelManager()
	m.CloseAll()
	if _, e := m.getOrOpenLocked(t.Context(), TunnelConnectOptions{NodeID: "missing"}, false); !errors.Is(e, net.ErrClosed) {
		t.Error("关闭后仍接受隧道打开")
	}
	if _, e := m.getOrOpenSSHLocked(t.Context(), SSHDirectOptions{NodeID: "missing"}, false); !errors.Is(e, net.ErrClosed) {
		t.Error("关闭后仍接受SSH打开")
	}
}
func TestR33ProxyCancellation(t *testing.T) {
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer ln.Close()
	u, _ := url.Parse("http://" + ln.Addr().String())
	dial, e := newPinnedUpstreamProxyDialer(u)
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := make(chan error, 1)
	go func() {
		conn, err := dial(ctx, "tcp", "example.invalid:443")
		if conn != nil {
			conn.Close()
		}
		out <- err
	}()
	ln.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
	c, e := ln.Accept()
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	cancel()
	select {
	case e := <-out:
		if e == nil {
			t.Error("取消后不应移交连接")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("取消后仍等待握手")
	}
}
func TestR33AddressPolicy(t *testing.T) {
	for _, name := range []string{"192.0.0.192", "metadata.aliyuncs.com"} {
		if ValidateSSHHostStatic(name, false) == nil {
			t.Errorf("自有主机校验遗漏 %s", name)
		}
		if _, _, _, err := parseAndValidateOutboundProxyURL("http://" + name); err == nil {
			t.Errorf("代理校验遗漏 %s", name)
		}
	}
}

func TestR33HandshakeOwner(t *testing.T) {
	srv := startFakeSSHTestServer(t, "test", "fixture", nil, func(string) (string, int) { return "", 0 })
	for i := 0; i < 6; i++ {
		opts := SSHDirectOptions{NodeID: "fixture", Host: srv.host, Port: srv.port, User: "test", AuthType: "password", Credential: "fixture", allowLoopbackForTest: true}
		tun, err := openDirectSSHTunnel(t.Context(), opts, "local")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		if !tun.isAlive() {
			t.Fatal("握手返回后的连接被错误关闭")
		}
		tun.close()
	}
}

func TestR33CLIProxyOwnership(t *testing.T) {
	profile := fixtureCLIProfile(t)
	defer setProxyResolverForTest(&stubProxyResolver{records: map[string][]netip.Addr{"proxy.test": {netip.MustParseAddr("198.51.100.5")}}})()
	profile.SetDefaultProxy("http://proxy.test:9000")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	command := profile.command(ctx, "whoami")
	vars := strings.Join(command.Env, "\n")
	if strings.Contains(vars, "proxy.test:9000") || !strings.Contains(vars, "127.0.0.1:") {
		t.Error("子进程未使用本地核验出口")
	}
	profile.SetDefaultProxy("invalid")
	if profile.command(ctx, "sessions").Err == nil {
		t.Error("无效代理未阻止启动")
	}
}
func TestR33RegionInventory(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("HTTP_PROXY", "")
	p := fixtureCLIProfile(t)
	writeCLIState(t, p, "sessions", "")
	os.WriteFile(filepath.Join(p.home, "fixture-check-route"), nil, 0600)
	_, err := p.AllocateConcurrentWithReceipt(t.Context(), "parallel-1", "T4", false, func(ctx context.Context, n, a string) (net.Conn, error) { return nil, errors.New("未连接") }, &AllocationReceipt{})
	if err != nil {
		t.Errorf("并发清单预检没有跟随出口: %T", err)
	}
}

func TestR33HandshakeInterruptOwnsSocket(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, allow := make(chan struct{}), make(chan struct{})
	defer close(allow)
	finish := watchSSHHandshake(ctx, func() { close(started); <-allow })
	cancel()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("超时中断未执行")
	}
	if !errors.Is(finish(), context.Canceled) {
		t.Fatal("中断已开始，连接不应交给连接池")
	}
}
