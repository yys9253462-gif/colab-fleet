// 包 proxycore 的正反向单元测试：覆盖防 SSRF、VLESS 后量子三层拦截、Hysteria2 主端口回退、全格式解析与原生零子进程拨号。
package proxycore

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sagernet/sing-box/option"
)

type stubDNSResolver struct {
	records map[string][]netip.Addr
	err     error
}

func (s *stubDNSResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.records[strings.ToLower(host)], nil
}

func TestSSRFStaticObfuscatedAndDNSGuard(t *testing.T) {
	blockedHosts := []string{
		"127.0.0.1",
		"localhost",
		"sub.localhost",
		"10.0.0.8",
		"172.16.5.4",
		"192.168.1.1",
		"100.64.10.20",
		"169.254.169.254",
		"metadata.google.internal",
		"::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"2130706433",    // 十进制 127.0.0.1
		"0x7f000001",    // 十六进制 127.0.0.1
		"0177.0.0.1",    // 八进制 127.0.0.1
		"0x7f.0.0.1",    // 点分十六进制 127.0.0.1
		"127.1",         // 简写 IPv4
		"169.254.43518", // 简写云元数据 169.254.169.254
		"internal-db",   // 单标签短主机名
		"node.local",
		"svc.internal",
	}
	for _, host := range blockedHosts {
		if err := ValidateServerSafe(host); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("期望拦截危险主机 %q，实际返回：%v", host, err)
		}
	}

	allowedHosts := []string{"1.1.1.1", "8.8.8.8", "node-us.example.org", "2606:4700:4700::1111"}
	for _, host := range allowedHosts {
		if err := ValidateServerSafe(host); err != nil {
			t.Fatalf("合法公网主机 %q 不应被拦截：%v", host, err)
		}
	}

	// DNS 实解析复核：外网域名被解析到内网或云元数据地址时必须拦杀
	resolver := &stubDNSResolver{
		records: map[string][]netip.Addr{
			"rebind.example.org": {netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("169.254.169.254")},
			"public.example.org": {netip.MustParseAddr("93.184.216.34")},
		},
	}
	if _, err := AssertHostDNSSSRFSafe(context.Background(), "rebind.example.org", resolver); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("DNS 混入云元数据地址必须被拦截，实际：%v", err)
	}
	addrs, err := AssertHostDNSSSRFSafe(context.Background(), "public.example.org", resolver)
	if err != nil || len(addrs) != 1 || addrs[0].String() != "93.184.216.34" {
		t.Fatalf("公网 DNS 解析应通过，实际 addrs=%v err=%v", addrs, err)
	}

	// FetchSubscription 静态拦截云元数据链接
	if _, _, err := FetchSubscription(context.Background(), "http://169.254.169.254/latest/meta-data/", FetchOptions{}); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("订阅拉取必须拦截云元数据 URL，实际：%v", err)
	}
}

