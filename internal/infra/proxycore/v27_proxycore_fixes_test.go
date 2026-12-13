// 本文件为 v2.2.27 代理内核高危修复的专项真实行为单元测试，覆盖地区识别专线清洗、多 IP 候补与超时保底、
// 订阅拉取 IPv4 优先、拨号器关闭哨兵以及四类协议与 Clash YAML 解析修复。
package proxycore

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
)

// TestV27RegionDetectionCarrierRoutesAndCNProtection 验证运营商专线标签清洗不误杀无国旗海外优化节点，
// 同时保持中国大陆、香港、古巴等受限地区仍被精准识别拦截。
func TestV27RegionDetectionCarrierRoutesAndCNProtection(t *testing.T) {
	recommendedCases := []struct {
		name     string
		wantCode string
	}{
		{"美国-CN2-GIA-01", "US"},
		{"美国-CN2GIA01", "US"},
		{"日本 CN2 02", "JP"},
		{"新加坡-洛杉矶-CN2", "US"},
		{"新加坡-CN2-GT-01", "SG"},
		{"美国-CU-01", "US"},
		{"日本-CU-优化", "JP"},
		{"新加坡-CU9929-01", "SG"},
		{"日本-CU4837-02", "JP"},
		{"新加坡-CMI-01", "SG"},
		{"美国-CMIN2-02", "US"},
		{"US-CN2-01", "US"},
		{"JP-CN2-GIA", "JP"},
		{"SG-CN2GIA01", "SG"},
		{"US-CU-01", "US"},
		{"CU-US-01", "US"},
		{"US-CN2-CU9929-CMIN2", "US"},
		{"美国-CN2-GIA-100GB", "US"},
		{"上海-US-CN2-GIA", "US"},
		{"深圳-JP-CU9929", "JP"},
	}
	for _, tc := range recommendedCases {
		got := DetectRegion(tc.name)
		if got.Code != tc.wantCode || !got.ColabRecommended {
			t.Errorf("海外专线优化节点 %q 识别异常：期望 (%s, rec=true)，实际 (%s, rec=%v, label=%s)",
				tc.name, tc.wantCode, got.Code, got.ColabRecommended, got.Label)
		}
	}

	restrictedCases := []struct {
		name     string
		wantCode string
	}{
		{"中国-CN2-GIA", "CN"},
		{"上海-CN2-01", "CN"},
		{"北京-CU-01", "CN"},
		{"北京-CU9929", "CN"},
		{"CN01", "CN"},
		{"CN-02", "CN"},
		{"CN20", "CN"},
		{"CN-US", "CN"},
		{"HK-CN2-GIA", "HK"},
		{"美国-香港-CN2", "HK"},
		{"CU02", "CU"},
		{"CU-01", "CU"},
		{"古巴-01", "CU"},
		{"US-Cuba", "CU"},
		{"SG-CUB01", "CU"},
		{"CN2-01", "UN"},
	}
	for _, tc := range restrictedCases {
		got := DetectRegion(tc.name)
		if got.Code != tc.wantCode || got.ColabRecommended {
			t.Errorf("受限或无海外归属节点 %q 识别异常：期望 (%s, rec=false)，实际 (%s, rec=%v, label=%s)",
				tc.name, tc.wantCode, got.Code, got.ColabRecommended, got.Label)
		}
	}
}

type delayedMockOutbound struct {
	adapter.Outbound
	delay       time.Duration
	lastBudget  time.Duration
	failErr     error
	dialedCount int
}

