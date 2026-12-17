package proxycore

import (
	"context"
	"net/netip"
	"strings"
	"testing"
)

func TestS54P144ClashYAMLDoubleQuotedUnescape(t *testing.T) {
	clashYAML := `proxies:
  - {name: "\uD83C\uDDFA\uD83C\uDDF8 \u7F8E\u56FD 01", type: vless, server: 93.184.216.34, port: 443, uuid: 11111111-1111-1111-1111-111111111111, tls: true, network: ws, ws-opts: {path: "\/vless\/ws", headers: {Host: "us.example.invalid"}}}
  - name: "\uD83C\uDDEF\uD83C\uDDF5 \u65E5\u672C 02"
    type: trojan
    server: 93.184.216.35
    port: 443
    password: "pass\/word\"123"
    sni: "jp.example.invalid"
`
	res := ParseSubscription(clashYAML)
	if len(res.Nodes) != 2 {
		t.Fatalf("应解析出 2 个代理节点，实际 %d (skipped=%+v)", len(res.Nodes), res)
	}
	n0 := res.Nodes[0]
	if n0.Name != "🇺🇸 美国 01" || n0.RegionCode != "US" || !n0.ColabRecommended || n0.Config.WSPath != "/vless/ws" {
		t.Fatalf("P1-44 节点 0 解码异常：Name=%q Region=%q Rec=%v WSPath=%q", n0.Name, n0.RegionCode, n0.ColabRecommended, n0.Config.WSPath)
	}
	n1 := res.Nodes[1]
	if n1.Name != "🇯🇵 日本 02" || n1.RegionCode != "JP" || !n1.ColabRecommended || n1.Config.Password != `pass/word"123` {
		t.Fatalf("P1-44 节点 1 解码异常：Name=%q Region=%q Rec=%v Pass=%q", n1.Name, n1.RegionCode, n1.ColabRecommended, n1.Config.Password)
	}

	// 同时验证 YAML 1.2 专有转义（\U 32位码点、\x 十六进制、\ 空格）与 \/ 混用。
	gotYAML := unquoteYAMLScalar(`"\U0001F1FA\U0001F1F8\x20\/path\ ok"`)
	if gotYAML != "🇺🇸 /path ok" {
		t.Fatalf("P1-44 YAML 专有转义混用解码失败：got=%q want=%q", gotYAML, "🇺🇸 /path ok")
	}
}

