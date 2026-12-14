// 本文件为代理内核安全与解析边界专项回归单测，覆盖影梭 v2ray-plugin 白名单、
// 在飞关闭错误链自愈、经代理目标解析校验、地区标签边界、Clash YAML 与协议解析边界。
package proxycore

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
)

// TestR29SSV2RayPluginWhitelistAndAllEntrypointsNormalization 验证 M-01：
// 1. 严禁 cert / c\ert / certRaw 等任意本地证书路径与非白名单参数穿透；
// 2. 字符串、字典、ss:// 分享链接（含编码分号与裸分号）全入口统一省略 tls=false 并规范化 mux=false/true。
func TestR29SSV2RayPluginWhitelistAndAllEntrypointsNormalization(t *testing.T) {
	// 1. 攻击载荷：直接 cert=、反斜杠绕过 c\ert=、certRaw=、非白名单 mode=quic 与 loglevel。
	cases := []struct {
		name      string
		rawOpts   string
		mustHave  []string
		mustAvoid []string
	}{
		{
			name:      "阻断直接cert与certRaw并保留合法选项",
			rawOpts:   "mode=websocket;tls;cert=/etc/passwd;certRaw=AAAA;host=cdn.example.org;path=/ws;mux=false;loglevel=debug",
			mustHave:  []string{"mode=websocket", "host=cdn.example.org", "path=/ws", "mux=0", "tls=true"},
			mustAvoid: []string{"cert", "/etc/passwd", "certRaw", "loglevel"},
		},
		{
			name:      "阻断SIP003反斜杠转义绕过cert",
			rawOpts:   `tls=true;c\ert=/etc/shadow;ce\rtRaw=BBBB;mode=quic;host=safe.example.org`,
			mustHave:  []string{"host=safe.example.org", "tls=true"},
			mustAvoid: []string{"cert", "shadow", "quic"},
		},
		{
			name:      "字符串入口清洗tls=false与mux=false",
			rawOpts:   "mode=websocket;tls=false;mux=false;host=plain.example.org;path=/plain",
			mustHave:  []string{"mode=websocket", "mux=0", "host=plain.example.org", "path=/plain"},
			mustAvoid: []string{"tls"},
		},
		{
			name:      "字符串入口清洗tls=0与mux=true与后值覆盖前值",
			rawOpts:   "tls;tls=0;mux=true;host=override.example.org",
			mustHave:  []string{"mux=1", "host=override.example.org"},
			mustAvoid: []string{"tls"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plugin, opts := SanitizeSSPlugin("v2ray-plugin", tc.rawOpts)
			if plugin != "v2ray-plugin" {
				t.Fatalf("期望插件名 v2ray-plugin，实际 %q", plugin)
			}
			for _, want := range tc.mustHave {
				if !strings.Contains(opts, want) {
					t.Errorf("清洗后缺少期望参数 %q，实际 opts=%q", want, opts)
				}
			}
			for _, bad := range tc.mustAvoid {
				if strings.Contains(strings.ToLower(opts), strings.ToLower(bad)) {
					t.Errorf("清洗后残留禁止内容 %q，实际 opts=%q", bad, opts)
				}
			}
			// 交由真实 sing-box 内核初始化，确认可正常启动且无参数解析错误。
			d, err := NewDialer(t.Context(), NodeConfig{
				Protocol:   "shadowsocks",
				Server:     "93.184.216.34",
				Port:       443,
				Method:     "aes-256-gcm",
				Password:   "FAKE-SS-PASS-TEST-ONLY",
				Plugin:     plugin,
				PluginOpts: opts,
			})
			if err != nil {
				t.Fatalf("清洗后 v2ray-plugin 初始化 sing-box 失败：%v（opts=%q）", err, opts)
			}
			_ = d.Close()
		})
	}

	// 2. 字典形态含字符串值 "false" 及 host 值内夹带 ";cert=/etc/passwd" 注入。
	dictOpts := formatSSPluginOpts("v2ray-plugin", map[string]any{
		"mode":    "websocket",
		"tls":     "false",
		"mux":     "false",
		"cert":    "/etc/passwd",
		"certRaw": "FAKE-CERT-RAW",
		"host":    "edge.example.org;cert=/etc/passwd",
		"path":    "/ws",
	})
	if strings.Contains(dictOpts, "tls=") {
		t.Fatalf("字典字符串 tls:\"false\" 必须省略 tls 键，实际 opts=%q", dictOpts)
	}
	if !strings.Contains(dictOpts, "mux=0") {
		t.Fatalf("字典字符串 mux:\"false\" 必须规范为 mux=0，实际 opts=%q", dictOpts)
	}
	if strings.Contains(dictOpts, ";cert=") {
		t.Fatalf("字典值内夹带的 ;cert= 不得成为独立参数键，实际 opts=%q", dictOpts)
	}

	// 3. 分享链接入口（URL 编码分号与裸分号两种形态）均须清洗 tls=false / mux=false 并剥离 cert=。
	ui := base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:FAKE-SS-URI-PASS-ONLY"))
	uriList := strings.Join([]string{
		"ss://" + ui + "@93.184.216.34:80/?plugin=v2ray-plugin%3Bmode%3Dwebsocket%3Btls%3Dfalse%3Bmux%3Dfalse%3Bcert%3D%2Fetc%2Fpasswd%3Bhost%3Dplain1.example.org#US-URI-Encoded",
		"ss://" + ui + "@93.184.216.35:80/?plugin=v2ray-plugin;mode=websocket;tls=false;mux=false;cert=/etc/passwd;host=plain2.example.org#US-URI-RawSemi",
	}, "\n")
	res := ParseSubscription(uriList)
	if len(res.Nodes) != 2 {
		t.Fatalf("期望解析出 2 个 ss:// v2ray-plugin 节点，实际 %d", len(res.Nodes))
	}
	for _, n := range res.Nodes {
		if n.Config.Plugin != "v2ray-plugin" {
			t.Fatalf("节点 %s 插件丢失：%q", n.Name, n.Config.Plugin)
		}
		if strings.Contains(n.Config.PluginOpts, "tls") || strings.Contains(n.Config.PluginOpts, "cert") {
			t.Fatalf("节点 %s 未清洗 tls=false 或 cert=：%q", n.Name, n.Config.PluginOpts)
		}
		if !strings.Contains(n.Config.PluginOpts, "mux=0") {
			t.Fatalf("节点 %s 未将 mux=false 规范为 mux=0：%q", n.Name, n.Config.PluginOpts)
		}
		d, err := NewDialer(t.Context(), n.Config)
		if err != nil {
			t.Fatalf("分享链接 v2ray-plugin 节点 %s 启动 sing-box 失败：%v", n.Name, err)
		}
		_ = d.Close()
	}

	// 4. 校验层/出站构造层纵深防御：即使历史落盘配置直接带 cert=/etc/passwd，NewDialer 也必须自动剥离而非读文件。
	dLegacy, err := NewDialer(t.Context(), NodeConfig{
		Protocol:   "shadowsocks",
		Server:     "93.184.216.36",
		Port:       443,
		Method:     "aes-256-gcm",
		Password:   "FAKE-LEGACY-PASS-ONLY",
		Plugin:     "v2ray-plugin",
		PluginOpts: "tls=true;cert=/nonexistent/host/secret.pem;mux=false",
	})
	if err != nil {
		t.Fatalf("落盘配置中含 cert= 应被出站校验层自动剥离后正常初始化，实际失败：%v", err)
	}
	if strings.Contains(dLegacy.Config().PluginOpts, "cert") {
		t.Fatalf("出站校验层未剥离 cert=：%q", dLegacy.Config().PluginOpts)
	}
	_ = dLegacy.Close()
}

