package workbench

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestS54P279WorkbenchTestPythonFallback 验证工作台全部测试不再硬编码 "python" 导致标准 Linux（仅装 python3）静默跳过或失败。
func TestS54P279WorkbenchTestPythonFallback(t *testing.T) {
	matches, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatalf("枚举工作台测试文件失败: %v", err)
	}
	for _, name := range matches {
		if name == "s54_p279_python_lookup_test.go" {
			continue
		}
		raw, readErr := os.ReadFile(name)
		if readErr != nil {
			t.Fatalf("读取测试文件 %s 失败: %v", name, readErr)
		}
		src := string(raw)
		if strings.Contains(src, `exec.CommandContext(ctx, "python"`) ||
			strings.Contains(src, `exec.CommandContext(t.Context(), "python"`) ||
			strings.Contains(src, `exec.Command("python"`) {
			t.Errorf("测试文件 %s 硬编码启动 \"python\"，应改用先查 python3 再回退 python 的 findLocalPython", name)
		}
		if strings.Contains(src, `exec.LookPath("python")`) && !strings.Contains(src, `exec.LookPath("python3")`) {
			t.Errorf("测试文件 %s 仅调用 exec.LookPath(\"python\") 未先回退探测 python3", name)
		}
	}
}
