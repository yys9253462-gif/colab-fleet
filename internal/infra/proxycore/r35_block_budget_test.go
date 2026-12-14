package proxycore

import (
	"strings"
	"testing"
)

func TestR35BlockFallbackSharedBudget(t *testing.T) {
	// 小样本模拟块字段均未闭合，不能对后续同缩进字段重复组装余下全文。
	sample := "proxies:\n  - name: local\n" + strings.Repeat("    ] note: [draft\n", 20)
	if _, ok := ParseClashYAMLProxies(sample); ok {
		t.Fatal("重叠扫描超出整份输入的预算后仍接受")
	}
}
func TestR35FlowCloseAndBlockLabels(t *testing.T) {
	var b flowBudget
	if !b.accept(2, "    label: [west]line") || b.depth != 1 {
		t.Error("非结构右括号与拼接器的深度判断不一致")
	}
	sample := "proxies:\n" + strings.Repeat("  - name: [东京]线路\n    type: socks5\n    server: example.org\n    port: 1080\n    options: {\n      mtu: 1200\n    }\n", 48)
	rows, ok := ParseClashYAMLProxies(sample)
	if !ok || len(rows) != 48 || rows[47]["name"] != "[东京]线路" {
		t.Fatal("独立节点名称误触发深度限制")
	}
}
