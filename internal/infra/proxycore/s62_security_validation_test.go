// 本文件为 S62 专题 1 回归测试：覆盖 P0-01（Reality ShortID/PublicKey 四入口与校验层拦截）、
// R2-P1-1（socks5+tls 拒绝明文降级）、R3-P1-1（VLESS 查询串裸分号与重复 encryption 拦截）、
// 以及 R2-P1-3（跨入口 CRLF/NUL 控制字符与 HTTP 请求头键名严格校验）。
package proxycore

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
)

// s62ValidRealityPBK 为 32 字节纯测试假值占位符的 RawURL Base64 编码，仅用于离线单测。
var s62ValidRealityPBK = base64.RawURLEncoding.EncodeToString([]byte("FAKE-PBK-TEST-ONLY-0000000000000"))

// TestS62P0RealityShortIDAndPublicKeyRejectedAcrossAllEntries 验证四个解析入口与统一校验层均严格拦截非法 Reality 短标识与公钥。
func TestS62P0RealityShortIDAndPublicKeyRejectedAcrossAllEntries(t *testing.T) {
	const testUUID = "11111111-2222-3333-4444-555555555555"

	badShortIDs := []struct {
		name string
		sid  string
	}{
		{"18位偶数越界", "001122334455667788"},
		{"19位奇数越界", "0011223344556677889"},
		{"20位偶数越界", "00112233445566778899"},
		{"17位奇数", "00112233445566778"},
		{"3位奇数", "abc"},
		{"非十六进制字符", "zz11"},
		{"含空格非法字符", "00 11"},
	}

	for _, tc := range badShortIDs {
		t.Run("四入口拦截非法shortID/"+tc.name, func(t *testing.T) {
			// 1. 分享链接入口
			uri := "vless://" + testUUID + "@proxy.example.com:443?security=reality&sni=example.com&pbk=" + s62ValidRealityPBK + "&sid=" + tc.sid + "#US-URI"
			resURI := ParseSubscription(uri)
			if len(resURI.Nodes) != 0 {
				t.Fatalf("分享链接入口放行了非法 RealityShortID=%q：nodes=%d", tc.sid, len(resURI.Nodes))
			}

			// 2. Clash YAML 入口
			clash := "proxies:\n  - {name: \"US-Clash\", type: vless, server: proxy.example.com, port: 443, uuid: \"" + testUUID + "\", tls: true, servername: example.com, reality-opts: {public-key: \"" + s62ValidRealityPBK + "\", short-id: \"" + tc.sid + "\"}}\n"
			resClash := ParseSubscription(clash)
			if len(resClash.Nodes) != 0 {
				t.Fatalf("Clash YAML 入口放行了非法 RealityShortID=%q：nodes=%d", tc.sid, len(resClash.Nodes))
			}

			// 3. sing-box JSON 入口
			sbJSON := `{"outbounds":[{"type":"vless","tag":"US-SB","server":"proxy.example.com","server_port":443,"uuid":"` + testUUID + `","tls":{"enabled":true,"server_name":"example.com","reality":{"enabled":true,"public_key":"` + s62ValidRealityPBK + `","short_id":"` + tc.sid + `"}}}]}`
			resSB := ParseSubscription(sbJSON)
			if len(resSB.Nodes) != 0 {
				t.Fatalf("sing-box JSON 入口放行了非法 RealityShortID=%q：nodes=%d", tc.sid, len(resSB.Nodes))
			}

			// 4. Xray JSON 入口
			xrayJSON := `{"outbounds":[{"protocol":"vless","tag":"US-Xray","settings":{"vnext":[{"address":"proxy.example.com","port":443,"users":[{"id":"` + testUUID + `","encryption":"none"}]}]},"streamSettings":{"network":"tcp","security":"reality","realitySettings":{"serverName":"example.com","publicKey":"` + s62ValidRealityPBK + `","shortId":"` + tc.sid + `"}}}]}`
			resXray := ParseSubscription(xrayJSON)
			if len(resXray.Nodes) != 0 {
				t.Fatalf("Xray JSON 入口放行了非法 RealityShortID=%q：nodes=%d", tc.sid, len(resXray.Nodes))
			}

			// 5. 统一校验层直接校验
			cfg := NodeConfig{
				Protocol:         "vless",
				Server:           "proxy.example.com",
				Port:             443,
				UUID:             testUUID,
				TLS:              true,
				SNI:              "example.com",
				RealityPublicKey: s62ValidRealityPBK,
				RealityShortID:   tc.sid,
			}
			if _, err := ValidateAndNormalizeConfig(cfg, OutboundBuildOptions{AllowPrivateServerForTest: true}); err == nil {
				t.Fatalf("ValidateAndNormalizeConfig 放行了非法 RealityShortID=%q", tc.sid)
			}
		})
	}

	t.Run("拦截非法Reality公钥与缺公钥降级", func(t *testing.T) {
		badPBKs := []string{"not-valid-pbk", "short", "!!!invalid!!!"}
		for _, pbk := range badPBKs {
			cfg := NodeConfig{
				Protocol:         "vless",
				Server:           "proxy.example.com",
				Port:             443,
				UUID:             testUUID,
				TLS:              true,
				RealityPublicKey: pbk,
				RealityShortID:   "0102",
			}
			if _, err := ValidateAndNormalizeConfig(cfg, OutboundBuildOptions{AllowPrivateServerForTest: true}); err == nil {
				t.Fatalf("ValidateAndNormalizeConfig 放行了非法 RealityPublicKey=%q", pbk)
			}
		}

		// 四入口显式声明 reality 但缺少 publicKey 时不得静默降级为普通 TLS。
		xrayNoPBK := `{"outbounds":[{"protocol":"vless","tag":"US-Xray-NoPBK","settings":{"vnext":[{"address":"proxy.example.com","port":443,"users":[{"id":"` + testUUID + `","encryption":"none"}]}]},"streamSettings":{"network":"tcp","security":"reality","realitySettings":{"serverName":"example.com"}}}]}`
		if res := ParseSubscription(xrayNoPBK); len(res.Nodes) != 0 {
			t.Fatalf("Xray JSON 缺 publicKey 的 Reality 节点不得静默降级为普通 TLS：nodes=%+v", res.Nodes)
		}
		uriNoPBK := "vless://" + testUUID + "@proxy.example.com:443?security=reality&sni=example.com#US-URI-NoPBK"
		if res := ParseSubscription(uriNoPBK); len(res.Nodes) != 0 {
			t.Fatalf("分享链接缺 pbk 的 Reality 节点不得静默降级为普通 TLS：nodes=%+v", res.Nodes)
		}
		clashNoPBK := "proxies:\n  - {name: \"US-Clash-NoPBK\", type: vless, server: proxy.example.com, port: 443, uuid: \"" + testUUID + "\", tls: true, servername: example.com, reality-opts: {short-id: \"0102\"}}\n"
		if res := ParseSubscription(clashNoPBK); len(res.Nodes) != 0 {
			t.Fatalf("Clash YAML 缺 public-key 的 Reality 节点不得静默降级为普通 TLS：nodes=%+v", res.Nodes)
		}
		sbNoPBK := `{"outbounds":[{"type":"vless","tag":"US-SB-NoPBK","server":"proxy.example.com","server_port":443,"uuid":"` + testUUID + `","tls":{"enabled":true,"server_name":"example.com","reality":{"enabled":true,"short_id":"0102"}}}]}`
		if res := ParseSubscription(sbNoPBK); len(res.Nodes) != 0 {
			t.Fatalf("sing-box JSON 缺 public_key 的 Reality 节点不得静默降级为普通 TLS：nodes=%+v", res.Nodes)
		}
	})

	t.Run("合法16位及空shortID正常放行且不崩溃", func(t *testing.T) {
		for _, sid := range []string{"", "01", "0011223344556677", "AaBbCcDdEeFf0011"} {
			cfg := NodeConfig{
				Protocol:         "vless",
				Server:           "127.0.0.1",
				Port:             443,
				UUID:             testUUID,
				TLS:              true,
				SNI:              "example.com",
				RealityPublicKey: s62ValidRealityPBK,
				RealityShortID:   sid,
			}
			if _, err := ValidateAndNormalizeConfig(cfg, OutboundBuildOptions{AllowPrivateServerForTest: true}); err != nil {
				t.Fatalf("合法 RealityShortID=%q 被误拦截：%v", sid, err)
			}
			if HasUTLSSupport {
				d, err := NewDialer(t.Context(), cfg, WithAllowPrivateServerForTest())
				if err != nil {
					t.Fatalf("with_utls 下合法 RealityShortID=%q 初始化拨号器失败：%v", sid, err)
				}
				_ = d.Close()
			}
		}
	})
}

