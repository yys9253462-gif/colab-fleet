package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditEmptyVault(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "master.key"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenVault(dir, ""); err == nil || strings.Contains(err.Error(), "%!") || !strings.Contains(err.Error(), "空") {
		t.Error("空文件应报明确错误，不能悄悄重置")
	}
}
func TestAuditInvalidMode(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("COLAB_NEXUS_MODE", "sim")
	t.Setenv("COLAB_NEXUS_ROLE", "unknown")
	t.Setenv("COLAB_NEXUS_PORT", "70001")
	s := LoadSettings()
	if s.Mode == ModeLive || s.Role == RoleAll || s.Port != 0 || s.ValidateRuntime() == nil {
		t.Fatal("显式无效配置不应恢复真实全功能默认值")
	}
}
