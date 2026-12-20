// 本文件为 S65 原生代理核心解析与出站构造修复的先红后绿回归测试（S64-A30-01 ~ S64-A30-06）。
package proxycore

import (
	"context"
	"testing"
)

func TestS65A3001ClashFlowUnquotedBracketNameAndMultiline(t *testing.T) {
	yamlContent := "proxies:\n" +
		"  - {name: [香港]节点1, type: ss, server: 93.184.216.34, port: 443, cipher: aes-128-gcm, password: FAKE-SS-PASS-TEST-ONLY}\n" +
		"  - {name: [🇺🇸]洛杉矶节点2, type: trojan, server: 93.184.216.35, port: 443, password: FAKE-TR-PASS-TEST-ONLY, sni: example.com}\n"
	res := ParseSubscription(yamlContent)
	if len(res.Nodes) != 2 {
		t.Fatalf("S64-A30-01 含无引号 [标签]名称 的 Clash 流式条目应全部解析成功，实际 nodes=%d skipped=%d", len(res.Nodes), res.SkippedUnsupported)
	}
	if res.Nodes[0].Name != "[香港]节点1" {
		t.Fatalf("节点名解析异常: got=%q want=%q", res.Nodes[0].Name, "[香港]节点1")
	}
	if res.Nodes[1].Name != "[🇺🇸]洛杉矶节点2" {
		t.Fatalf("节点名解析异常: got=%q want=%q", res.Nodes[1].Name, "[🇺🇸]洛杉矶节点2")
	}
	// 同时确认带嵌套流式数组（如 alpn: [h2, http/1.1]）与多行流式块仍正常解析。
	multiline := "proxies:\n" +
		"  - {\n" +
		"      name: [日本]多行流式,\n" +
		"      type: trojan,\n" +
		"      server: 93.184.216.36,\n" +
		"      port: 443,\n" +
		"      password: FAKE-TR-PASS-TEST-ONLY,\n" +
		"      alpn: [h2, http/1.1]\n" +
		"    }\n"
	resMulti := ParseSubscription(multiline)
	if len(resMulti.Nodes) != 1 || len(resMulti.Nodes[0].Config.ALPN) != 2 {
		t.Fatalf("多行流式块与 alpn 数组解析异常: nodes=%d alpn=%v", len(resMulti.Nodes), func() []string {
			if len(resMulti.Nodes) == 0 {
				return nil
			}
			return resMulti.Nodes[0].Config.ALPN
		}())
	}
}