// TestS62Socks5WithTLSRejectedNoPlaintextDowngrade 验证 socks5 + tls: true 被全入口与校验层明确拒收，严防静默降明文。
func TestS62Socks5WithTLSRejectedNoPlaintextDowngrade(t *testing.T) {
	clash := `proxies:
  - {name: "US-Socks5-TLS", type: socks5, server: proxy.example.com, port: 1080, username: fakeuser, password: FAKE-PASS-TEST-ONLY, tls: true, sni: proxy.example.com}
`
	res := ParseSubscription(clash)
	if len(res.Nodes) != 0 || res.SkippedUnsupported != 1 {
		t.Fatalf("Clash socks5 + tls: true 必须被拒收，实际 nodes=%d skippedUnsupported=%d", len(res.Nodes), res.SkippedUnsupported)
	}

	sb := `{"outbounds":[{"type":"socks","tag":"US-SB-Socks5-TLS","server":"proxy.example.com","server_port":1080,"username":"fakeuser","password":"FAKE-PASS-TEST-ONLY","tls":{"enabled":true}}]}`
	if resSB := ParseSubscription(sb); len(resSB.Nodes) != 0 {
		t.Fatalf("sing-box JSON socks + tls 必须被拒收，实际 nodes=%d", len(resSB.Nodes))
	}

	xray := `{"outbounds":[{"protocol":"socks","tag":"US-Xray-Socks5-TLS","settings":{"servers":[{"address":"proxy.example.com","port":1080}]},"streamSettings":{"security":"tls"}}]}`
	if resX := ParseSubscription(xray); len(resX.Nodes) != 0 {
		t.Fatalf("Xray JSON socks + tls 必须被拒收，实际 nodes=%d", len(resX.Nodes))
	}

	uri := "socks5://fakeuser:FAKE-PASS-TEST-ONLY@proxy.example.com:1080?tls=1#US-URI-Socks5-TLS"
	if resU := ParseSubscription(uri); len(resU.Nodes) != 0 {
		t.Fatalf("分享链接 socks5 + tls=1 必须被拒收，实际 nodes=%d", len(resU.Nodes))
	}

	cfg := NodeConfig{
		Protocol: "socks5",
		Server:   "127.0.0.1",
		Port:     1080,
		Username: "fakeuser",
		Password: "FAKE-PASS-TEST-ONLY",
		TLS:      true,
	}
	if _, err := ValidateAndNormalizeConfig(cfg, OutboundBuildOptions{AllowPrivateServerForTest: true}); err == nil {
		t.Fatal("ValidateAndNormalizeConfig 必须拒绝 socks5 + tls: true")
	}
	if _, err := BuildSingboxOutbound("proxy", cfg, OutboundBuildOptions{AllowPrivateServerForTest: true}); err == nil {
		t.Fatal("BuildSingboxOutbound 必须拒绝 socks5 + tls: true")
	}
}