func (m *delayedMockOutbound) DialContext(ctx context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
	m.dialedCount++
	if dl, ok := ctx.Deadline(); ok {
		m.lastBudget = time.Until(dl)
	}
	if m.delay > 0 {
		timer := time.NewTimer(m.delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	if m.failErr != nil {
		return nil, m.failErr
	}
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return c1, nil
}

// TestV27MultiIPFallbackLimitAndTimeoutBudget 验证多 IP 域名候补出站上限、IPv4 优先、单次拨号最低超时下限与订阅拉取 IPv4 优先。
func TestV27MultiIPFallbackLimitAndTimeoutBudget(t *testing.T) {
	const host = "cdn16.proxy.example.org"
	addrs := make([]netip.Addr, 0, 16)
	// 故意将 8 个公网 IPv6 放在前部、8 个公网 IPv4 放在后部，模拟双栈大型 CDN 返回 16 个地址。
	for i := 1; i <= 8; i++ {
		addrs = append(addrs, netip.MustParseAddr(fmt.Sprintf("2606:2800:220:1::%x", i)))
	}
	for i := 1; i <= 8; i++ {
		addrs = append(addrs, netip.MustParseAddr(fmt.Sprintf("93.184.216.%d", 30+i)))
	}

	d, err := NewDialer(t.Context(), NodeConfig{
		Protocol: "socks5",
		Server:   host,
		Port:     1080,
	}, WithDNSResolver(r4MockResolver{addrs: map[string][]netip.Addr{host: addrs}}))
	if err != nil {
		t.Fatalf("16 IP 双栈域名构造拨号器失败：%v", err)
	}
	defer d.Close()

	if d.Config().Server != "93.184.216.31" {
		t.Fatalf("主出站必须优先锁选首个公网 IPv4 93.184.216.31，实际 %q", d.Config().Server)
	}
	if len(d.fallbacks) != maxDialerFallbackOutbounds {
		t.Fatalf("候补出站数量必须受上限 %d 约束，实际 %d", maxDialerFallbackOutbounds, len(d.fallbacks))
	}
	if _, exists := d.instance.Outbound().Outbound(fmt.Sprintf("proxy-%d", maxDialerFallbackOutbounds+1)); exists {
		t.Fatalf("超过上限的第 %d 个候补出站不应被实例化", maxDialerFallbackOutbounds+1)
	}

	// 验证单次尝试预算下限：6 秒总预算下即使存在多个候补，首 IP 预算仍不低于 2 秒（绝非 375ms）。
	if got := computeDialAttemptBudget(6*time.Second, 15); got < minDialAttemptBudget {
		t.Fatalf("6 秒预算 16 出口的首 IP 预算不应低于 %v，实际 %v", minDialAttemptBudget, got)
	}
	if got := computeDialAttemptBudget(3*time.Second, 3); got != 2*time.Second {
		t.Fatalf("3 秒预算 4 出口的预算应保底为 2 秒，实际 %v", got)
	}

	// 真实行为验证：模拟首 IP 握手耗时 500ms（高于原 16 IP 均分的 375ms 切碎线），在 6 秒总预算下必须成功连上而不被误杀。
	primary := &delayedMockOutbound{delay: 500 * time.Millisecond}
	fallbacks := make([]adapter.Outbound, 15)
	for i := range fallbacks {
		fallbacks[i] = &delayedMockOutbound{failErr: errors.New("不应走到候补出口")}
	}
	fakeDialer := &Dialer{
		outbound:         primary,
		fallbacks:        fallbacks,
		allowPrivateDest: true,
	}
	ctx6s, cancel6s := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel6s()
	conn, err := fakeDialer.DialContext(ctx6s, "tcp", "127.0.0.1:443")
	if err != nil {
		t.Fatalf("6 秒预算下 500ms 健康首 IP 不应被多 IP 预算均分误杀：%v", err)
	}
	_ = conn.Close()
	if primary.lastBudget < 1900*time.Millisecond {
		t.Fatalf("首 IP 实际获得的子超时预算过短：%v", primary.lastBudget)
	}

	// 验证订阅拉取 dialPinnedAddrs：双栈解析返回 [IPv6..., IPv4...] 时必须优先拨号 IPv4，规避无 IPv6 宿主机超时。
	var attempted []string
	fetchCtx, cancelFetch := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelFetch()
	fConn, err := dialPinnedAddrs(fetchCtx, func(_ context.Context, _, target string) (net.Conn, error) {
		attempted = append(attempted, target)
		if strings.HasPrefix(target, "[") {
			return nil, errors.New("模拟无 IPv6 宿主机不可达")
		}
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}, "tcp", "443", addrs, 10*time.Second)
	if err != nil {
		t.Fatalf("订阅拉取 IPv4 优先拨号应成功：%v", err)
	}
	_ = fConn.Close()
	if len(attempted) != 1 || attempted[0] != "93.184.216.31:443" {
		t.Fatalf("订阅拉取首次拨号必须直接尝试首个公网 IPv4 93.184.216.31:443，实际尝试序列=%v", attempted)
	}

	// 验证订阅拉取全部地址失败时最多尝试 maxFetchDialAddrs 个地址（IPv4 排前）。
	attempted = attempted[:0]
	_, err = dialPinnedAddrs(fetchCtx, func(_ context.Context, _, target string) (net.Conn, error) {
		attempted = append(attempted, target)
		return nil, errors.New("模拟连接被拒")
	}, "tcp", "443", addrs, 10*time.Second)
	if err == nil {
		t.Fatal("全部地址失败时应返回错误")
	}
	if len(attempted) != maxFetchDialAddrs {
		t.Fatalf("订阅拉取单跳尝试地址数应受上限 %d 限制，实际尝试 %d 次：%v", maxFetchDialAddrs, len(attempted), attempted)
	}
	for i, target := range attempted {
		if strings.HasPrefix(target, "[") {
			t.Fatalf("存在 8 个 IPv4 时前 %d 次尝试均应为 IPv4，第 %d 次却为 %s", maxFetchDialAddrs, i, target)
		}
	}
}

// TestV27DialerClosedSentinelAndIsClosed 验证拨号器关闭后暴露 IsClosed 与 ErrDialerClosed 哨兵错误。
func TestV27DialerClosedSentinelAndIsClosed(t *testing.T) {
	d, err := NewDialer(t.Context(), NodeConfig{
		Protocol: "socks5",
		Server:   "93.184.216.34",
		Port:     1080,
	})
	if err != nil {
		t.Fatalf("初始化拨号器失败：%v", err)
	}
	if d.IsClosed() {
		t.Fatal("刚初始化的拨号器不应处于已关闭状态")
	}
	if err := d.Close(); err != nil {
		t.Fatalf("关闭拨号器失败：%v", err)
	}
	if !d.IsClosed() {
		t.Fatal("调用 Close 后 IsClosed 必须返回 true")
	}
	_, err = d.DialContext(t.Context(), "tcp", "93.184.216.34:443")
	if !errors.Is(err, ErrDialerClosed) {
		t.Fatalf("已关闭拨号器再次拨号必须返回 ErrDialerClosed，实际：%v", err)
	}
}

// TestV27UnsupportedTransportRejectedNotDegraded 验证 xhttp/splithttp/kcp/quic 等未实现传输层在解析层、校验层与出站构造层均被显式拒绝。
func TestV27UnsupportedTransportRejectedNotDegraded(t *testing.T) {
	const fakeUUID = "11111111-2222-3333-4444-555555555555"

	for _, netType := range []string{"xhttp", "splithttp", "kcp", "mkcp", "quic"} {
		cfg := NodeConfig{
			Protocol: "vless",
			Server:   "93.184.216.34",
			Port:     443,
			UUID:     fakeUUID,
			Network:  netType,
			TLS:      true,
		}
		if _, err := buildV2RayTransport(cfg); !errors.Is(err, ErrUnsupportedTransport) {
			t.Errorf("buildV2RayTransport(%s) 必须返回 ErrUnsupportedTransport 而非静默退化裸 TCP，实际：%v", netType, err)
		}
		if _, err := ValidateAndNormalizeConfig(cfg, OutboundBuildOptions{}); !errors.Is(err, ErrUnsupportedTransport) {
			t.Errorf("ValidateAndNormalizeConfig(%s) 必须返回 ErrUnsupportedTransport，实际：%v", netType, err)
		}
		if _, err := BuildSingboxOutbound("proxy", cfg, OutboundBuildOptions{}); !errors.Is(err, ErrUnsupportedTransport) {
			t.Errorf("BuildSingboxOutbound(%s) 必须返回 ErrUnsupportedTransport，实际：%v", netType, err)
		}
		if _, err := NewDialer(t.Context(), cfg); !errors.Is(err, ErrUnsupportedTransport) {
			t.Errorf("NewDialer(%s) 必须返回 ErrUnsupportedTransport，实际：%v", netType, err)
		}
	}

	// 四种主流订阅格式中的 xhttp/kcp 节点均必须在解析层被明确跳过并计入 SkippedUnsupported。
	clashYAML := `
proxies:
  - {name: "US-XHTTP", type: vless, server: 93.184.216.34, port: 443, uuid: 11111111-2222-3333-4444-555555555555, tls: true, network: xhttp}
  - {name: "US-KCP", type: vmess, server: 93.184.216.35, port: 443, uuid: 11111111-2222-3333-4444-555555555555, network: kcp}
`
	if res := ParseSubscription(clashYAML); len(res.Nodes) != 0 || res.SkippedUnsupported != 2 {
		t.Fatalf("Clash YAML 不支持传输层应全部拦截：nodes=%d skipped=%d", len(res.Nodes), res.SkippedUnsupported)
	}

	singboxJSON := fmt.Sprintf(`{"outbounds":[{"type":"vless","tag":"US-SB-XHTTP","server":"93.184.216.34","server_port":443,"uuid":"%s","transport":{"type":"xhttp"}}]}`, fakeUUID)
	if res := ParseSubscription(singboxJSON); len(res.Nodes) != 0 || res.SkippedUnsupported != 1 {
		t.Fatalf("sing-box JSON 不支持传输层应拦截：nodes=%d skipped=%d", len(res.Nodes), res.SkippedUnsupported)
	}

	xrayJSON := fmt.Sprintf(`{"outbounds":[{"protocol":"vless","tag":"US-XR-KCP","settings":{"vnext":[{"address":"93.184.216.34","port":443,"users":[{"id":"%s"}]}]},"streamSettings":{"network":"kcp"}}]}`, fakeUUID)
	if res := ParseSubscription(xrayJSON); len(res.Nodes) != 0 || res.SkippedUnsupported != 1 {
		t.Fatalf("Xray JSON 不支持传输层应拦截：nodes=%d skipped=%d", len(res.Nodes), res.SkippedUnsupported)
	}

	vmessKCP := base64.StdEncoding.EncodeToString([]byte(`{"v":"2","ps":"US-VMess-KCP","add":"93.184.216.36","port":"443","id":"11111111-2222-3333-4444-555555555555","net":"kcp"}`))
	shareURIs := strings.Join([]string{
		fmt.Sprintf("vless://%s@93.184.216.34:443?type=xhttp&security=tls#US-URI-XHTTP", fakeUUID),
		"trojan://FAKE-PASS-TEST-ONLY@93.184.216.35:443?type=kcp#US-URI-KCP",
		"vmess://" + vmessKCP,
	}, "\n")
	if res := ParseSubscription(shareURIs); len(res.Nodes) != 0 || res.SkippedUnsupported != 3 {
		t.Fatalf("分享链接不支持传输层应全部拦截：nodes=%d skipped=%d", len(res.Nodes), res.SkippedUnsupported)
	}
}

// TestV27ClashSSPluginObfsAndBoolPluginOpts 验证 Clash plugin: obfs/simple-obfs 放行、anyString(bool) 不丢布尔项以及真实 sing-box 启动成功。
func TestV27ClashSSPluginObfsAndBoolPluginOpts(t *testing.T) {
	if anyString(true) != "true" || anyString(false) != "false" {
		t.Fatalf("anyString 必须支持 bool 类型：true=%q false=%q", anyString(true), anyString(false))
	}

	clashYAML := `
proxies:
  - name: "US-SS-Obfs"
    type: ss
    server: 93.184.216.34
    port: 8388
    cipher: aes-256-gcm
    password: FAKE-SS-PASS-TEST-ONLY
    plugin: obfs
    plugin-opts:
      mode: http
      host: bing.com
  - name: "JP-SS-SimpleObfs"
    type: ss
    server: 93.184.216.35
    port: 8388
    cipher: aes-256-gcm
    password: FAKE-SS-PASS-TEST-ONLY
    plugin: simple-obfs
    plugin-opts: "mode=tls;host=example.org"
  - name: "SG-SS-V2Ray-TLS"
    type: ss
    server: 93.184.216.36
    port: 443
    cipher: aes-256-gcm
    password: FAKE-SS-PASS-TEST-ONLY
    plugin: v2ray-plugin
    plugin-opts:
      mode: websocket
      tls: true
      mux: false
      host: cdn.example.org
      path: /ws
  - name: "DE-SS-V2Ray-NoTLS"
    type: ss
    server: 93.184.216.37
    port: 80
    cipher: aes-256-gcm
    password: FAKE-SS-PASS-TEST-ONLY
    plugin: v2ray-plugin
    plugin-opts:
      mode: websocket
      tls: false
      mux: true
      host: plain.example.org
      path: /ws
`
	res := ParseSubscription(clashYAML)
	if len(res.Nodes) != 4 {
		t.Fatalf("期望解析出 4 条 SS 插件节点，实际=%d（跳过=%d）", len(res.Nodes), res.SkippedTotal)
	}

	obfsNode := res.Nodes[0].Config
	if obfsNode.Plugin != "obfs-local" || !strings.Contains(obfsNode.PluginOpts, "obfs=http") || !strings.Contains(obfsNode.PluginOpts, "obfs-host=bing.com") {
		t.Fatalf("Clash plugin: obfs 规范化异常：plugin=%q opts=%q", obfsNode.Plugin, obfsNode.PluginOpts)
	}

	simpleObfsNode := res.Nodes[1].Config
	if simpleObfsNode.Plugin != "obfs-local" || simpleObfsNode.PluginOpts != "obfs=tls;obfs-host=example.org" {
		t.Fatalf("Clash plugin: simple-obfs 规范化异常：plugin=%q opts=%q", simpleObfsNode.Plugin, simpleObfsNode.PluginOpts)
	}

	v2TLSNode := res.Nodes[2].Config
	if v2TLSNode.Plugin != "v2ray-plugin" || !strings.Contains(v2TLSNode.PluginOpts, "tls=true") || !strings.Contains(v2TLSNode.PluginOpts, "mux=0") {
		t.Fatalf("v2ray-plugin 布尔参数丢失或未适配：plugin=%q opts=%q", v2TLSNode.Plugin, v2TLSNode.PluginOpts)
	}

	v2PlainNode := res.Nodes[3].Config
	if v2PlainNode.Plugin != "v2ray-plugin" || strings.Contains(v2PlainNode.PluginOpts, "tls=") || !strings.Contains(v2PlainNode.PluginOpts, "mux=1") {
		t.Fatalf("v2ray-plugin tls:false 不应透出 tls 键且 mux:true 应转为 mux=1：plugin=%q opts=%q", v2PlainNode.Plugin, v2PlainNode.PluginOpts)
	}

	// 真实交由内嵌 sing-box 初始化并启动每个插件出站，验证内核可 100% 识别解析结果。
	for _, node := range res.Nodes {
		d, err := NewDialer(t.Context(), node.Config)
		if err != nil {
			t.Fatalf("SS 插件节点 %q 初始化 sing-box 拨号器失败：%v（plugin=%q opts=%q）", node.Name, err, node.Config.Plugin, node.Config.PluginOpts)
		}
		_ = d.Close()
	}

	// 反向安全验证：非法插件路径仍被白名单拦杀。
	if p, o := SanitizeSSPlugin("/usr/bin/python3", "-c id"); p != "" || o != "" {
		t.Fatalf("非法 SS 插件必须被清空：plugin=%q opts=%q", p, o)
	}
}

// TestV27ClashYAMLUnquotedApostropheAndFlowBudget 验证流式/内联 Clash YAML 遇到未加引号撇号时不吞噬后续节点，且 rules 单边括号不误杀订阅。
func TestV27ClashYAMLUnquotedApostropheAndFlowBudget(t *testing.T) {
	clashYAML := `
port: 7890
proxies:
  - {name: Tom's US, type: vmess, server: 93.184.216.34, port: 443, uuid: 11111111-2222-3333-4444-555555555555, tls: true} # 节点一注释
  - {name: Côte d'Ivoire JP, type: trojan, server: 93.184.216.35, port: 443, password: FAKE-TROJAN-PASS-TEST-ONLY}
  - {name: King's Road SG, type: socks5, server: 93.184.216.36, port: 1080}
  - {name: 'Tom''s US, {VIP}', type: http, server: 93.184.216.37, port: 8080}
  - {name: US 'Fast Node, type: socks5, server: 93.184.216.38, port: 1080}
rules:
` + strings.Repeat("  - DOMAIN-KEYWORD,rule-with-unclosed[bracket\n", 40)

	res := ParseSubscription(clashYAML)
	if len(res.Nodes) != 5 {
		t.Fatalf("流式 YAML 含未加引号撇号与 40 条含单边括号规则时必须完整解析 5 个节点，实际=%d（format=%s skipped=%d）",
			len(res.Nodes), res.DetectedFormat, res.SkippedTotal)
	}
	wantNames := []string{"Tom's US", "Côte d'Ivoire JP", "King's Road SG", "Tom's US, {VIP}", "US 'Fast Node"}
	for i, want := range wantNames {
		if res.Nodes[i].Name != want {
			t.Errorf("第 %d 个节点名称损坏：期望 %q，实际 %q", i, want, res.Nodes[i].Name)
		}
	}

	// 顶层内联数组含未加引号撇号也必须完整拆出全部节点。
	inlineArr := `proxies: [
  {name: Tom's US, type: socks5, server: 93.184.216.34, port: 1080},
  {name: JP-After-Apostrophe, type: socks5, server: 93.184.216.35, port: 1080}
]`
	resArr := ParseSubscription(inlineArr)
	if len(resArr.Nodes) != 2 || resArr.Nodes[0].Name != "Tom's US" || resArr.Nodes[1].Name != "JP-After-Apostrophe" {
		t.Fatalf("顶层内联数组撇号解析异常：%#v", resArr.Nodes)
	}
}

// TestV27PreserveDisguisedHostUnderDNSPinning 验证 Clash http-opts 与 sing-box httpupgrade 的伪装 Host 头在 DNS IP 钉扎后绝不被覆写。
func TestV27PreserveDisguisedHostUnderDNSPinning(t *testing.T) {
	const (
		origDomain    = "edge-origin.proxy.example.org"
		disguiseHost1 = "disguise.cdn.example.org"
		disguiseHost2 = "backup.cdn.example.org"
		fakeUUID      = "11111111-2222-3333-4444-555555555555"
	)
	resolver := r4MockResolver{
		addrs: map[string][]netip.Addr{
			origDomain: {netip.MustParseAddr("93.184.216.34")},
		},
	}

	// 1. Clash http-opts 在 headers.Host 声明伪装域名列表。
	clashHTTP := fmt.Sprintf(`
proxies:
  - name: "US-Clash-HTTPOpts"
    type: vmess
    server: %s
    port: 80
    uuid: %s
    network: http
    http-opts:
      method: GET
      path:
        - /api/v1
      headers:
        Host:
          - %s
          - %s
`, origDomain, fakeUUID, disguiseHost1, disguiseHost2)
	resClash := ParseSubscription(clashHTTP)
	if len(resClash.Nodes) != 1 {
		t.Fatalf("Clash http-opts 解析失败：len=%d", len(resClash.Nodes))
	}
	if !reflect.DeepEqual(resClash.Nodes[0].Config.HTTPHosts, []string{disguiseHost1, disguiseHost2}) {
		t.Fatalf("Clash http-opts 未提取 headers.Host 到 HTTPHosts：实际 %v", resClash.Nodes[0].Config.HTTPHosts)
	}
	dClash, err := NewDialer(t.Context(), resClash.Nodes[0].Config, WithDNSResolver(resolver))
	if err != nil {
		t.Fatalf("Clash http-opts 构造拨号器失败：%v", err)
	}
	defer dClash.Close()
	if dClash.Config().Server != "93.184.216.34" || !reflect.DeepEqual(dClash.Config().HTTPHosts, []string{disguiseHost1, disguiseHost2}) {
		t.Fatalf("DNS 钉扎不得覆写 Clash http-opts 伪装 Host：server=%q hosts=%v", dClash.Config().Server, dClash.Config().HTTPHosts)
	}

	// 2. sing-box JSON httpupgrade 仅在 transport.headers.Host 声明伪装 Host。
	sbHU := fmt.Sprintf(`{"outbounds":[{"type":"vless","tag":"US-SB-HU","server":"%s","server_port":443,"uuid":"%s","tls":{"enabled":true},"transport":{"type":"httpupgrade","path":"/up","headers":{"Host":"%s"}}}]}`,
		origDomain, fakeUUID, disguiseHost1)
	resSB := ParseSubscription(sbHU)
	if len(resSB.Nodes) != 1 {
		t.Fatalf("sing-box httpupgrade 解析失败：len=%d", len(resSB.Nodes))
	}
	if resSB.Nodes[0].Config.HTTPUpgradeHost != disguiseHost1 {
		t.Fatalf("sing-box httpupgrade 未提取 headers.Host 到 HTTPUpgradeHost：实际 %q", resSB.Nodes[0].Config.HTTPUpgradeHost)
	}
	dSB, err := NewDialer(t.Context(), resSB.Nodes[0].Config, WithDNSResolver(resolver))
	if err != nil {
		t.Fatalf("sing-box httpupgrade 构造拨号器失败：%v", err)
	}
	defer dSB.Close()
	if dSB.Config().Server != "93.184.216.34" || dSB.Config().HTTPUpgradeHost != disguiseHost1 {
		t.Fatalf("DNS 钉扎不得覆写 sing-box httpupgrade 伪装 Host：server=%q host=%q", dSB.Config().Server, dSB.Config().HTTPUpgradeHost)
	}

	// 3. 历史已落盘配置兜底：HTTPHosts / HTTPUpgradeHost 为空但 Headers["host"] 已存在时，NewDialer DNS 钉扎不得覆盖为 origDomain。
	legacyHU := NodeConfig{
		Protocol:           "vless",
		Server:             origDomain,
		Port:               443,
		UUID:               fakeUUID,
		TLS:                true,
		Network:            "httpupgrade",
		HTTPUpgradePath:    "/legacy",
		HTTPUpgradeHeaders: map[string]string{"host": disguiseHost1},
	}
	dLegacyHU, err := NewDialer(t.Context(), legacyHU, WithDNSResolver(resolver))
	if err != nil {
		t.Fatalf("历史 httpupgrade 构造拨号器失败：%v", err)
	}
	defer dLegacyHU.Close()
	if dLegacyHU.Config().HTTPUpgradeHost != disguiseHost1 {
		t.Fatalf("历史 httpupgrade 经 DNS 钉扎后必须保留 headers 伪装 Host %q，实际 %q", disguiseHost1, dLegacyHU.Config().HTTPUpgradeHost)
	}

	legacyHTTP := NodeConfig{
		Protocol:    "vmess",
		Server:      origDomain,
		Port:        80,
		UUID:        fakeUUID,
		Network:     "http",
		HTTPPath:    "/legacy",
		HTTPHeaders: map[string]string{"Host": disguiseHost2},
	}
	dLegacyHTTP, err := NewDialer(t.Context(), legacyHTTP, WithDNSResolver(resolver))
	if err != nil {
		t.Fatalf("历史 http 构造拨号器失败：%v", err)
	}
	defer dLegacyHTTP.Close()
	if !reflect.DeepEqual(dLegacyHTTP.Config().HTTPHosts, []string{disguiseHost2}) {
		t.Fatalf("历史 http 经 DNS 钉扎后必须保留 headers 伪装 Host %q，实际 %v", disguiseHost2, dLegacyHTTP.Config().HTTPHosts)
	}
	outLegacyHTTP, err := BuildSingboxOutbound("proxy", legacyHTTP, OutboundBuildOptions{})
	if err != nil {
		t.Fatalf("BuildSingboxOutbound 历史 http 失败：%v", err)
	}
	vmOpts := outLegacyHTTP.Options.(*option.VMessOutboundOptions)
	if vmOpts.Transport == nil || !reflect.DeepEqual([]string(vmOpts.Transport.HTTPOptions.Host), []string{disguiseHost2}) {
		t.Fatalf("BuildSingboxOutbound 必须透出 headers 伪装 Host，实际 %+v", vmOpts.Transport)
	}
}
