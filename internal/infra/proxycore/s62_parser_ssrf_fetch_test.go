// 本文件为 S62 专题 2 回归测试：覆盖 Clash YAML 前导零保留（R1-P1-2/R3-P2-1）、
// 块序列未闭合与畸形引号及 URI Fragment 二次解码（R2-OPT-1/R1-OPT-6）、
// SSRF 网段与多点后缀及协议边界（R1-P2-7/R2-P2-6）、订阅链接脱敏/错误脱敏/HTTPS 防降级（R1-P2-1/R1-P2-8/R2-P2-1/R2-OPT-2）、
// Hysteria2 带宽溢出与跳频下限及拨号认证错不放大（R2-P2-5/R2-OPT-3）、香港宽频与 LA-CA 区域识别（R1-P2-9）。
package proxycore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
)

// TestS62ClashYAMLPreservesLeadingZerosAndSign 验证未加引号前导零纯数字与前导加号的 short-id、密码、用户名均保留原始词面量。
func TestS62ClashYAMLPreservesLeadingZerosAndSign(t *testing.T) {
	yamlDoc := `proxies:
  - name: "US-Reality-Zero"
    type: vless
    server: proxy.example.com
    port: 443
    uuid: 11111111-2222-3333-4444-555555555555
    tls: true
    servername: example.com
    reality-opts:
      public-key: ` + s62ValidRealityPBK + `
      short-id: 00112233
  - name: "US-Reality-AllZero"
    type: vless
    server: proxy2.example.com
    port: 443
    uuid: 11111111-2222-3333-4444-555555555555
    tls: true
    servername: example.com
    reality-opts:
      public-key: ` + s62ValidRealityPBK + `
      short-id: 00000000
  - name: "JP-SS-ZeroPass"
    type: ss
    server: ss.example.com
    port: 8388
    cipher: aes-256-gcm
    password: 001234
  - name: "SG-Hy2-ZeroPass"
    type: hysteria2
    server: hy2.example.com
    port: 443
    password: +009876
    obfs: salamander
    obfs-password: 000111
  - name: "DE-Socks-ZeroAuth"
    type: socks5
    server: sk.example.com
    port: 1080
    username: 007
    password: 008
`
	res := ParseSubscription(yamlDoc)
	if len(res.Nodes) != 5 {
		t.Fatalf("期望解析出 5 个合法节点，实际 %d (skipped=%+v)", len(res.Nodes), res)
	}
	if got := res.Nodes[0].Config.RealityShortID; got != "00112233" {
		t.Fatalf("Reality short-id 前导零丢失：期望 \"00112233\"，实际 %q", got)
	}
	if got := res.Nodes[1].Config.RealityShortID; got != "00000000" {
		t.Fatalf("全零 Reality short-id 被坍缩：期望 \"00000000\"，实际 %q", got)
	}
	if got := res.Nodes[2].Config.Password; got != "001234" {
		t.Fatalf("SS 密码前导零丢失：期望 \"001234\"，实际 %q", got)
	}
	if got := res.Nodes[3].Config.Password; got != "+009876" {
		t.Fatalf("Hy2 密码前导加号或零丢失：期望 \"+009876\"，实际 %q", got)
	}
	if got := res.Nodes[3].Config.ObfsPassword; got != "000111" {
		t.Fatalf("Hy2 混淆密码前导零丢失：期望 \"000111\"，实际 %q", got)
	}
	if res.Nodes[4].Config.Username != "007" || res.Nodes[4].Config.Password != "008" {
		t.Fatalf("SOCKS5 账密前导零丢失：user=%q pass=%q", res.Nodes[4].Config.Username, res.Nodes[4].Config.Password)
	}
}

