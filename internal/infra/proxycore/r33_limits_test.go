package proxycore

import (
	"strings"
	"testing"
)

func TestR33FlowLimits(t *testing.T) {
	raw := "proxies: [\n" + strings.Repeat("[\n", 32) + strings.Repeat("]", 33)
	if _, ok := ParseClashYAMLProxies(raw); ok {
		t.Error("跨行流式集合应受32层限制")
	}
	if _, ok := parseFlowSequence(strings.Repeat("[", 33) + strings.Repeat("]", 33)); ok {
		t.Error("递归入口未独立限制深度")
	}
	if _, ok := ParseClashYAMLProxies("proxies: [\n{name: one},\n{name: two}\n]"); !ok {
		t.Error("普通多行集合应可读")
	}
	// 缺少结尾的多行数据只需扫描一遍，不能为每一行分配一份越来越长的新字符串。
	sample := "proxies: [\n" + strings.Repeat("abc,\n", 500)
	allocations := testing.AllocsPerRun(3, func() { ParseClashYAMLProxies(sample) })
	t.Logf("小样本分配次数 %.0f", allocations)
	if allocations > 100 {
		t.Errorf("增量组装分配过多 %.0f", allocations)
	}
}

func TestR33SubscriptionHostPolicy(t *testing.T) {
	for _, name := range []string{"metadata.aliyuncs.com", "192.0.0.192"} {
		if ValidateServerSafe(name) == nil {
			t.Errorf("订阅未拦截保留地址 %s", name)
		}
	}
}
