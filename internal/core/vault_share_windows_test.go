package core

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// 持有一个不共享读权限的真实句柄，复现文件刚发布时 Windows 暂时拒绝读取。
func holdVaultFixture(path string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
}

func TestVaultWindowsReadAfterPublication(t *testing.T) {
	origLink, origRename := linkFileFunc, renameFileFunc
	t.Cleanup(func() { linkFileFunc, renameFileFunc = origLink, origRename })
	linkFileFunc = func(_, _ string) error { return syscall.ENOTSUP }
	var released chan struct{}
	renameFileFunc = func(src, dst string) error {
		if err := os.Rename(src, dst); err != nil {
			return err
		}
		handle, err := holdVaultFixture(dst)
		if err != nil {
			return err
		}
		released = make(chan struct{})
		time.AfterFunc(100*time.Millisecond, func() { windows.CloseHandle(handle); close(released) })
		return nil
	}
	dir := t.TempDir()
	first, err := OpenVault(dir, "")
	if released == nil {
		t.Fatalf("未能模拟发布后的共享冲突：%v", err)
	}
	<-released
	if err != nil {
		t.Fatalf("发布后瞬时共享冲突应重试：%v", err)
	}
	next, err := OpenVault(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := first.Encrypt("fixture")
	if err != nil {
		t.Fatal(err)
	}
	if v, err := next.Decrypt(encrypted); err != nil || v != "fixture" {
		t.Fatal("重新打开时未沿用已发布的密钥")
	}
}

func TestVaultWindowsPersistentSharingViolation(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "master.key")
	const fixture = "FAKE-WINDOWS-CONTENTION-TEST-ONLY\n"
	if err := os.WriteFile(key, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	handle, err := holdVaultFixture(key)
	if err != nil {
		t.Fatal(err)
	}
	old := vaultInitWaitLimit
	vaultInitWaitLimit = 50 * time.Millisecond
	defer func() { vaultInitWaitLimit = old }()
	started := time.Now()
	_, err = OpenVault(dir, "")
	elapsed := time.Since(started)
	windows.CloseHandle(handle)
	if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || elapsed < vaultInitWaitLimit || elapsed > time.Second {
		t.Fatalf("持续占用必须有界等待并保留原错误：%v %v", elapsed, err)
	}
	if got, err := os.ReadFile(key); err != nil || string(got) != fixture {
		t.Fatal("占用时不应重建密钥")
	}
}
