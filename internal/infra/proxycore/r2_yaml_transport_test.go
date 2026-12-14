// 本文件补齐 proxycore 中 Clash YAML 块序列解析与 V2Ray 全四大传输层构建的单测覆盖。
package proxycore

import (
	"testing"

	C "github.com/sagernet/sing-box/constant"
)

func TestR2ParseYAMLBlockSequenceAndV2RayTransports(t *testing.T) {
	// 1. 覆盖 parseYAMLBlockSequence：带多行块序列（alpn 标量序列 + 节点内联/块对象序列）。
	clashYAML := `
proxies:
  - name: "JP-WS-Test"
    type: vless
    server: 1.1.1.1
    port: 443
    uuid: 11111111-2222-3333-4444-555555555555
    tls: true
    network: ws
    alpn:
      - h2
      - http/1.1
    ws-opts:
      path: /ws-path
      headers:
        Host: ws.example.test
  -
    name: "SG-GRPC-Test"
    type: trojan
    server: 8.8.8.8
    port: 443
    password: FAKE-PASSWORD-TEST-ONLY
    network: grpc
    grpc-opts:
      grpc-service-name: grpc-svc
`
	res := ParseSubscription(clashYAML)
	if len(res.Nodes) < 2 {
		t.Fatalf("Clash YAML 块序列解析数量异常，期望 >=2 实际 %d（format=%s）", len(res.Nodes), res.DetectedFormat)
	}

	// 直接覆盖 parseYAMLBlockSequence 的多分支（块映射项、行内映射项、空项与标量值）。
	lines := []yamlLine{
		{indent: 2, text: "-"},
		{indent: 4, text: "k: v1"},
		{indent: 2, text: "- {a: 1, b: two}"},
		{indent: 2, text: "- plain-item"},
		{indent: 2, text: "-"},
	}
	arr, _ := newFlowCollector(len(lines), 1024).parseYAMLBlockSequence(lines, 0, 2)
	if len(arr) < 3 {
		t.Fatalf("parseYAMLBlockSequence 返回元素过少: %+v", arr)
	}

	// 2. 覆盖 buildV2RayTransport 全 4 种传输层：ws / grpc / httpupgrade / http(h2) 及空网络返回 nil。
	wsTr, err := buildV2RayTransport(NodeConfig{
		Network:               "ws",
		WSPath:                "/chat",
		WSHost:                "cdn.example.test",
		WSEarlyDataHeaderName: "Sec-WebSocket-Protocol",
		WSMaxEarlyData:        2048,
	})
	if err != nil || wsTr == nil || wsTr.Type != C.V2RayTransportTypeWebsocket || wsTr.WebsocketOptions.Path != "/chat" || wsTr.WebsocketOptions.MaxEarlyData != 2048 {
		t.Fatalf("ws 传输层构建异常: tr=%+v err=%v", wsTr, err)
	}

	grpcTr, err := buildV2RayTransport(NodeConfig{Network: "grpc", GRPCServiceName: "my-grpc"})
	if err != nil || grpcTr == nil || grpcTr.Type != C.V2RayTransportTypeGRPC || grpcTr.GRPCOptions.ServiceName != "my-grpc" {
		t.Fatalf("grpc 传输层构建异常: tr=%+v err=%v", grpcTr, err)
	}

	huTr, err := buildV2RayTransport(NodeConfig{
		Network:            "httpupgrade",
		HTTPUpgradeHost:    "up.example.test",
		HTTPUpgradePath:    "/up",
		HTTPUpgradeHeaders: map[string]string{"X-Test": "1"},
	})
	if err != nil || huTr == nil || huTr.Type != C.V2RayTransportTypeHTTPUpgrade || huTr.HTTPUpgradeOptions.Host != "up.example.test" {
		t.Fatalf("httpupgrade 传输层构建异常: tr=%+v err=%v", huTr, err)
	}

	h2Tr, err := buildV2RayTransport(NodeConfig{
		Network:   "h2",
		HTTPHosts: []string{"h2.example.test"},
		HTTPPath:  "/h2",
	})
	if err != nil || h2Tr == nil || h2Tr.Type != C.V2RayTransportTypeHTTP || h2Tr.HTTPOptions.Path != "/h2" {
		t.Fatalf("h2 传输层构建异常: tr=%+v err=%v", h2Tr, err)
	}

	if noneTr, err := buildV2RayTransport(NodeConfig{Network: "tcp"}); err != nil || noneTr != nil {
		t.Fatalf("普通 tcp 网络不应构造 V2Ray 传输层: tr=%+v err=%v", noneTr, err)
	}
}
