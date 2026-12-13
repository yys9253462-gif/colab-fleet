// 本文件验证命令行启动参数覆盖损坏环境变量后再统一执行运行时配置校验的预期语义。
package main

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestResolveServeSettingsCLIOverridesBadEnvBeforeValidate(t *testing.T) {
	t.Setenv("COLAB_NEXUS_ROLE", "invalid-broken-role")
	t.Setenv("COLAB_NEXUS_PORT", "99999")
	t.Setenv("COLAB_NEXUS_MODE", "simulation")

	// 未传命令行覆盖时，损坏的环境变量必须被 ValidateRuntime 拦截。
	if _, err := resolveServeSettings(nil); err == nil {
		t.Fatal("环境变量非法且未传命令行覆盖时应返回校验错误")
	}

	// 传入合法命令行覆盖参数后，必须先应用覆盖再执行 ValidateRuntime，顺利通过。
	settings, err := resolveServeSettings([]string{"--host", "127.0.0.1", "--port", "18765", "--role", "gateway"})
	if err != nil {
		t.Fatalf("命令行合法参数应覆盖损坏环境变量并通过校验，实际报错: %v", err)
	}
	if settings.Host != "127.0.0.1" || settings.Port != 18765 || settings.Role != core.RoleGateway {
		t.Fatalf("命令行覆盖结果异常: %+v", settings)
	}

	// 非法命令行参数仍必须被拦截。
	if _, err := resolveServeSettings([]string{"--port", "70000"}); err == nil {
		t.Fatal("越界命令行端口应返回校验错误")
	}
	if _, err := resolveServeSettings([]string{"--role", "unknown"}); err == nil {
		t.Fatal("未知命令行角色应返回校验错误")
	}
}
