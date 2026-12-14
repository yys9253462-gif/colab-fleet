package recipes

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestR35CustomShellPrelude(t *testing.T) {
	for _, recipe := range []RecipeOut{
		{Name: "测试", WorkflowJSON: map[string]any{"start_command": "echo test", "model_id": "org/test"}},
		{Name: "转写", Builtin: true, ID: "model-whisper-large-v3-turbo", WorkflowJSON: map[string]any{"model_id": "org/test"}},
	} {
		script, err := (CustomAdapter{}).RenderScript(recipe, map[string]any{"port": 9011}, "")
		if err != nil {
			t.Fatal(err)
		}
		if count := strings.Count(script, "_nexus_safe_path()"); count != 1 {
			t.Error("重复注入路径函数", count)
		}
		pre, _, ok := strings.Cut(script, "RUNNER_SCRIPT=")
		if !ok {
			t.Fatal("无法定位启动边界")
		}
		for _, shell := range []string{"bash", "dash"} {
			t.Run(recipe.Name+shell, func(t *testing.T) {
				bin := shell
				args := []string{"-s"}
				if runtime.GOOS == "windows" {
					distro := os.Getenv("NEXUS_TEST_WSL_DISTRO")
					if distro == "" {
						t.Skip("可指定隔离的 WSL 发行版执行双壳验证")
					}
					bin = "wsl.exe"
					const runner = `import sys, tempfile, subprocess
with tempfile.TemporaryDirectory() as home:
    sys.exit(subprocess.run([sys.argv[1],"-s"],cwd=home,input=sys.stdin.buffer.read(),env={"PATH":"/usr/bin:/bin","HOME":home}).returncode)`
					args = []string{"-d", distro, "--", "python3", "-I", "-B", "-c", runner, shell}
				}
				if _, err := exec.LookPath(bin); err != nil {
					t.Skip("缺少对应 Shell")
				}
				home := t.TempDir()
				cmd := exec.Command(bin, args...)
				if runtime.GOOS != "windows" {
					cmd.Env = []string{"HOME=" + home, "PATH=/bin:/usr/bin"}
				}
				cmd.Dir = home
				cmd.Stdin = strings.NewReader(pre + "\ntest -d \"$NEXUS_RUN_DIR\"\n")
				if data, err := cmd.CombinedOutput(); err != nil {
					t.Errorf("前置脚本失败 %s %v", data, err)
				}
			})
		}
	}
}