// TestS62ClashUnclosedSequenceMalformedQuotesAndFragmentOnce 验证块序列未闭合不吞项、畸形双引号不静默剥离、URI 片段不二次解码。
func TestS62ClashUnclosedSequenceMalformedQuotesAndFragmentOnce(t *testing.T) {
	yamlDoc := `proxies:
  - name: "US-Unclosed-Seq"
    type: trojan
    server: proxy.example.com
    port: 443
    password: FAKE-PASS-TEST-ONLY
    alpn:
      - [unclosed
      - h2
`
	res := ParseSubscription(yamlDoc)
	if len(res.Nodes) != 1 {
		t.Fatalf("期望解析出 1 个节点，实际 %d", len(res.Nodes))
	}
	wantALPN := []string{"[unclosed", "h2"}
	if !reflect.DeepEqual(res.Nodes[0].Config.ALPN, wantALPN) {
		t.Fatalf("未闭合块序列吞噬了后续列表项：got=%v want=%v", res.Nodes[0].Config.ALPN, wantALPN)
	}

	// 畸形双引号标量（内部存在未转义裸引号）不得静默剥除最外层引号。
	rawMalformed := `"abc" "def"`
	if got := unquoteYAMLScalar(rawMalformed); got != rawMalformed {
		t.Fatalf("畸形引号标量不应静默剥离外层引号：got=%q want=%q", got, rawMalformed)
	}

	// URI Fragment 中的 %2520 解码一次应保持 "%20"，不应二次解码为空格。
	uri := "trojan://FAKE-PASS-TEST-ONLY@proxy.example.com:443#US%2520Literal"
	resURI := ParseSubscription(uri)
	if len(resURI.Nodes) != 1 || resURI.Nodes[0].Name != "US%20Literal" {
		t.Fatalf("URI Fragment 发生了二次解码：nodes=%+v", resURI.Nodes)
	}
}

// TestS62MaskSubscriptionURLSanitizeAllSchemesAndHTTPSNoDowngrade 验证订阅首段令牌脱敏、全协议分享链接凭据脱敏、HTTPS 防降级与 stickySingbox 收紧。
func TestS62MaskSubscriptionURLSanitizeAllSchemesAndHTTPSNoDowngrade(t *testing.T) {
	// 1. MaskSubscriptionURL 不得暴露非白名单首段令牌，也不得泄露单段令牌前 4 字符。
	secretToken := "supersecret998877"
	m1 := MaskSubscriptionURL("https://sub.example.com/" + secretToken + "/clash")
	if strings.Contains(m1, secretToken) || strings.Contains(m1, "super") {
		t.Fatalf("MaskSubscriptionURL 泄露了首段路径令牌：%q", m1)
	}
	m2 := MaskSubscriptionURL("https://sub.example.com/" + secretToken)
	if strings.Contains(m2, "supe") {
		t.Fatalf("MaskSubscriptionURL 泄露了单段令牌前 4 字符：%q", m2)
	}
	// 常见固定非令牌前缀（如 /sub/token）可保留 /sub/*** 方便识别，但严禁泄露后续段。
	m3 := MaskSubscriptionURL("https://sub.example.com/sub/" + secretToken)
	if m3 != "https://sub.example.com/sub/***" || strings.Contains(m3, secretToken) {
		t.Fatalf("常见静态前缀脱敏不符合预期：%q", m3)
	}

	// 2. SanitizeError 覆盖全部受支持代理分享协议的 userinfo@ 凭据脱敏。
	for _, scheme := range []string{"vless", "vmess", "trojan", "ss", "hy2", "hysteria2", "tuic", "anytls"} {
		raw := "拨号失败: " + scheme + "://mySecretCred99@proxy.example.com:443#US"
		san := SanitizeError(raw, 200)
		if strings.Contains(san, "mySecretCred99") {
			t.Fatalf("SanitizeError 未脱敏 %s:// 分享链接凭据：%q", scheme, san)
		}
	}

	// 3. HTTPS 重定向禁止降级为明文 HTTP；stickySingbox 仅匹配路径/查询参数，不被主机名含 singbox 误触发。
	if err := validateRedirectSchemeTransition("https", "http"); err == nil {
		t.Fatal("HTTPS 重定向降级为 HTTP 必须被安全拦截")
	}
	if err := validateRedirectSchemeTransition("http", "https"); err != nil {
		t.Fatalf("HTTP 升级重定向为 HTTPS 应允许，实际：%v", err)
	}
	if err := validateRedirectSchemeTransition("https", "https"); err != nil {
		t.Fatalf("HTTPS 同协议重定向应允许，实际：%v", err)
	}
	uHostOnly, _ := url.Parse("https://singbox-blog.example.com/clash/sub?target=clash")
	if isSingboxTargetURL(uHostOnly) {
		t.Fatal("主机名包含 singbox 不应误触发 stickySingbox")
	}
	var gotUA string
	uaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		_, _ = w.Write([]byte("http://93.184.216.34:8080#US01\n"))
	}))
	defer uaSrv.Close()
	if _, _, err := FetchSubscription(t.Context(), uaSrv.URL+"/api/v1/client?flag=sing-box", FetchOptions{AllowPrivateForTest: true}); err != nil {
		t.Fatalf("拉取本地测试订阅失败：%v", err)
	}
	if !strings.HasPrefix(gotUA, "sing-box/") {
		t.Fatalf("查询参数含 sing-box 应使用 sing-box UA，实际：%q", gotUA)
	}
	// 4. ScrubSecrets 覆盖 PluginOpts 与自有域名。
	scrubbed := ScrubSecrets("连接失败 host=secret-cdn.example.net 凭证", NodeConfig{
		Protocol:   "shadowsocks",
		Server:     "93.184.216.34",
		Plugin:     "v2ray-plugin",
		PluginOpts: "mode=websocket;host=secret-cdn.example.net;tls=true",
	})
	if strings.Contains(scrubbed, "secret-cdn.example.net") {
		t.Fatalf("ScrubSecrets 未脱敏 PluginOpts 中的自定义主机：%q", scrubbed)
	}
}

