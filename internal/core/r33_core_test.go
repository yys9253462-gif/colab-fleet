package core

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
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

func TestR35VaultUnsupportedLock(t *testing.T) {
	original, originalLink := vaultLockFileFunc, linkFileFunc
	t.Cleanup(func() { vaultLockFileFunc = original; linkFileFunc = originalLink })
	linkFileFunc = func(_, _ string) error { return syscall.ENOTSUP }
	for _, lockErr := range []error{syscall.ENOSYS, syscall.EOPNOTSUPP, syscall.ENOLCK, errors.ErrUnsupported} {
		vaultLockFileFunc = func(*os.File) (bool, error) { return false, lockErr }
		dir := t.TempDir()
		marker := filepath.Join(dir, vaultInitLockName)
		if err := os.WriteFile(marker, []byte("stale"), 0600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(marker, old, old); err != nil {
			t.Fatal(err)
		}
		const workers = 10
		var wg sync.WaitGroup
		vaults := make([]*Vault, workers)
		errorsByWorker := make([]error, workers)
		for i := range workers {
			wg.Go(func() { vaults[i], errorsByWorker[i] = OpenVault(dir, "") })
		}
		wg.Wait()
		for _, err := range errorsByWorker {
			if err != nil {
				t.Fatalf("无文件锁启动失败 %v", err)
			}
		}
		ciphertext, err := vaults[0].Encrypt("fixture")
		if err != nil {
			t.Fatal(err)
		}
		for _, vault := range vaults {
			if v, err := vault.Decrypt(ciphertext); err != nil || v != "fixture" {
				t.Fatal("并发启动未取得同一密钥")
			}
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("过期初始化标记未回收")
		}
	}
	dir := t.TempDir()
	vaultLockFileFunc = func(*os.File) (bool, error) { return false, os.ErrPermission }
	if _, err := OpenVault(dir, ""); !errors.Is(err, os.ErrPermission) {
		t.Error("权限故障被误当成锁能力缺失")
	}
}

func TestR35ReclaimDoesNotRemoveNewOwner(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, vaultInitLockName)
	if err := os.WriteFile(marker, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(marker, old, old); err != nil {
		t.Fatal(err)
	}
	first, err := vaultMarkerSnapshot(marker)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(marker, marker+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(marker, old, old); err != nil {
		t.Fatal(err)
	}
	if retireVaultInitMarker(marker, first, time.Minute) {
		t.Fatal("旧持有者回收了新占位")
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "new" {
		t.Fatal("新占位已丢失")
	}
}