func TestS54S53P264DialerBackfillsShadowsocksPluginHost(t *testing.T) {
	ctx := context.Background()
	resolver := r4MockResolver{
		addrs: map[string][]netip.Addr{
			"v2ss.proxy.example.org":  {netip.MustParseAddr("93.184.216.34")},
			"obfss.proxy.example.org": {netip.MustParseAddr("93.184.216.35")},
		},
	}

	t.Run("v2ray-plugin 省略 host 时钉扎 IP 前回填原始域名", func(t *testing.T) {
		d, err := NewDialer(ctx, NodeConfig{
			Protocol:   "shadowsocks",
			Server:     "v2ss.proxy.example.org",
			Port:       443,
			Method:     "aes-256-gcm",
			Password:   "FAKE-SS-V2-PASS-0001",
			Plugin:     "v2ray-plugin",
			PluginOpts: "mode=websocket;tls=true;path=/ws",
		}, WithDNSResolver(resolver))
		if err != nil {
			t.Fatalf("构造 v2ray-plugin 拨号器失败: %v", err)
		}
		defer d.Close()
		cfg := d.Config()
		if cfg.Server != "93.184.216.34" {
			t.Fatalf("Server 应钉扎为公网 IP，实际 %q", cfg.Server)
		}
		if !strings.Contains(cfg.PluginOpts, "host=v2ss.proxy.example.org") || !strings.Contains(cfg.PluginOpts, "tls=true") || !strings.Contains(cfg.PluginOpts, "path=/ws") {
			t.Fatalf("S53-P2-64 v2ray-plugin 未回填原始域名 host：got=%q", cfg.PluginOpts)
		}
	})

	t.Run("obfs-local 省略 obfs-host 时钉扎 IP 前回填原始域名", func(t *testing.T) {
		d, err := NewDialer(ctx, NodeConfig{
			Protocol:   "shadowsocks",
			Server:     "obfss.proxy.example.org",
			Port:       8388,
			Method:     "aes-256-gcm",
			Password:   "FAKE-SS-OBFS-PASS-0002",
			Plugin:     "obfs",
			PluginOpts: "obfs=http",
		}, WithDNSResolver(resolver))
		if err != nil {
			t.Fatalf("构造 obfs-local 拨号器失败: %v", err)
		}
		defer d.Close()
		cfg := d.Config()
		if cfg.Server != "93.184.216.35" {
			t.Fatalf("Server 应钉扎为公网 IP，实际 %q", cfg.Server)
		}
		if cfg.Plugin != "obfs-local" || !strings.Contains(cfg.PluginOpts, "obfs-host=obfss.proxy.example.org") || !strings.Contains(cfg.PluginOpts, "obfs=http") {
			t.Fatalf("S53-P2-64 obfs-local 未回填原始域名 obfs-host：plugin=%q opts=%q", cfg.Plugin, cfg.PluginOpts)
		}
	})

	t.Run("v2ray-plugin 空参数同样回填原始域名且已显式指定主机时绝不覆盖", func(t *testing.T) {
		dEmpty, err := NewDialer(ctx, NodeConfig{
			Protocol:   "shadowsocks",
			Server:     "v2ss.proxy.example.org",
			Port:       443,
			Method:     "aes-256-gcm",
			Password:   "FAKE-SS-EMPTY-PASS-0003",
			Plugin:     "v2ray-plugin",
			PluginOpts: "",
		}, WithDNSResolver(resolver))
		if err != nil {
			t.Fatalf("构造空参数 v2ray-plugin 拨号器失败: %v", err)
		}
		defer dEmpty.Close()
		if dEmpty.Config().PluginOpts != "host=v2ss.proxy.example.org" {
			t.Fatalf("S53-P2-64 空参数 v2ray-plugin 应回填 host=v2ss.proxy.example.org，实际 %q", dEmpty.Config().PluginOpts)
		}

		dExplicit, err := NewDialer(ctx, NodeConfig{
			Protocol:   "shadowsocks",
			Server:     "v2ss.proxy.example.org",
			Port:       443,
			Method:     "aes-256-gcm",
			Password:   "FAKE-SS-EXP-PASS-0004",
			Plugin:     "v2ray-plugin",
			PluginOpts: "mode=websocket;host=cdn.example.org;tls=true",
		}, WithDNSResolver(resolver))
		if err != nil {
			t.Fatalf("构造显式 host 拨号器失败: %v", err)
		}
		defer dExplicit.Close()
		if !strings.Contains(dExplicit.Config().PluginOpts, "host=cdn.example.org") || strings.Contains(dExplicit.Config().PluginOpts, "v2ss.proxy.example.org") {
			t.Fatalf("已显式指定 host 不应被覆盖：got=%q", dExplicit.Config().PluginOpts)
		}

		dObfsExplicit, err := NewDialer(ctx, NodeConfig{
			Protocol:   "shadowsocks",
			Server:     "obfss.proxy.example.org",
			Port:       8388,
			Method:     "aes-256-gcm",
			Password:   "FAKE-SS-OBFS-EXP-0005",
			Plugin:     "obfs-local",
			PluginOpts: "obfs=tls;host=bing.example.org",
		}, WithDNSResolver(resolver))
		if err != nil {
			t.Fatalf("构造显式 obfs-host 拨号器失败: %v", err)
		}
		defer dObfsExplicit.Close()
		if !strings.Contains(dObfsExplicit.Config().PluginOpts, "obfs-host=bing.example.org") || strings.Contains(dObfsExplicit.Config().PluginOpts, "obfss.proxy.example.org") {
			t.Fatalf("已显式指定 obfs host 不应被覆盖：got=%q", dObfsExplicit.Config().PluginOpts)
		}
	})
}
