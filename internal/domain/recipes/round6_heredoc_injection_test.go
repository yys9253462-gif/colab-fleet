// 包 recipes 第 6 轮专项单元测试：验证自定义适配器 Heredoc 分隔符密码学随机化与防提前闭合注入。
package recipes

import (
	"regexp"
	"strings"
	"testing"
)

// TestR6CustomAdapterRandomHeredocDelimiterPreventsPrematureClose 验证随机 Heredoc 分隔符防注入。
func TestR6CustomAdapterRandomHeredocDelimiterPreventsPrematureClose(t *testing.T) {
	maliciousCmd := strings.Join([]string{
		"echo start-service",
		"__NEXUS_CUSTOM_RUNNER__",
		"echo injected-outside-heredoc",
		"python3 -m http.server {port}",
	}, "\n")

	recipe := RecipeOut{
		ID:       "custom-heredoc-test",
		Name:     "自定义 Heredoc 防注入测试",
		Category: "custom",
		Builtin:  false,
		WorkflowJSON: map[string]any{
			"model":                    "demo/custom-model",
			"use_custom_start_command": true,
			"start_command":            maliciousCmd,
			"port":                     8099,
		},
	}

	adapter := CustomAdapter{}
	script1, err := adapter.RenderScript(recipe, map[string]any{"port": 8099}, "https://huggingface.co")
	if err != nil {
		t.Fatalf("首次渲染自定义启动脚本失败：%v", err)
	}
	script2, err := adapter.RenderScript(recipe, map[string]any{"port": 8099}, "https://huggingface.co")
	if err != nil {
		t.Fatalf("二次渲染自定义启动脚本失败：%v", err)
	}

	// 1. 提取 cat <<'__NEXUS_CUSTOM_RUNNER_<24位十六进制>__' 分隔符，校验密码学随机长度与格式
	delimRE := regexp.MustCompile(`cat <<'(__NEXUS_CUSTOM_RUNNER_[0-9a-f]{24}__)' > "\$RUNNER_SCRIPT"`)
	m1 := delimRE.FindStringSubmatch(script1)
	m2 := delimRE.FindStringSubmatch(script2)
	if len(m1) != 2 || len(m2) != 2 {
		t.Fatalf("未匹配到 24 位十六进制随机 Heredoc 分隔符：\nscript1=%s", script1)
	}
	delim1, delim2 := m1[1], m2[1]
	if delim1 == delim2 {
		t.Fatalf("两次渲染生成了相同 Heredoc 分隔符 %q（缺乏随机熵）", delim1)
	}
	if delim1 == "__NEXUS_CUSTOM_RUNNER__" {
		t.Fatalf("严禁继续使用固定分隔符 __NEXUS_CUSTOM_RUNNER__")
	}

	// 2. 验证分隔符在脚本中仅作为起止成对出现，恶意正文中的旧固定分隔符被完整关在 Heredoc 内部
	openMarker := "cat <<'" + delim1 + "' > \"$RUNNER_SCRIPT\"\n"
	closeMarker := "\n" + delim1 + "\n"
	openIdx := strings.Index(script1, openMarker)
	closeIdx := strings.Index(script1, closeMarker)
	if openIdx < 0 || closeIdx <= openIdx {
		t.Fatalf("随机 Heredoc 起止标记不成对：open=%d close=%d", openIdx, closeIdx)
	}
	heredocBody := script1[openIdx+len(openMarker) : closeIdx]
	if !strings.Contains(heredocBody, "__NEXUS_CUSTOM_RUNNER__") || !strings.Contains(heredocBody, "echo injected-outside-heredoc") {
		t.Fatalf("自定义命令中的恶意分隔符行必须完整留在 Heredoc 内部，实际正文=%q", heredocBody)
	}
	if strings.Count(script1, "\n"+delim1+"\n") != 1 {
		t.Fatalf("随机 Heredoc 结束行只允许出现 1 次，实际出现 %d 次", strings.Count(script1, "\n"+delim1+"\n"))
	}
}