func TestVLESSEncryptionThreeLayerGuardAndWhitelists(t *testing.T) {
	const fakeUUID = "11111111-2222-3333-4444-555555555555"

	// 1. 解析层（Clash YAML / 分享链接 / sing-box JSON / Xray JSON）全部拦截 VLESS 后量子 encryption
	pqURI := fmt.Sprintf("vless://%s@93.184.216.34:443?encryption=mlkem768x25519plus.native.0rtt.FAKE-KEY-TEST-ONLY&security=tls#US-PQ", fakeUUID)
	okURI := fmt.Sprintf("vless://%s@93.184.216.34:443?encryption=none&flow=xtls-rprx-vision&security=tls#US-Columbus-OK", fakeUUID)
	badFlowURI := fmt.Sprintf("vless://%s@93.184.216.34:444?encryption=none&flow=evil-flow-inject&security=tls#US-BadFlow", fakeUUID)
	resURI := ParseSubscription(strings.Join([]string{pqURI, okURI, badFlowURI}, "\n"))
	if resURI.SkippedVLESSEncryption != 1 {
		t.Fatalf("分享链接解析层应拦截 1 条后量子 VLESS，实际=%d", resURI.SkippedVLESSEncryption)
	}
	if len(resURI.Nodes) != 2 {
		t.Fatalf("期望保留 2 条合法 VLESS 节点，实际=%d", len(resURI.Nodes))
	}
	if resURI.Nodes[0].Config.Flow != "xtls-rprx-vision" || resURI.Nodes[1].Config.Flow != "" {
		t.Fatalf("VLESS flow 白名单清洗失败：node0=%q node1=%q", resURI.Nodes[0].Config.Flow, resURI.Nodes[1].Config.Flow)
	}

	sbJSON := fmt.Sprintf(`{"outbounds":[{"type":"vless","tag":"PQ","server":"93.184.216.34","server_port":443,"uuid":"%s","encryption":"mlkem768x25519plus.FAKE"}]}`, fakeUUID)
	resSB := ParseSubscription(sbJSON)
	if len(resSB.Nodes) != 0 || resSB.SkippedVLESSEncryption != 1 {
		t.Fatalf("sing-box JSON 解析层应拦截后量子 VLESS，实际 nodes=%d skipped=%d", len(resSB.Nodes), resSB.SkippedVLESSEncryption)
	}

	xrayJSON := fmt.Sprintf(`{"outbounds":[{"protocol":"vless","tag":"PQ-X","settings":{"vnext":[{"address":"93.184.216.34","port":443,"users":[{"id":"%s","encryption":"mlkem768x25519plus.FAKE"}]}]}}]}`, fakeUUID)
	resXray := ParseSubscription(xrayJSON)
	if len(resXray.Nodes) != 0 || resXray.SkippedVLESSEncryption != 1 {
		t.Fatalf("Xray JSON 解析层应拦截后量子 VLESS，实际 nodes=%d skipped=%d", len(resXray.Nodes), resXray.SkippedVLESSEncryption)
	}

	// 2. 规范化层拦截
	pqCfg := NodeConfig{Protocol: "vless", Server: "93.184.216.34", Port: 443, UUID: fakeUUID, Encryption: "mlkem768x25519plus.FAKE"}
	if _, err := ValidateAndNormalizeConfig(pqCfg, OutboundBuildOptions{}); !errors.Is(err, ErrUnsupportedVLESSEncryption) {
		t.Fatalf("规范化层必须拦截 VLESS 后量子 encryption，实际：%v", err)
	}

	// 3. 拨号层拦截
	if _, err := NewDialer(context.Background(), pqCfg); !errors.Is(err, ErrUnsupportedVLESSEncryption) {
		t.Fatalf("拨号层 NewDialer 必须拦截 VLESS 后量子 encryption，实际：%v", err)
	}

	// 4. Shadowsocks plugin 白名单拦杀任意可执行路径注入
	p1, o1 := SanitizeSSPlugin("/bin/sh", "-c id")
	if p1 != "" || o1 != "" {
		t.Fatalf("非法 SS 插件必须被清空，实际 plugin=%q opts=%q", p1, o1)
	}
	p2, o2 := SanitizeSSPlugin("obfs-local", "obfs=http;obfs-host=example.org")
	if p2 != "obfs-local" || o2 == "" {
		t.Fatalf("合法 obfs-local 插件应保留，实际 plugin=%q opts=%q", p2, o2)
	}
}

