package recipes

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P138ManagedASRPreflightChecksMultipartAndHFHub 验证托管语音转写（Whisper 与 SenseVoice）
// 启动脚本的依赖预检包含 FastAPI 原生 python-multipart 检测，且 Whisper 分支包含 huggingface_hub 校验。
func TestS54P138ManagedASRPreflightChecksMultipartAndHFHub(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()

	for _, tc := range []struct {
		recipeID    string
		wantEngine  string
		wantModules []string
	}{
		{
			recipeID:    "model-whisper-large-v3-turbo",
			wantEngine:  "NEXUS_ASR=whisper",
			wantModules: []string{"huggingface_hub", "ensure_multipart_is_installed"},
		},
		{
			recipeID:    "model-funasr-sensevoice-small",
			wantEngine:  "NEXUS_ASR=sensevoice",
			wantModules: []string{"huggingface_hub", "funasr", "ensure_multipart_is_installed"},
		},
	} {
		t.Run(tc.recipeID, func(t *testing.T) {
			rec, err := svc.GetRecipe(ctx, tc.recipeID)
			if err != nil {
				t.Fatalf("读取内置配方 %s 失败: %v", tc.recipeID, err)
			}
			script, err := RenderDeployScript(rec, mergeRecipeParams(rec, nil), "https://huggingface.co")
			if err != nil {
				t.Fatalf("渲染启动脚本失败: %v", err)
			}
			if !strings.Contains(script, tc.wantEngine) {
				t.Fatalf("脚本未包含预期转写引擎 %s", tc.wantEngine)
			}
			// 定位依赖预检行，确认在执行 pip install 前确实检查全部关键依赖
			var preflightLine string
			for _, line := range strings.Split(script, "\n") {
				if strings.Contains(line, `if ! "$NEXUS_ASR_PY" -c`) {
					preflightLine = line
					break
				}
			}
			if preflightLine == "" {
				t.Fatalf("未找到托管转写依赖预检命令")
			}
			for _, mod := range tc.wantModules {
				if !strings.Contains(preflightLine, mod) {
					t.Errorf("依赖预检命令缺少 %q，实际行: %s", mod, preflightLine)
				}
			}
			// 在 Linux 环境下通过 bash -n 校验渲染出的完整启动脚本语法无误
			if runtime.GOOS == "linux" {
				cmd := exec.Command("bash", "-n")
				cmd.Stdin = strings.NewReader(script)
				if out, bErr := cmd.CombinedOutput(); bErr != nil {
					t.Fatalf("bash -n 语法校验失败: %v\n%s", bErr, string(out))
				}
			}
		})
	}
}
