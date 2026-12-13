package proxycore

import (
	"net/netip"
	"strings"
	"testing"
)

func TestAuditURI(t *testing.T) {
	for _, proto := range []string{"trojan", "anytls"} {
		node, _ := parseShareURI(proto + "://demo:phrase@example.org:443#test")
		if node == nil || node.Config.Password != "demo:phrase" {
			t.Errorf("%s 冒号内容丢失", proto)
		}
	}
	node, _ := parseShareURI("trojan://demo@example.org:443?type=h2&path=%2Fhello&host=example.org")
	if node == nil || node.Config.Network != "http" || node.Config.HTTPPath != "/hello" || len(node.Config.HTTPHosts) != 1 {
		t.Error("传输字段缺失")
	}
	if name := extractSuggestedName("attachment; filename*=UTF-8''entry%0Atext"); strings.ContainsAny(name, "\r\n") {
		t.Error("订阅名称保留控制字符")
	}
	for _, raw := range []string{"::1:2", "2001::abcd"} {
		if IsPublicSafeIP(netip.MustParseAddr(raw)) {
			t.Error("未排除兼容网段")
		}
	}
}
