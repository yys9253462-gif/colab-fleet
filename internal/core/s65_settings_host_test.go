// 本文件为 S65 核心运行配置 Host 校验回归测试（S64-A32-06）。
package core

import "testing"

func TestS65ValidateRuntimeHostAndLoopbackConsistency(t *testing.T) {
	validHosts := []string{"127.0.0.1", "0.0.0.0", "::1", "[::1]", "::", "[::]", "localhost", "nexus.internal"}
	for _, host := range validHosts {
		s := Settings{Host: host, Port: 8765, Role: RoleAll, Mode: ModeLive}
		if err := s.ValidateRuntime(); err != nil {
			t.Fatalf("合法监听地址 %q 不应被 ValidateRuntime 拒绝: %v", host, err)
		}
	}

	invalidHosts := []string{
		"",
		"   ",
		"127.0.0.1:8765",
		"[::1",
		"::1]",
		"bad host",
		"http://127.0.0.1",
		"127.0.0.1/path",
		"bad\nhost",
	}
	for _, host := range invalidHosts {
		s := Settings{Host: host, Port: 8765, Role: RoleAll, Mode: ModeLive}
		if err := s.ValidateRuntime(); err == nil {
			t.Fatalf("S64-A32-06 畸形监听地址 %q 逃逸了 ValidateRuntime 校验", host)
		}
	}
}
