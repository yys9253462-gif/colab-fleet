package proxycore

import (
	"strings"
	"testing"
)

func TestAuditFlowLimits(t *testing.T) {
	nested := "proxies: [{name: demo, extra: " + strings.Repeat("[", 35) + "1" + strings.Repeat("]", 35) + "}]"
	if got, _ := ParseClashYAMLProxies(nested); len(got) != 0 {
		t.Error("未拒绝超出深度的内联结构")
	}
	got, _ := ParseClashYAMLProxies(`proxies: [{"name":"demo","port":443}]`)
	if len(got) != 1 || got[0]["name"] != "demo" {
		t.Error("紧凑 JSON 丢失字段")
	}
}
