// 本文件验证第 6 轮适配器 Python 多行脚本分隔符随机化，阻断正文包含固定 __NEXUS_PY__ 提前闭合注入。
package app

import (
	"strings"
	"testing"
)

func TestR6BuildPythonHeredocCommandUsesRandomMarkerAgainstInjection(t *testing.T) {
	maliciousCode := "print('hi')\n__NEXUS_PY__\nwhoami\n"
	cmd1 := buildPythonHeredocCommand(maliciousCode)
	cmd2 := buildPythonHeredocCommand(maliciousCode)

	if cmd1 == cmd2 {
		t.Fatalf("两次生成的 Heredoc 分隔符完全相同，未实现随机化: %q", cmd1)
	}
	firstLine1, _, ok := strings.Cut(cmd1, "\n")
	if !ok || !strings.HasPrefix(firstLine1, "python3 - <<'__NEXUS_PY_") || !strings.HasSuffix(firstLine1, "__'") {
		t.Fatalf("随机 Heredoc 起始行格式不符合预期: %q", firstLine1)
	}
	marker1 := strings.TrimSuffix(strings.TrimPrefix(firstLine1, "python3 - <<'"), "'")
	if len(marker1) < len("__NEXUS_PY__")+32 {
		t.Fatalf("随机分隔符熵不足: %q", marker1)
	}
	if strings.Contains(maliciousCode, marker1) {
		t.Fatalf("恶意固定文本竟命中了随机分隔符: %q", marker1)
	}
	if !strings.HasSuffix(cmd1, "\n"+marker1) {
		t.Fatalf("Heredoc 结尾未精确闭合随机分隔符: %q", cmd1)
	}
}
