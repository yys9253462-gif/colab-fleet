// 本文件验证第 5 轮代理拨号器 DNS 锁 IP 加固：双栈域名优先锁选公网 IPv4（防仅 IPv4 云主机锁死 IPv6 秒败）、纯 IPv6 回退、Trojan 强制 TLS SNI 与 H2 Host 回填。
package proxycore

import (
	"context"
	"net/netip"
	"testing"
)

func TestR5DialerPrefersIPv4OverIPv6AndPreservesTrojanSNIAndH2Host(t *testing.T) {
	ctx := context.Background()
	resolver := r4MockResolver{
		addrs: map[string][]netip.Addr{
			// 故意将公网 IPv6 放在索引 0、公网 IPv4 放在索引 1，模拟双栈 DNS 优先返回 AAAA 场景。
			"dualstack.proxy.example.org": {
				netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"),
				netip.MustParseAddr("93.184.216.34"),
			},
			"ipv6only.proxy.example.org": {
				netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"),
			},
		},
	}

	// 1. 双栈域名必须严格优先锁选公网 IPv4，绝不锁死首位 IPv6。
	// 同时故意给 Trojan 传入 TLS=false 且 SNI=""，验证自动补齐 TLS=true 与原域名 SNI 防止退化为 IP。
	dTrojan, err := NewDialer(ctx, NodeConfig{
		Protocol: "trojan",
		Server:   "dualstack.proxy.example.org",
		Port:     443,
		Password: "FAKE-TROJAN-DUALSTACK-TEST-ONLY",
		TLS:      false,
		SNI:      "",
	}, WithDNSResolver(resolver))
	if err != nil {
		t.Fatalf("双栈 Trojan 节点构造拨号器失败: %v", err)
	}
	cfg := dTrojan.Config()
	_ = dTrojan.Close()
	if cfg.Server != "93.184.216.34" {
		t.Fatalf("双栈解析 [IPv6, IPv4] 时必须优先锁选公网 IPv4 93.184.216.34，实际锁选了 %q", cfg.Server)
	}
	if !cfg.TLS || cfg.SNI != "dualstack.proxy.example.org" {
		t.Fatalf("Trojan 域名锁 IP 后必须保持 TLS=true 且回填原域名 SNI，实际 tls=%v sni=%q", cfg.TLS, cfg.SNI)
	}

	// 2. VMess + h2 传输层且 HTTPHosts 为空时，改写为公网 IPv4 后必须回填原域名至 HTTPHosts。
	dH2, err := NewDialer(ctx, NodeConfig{
		Protocol: "vmess",
		Server:   "dualstack.proxy.example.org",
		Port:     443,
		UUID:     "00000000-0000-4000-8000-000000000001",
		Network:  "h2",
		TLS:      true,
	}, WithDNSResolver(resolver))
	if err != nil {
		t.Fatalf("双栈 VMess-h2 节点构造拨号器失败: %v", err)
	}
	cfgH2 := dH2.Config()
	_ = dH2.Close()
	if cfgH2.Server != "93.184.216.34" {
		t.Fatalf("VMess-h2 节点应优先锁选 IPv4，实际 %q", cfgH2.Server)
	}
	if len(cfgH2.HTTPHosts) != 1 || cfgH2.HTTPHosts[0] != "dualstack.proxy.example.org" {
		t.Fatalf("h2 传输层锁 IP 后必须回填原域名 HTTPHosts，实际 %v", cfgH2.HTTPHosts)
	}

	// 3. 纯 IPv6 域名（无 IPv4 记录）应优雅回退至首个公网 IPv6。
	dV6, err := NewDialer(ctx, NodeConfig{
		Protocol: "socks5",
		Server:   "ipv6only.proxy.example.org",
		Port:     1080,
	}, WithDNSResolver(resolver))
	if err != nil {
		t.Fatalf("纯 IPv6 公网节点构造拨号器失败: %v", err)
	}
	cfgV6 := dV6.Config()
	_ = dV6.Close()
	if cfgV6.Server != "2606:2800:220:1:248:1893:25c8:1946" {
		t.Fatalf("纯 IPv6 域名应回退公网 IPv6，实际 %q", cfgV6.Server)
	}
}