func TestS65A3002SingboxQUICStripsUTLSAndTLSDisabledIgnoresReality(t *testing.T) {
	// 1. Hysteria2 / TUIC（QUIC）携带 uTLS/Reality 时必须剥离，绝不可在 buildOutboundTLS 中附加 UTLS/Reality。
	raw := `{"outbounds":[
		{"type":"hysteria2","tag":"US-Hy2-UTLS","server":"93.184.216.34","server_port":443,"password":"FAKE-HY2-PASS-TEST-ONLY","tls":{"enabled":true,"server_name":"example.com","utls":{"enabled":true,"fingerprint":"chrome"}}},
		{"type":"tuic","tag":"US-TUIC-UTLS","server":"93.184.216.35","server_port":443,"uuid":"11111111-2222-3333-4444-555555555555","password":"FAKE-TUIC-PASS-TEST-ONLY","tls":{"enabled":true,"server_name":"example.com","utls":{"enabled":true,"fingerprint":"firefox"}}},
		{"type":"vless","tag":"US-Plain-EmptyReality","server":"93.184.216.36","server_port":80,"uuid":"11111111-2222-3333-4444-555555555555","tls":{"enabled":false,"reality":{"public_key":""}}},
		{"type":"vless","tag":"US-Plain-EnabledFalseReality","server":"93.184.216.37","server_port":80,"uuid":"11111111-2222-3333-4444-555555555555","tls":{"enabled":false,"reality":{"enabled":true,"public_key":"FAKE-PBK-TEST-ONLY"}}}
	]}`
	res := ParseSubscription(raw)
	if len(res.Nodes) != 4 {
		t.Fatalf("S64-A30-02 预期解析 4 条 sing-box 节点（含 tls.enabled=false 模板），实际 %d 条（skipped=%d）", len(res.Nodes), res.SkippedUnsupported)
	}
	hy2Cfg := res.Nodes[0].Config
	if hy2Cfg.Fingerprint != "" || hy2Cfg.RealityPublicKey != "" {
		t.Fatalf("S64-A30-02 Hysteria2 解析后不应保留 uTLS/Reality: fp=%q pbk=%q", hy2Cfg.Fingerprint, hy2Cfg.RealityPublicKey)
	}
	// 即使历史库直接构造带 Fingerprint/Reality 的 Hysteria2/TUIC，buildOutboundTLS 亦必须兜底剥离。
	legacyHy2 := NodeConfig{Protocol: "hysteria2", Server: "93.184.216.34", Port: 443, Password: "FAKE-PASS-TEST-ONLY", TLS: true, SNI: "example.com", Fingerprint: "chrome", RealityPublicKey: "FAKE-PBK"}
	hy2TLS := buildOutboundTLS(legacyHy2, true)
	if hy2TLS == nil || hy2TLS.UTLS != nil || hy2TLS.Reality != nil {
		t.Fatalf("S64-A30-02 buildOutboundTLS 不得向 Hysteria2 透传 uTLS/Reality: %+v", hy2TLS)
	}
	legacyTUIC := NodeConfig{Protocol: "tuic", Server: "93.184.216.35", Port: 443, UUID: "11111111-2222-3333-4444-555555555555", TLS: true, SNI: "example.com", Fingerprint: "chrome"}
	tuicTLS := buildOutboundTLS(legacyTUIC, true)
	if tuicTLS == nil || tuicTLS.UTLS != nil || tuicTLS.Reality != nil {
		t.Fatalf("S64-A30-02 buildOutboundTLS 不得向 TUIC 透传 uTLS/Reality: %+v", tuicTLS)
	}
	// tls.enabled=false 绝不可被 reality 强置为 TLS=true。
	if res.Nodes[2].Config.TLS || res.Nodes[3].Config.TLS || res.Nodes[3].Config.RealityPublicKey != "" {
		t.Fatalf("S64-A30-02 tls.enabled=false 不应被 reality 强置开启 TLS: n2=%+v n3=%+v", res.Nodes[2].Config, res.Nodes[3].Config)
	}
}

func TestS65A3003UTLSFingerprintNormalizationAndDialerInit(t *testing.T) {
	uri := "trojan://FAKE-PASS-TEST-ONLY@93.184.216.34:443?sni=example.com&fp=none#US-FP-None\n" +
		"trojan://FAKE-PASS-TEST-ONLY@93.184.216.34:444?sni=example.com&fp=Chrome#US-FP-Upper\n" +
		"trojan://FAKE-PASS-TEST-ONLY@93.184.216.34:445?sni=example.com&fp=randomizednoalpn#US-FP-Ext\n" +
		"vless://11111111-2222-3333-4444-555555555555@93.184.216.34:446?security=reality&sni=example.com&pbk=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA&fp=none#US-Reality-None\n"
	res := ParseSubscription(uri)
	if len(res.Nodes) != 4 {
		t.Fatalf("预期解析 4 条节点，实际 %d 条", len(res.Nodes))
	}
	if res.Nodes[0].Config.Fingerprint != "" {
		t.Fatalf("S64-A30-03 fp=none 应剥离为空串，实际 %q", res.Nodes[0].Config.Fingerprint)
	}
	if res.Nodes[1].Config.Fingerprint != "chrome" {
		t.Fatalf("S64-A30-03 fp=Chrome 应归一化为 chrome，实际 %q", res.Nodes[1].Config.Fingerprint)
	}
	// 在 with_utls 下，所有 4 条节点必须能成功构造 sing-box 拨号器，绝不报 unknown uTLS fingerprint。
	ctx := context.Background()
	for _, n := range res.Nodes {
		d, err := NewDialer(ctx, n.Config)
		if err != nil {
			t.Fatalf("S64-A30-03 节点 %s (fp=%q) 初始化原生拨号器失败: %v", n.Name, n.Config.Fingerprint, err)
		}
		_ = d.Close()
	}
	// 兜底检查：即使历史库里残留未规范化的 fp=Chrome / fp=none，buildOutboundTLS 亦必须安全处理。
	rawUpper := NodeConfig{Protocol: "trojan", Server: "93.184.216.34", Port: 443, Password: "FAKE-PASS-TEST-ONLY", TLS: true, SNI: "example.com", Fingerprint: "Chrome"}
	if d, err := NewDialer(ctx, rawUpper); err != nil {
		t.Fatalf("历史库残存 fp=Chrome 拨号器初始化失败: %v", err)
	} else {
		_ = d.Close()
	}
	rawNone := NodeConfig{Protocol: "trojan", Server: "93.184.216.34", Port: 443, Password: "FAKE-PASS-TEST-ONLY", TLS: true, SNI: "example.com", Fingerprint: "none"}
	if d, err := NewDialer(ctx, rawNone); err != nil {
		t.Fatalf("历史库残存 fp=none 拨号器初始化失败: %v", err)
	} else {
		_ = d.Close()
	}
}