func TestHysteria2ServerPortsDefaultFallbackToMainPort(t *testing.T) {
	clashYAML := `
proxies:
  - name: "美东-哥伦布 Hy2"
    type: hysteria2
    server: 93.184.216.34
    port: 8443
    ports: 20000-30000
    password: FAKE-HY2-PASS-TEST-ONLY
    sni: hy2.example.org
    skip-cert-verify: true
`
	res := ParseSubscription(clashYAML)
	if len(res.Nodes) != 1 {
		t.Fatalf("Clash YAML 应解析出 1 条 Hysteria2 节点，实际=%d", len(res.Nodes))
	}
	node := res.Nodes[0]
	if node.RegionCode != "US" || !node.ColabRecommended {
		t.Fatalf("美东哥伦布节点必须归类为 US 推荐地区，实际=%+v", node)
	}
	if node.Port != 8443 || len(node.Config.ServerPorts) != 0 || len(node.Config.HopPorts) != 1 {
		t.Fatalf("Hysteria2 默认应保留主端口并把跳跃区间存入备用 HopPorts，实际 port=%d sp=%v hp=%v", node.Port, node.Config.ServerPorts, node.Config.HopPorts)
	}

	// 即便配置对象中显式带入了 server_ports，默认出站构造仍必须强制回退主 server_port
	cfgWithHop := node.Config
	cfgWithHop.ServerPorts = []string{"20000:30000"}
	out, err := BuildSingboxOutbound("hy2-test", cfgWithHop, OutboundBuildOptions{})
	if err != nil {
		t.Fatalf("构造 Hysteria2 出站不应失败：%v", err)
	}
	hOpts, ok := out.Options.(*option.Hysteria2OutboundOptions)
	if !ok {
		t.Fatalf("期望 Hysteria2OutboundOptions，实际=%T", out.Options)
	}
	if hOpts.ServerPort != 8443 || len(hOpts.ServerPorts) != 0 {
		t.Fatalf("默认出站必须回退主 server_port=8443 且清空 server_ports，实际 port=%d ports=%v", hOpts.ServerPort, hOpts.ServerPorts)
	}

	// 当原配置缺少主端口但有 server_ports 时，能自动提取首个合法端口作为回退主端口
	onlyRangeSB := `{"outbounds":[{"type":"hysteria2","tag":"US-Columbus-Range","server":"93.184.216.34","server_ports":["25000:26000"],"password":"FAKE-HY2-PASS-TEST-ONLY","tls":{"enabled":true,"server_name":"hy2.example.org"}}]}`
	resRange := ParseSubscription(onlyRangeSB)
	if len(resRange.Nodes) != 1 || resRange.Nodes[0].Port != 25000 {
		t.Fatalf("缺失主端口时应从 server_ports 提取首个合法端口 25000，实际=%+v", resRange.Nodes)
	}

	// 验证无标签与 with_quic 双编译标签下 Hysteria2 原生拨号器初始化行为均符合预期
	hy2Dialer, dialErr := NewDialer(context.Background(), cfgWithHop)
	if HasQUICSupport {
		if dialErr != nil {
			t.Fatalf("with_quic 模式下 Hysteria2 拨号器初始化应成功，实际=%v", dialErr)
		}
		if hy2Dialer.Config().Port != 8443 || len(hy2Dialer.Config().ServerPorts) != 0 {
			t.Fatalf("with_quic 模式下 Hysteria2 拨号器也应保持主端口回退，实际=%+v", hy2Dialer.Config())
		}
		_ = hy2Dialer.Close()
	} else if dialErr == nil || !strings.Contains(dialErr.Error(), "with_quic") {
		t.Fatalf("无 with_quic 标签时应返回清晰的中文构建标签提示，实际=%v", dialErr)
	}
}