type closingInFlightOutbound struct {
	adapter.Outbound
	onDial   func()
	retErr   error
	dialCnt  atomic.Int32
}

func (m *closingInFlightOutbound) DialContext(_ context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
	m.dialCnt.Add(1)
	if m.onDial != nil {
		m.onDial()
	}
	return nil, m.retErr
}

// TestR29DialContextInFlightClosePreservesErrChainAndStopsFallbacks 验证 M-02：
// 在飞拨号中途被订阅刷新或主动驱逐关闭时，立刻返回包装 ErrDialerClosed 的错误且停止空转候补。
func TestR29DialContextInFlightClosePreservesErrChainAndStopsFallbacks(t *testing.T) {
	var d *Dialer
	fb1 := &closingInFlightOutbound{retErr: errors.New("不应尝试候补 1")}
	fb2 := &closingInFlightOutbound{retErr: errors.New("不应尝试候补 2")}
	primary := &closingInFlightOutbound{
		onDial: func() {
			// 模拟在飞拨号中途发生订阅刷新或主动驱逐关闭拨号器。
			_ = d.Close()
		},
		retErr: errors.New("use of closed network connection secret=FAKE-SECRET-VALUE-999"),
	}
	d = &Dialer{
		outbound:         primary,
		fallbacks:        []adapter.Outbound{fb1, fb2},
		cfg:              NodeConfig{Password: "FAKE-SECRET-VALUE-999"},
		allowPrivateDest: true,
	}

	_, err := d.DialContext(context.Background(), "tcp", "127.0.0.1:443")
	if err == nil {
		t.Fatal("预期在飞关闭后返回错误，实际为 nil")
	}
	if !errors.Is(err, ErrDialerClosed) {
		t.Fatalf("在飞关闭必须保留 ErrDialerClosed 错误链以触发上层自愈重建，实际：%v", err)
	}
	if strings.Contains(err.Error(), "FAKE-SECRET-VALUE-999") {
		t.Fatalf("错误文本未脱敏节点凭据：%v", err)
	}
	if fb1.dialCnt.Load() != 0 || fb2.dialCnt.Load() != 0 {
		t.Fatalf("拨号器关闭后不得继续空转后续候补出站：fb1=%d fb2=%d", fb1.dialCnt.Load(), fb2.dialCnt.Load())
	}

	// 另验证底层仅返回 net.ErrClosed（但拨号器标记未置位）时，末次返回仍用 %w 保留 net.ErrClosed 错误链。
	d2 := &Dialer{
		outbound:         &closingInFlightOutbound{retErr: net.ErrClosed},
		allowPrivateDest: true,
	}
	_, err2 := d2.DialContext(context.Background(), "tcp", "127.0.0.1:443")
	if !errors.Is(err2, net.ErrClosed) {
		t.Fatalf("底层返回 net.ErrClosed 时必须用 %%w 保留错误链，实际：%v", err2)
	}
}