func TestS65A3004SanitizeVLESSFlowSupportsUDP443AndCase(t *testing.T) {
	for _, in := range []string{"xtls-rprx-vision", "xtls-rprx-vision-udp443", "XTLS-RPRX-VISION", "XTLS-RPRX-VISION-UDP443", " xtls-rprx-vision-udp443 "} {
		if got := SanitizeVLESSFlow(in); got != "xtls-rprx-vision" {
			t.Fatalf("S64-A30-04 SanitizeVLESSFlow(%q) = %q, want xtls-rprx-vision", in, got)
		}
	}
	for _, bad := range []string{"", "none", "xtls-rprx-direct", "unknown-flow"} {
		if got := SanitizeVLESSFlow(bad); got != "" {
			t.Fatalf("非白名单流控 %q 应返回空串，实际 %q", bad, got)
		}
	}
}

func TestS65A3005Hy2URIOmittedMainPortWithMPortAndDefault443(t *testing.T) {
	raw := "hy2://FAKE-HY2-PASS-TEST-ONLY@93.184.216.34/?mport=20000-20010&sni=example.com#US-Hy2-MPort\n" +
		"hy2://FAKE-HY2-PASS-TEST-ONLY@93.184.216.35?sni=example.com#US-Hy2-Default443\n"
	res := ParseSubscription(raw)
	if len(res.Nodes) != 2 {
		t.Fatalf("S64-A30-05 省略主端口的合法 Hysteria2 URI 应全部解析成功，实际 %d 条（skipped=%d）", len(res.Nodes), res.SkippedUnsupported)
	}
	if res.Nodes[0].Port != 20000 || len(res.Nodes[0].Config.HopPorts) == 0 {
		t.Fatalf("带 mport 的省略主端口 hy2 解析异常: port=%d hop=%v", res.Nodes[0].Port, res.Nodes[0].Config.HopPorts)
	}
	if res.Nodes[1].Port != 443 {
		t.Fatalf("无端口且无 mport 的 hy2 应回退默认 443 端口，实际 %d", res.Nodes[1].Port)
	}
}

func TestS65A3006ClashJSONArrayDetectedWithSNIAndObfsPassword(t *testing.T) {
	raw := `[{"name":"🇺🇸 US-Hy2","type":"hysteria2","server":"93.184.216.34","port":443,"password":"FAKE-PASS-TEST-ONLY","sni":"hy2.example.org","obfs":"salamander","obfs-password":"FAKE-OBFS-TEST-ONLY","ports":"20000-30000"}]`
	res := ParseSubscription(raw)
	if len(res.Nodes) != 1 {
		t.Fatalf("S64-A30-06 Clash JSON 节点数组应解析成功，实际 %d 条", len(res.Nodes))
	}
	cfg := res.Nodes[0].Config
	if cfg.SNI != "hy2.example.org" || cfg.Obfs != "salamander" || cfg.ObfsPassword != "FAKE-OBFS-TEST-ONLY" || len(cfg.HopPorts) == 0 {
		t.Fatalf("S64-A30-06 Clash JSON 数组误走 sing-box 导致字段丢失: %+v", cfg)
	}
	if res.DetectedFormat != "clash_json" && res.DetectedFormat != "clash_yaml" {
		t.Fatalf("S64-A30-06 格式标签不应误报为 sing-box，实际 format=%q label=%q", res.DetectedFormat, res.DetectedFormatLabel)
	}
}
