// 本文件针对审计 #1644-1（保险箱初始化锁回收目录崩溃残留防死锁与自身释锁重试）提供真实行为回归测试。
package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestA45VaultStaleRetireDirCrashRecoveryPreventsDeadlock(t *testing.T) {
	origLink := linkFileFunc
	origLockAge := vaultLockStaleAge
	origWaitLimit := vaultInitWaitLimit
	linkFileFunc = func(_, _ string) error {
		return &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: syscall.ENOTSUP}
	}
	vaultLockStaleAge = 50 * time.Millisecond
	vaultInitWaitLimit = 600 * time.Millisecond
	t.Cleanup(func() {
		linkFileFunc = origLink
		vaultLockStaleAge = origLockAge
		vaultInitWaitLimit = origWaitLimit
	})

	t.Run("崩溃遗留超龄回收目录与锁文件时冷启动必须自愈而非死锁", func(t *testing.T) {
		dir := t.TempDir()
		lockPath := filepath.Join(dir, vaultInitLockName)
		if err := os.WriteFile(lockPath, []byte("99999 2020-01-01T00:00:00Z\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		staleTime := time.Now().Add(-5 * time.Minute)
		if err := os.Chtimes(lockPath, staleTime, staleTime); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		// 模拟进程在 os.Mkdir(claim) 之后、os.Rename 之前崩溃，留下同名回收目录（甚至带残留垃圾文件）。
		claimDir := fmt.Sprintf("%s.retire-%x", lockPath, info.ModTime().UnixNano())
		if err := os.Mkdir(claimDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(claimDir, "leftover"), []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(claimDir, staleTime, staleTime); err != nil {
			t.Fatal(err)
		}
		// 同时放置一个孤立的超龄回收目录，验证启动清理会顺带清除。
		orphanRetireDir := filepath.Join(dir, vaultInitLockName+".retire-deadbeef")
		if err := os.Mkdir(orphanRetireDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(orphanRetireDir, staleTime, staleTime); err != nil {
			t.Fatal(err)
		}

		v, err := OpenVault(dir, "")
		if err != nil {
			t.Fatalf("存在崩溃遗留超龄回收目录时 OpenVault 不应死锁失败，实际: %v", err)
		}
		cipher, err := v.Encrypt("FAKE-AFTER-RECOVERY-TEST")
		if err != nil {
			t.Fatalf("自愈后保险箱加密失败: %v", err)
		}
		plain, err := v.Decrypt(cipher)
		if err != nil || plain != "FAKE-AFTER-RECOVERY-TEST" {
			t.Fatalf("自愈后加解密校验失败: plain=%q err=%v", plain, err)
		}

		// 验证陈旧锁文件及所有 .vault.init.lock.retire-* 残留目录均已清理干净。
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() == vaultInitLockName || strings.HasPrefix(e.Name(), vaultInitLockName+".retire-") {
				t.Fatalf("冷启动自愈完成后仍残留锁或回收目录: %s", e.Name())
			}
		}
	})

	t.Run("retireVaultInitMarker 单独遇超龄残留回收目录也必须自愈回收", func(t *testing.T) {
		dir := t.TempDir()
		lockPath := filepath.Join(dir, vaultInitLockName)
		if err := os.WriteFile(lockPath, []byte("88888\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		staleTime := time.Now().Add(-5 * time.Minute)
		if err := os.Chtimes(lockPath, staleTime, staleTime); err != nil {
			t.Fatal(err)
		}
		snap, err := vaultMarkerSnapshot(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		claimDir := fmt.Sprintf("%s.retire-%x", lockPath, snap.ModTime().UnixNano())
		if err := os.Mkdir(claimDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(claimDir, staleTime, staleTime); err != nil {
			t.Fatal(err)
		}

		if ok := retireVaultInitMarker(lockPath, snap, vaultLockStaleAge); !ok {
			t.Fatal("retireVaultInitMarker 遇到超龄残留回收目录时必须清理并成功回收锁文件")
		}
		if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("回收后锁文件应已删除，实际 err=%v", err)
		}
		if _, err := os.Stat(claimDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("回收后回收目录应已删除，实际 err=%v", err)
		}
	})

	t.Run("自身释锁遇瞬时竞争占用回收目录时短重试必须清理干净", func(t *testing.T) {
		dir := t.TempDir()
		lockPath := filepath.Join(dir, vaultInitLockName)
		origRename := renameFileFunc
		renameFileFunc = func(oldPath, newPath string) error {
			// 在原子发布重命名完成后、函数即将执行 defer 释锁前，
			// 制造与当前锁同名的瞬时回收目录，并在 15ms 后自动撤离模拟其他节点瞬时竞争。
			if info, err := os.Lstat(lockPath); err == nil {
				claimDir := fmt.Sprintf("%s.retire-%x", lockPath, info.ModTime().UnixNano())
				if mkErr := os.Mkdir(claimDir, 0o700); mkErr == nil {
					go func() {
						time.Sleep(15 * time.Millisecond)
						_ = os.Remove(claimDir)
					}()
				}
			}
			return origRename(oldPath, newPath)
		}
		t.Cleanup(func() { renameFileFunc = origRename })

		if _, err := OpenVault(dir, ""); err != nil {
			t.Fatalf("发布主密钥失败: %v", err)
		}
		if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("自身释锁遇瞬时竞争后未通过短重试清理新鲜锁，遗留锁将阻塞后续启动: err=%v", err)
		}
	})
}