// TestS62VLESSEncryptionSemicolonAndDuplicateBypassBlocked 验证 VLESS 查询串裸分号与重复 encryption 参数无法绕过加密拦截。
func TestS62VLESSEncryptionSemicolonAndDuplicateBypassBlocked(t *testing.T) {
	const testUUID = "11111111-2222-3333-4444-555555555555"

	t.Run("裸分号置于encryption参数内必须拦截", func(t *testing.T) {
		uri := "vless://" + testUUID + "@proxy.example.com:443?encryption=mlkem768x25519plus;x=1&security=tls&sni=example.com#US-Semi-PQ"
		res := ParseSubscription(uri)
		if len(res.Nodes) != 0 || res.SkippedVLESSEncryption != 1 {
			t.Fatalf("裸分号绕过 VLESS 加密拦截未封堵：nodes=%d skippedVLESSEnc=%d skippedUnsupported=%d",
				len(res.Nodes), res.SkippedVLESSEncryption, res.SkippedUnsupported)
		}
	})

	t.Run("重复encryption参数必须全部核验", func(t *testing.T) {
		uri := "vless://" + testUUID + "@proxy.example.com:443?encryption=none&encryption=mlkem768x25519plus&security=tls#US-Dup-PQ"
		res := ParseSubscription(uri)
		if len(res.Nodes) != 0 || res.SkippedVLESSEncryption != 1 {
			t.Fatalf("重复 encryption 参数未拦截：nodes=%d skippedVLESSEnc=%d", len(res.Nodes), res.SkippedVLESSEncryption)
		}
	})

	t.Run("普通查询参数含裸分号拒绝而非静默丢参数", func(t *testing.T) {
		uri := "vless://" + testUUID + "@proxy.example.com:443?sni=a.com;x=1&security=tls#US-Semi-SNI"
		res := ParseSubscription(uri)
		if len(res.Nodes) != 0 {
			t.Fatalf("含裸分号畸形查询串应拒收而非静默丢弃 sni，实际 nodes=%+v", res.Nodes)
		}
	})
}

