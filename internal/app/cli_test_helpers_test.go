package app

import (
	"os"
	"path/filepath"
	"testing"
)

func init() {
	allowLoopbackStubForTest = true
}

// privateCLITempDir 创建权限严格为 0700 的私有临时目录供官方命令行测试使用，
// 避免标准 Linux umask 0022 下裸 t.TempDir() 默认 0755 权限触发 NewCLIProfile 私有目录校验失败。
func privateCLITempDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cli-profile")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("创建私有 CLI 测试目录失败: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("设置私有 CLI 测试目录 0700 权限失败: %v", err)
	}
	return dir
}