// TestS62SSRFPrefixesMultiDotAndProtocolBoundaries 验证冷门保留网段、多点后缀、SOCKS4/4a 拦截与 VMess 多域名 SNI。
func TestS62SSRFPrefixesMultiDotAndProtocolBoundaries(t *testing.T) {
	// 1. 保留网段：RFC 2765 ::ffff:0:0:0/96、192.88.99.0/24、fec0::/10。
	for _, rawIP := range []string{"::ffff:0:127.0.0.1", "192.88.99.1", "fec0::1"} {
		addr := netip.MustParseAddr(rawIP)
		if IsPublicSafeIP(addr) {
			t.Fatalf("保留网段地址 %s 必须被 IsPublicSafeIP 拦截", rawIP)
		}
	}

	// 2. 多点后缀静态拦截（127.0.0.1.. / localhost..）。
	for _, host := range []string{"127.0.0.1..", "localhost..", "169.254.169.254..."} {
		if err := ValidateServerSafe(host); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("多点后缀主机 %q 必须被 ValidateServerSafe 拦杀，实际：%v", host, err)
		}
	}

	// 3. sing-box / Xray SOCKS4 / 4a 不得静默改写为 SOCKS5。
	sbSocks4 := `{"outbounds":[{"type":"socks","tag":"US-S4","server":"proxy.example.com","server_port":1080,"version":"4a"}]}`
	if res := ParseSubscription(sbSocks4); len(res.Nodes) != 0 {
		t.Fatalf("sing-box SOCKS4a 必须被拒收，实际：%v", res.Nodes)
	}
	xraySocks4 := `{"outbounds":[{"protocol":"socks","tag":"US-XS4","settings":{"servers":[{"address":"proxy.example.com","port":1080}],"version":"4"}}]}`
	if res := ParseSubscription(xraySocks4); len(res.Nodes) != 0 {
		t.Fatalf("Xray SOCKS4 必须被拒收，实际：%v", res.Nodes)
	}

	// 4. VMess 多域名 host 回填 TLS SNI 时仅取首个域名。
	vmessObj := map[string]any{
		"v": "2", "ps": "US-VMess-MultiHost", "add": "proxy.example.com", "port": 443,
		"id": "11111111-2222-3333-4444-555555555555", "net": "h2", "host": "a.example.com,b.example.com", "path": "/h2", "tls": "tls",
	}
	rawJSON, _ := json.Marshal(vmessObj)
	resVM := ParseSubscription("vmess://" + base64.StdEncoding.EncodeToString(rawJSON))
	if len(resVM.Nodes) != 1 || resVM.Nodes[0].Config.SNI != "a.example.com" {
		t.Fatalf("VMess 多域名 host 回填 SNI 应仅取首个域名 a.example.com，实际：%#v", resVM.Nodes)
	}
}

type s62CountingAuthFailOutbound struct {
	adapter.Outbound
	err   error
	count int
}

func (o *s62CountingAuthFailOutbound) DialContext(context.Context, string, M.Socksaddr) (net.Conn, error) {
	o.count++
	return nil, o.err
}