// TestS62ControlCharsAndInvalidHTTPHeaderNamesBlocked 验证跨入口控制字符（CRLF/NUL）与非法 HTTP 头键名在解析与校验双层均被拦截。
func TestS62ControlCharsAndInvalidHTTPHeaderNamesBlocked(t *testing.T) {
	const testUUID = "11111111-2222-3333-4444-555555555555"

	t.Run("Clash双引号转义控制字符与非法头名被拦截", func(t *testing.T) {
		cases := []struct {
			name string
			yaml string
		}{
			{
				name: "SNI含CRLF和NUL",
				yaml: "proxies:\n  - {name: \"US-Bad-SNI\", type: vless, server: proxy.example.com, port: 443, uuid: \"" + testUUID + "\", tls: true, servername: \"ok.example.com\\r\\n\\0evil\"}\n",
			},
			{
				name: "WS路径含NUL",
				yaml: "proxies:\n  - {name: \"US-Bad-WS\", type: vless, server: proxy.example.com, port: 443, uuid: \"" + testUUID + "\", tls: true, network: ws, ws-opts: {path: \"/ws\\r\\n\\0\"}}\n",
			},
			{
				name: "gRPC服务名含NUL",
				yaml: "proxies:\n  - {name: \"US-Bad-GRPC\", type: vless, server: proxy.example.com, port: 443, uuid: \"" + testUUID + "\", tls: true, network: grpc, grpc-opts: {grpc-service-name: \"svc\\0name\"}}\n",
			},
			{
				name: "ALPN含内嵌控制字符",
				yaml: "proxies:\n  - {name: \"US-Bad-ALPN\", type: vless, server: proxy.example.com, port: 443, uuid: \"" + testUUID + "\", tls: true, alpn: [\"h2\\x00bad\"]}\n",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := ParseSubscription(tc.yaml)
				if len(res.Nodes) != 0 {
					t.Fatalf("Clash 含控制字符配置未被拦截：nodes=%+v", res.Nodes)
				}
			})
		}
	})

	t.Run("URI百分号编码控制字符被拦截", func(t *testing.T) {
		uri := "vless://" + testUUID + "@proxy.example.com:443?security=tls&sni=a.com%0d%0aevil%00#US-Bad-URI-SNI"
		if res := ParseSubscription(uri); len(res.Nodes) != 0 {
			t.Fatalf("URI 含 %%0d%%0a/%%00 控制字符未被拦截：nodes=%+v", res.Nodes)
		}
	})

	t.Run("anyHeadersMap过滤非法头名与NUL值", func(t *testing.T) {
		hdrs := anyHeadersMap(map[string]any{
			"X-Bad:Key\x00": "val\x00ue",
			"Bad Space":     "v1",
			"X-Good-Header": "ok\x00val",
			"Host":          "cdn.example.com",
		})
		if _, exists := hdrs["X-Bad:Key\x00"]; exists {
			t.Fatalf("anyHeadersMap 不应保留含冒号/NUL 的非法头名：%v", hdrs)
		}
		if _, exists := hdrs["Bad Space"]; exists {
			t.Fatalf("anyHeadersMap 不应保留含空格的非法头名：%v", hdrs)
		}
		if v, ok := hdrs["X-Good-Header"]; ok && strings.ContainsRune(v, 0) {
			t.Fatalf("anyHeadersMap 不应保留含 NUL 的头值：%q", v)
		}
		if hdrs["Host"] != "cdn.example.com" {
			t.Fatalf("合法 Host 头不应被误删：%v", hdrs)
		}
	})

	t.Run("ValidateAndNormalizeConfig拦杀各字段控制字符与非法头名", func(t *testing.T) {
		base := func() NodeConfig {
			return NodeConfig{
				Protocol: "vless",
				Server:   "127.0.0.1",
				Port:     443,
				UUID:     testUUID,
				TLS:      true,
				Network:  "ws",
				WSPath:   "/ws",
			}
		}
		mutations := []struct {
			name string
			mut  func(*NodeConfig)
		}{
			{"SNI含CRLF", func(c *NodeConfig) { c.SNI = "a.com\r\nb.com" }},
			{"WSPath含NUL", func(c *NodeConfig) { c.WSPath = "/ws\x00" }},
			{"WSHost含换行", func(c *NodeConfig) { c.WSHost = "a.com\nX-Inject: 1" }},
			{"WSHeaders非法键名", func(c *NodeConfig) { c.WSHeaders = map[string]string{"X-Bad:Key": "1"} }},
			{"WSHeaders值含NUL", func(c *NodeConfig) { c.WSHeaders = map[string]string{"X-Test": "a\x00b"} }},
			{"ALPN含控制字符", func(c *NodeConfig) { c.ALPN = []string{"h2\x00"} }},
			{"Fingerprint含控制字符", func(c *NodeConfig) { c.Fingerprint = "chrome\r\n" }},
		}
		for _, tc := range mutations {
			t.Run(tc.name, func(t *testing.T) {
				cfg := base()
				tc.mut(&cfg)
				if _, err := ValidateAndNormalizeConfig(cfg, OutboundBuildOptions{AllowPrivateServerForTest: true}); err == nil {
					t.Fatalf("ValidateAndNormalizeConfig 未拦杀 %s", tc.name)
				}
			})
		}
	})
}

