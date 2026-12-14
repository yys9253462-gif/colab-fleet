package core

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestR33DotEnvTrailingEscape(t *testing.T) {
	if got := parseDotEnvValue(`"tail\\" # comment`); got != "tail\\" {
		t.Fatalf("尾反斜线 %q", got)
	}
}
func TestR33VaultLiveLockNotReaped(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, vaultInitLockName)
	if err := os.WriteFile(lock, []byte("held"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	// 模拟回收器已持有初始化文件的跨进程互斥锁。
	guard, err := os.OpenFile(filepath.Join(dir, ".vault.init.guard"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	if ok, err := tryVaultLock(guard); err != nil || !ok {
		t.Fatal(err)
	}
	cleanupStaleVaultTempFiles(dir, filepath.Join(dir, "fixture"))
	if _, err := os.Stat(lock); err != nil {
		t.Fatal("正在发布的占位文件被回收")
	}
}