// TestS62Hy2BandwidthCapHopIntervalMinAndNoAuthAmplification 验证 Hy2 带宽防溢出、跳频间隔下限与认证错误不放大遍历候补 IP。
func TestS62Hy2BandwidthCapHopIntervalMinAndNoAuthAmplification(t *testing.T) {
	// 1. 极端超大 UpMbps/DownMbps 不得穿透触发 int64/uint64 溢出回绕。
	if v := anyPositiveMbps(999999999999999); v > 100000 {
		t.Fatalf("anyPositiveMbps 未限上限：got=%d max=100000", v)
	}
	badCfg := NodeConfig{
		Protocol: "hysteria2",
		Server:   "127.0.0.1",
		Port:     443,
		Password: "FAKE-HY2-PASS-TEST-ONLY",
		UpMbps:   99999999999999,
	}
	if _, err := ValidateAndNormalizeConfig(badCfg, OutboundBuildOptions{AllowPrivateServerForTest: true}); err == nil {
		t.Fatal("ValidateAndNormalizeConfig 必须拦截超出安全上限的 Hysteria2 UpMbps")
	}
	negCfg := badCfg
	negCfg.UpMbps = -10
	if _, err := ValidateAndNormalizeConfig(negCfg, OutboundBuildOptions{AllowPrivateServerForTest: true}); err == nil {
		t.Fatal("ValidateAndNormalizeConfig 必须拦截负数的 Hysteria2 UpMbps")
	}

	// 2. Hysteria2 HopInterval 下限 5s，拦截 1ms/1s 防止端口跳跃风暴。
	if got := sanitizeHopInterval("1ms"); got != "" {
		t.Fatalf("1ms 端口跳跃间隔过短应被拦截，实际：%q", got)
	}
	if got := sanitizeHopInterval("1"); got != "" {
		t.Fatalf("1s 端口跳跃间隔过短应被拦截，实际：%q", got)
	}
	if got := sanitizeHopInterval("30s"); got != "30s" {
		t.Fatalf("合法 30s 间隔不应被误拦，实际：%q", got)
	}

	// 3. 确定性认证/证书失败不再遍历其余 4 个候补出站。
	primary := &s62CountingAuthFailOutbound{err: errors.New("socks5: incorrect user name or password")}
	fb1 := &s62CountingAuthFailOutbound{err: errors.New("socks5: incorrect user name or password")}
	fb2 := &s62CountingAuthFailOutbound{err: errors.New("socks5: incorrect user name or password")}
	d := &Dialer{
		outbound:         primary,
		fallbacks:        []adapter.Outbound{fb1, fb2},
		cfg:              NodeConfig{Protocol: "socks5", Server: "proxy.example.com", Port: 1080},
		allowPrivateDest: true,
	}
	_, err := d.DialContext(t.Context(), "tcp", "93.184.216.34:443")
	if err == nil {
		t.Fatal("认证失败应返回错误")
	}
	if primary.count != 1 || fb1.count != 0 || fb2.count != 0 {
		t.Fatalf("确定性认证失败不应放大重试候补出站：primary=%d fb1=%d fb2=%d", primary.count, fb1.count, fb2.count)
	}
}

// TestS62RegionHKISPAndLACAClassification 验证香港常见宽频代码与 LA-CA 洛杉矶简称归属准确，同时保留 CN-US/CU-01 既有安全约定。
func TestS62RegionHKISPAndLACAClassification(t *testing.T) {
	cases := []struct {
		name     string
		wantCode string
		wantRec  bool
	}{
		{"HKT-01", "HK", false},
		{"HKBN-01", "HK", false},
		{"HGC-01", "HK", false},
		{"LA-CA", "US", true},
		{"LA-01", "US", true},
		// 既有安全约定不得破坏：
		{"CN-US", "CN", false},
		{"CU-01", "CU", false},
	}
	for _, tc := range cases {
		got := DetectRegion(tc.name)
		if got.Code != tc.wantCode || got.ColabRecommended != tc.wantRec {
			t.Errorf("节点 %q 地区归类不符：期望 (%s, rec=%v)，实际 (%s, rec=%v)",
				tc.name, tc.wantCode, tc.wantRec, got.Code, got.ColabRecommended)
		}
	}
}
