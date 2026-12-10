// 本文件验证第 4 轮红队 P0-2 拨号器生产环境强制 DNS SSRF 复核，并清零 proxycore A 档剩余 0% 函数。
package proxycore

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"

	C "github.com/sagernet/sing-box/constant"
)

type r4MockResolver struct {
	addrs map[string][]netip.Addr
}

func (r r4MockResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if list, ok := r.addrs[strings.ToLower(strings.TrimSuffix(host, "."))]; ok {
		return list, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func TestR4DialerEnforcesDNSSSRFByDefaultAndZeroCovHelpers(t *testing.T) {
	ctx := context.Background()

	// 1. 核心反证点（P0-2）：不传 WithDNSResolver 时，生产模式（未开启 AllowPrivateServerForTest）
	// 必须强制走系统默认解析器执行 DNS SSRF 复核，绝不允许跳过复核直接放行一个根本无法公网解析的非法域名节点！
	domainCfg := NodeConfig{
		Protocol: "socks5",
		Server:   "ssrf-rebind-nonexistent-r4.invalid",
		Port:     1080,
	}
	if _, err := NewDialer(ctx, domainCfg); err == nil {
		t.Fatal("未注入自定义 resolver 时 NewDialer 仍必须执行默认 DNS SSRF 复核，绝不可跳过复核直接建连")
	}

	// 2. 注入 WithDNSResolver：解析到阿里云元数据 100.100.100.200 或 AWS 元数据 169.254.169.254 必须返回 ErrSSRFBlocked。
	resBlocked := r4MockResolver{
		addrs: map[string][]netip.Addr{
			"evil-meta.example.org": {netip.MustParseAddr("169.254.169.254")},
			"good-pub.example.org":  {netip.MustParseAddr("93.184.216.34")},
		},
	}
	if _, err := NewDialer(ctx, NodeConfig{Protocol: "socks5", Server: "evil-meta.example.org", Port: 1080}, WithDNSResolver(resBlocked)); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("DNS 解析到云元数据必须返回 ErrSSRFBlocked，实际: %v", err)
	}

	// 3. 解析到合法公网 IP 93.184.216.34 时，应锁死 Server 为该公网 IP 防止 DNS 重绑定，同时保留原始域名作为 TLS SNI。
	d, err := NewDialer(ctx, NodeConfig{
		Protocol: "trojan",
		Server:   "good-pub.example.org",
		Port:     443,
		Password: "FAKE-TROJAN-PASS-TEST-ONLY",
		TLS:      true,
	}, WithDNSResolver(resBlocked))
	if err != nil {
		t.Fatalf("合法公网域名经 DNS 复核应成功建连拨号器: %v", err)
	}
	if d.Config().Server != "93.184.216.34" || d.Config().SNI != "good-pub.example.org" {
		_ = d.Close()
		t.Fatalf("域名拨号器应锁死公网 IP 且保留原域名 SNI，实际 server=%q sni=%q", d.Config().Server, d.Config().SNI)
	}
	_ = d.Close()

	// 4. 覆盖 WithHysteria2PortHopping 选项。
	var opt dialerOptions
	WithHysteria2PortHopping()(&opt)
	if !opt.enableHysteria2PortHopping {
		t.Fatal("WithHysteria2PortHopping 应置位 enableHysteria2PortHopping")
	}

	// 5. 覆盖 translateSingboxError 三条分支（nil、ErrQUICNotIncluded、普通底层错误）。
	if translateSingboxError(nil, NodeConfig{}) != nil {
		t.Fatal("translateSingboxError(nil) 应返回 nil")
	}
	if err := translateSingboxError(C.ErrQUICNotIncluded, NodeConfig{Protocol: "hysteria2"}); err == nil || !strings.Contains(err.Error(), "with_quic") {
		t.Fatalf("ErrQUICNotIncluded 应转译为含 with_quic 的中文提示，实际: %v", err)
	}
	if err := translateSingboxError(errors.New("mock low-level boom"), NodeConfig{Protocol: "vless"}); err == nil || !strings.Contains(err.Error(), "mock low-level boom") {
		t.Fatalf("普通错误转译异常: %v", err)
	}

	// 6. 覆盖 sanitizeHTTPMethod 合法与非法方法。
	if got := sanitizeHTTPMethod(" post "); got != "POST" {
		t.Fatalf("sanitizeHTTPMethod(post) 预期 POST 实际 %q", got)
	}
	if got := sanitizeHTTPMethod("BAD METHOD\r\n"); got != "" {
		t.Fatalf("sanitizeHTTPMethod 非法输入应返回空串，实际 %q", got)
	}
}