func TestAllSubscriptionFormatsRegionAndFakeFilter(t *testing.T) {
	// 1. Clash YAML（流式 + 多行 + 伪节点 + 私网节点）
	clashText := `
port: 7890
proxies:
  - {name: "剩余流量：128 GB", type: trojan, server: 93.184.216.34, port: 443, password: FAKE-PASS-TEST-ONLY}
  - {name: "内网测试", type: trojan, server: 127.0.0.1, port: 443, password: FAKE-PASS-TEST-ONLY}
  - {name: "🇺🇸 Columbus Ohio 01", type: vless, server: 93.184.216.34, port: 443, uuid: "11111111-2222-3333-4444-555555555555", tls: true, servername: edge.example.org, flow: xtls-rprx-vision, reality-opts: {public-key: RkFLRS1QQkstVEVTVC1PTkxZLTAwMDAwMDAwMDAwMDA, short-id: abcd}}
  - name: "香港专线 01"
    type: ss
    server: 93.184.216.35
    port: 8388
    cipher: aes-256-gcm
    password: FAKE-SS-PASS-TEST-ONLY
proxy-groups:
  - name: PROXY
    type: select
`
	resClash := ParseSubscription(clashText)
	if resClash.DetectedFormat != "clash_yaml" || len(resClash.Nodes) != 2 {
		t.Fatalf("Clash YAML 解析异常：format=%s nodes=%d skipped=%+v", resClash.DetectedFormat, len(resClash.Nodes), resClash)
	}
	if resClash.SkippedFakeNodes != 1 || resClash.SkippedUnsafeNodes != 1 {
		t.Fatalf("期望过滤 1 个伪节点与 1 个私网节点，实际 fake=%d unsafe=%d", resClash.SkippedFakeNodes, resClash.SkippedUnsafeNodes)
	}
	if resClash.Nodes[0].RegionCode != "US" || !resClash.Nodes[0].ColabRecommended {
		t.Fatalf("Columbus 节点应识别为 US 且推荐，实际=%+v", resClash.Nodes[0])
	}
	if resClash.Nodes[1].RegionCode != "HK" || resClash.Nodes[1].ColabRecommended {
		t.Fatalf("香港节点应识别为 HK 且非推荐，实际=%+v", resClash.Nodes[1])
	}

	// 2. Base64 整段分享链接（覆盖 vmess / ss / trojan / hy2 / socks5 / http）
	vmessPayload := base64.StdEncoding.EncodeToString([]byte(`{"v":"2","ps":"日本东京 VMess","add":"93.184.216.36","port":"443","id":"11111111-2222-3333-4444-555555555555","aid":"0","net":"ws","path":"/ws","host":"ws.example.org","tls":"tls"}`))
	ssUser := base64.StdEncoding.EncodeToString([]byte("aes-128-gcm:FAKE-SS-PASS-TEST-ONLY"))
	uriBundle := strings.Join([]string{
		"vmess://" + vmessPayload,
		"ss://" + ssUser + "@93.184.216.37:8388#SG-Singapore-01",
		"trojan://FAKE-TROJAN-PASS-TEST-ONLY@93.184.216.38:443?sni=tr.example.org#DE-Frankfurt",
		"hy2://FAKE-HY2-PASS-TEST-ONLY@93.184.216.39:443?sni=hy2.example.org&mport=30000-40000#US-CMH-02",
		"socks5://user:FAKE-SOCKS-PASS-TEST-ONLY@93.184.216.40:1080#GB-London",
		"http://user:FAKE-HTTP-PASS-TEST-ONLY@93.184.216.41:8080#JP-Osaka",
	}, "\n")
	b64Sub := base64.StdEncoding.EncodeToString([]byte(uriBundle))
	resB64 := ParseSubscription(b64Sub)
	if len(resB64.Nodes) != 6 {
		t.Fatalf("Base64 分享链接应解析出 6 个全协议节点，实际=%d", len(resB64.Nodes))
	}

	// 3. HTML 防爬页诊断
	resHTML := ParseSubscription("<!DOCTYPE html><html><body>Login Required</body></html>")
	if resHTML.DetectedFormat != "html" || len(resHTML.Nodes) != 0 {
		t.Fatalf("HTML 响应必须识别为 html 并返回 0 节点，实际=%+v", resHTML)
	}
	if !strings.Contains(BuildEmptySubscriptionDiagnostic(resHTML, false), "HTML") {
		t.Fatalf("HTML 诊断文案应明确提示 HTML")
	}

	// 4. 报错脱敏校验
	rawErr := `dial failed password=FAKE-SUPER-SECRET-999 uuid=11111111-2222-3333-4444-555555555555 at C:\Users\secret\key.pem`
	sanitized := SanitizeError(rawErr, 220)
	if strings.Contains(sanitized, "FAKE-SUPER-SECRET-999") || strings.Contains(sanitized, "11111111-2222") || strings.Contains(sanitized, `C:\Users`) {
		t.Fatalf("报错脱敏不彻底：%s", sanitized)
	}
}