// TestR29DialerTargetDNSResolutionSSRFGuard 验证 S-01(③)：经代理目标域名解析指向云元数据/回环/私网时必须阻断。
func TestR29DialerTargetDNSResolutionSSRFGuard(t *testing.T) {
	resolver := r4MockResolver{
		addrs: map[string][]netip.Addr{
			"meta.rebind.test":    {netip.MustParseAddr("169.254.169.254")},
			"ec2v6.rebind.test":   {netip.MustParseAddr("fd00:ec2::254")},
			"loop.rebind.test":    {netip.MustParseAddr("127.0.0.1")},
			"private.rebind.test": {netip.MustParseAddr("10.0.0.5")},
			"safe.public.test":    {netip.MustParseAddr("93.184.216.34")},
		},
	}
	mockOut := &delayedMockOutbound{}
	d := &Dialer{
		outbound:         mockOut,
		resolver:         resolver,
		allowPrivateDest: false,
	}

	for _, badTarget := range []string{
		"meta.rebind.test:80",
		"ec2v6.rebind.test:80",
		"loop.rebind.test:8080",
		"private.rebind.test:443",
	} {
		if _, err := d.DialContext(context.Background(), "tcp", badTarget); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("目标 %s 解析指向危险地址必须返回 ErrSSRFBlocked，实际：%v", badTarget, err)
		}
	}
	if mockOut.dialedCount != 0 {
		t.Fatalf("被拦截目标绝不应触达底层出站拨号，实际 dialedCount=%d", mockOut.dialedCount)
	}

	conn, err := d.DialContext(context.Background(), "tcp", "safe.public.test:443")
	if err != nil {
		t.Fatalf("公网安全目标应放行，实际失败：%v", err)
	}
	_ = conn.Close()
}

