package recipes

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

func TestQwenImageL4LaunchErrorIsActionable(t *testing.T) {
	isolateInitialDeployEnvironment(t)
	svc, st, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	id := "local-l4"
	insertTestNode(t, st, id, "演练 L4", "L4-24GB", 24, 128, "live", core.UTCNowISO())
	clean, _ := runtimes.RenderPortCleanup(8188)
	for _, tc := range []struct{ cause, want string }{
		{"bash: Argument list too long", "命令长度"},
		{"No space left on device", "磁盘"},
		{"permission denied", "权限"},
		{"unknown remote error", "退出码 1"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			received := 0
			svc.executor = failedLaunchExecutor(func(_ context.Context, script string) (string, string, int, error) {
				if script == clean {
					return "", "", 0, nil
				}
				received = len(script)
				if !strings.HasPrefix(script, "#!/usr/bin/env bash\n") {
					t.Error("期望收到 Bash 启动脚本")
				}
				return "fixture-private-out", "fixture-private-err " + tc.cause, 1, nil
			})
			_, err := svc.DeployRecipe(t.Context(), RecipeDeployRequest{RecipeID: "model-qwen-image-21-turbo", NodeID: &id, ForceOverride: true}, "", "test")
			if err == nil || received == 0 {
				t.Fatalf("未进入真实配方下发分支 %v", err)
			}
			t.Logf("L4 24GB 真实配方已通过预检，脚本 %d 字节", received)
			msg := mapServiceError(err).Error()
			if !strings.Contains(msg, tc.want) || !strings.Contains(msg, "8188") || strings.Contains(msg, "fixture-private") || strings.Contains(msg, "<nil>") || strings.Contains(err.Error(), "fixture-private") {
				t.Errorf("返回内容缺少安全的故障类别和目标端口，或泄漏内部输出")
			}
		})
	}
}