func TestNativeZeroSubprocessDialerHTTPAndSOCKS5(t *testing.T) {
	// 启动本地目标 HTTP 服务
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("NEXUS-V2-NATIVE-OK"))
	}))
	defer targetSrv.Close()

	// 1. 启动本地 HTTP CONNECT 代理测试 sing-box 原生 HTTP 出站拨号
	httpProxyAddr, closeHTTPProxy := startTestHTTPConnectProxy(t)
	defer closeHTTPProxy()
	hpHost, hpPortStr, _ := net.SplitHostPort(httpProxyAddr)
	hpPort, _ := strconv.Atoi(hpPortStr)

	httpDialer, err := NewDialer(context.Background(), NodeConfig{
		Protocol: "http",
		Server:   hpHost,
		Port:     hpPort,
	}, WithAllowPrivateServerForTest(), WithAllowPrivateTargetForTest())
	if err != nil {
		t.Fatalf("初始化原生 HTTP 代理拨号器失败：%v", err)
	}
	defer func() { _ = httpDialer.Close() }()

	latMs, code, err := httpDialer.ProbeHTTP(context.Background(), targetSrv.URL, 5*time.Second)
	if err != nil || code != http.StatusOK || latMs < 1 {
		t.Fatalf("经由原生 HTTP 代理拨号测活失败：lat=%d code=%d err=%v", latMs, code, err)
	}

	// 验证 HTTPTransport 注入 DialContext 后可完整读取响应正文
	client := &http.Client{Transport: httpDialer.HTTPTransport(nil), Timeout: 5 * time.Second}
	resp, err := client.Get(targetSrv.URL)
	if err != nil {
		t.Fatalf("经由 HTTPTransport 请求失败：%v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(bodyBytes) != "NEXUS-V2-NATIVE-OK" {
		t.Fatalf("期望响应 NEXUS-V2-NATIVE-OK，实际=%q", string(bodyBytes))
	}

	// 2. 启动本地 SOCKS5 代理测试 sing-box 原生 SOCKS5 出站拨号
	socksAddr, closeSocks := startTestSOCKS5Proxy(t)
	defer closeSocks()
	skHost, skPortStr, _ := net.SplitHostPort(socksAddr)
	skPort, _ := strconv.Atoi(skPortStr)

	socksDialer, err := NewDialer(context.Background(), NodeConfig{
		Protocol: "socks5",
		Server:   skHost,
		Port:     skPort,
	}, WithAllowPrivateServerForTest(), WithAllowPrivateTargetForTest())
	if err != nil {
		t.Fatalf("初始化原生 SOCKS5 代理拨号器失败：%v", err)
	}
	defer func() { _ = socksDialer.Close() }()

	_, skCode, skErr := socksDialer.ProbeHTTP(context.Background(), targetSrv.URL, 5*time.Second)
	if skErr != nil || skCode != http.StatusOK {
		t.Fatalf("经由原生 SOCKS5 代理拨号测活失败：code=%d err=%v", skCode, skErr)
	}

	// 3. 反向断言：未开启 WithAllowPrivateTargetForTest 时，DialContext 必须拦截本地与云元数据目标
	strictDialer, err := NewDialer(context.Background(), NodeConfig{
		Protocol: "socks5",
		Server:   skHost,
		Port:     skPort,
	}, WithAllowPrivateServerForTest())
	if err != nil {
		t.Fatalf("初始化严格目标拨号器失败：%v", err)
	}
	defer func() { _ = strictDialer.Close() }()
	u, _ := url.Parse(targetSrv.URL)
	if _, err := strictDialer.DialContext(context.Background(), "tcp", u.Host); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("默认拨号器必须拦截对私网目标的探测，实际：%v", err)
	}
}

func startTestHTTPConnectProxy(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听测试 HTTP 代理失败：%v", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				dst, dErr := net.DialTimeout("tcp", r.Host, 3*time.Second)
				if dErr != nil {
					http.Error(w, dErr.Error(), http.StatusBadGateway)
					return
				}
				hj, ok := w.(http.Hijacker)
				if !ok {
					_ = dst.Close()
					return
				}
				src, _, hErr := hj.Hijack()
				if hErr != nil {
					_ = dst.Close()
					return
				}
				_, _ = src.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				go func() { defer dst.Close(); defer src.Close(); _, _ = io.Copy(dst, src) }()
				go func() { defer dst.Close(); defer src.Close(); _, _ = io.Copy(src, dst) }()
				return
			}
			// 兼容明文 HTTP 代理请求转发
			outReq := r.Clone(r.Context())
			outReq.RequestURI = ""
			resp, rErr := http.DefaultTransport.RoundTrip(outReq)
			if rErr != nil {
				http.Error(w, rErr.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			for k, vals := range resp.Header {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String(), func() { _ = srv.Close(); _ = ln.Close() }
}

func startTestSOCKS5Proxy(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听测试 SOCKS5 代理失败：%v", err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleSOCKS5Conn(conn)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func handleSOCKS5Conn(src net.Conn) {
	defer src.Close()
	br := bufio.NewReader(src)
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	_, _ = src.Write([]byte{0x05, 0x00})

	req := make([]byte, 4)
	if _, err := io.ReadFull(br, req); err != nil || req[1] != 0x01 {
		return
	}
	var host string
	switch req[3] {
	case 0x01:
		ip := make([]byte, 4)
		if _, err := io.ReadFull(br, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	case 0x03:
		lb, err := br.ReadByte()
		if err != nil {
			return
		}
		dom := make([]byte, int(lb))
		if _, err := io.ReadFull(br, dom); err != nil {
			return
		}
		host = string(dom)
	case 0x04:
		ip := make([]byte, 16)
		if _, err := io.ReadFull(br, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	default:
		return
	}
	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(br, portBuf); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(portBuf)
	dst, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(int(port))), 3*time.Second)
	if err != nil {
		_, _ = src.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer dst.Close()
	_, _ = src.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(dst, br); done <- struct{}{} }()
	go func() { _, _ = io.Copy(src, dst); done <- struct{}{} }()
	<-done
}