// TestR29RegionDetectionCompactCarrierAndTrafficUnit 验证 P2-02：
// 编号紧贴专线标签（US01CN2/JP2CN2GIA/SG1CN2）与无空格流量单位（Node100GB/Server50GB）不再误杀或误判。
func TestR29RegionDetectionCompactCarrierAndTrafficUnit(t *testing.T) {
	cases := []struct {
		name     string
		wantCode string
		wantRec  bool
	}{
		{"US01CN2", "US", true},
		{"JP2CN2GIA", "JP", true},
		{"SG1CN2", "SG", true},
		{"US01CU9929", "US", true},
		{"JP02CMI", "JP", true},
		{"US100GB", "US", true},
		{"Node100GB", "UN", false},
		{"Server50GB", "UN", false},
		{"100GB-UK", "GB", true},
		{"GB01", "GB", true},
		{"CN20", "CN", false},
		{"CN01", "CN", false},
		{"CN2-01", "UN", false},
	}
	for _, tc := range cases {
		got := DetectRegion(tc.name)
		if got.Code != tc.wantCode || got.ColabRecommended != tc.wantRec {
			t.Errorf("节点 %q 地区识别异常：期望 (%s, rec=%v)，实际 (%s, rec=%v)",
				tc.name, tc.wantCode, tc.wantRec, got.Code, got.ColabRecommended)
		}
	}
}

// TestR29ClashYAMLBoundaryFixes 验证 P2-03：
// 同缩进闭合多行流式对象、首尾方括号节点名、块级单边未闭合括号与流式对象内裸露右花括号。
func TestR29ClashYAMLBoundaryFixes(t *testing.T) {
	yamlText := `
proxies:
  - {
      name: US-Multiline-SameIndent,
      type: socks5,
      server: 93.184.216.34,
      port: 1080
  }
  - name: [🇺🇸] 洛杉矶 [1x]
    type: socks5
    server: 93.184.216.35
    port: 1080
  - name: [IEPL] 日本 [高速]
    type: socks5
    server: 93.184.216.36
    port: 1080
  - name: [US 洛杉矶未闭合
    type: socks5
    server: 93.184.216.37
    port: 1080
  - {name: JP-BareBrace a}b, type: socks5, server: 93.184.216.38, port: 1080}
`
	res := ParseSubscription(yamlText)
	if len(res.Nodes) != 5 {
		t.Fatalf("期望解析出全部 5 个边界节点，实际 %d（skipped=%d）", len(res.Nodes), res.SkippedTotal)
	}
	want := []struct {
		name   string
		region string
	}{
		{"US-Multiline-SameIndent", "US"},
		{"[🇺🇸] 洛杉矶 [1x]", "US"},
		{"[IEPL] 日本 [高速]", "JP"},
		{"[US 洛杉矶未闭合", "US"},
		{"JP-BareBrace a}b", "JP"},
	}
	for i, w := range want {
		if res.Nodes[i].Name != w.name || res.Nodes[i].RegionCode != w.region {
			t.Errorf("第 %d 个节点解析不符：期望 name=%q region=%q，实际 name=%q region=%q",
				i, w.name, w.region, res.Nodes[i].Name, res.Nodes[i].RegionCode)
		}
	}
}

