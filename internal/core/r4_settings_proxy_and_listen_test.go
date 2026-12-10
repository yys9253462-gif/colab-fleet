// 本文件验证第 4 轮 core.Settings.ListenAddr 与 IsTrustedProxyAddr 零覆盖与安全边界。
package core

import "testing"

func TestR4SettingsListenAddrAndTrustedProxyMatcher(t *testing.T) {
	if got := (Settings{Host: "127.0.0.1", Port: 8765}).ListenAddr(); got != "127.0.0.1:8765" {
		t.Fatalf("IPv4 ListenAddr 异常: %q", got)
	}
	if got := (Settings{Host: "[::1]", Port: 9000}).ListenAddr(); got != "[::1]:9000" {
		t.Fatalf("IPv6 ListenAddr 异常: %q", got)
	}

	// 默认空 TrustedProxies 仅信任 127.0.0.1 / ::1，绝不信任公网地址。
	defaultCfg := Settings{}
	if !defaultCfg.IsTrustedProxyAddr("127.0.0.1") || !defaultCfg.IsTrustedProxyAddr("::1") {
		t.Fatal("默认空 TrustedProxies 应信任本机环回地址")
	}
	if defaultCfg.IsTrustedProxyAddr("203.0.113.5") || defaultCfg.IsTrustedProxyAddr("invalid-ip") {
		t.Fatal("默认配置不应信任公网或非法 IP")
	}

	// 显式 CIDR + 单 IP 匹配。
	customCfg := Settings{TrustedProxies: []string{"10.0.0.0/8", "172.16.0.5", " "}}
	if !customCfg.IsTrustedProxyAddr("10.20.30.40") || !customCfg.IsTrustedProxyAddr("172.16.0.5") {
		t.Fatal("显式 CIDR/单 IP 可信代理匹配失败")
	}
	if customCfg.IsTrustedProxyAddr("127.0.0.1") || customCfg.IsTrustedProxyAddr("172.16.0.6") {
		t.Fatal("不在显式 TrustedProxies 列表中的地址不应被误信")
	}
}