// TestS62StartSingboxInstanceRecoversRealUpstreamPanic 验证即使绕过前两层校验直接触发上游 sing-box
// reality_client.go 的 hex.Decode([8]byte) 越界崩溃，startSingboxInstance 也能通过 recover 安全拦截而不杀进程。
func TestS62StartSingboxInstanceRecoversRealUpstreamPanic(t *testing.T) {
	if !HasUTLSSupport {
		t.Skip("仅在启用 with_utls 标签时可触发上游 reality_client 路径")
	}
	vOpts := &option.VLESSOutboundOptions{
		ServerOptions: option.ServerOptions{Server: "127.0.0.1", ServerPort: 443},
		UUID:          "11111111-2222-3333-4444-555555555555",
	}
	vOpts.TLS = &option.OutboundTLSOptions{
		Enabled:    true,
		ServerName: "example.com",
		UTLS:       &option.OutboundUTLSOptions{Enabled: true, Fingerprint: "chrome"},
		Reality: &option.OutboundRealityOptions{
			Enabled:   true,
			PublicKey: s62ValidRealityPBK,
			ShortID:   "001122334455667788", // 18 位越界，直接触发 sing-box panic
		},
	}
	badOpts := option.Options{
		Log: &option.LogOptions{Disabled: true},
		Outbounds: []option.Outbound{
			{
				Type:    C.TypeVLESS,
				Tag:     "proxy",
				Options: vOpts,
			},
		},
	}
	inst, err := startSingboxInstance(buildBoxContext(context.Background()), badOpts, NodeConfig{Protocol: "vless", Server: "127.0.0.1"}, nil)
	if inst != nil {
		_ = inst.Close()
		t.Fatal("触发上游越界崩溃时不得返回非空实例")
	}
	if err == nil || !strings.Contains(err.Error(), "异常") {
		t.Fatalf("期望捕获上游 panic 并返回中文异常拦截错误，实际：%v", err)
	}
}