// TestR29ProtocolParserBoundaryFixes 验证 P2-04：
// ss:// 裸分号不丢插件、hy2:// 尾冒号与空格密码保留、Clash h2-opts.path 数组与 sing-box 整数秒 hop_interval。
func TestR29ProtocolParserBoundaryFixes(t *testing.T) {
	// 1. ss:// 裸分号插件
	ui := base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:FAKE-SS-OBFS-PASS-ONLY"))
	ssRes := ParseSubscription("ss://" + ui + "@93.184.216.34:8388/?plugin=obfs-local;obfs=http;obfs-host=a.com#US-Obfs-RawSemi")
	if len(ssRes.Nodes) != 1 {
		t.Fatalf("ss:// 裸分号插件节点解析失败：len=%d", len(ssRes.Nodes))
	}
	if ssRes.Nodes[0].Config.Plugin != "obfs-local" || ssRes.Nodes[0].Config.PluginOpts != "obfs=http;obfs-host=a.com" {
		t.Fatalf("ss:// 裸分号插件参数异常：plugin=%q opts=%q", ssRes.Nodes[0].Config.Plugin, ssRes.Nodes[0].Config.PluginOpts)
	}

	// 2. hy2:// 尾冒号与前后空格密码保留
	hy2URIs := strings.Join([]string{
		"hy2://FAKE-TAIL-COLON:@93.184.216.34:443#US-Hy2-Colon",
		"hy2://%20FAKE-SPACE%20@93.184.216.35:443#JP-Hy2-Space",
	}, "\n")
	hy2Res := ParseSubscription(hy2URIs)
	if len(hy2Res.Nodes) != 2 {
		t.Fatalf("hy2:// 边界密码解析失败：len=%d", len(hy2Res.Nodes))
	}
	if hy2Res.Nodes[0].Config.Password != "FAKE-TAIL-COLON:" {
		t.Fatalf("hy2:// 尾冒号密码被篡改：%q", hy2Res.Nodes[0].Config.Password)
	}
	if hy2Res.Nodes[1].Config.Password != " FAKE-SPACE " {
		t.Fatalf("hy2:// 含空格密码被篡改：%q", hy2Res.Nodes[1].Config.Password)
	}
	// 校验经 ValidateAndNormalizeConfig 后密码仍不被静默裁剪
	if norm, err := ValidateAndNormalizeConfig(hy2Res.Nodes[1].Config, OutboundBuildOptions{}); err != nil || norm.Password != " FAKE-SPACE " {
		t.Fatalf("ValidateAndNormalizeConfig 不应篡改空格密码：norm=%q err=%v", norm.Password, err)
	}

	// 3. Clash h2-opts.path 数组提取
	clashH2 := `
proxies:
  - name: US-H2-ArrayPath
    type: vless
    server: 93.184.216.34
    port: 443
    uuid: 11111111-2222-3333-4444-555555555555
    tls: true
    network: h2
    h2-opts:
      host:
        - h2.example.org
      path:
        - /h2-custom
`
	h2Res := ParseSubscription(clashH2)
	if len(h2Res.Nodes) != 1 || h2Res.Nodes[0].Config.HTTPPath != "/h2-custom" {
		t.Fatalf("Clash h2-opts.path 数组解析失败：nodes=%+v", h2Res.Nodes)
	}

	// 4. sing-box hop_interval 整数秒兼容
	sbHy2 := `{"outbounds":[{"type":"hysteria2","tag":"US-SB-Hy2","server":"93.184.216.34","server_port":443,"server_ports":["20000:20010"],"hop_interval":30,"password":"FAKE-HY2-PASS-ONLY"}]}`
	sbRes := ParseSubscription(sbHy2)
	if len(sbRes.Nodes) != 1 || sbRes.Nodes[0].Config.HopInterval != "30s" {
		t.Fatalf("sing-box hop_interval 纯整数秒未规范为 30s：nodes=%+v", sbRes.Nodes)
	}
}
