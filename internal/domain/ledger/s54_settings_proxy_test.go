package ledger

import (
	"context"
	"net/netip"
	"testing"
)

func TestS54P265DefaultProxyBlocksTransitionTunnelLoopback(t *testing.T) {
	blocked := []string{
		"http://[64:ff9b::127.0.0.1]:80",
		"http://[64:ff9b::127.0.0.1]:7890",
		"http://[64:ff9b:1::127.0.0.1]:80",
		"http://[2002:7f00:0001::1]:80",
		"http://[::127.0.0.1]:80",
		"http://[2001::80ff:fffe]:80",
		"socks5://[2001::80ff:fffe]:1080",
	}
	for _, raw := range blocked {
		if err := validateProxyURL(raw); err == nil {
			t.Errorf("P2-65 过渡隧道封装回环代理地址未被拦截：%s", raw)
		}
	}

	// DNS 解析返回过渡隧道封装回环地址时同样必须拦截。
	origLookup := lookupDefaultProxyHostIPs
	t.Cleanup(func() { lookupDefaultProxyHostIPs = origLookup })
	lookupDefaultProxyHostIPs = func(_ context.Context, _ string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("64:ff9b::127.0.0.1")}, nil
	}
	if err := validateProxyURL("http://tunnel-loopback.example.org.internal:8080"); err == nil {
		t.Error("P2-65 解析至过渡隧道封装回环地址的域名未被拦截")
	}

	// 合法标准回环（>=1024）与合法公网 IPv6 代理必须保持放行。
	lookupDefaultProxyHostIPs = origLookup
	for _, okURL := range []string{
		"http://127.0.0.1:7890",
		"http://[::1]:7890",
		"http://localhost:7890",
		"http://[2606:4700:4700::1111]:8080",
	} {
		if err := validateProxyURL(okURL); err != nil {
			t.Errorf("合法代理地址 %s 被误拦截: %v", okURL, err)
		}
	}
}
