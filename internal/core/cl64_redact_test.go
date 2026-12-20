// 本文件为 CL64 核心脱敏引擎环境变量空默认值展开回归测试（B09-03）。
package core

import (
	"strings"
	"testing"
)

func TestCL64B0903RedactSecretsForBackupPreservesEmptyDefaultExpansion(t *testing.T) {
	benign := []string{
		`HF_TOKEN="${HF_TOKEN:-}"`,
		`API_KEY=${API_KEY-}`,
		`ACCESS_TOKEN="${ACCESS_TOKEN:-}" CLIENT_SECRET=${CLIENT_SECRET-}`,
	}
	for _, s := range benign {
		got := RedactSecretsForBackup(s)
		if got != s {
			t.Fatalf("B09-03 核心备份脱敏误伤合法空默认值展开:\n原文: %s\n结果: %s", s, got)
		}
	}

	// 非空默认值仍必须脱敏，不得绕过。
	fallback := `API_KEY="${API_KEY:-FAKE-FALLBACK-SECRET-999}"`
	got := RedactSecretsForBackup(fallback)
	if strings.Contains(got, "FAKE-FALLBACK-SECRET-999") {
		t.Fatalf("B09-03 含非空默认值的环境变量展开漏脱敏: %s", got)
	}
}
