package colab

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestR35InvalidDefaultCannotReuseTunnel(t *testing.T) {
	p := fixtureCLIProfile(t)
	opts := TunnelConnectOptions{CLIProfile: p, CLISessionName: "sample", RuntimeID: "ep-id"}
	if p.SetDefaultProxy("http://127.0.0.1:9010") != nil {
		t.Fatal("合法地址")
	}
	before := tunnelTargetKey(opts)
	if p.SetDefaultProxy("invalid") == nil || before == tunnelTargetKey(opts) {
		t.Fatal("配置失效仍匹配旧隧道")
	}
}
func TestR35CLITunnelInventoryUsesRegion(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("HTTP_PROXY", "")
	p := fixtureCLIProfile(t)
	writeCLIState(t, p, "check-route", "1")
	opts := TunnelConnectOptions{CLIProfile: p, CLISessionName: "absent", RuntimeID: "ep-id", DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("仅测试本地会话")
	}}
	_, err := openPublicCLITunnel(t.Context(), opts)
	if !errors.Is(err, errCLIWrongSession) {
		t.Errorf("会话替身没有经过指定出口，错误 %v", err)
	}
}
func TestR35ConsistentHostPolicy(t *testing.T) {
	for _, h := range []string{"metadata.nic.google", "metadata.platformequinix.com", "demo.compute.internal"} {
		if ValidateSSHHostStatic(h, false) == nil || validateOutboundProxyHostStatic(h) == nil {
			t.Errorf("保留域名未拒绝 %s", h)
		}
	}
}

func TestR35CommandReleasesBridgeBeforeReturn(t *testing.T) {
	p := fixtureCLIProfile(t)
	defer setProxyResolverForTest(&stubProxyResolver{records: map[string][]netip.Addr{"proxy.test": {netip.MustParseAddr("198.51.100.5")}}})()
	if err := p.SetDefaultProxy("http://proxy.test:9010"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := p.command(ctx, "whoami")
	var addr string
	for _, v := range cmd.Env {
		if value, ok := strings.CutPrefix(v, "HTTPS_PROXY="); ok {
			u, err := url.Parse(value)
			if err != nil {
				t.Fatal("替身地址无效")
			}
			addr = u.Host
		}
	}
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatal("没有启动内部桥")
	}
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	// 不借助父上下文取消，子命令完成就应释放所属端口。
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		c.Close()
		t.Fatal("子进程已结束，本地代理仍在监听")
	}
}
