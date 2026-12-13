// 本文件对保险箱主密钥发布逻辑进行真实行为验证：
// 1. 不支持硬链接的文件系统（EXDEV/EPERM/ENOTSUP/EOPNOTSUPP/EINVAL/ENOSYS/ErrUnsupported）自动回退独占创建；
// 2. 并发冷启动在硬链接与回退路径下均只产生唯一一致的主密钥且无 .vault-* 残留；
// 3. 发布失败、恐慌异常退出及历史遗留 .vault-* 临时文件均会被安全清理。
package core

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func listVaultTempFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取保险箱目录失败: %v", err)
	}
	var leftovers []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), vaultTempPrefix) {
			leftovers = append(leftovers, entry.Name())
		}
	}
	return leftovers
}

func TestPublishMasterKeyFallbackOnUnsupportedHardLinkFS(t *testing.T) {
	unsupportedErrors := []struct {
		name string
		err  error
	}{
		{"EXDEV", &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: syscall.EXDEV}},
		{"EPERM", &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: syscall.EPERM}},
		{"ENOTSUP", &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: syscall.ENOTSUP}},
		{"EOPNOTSUPP", &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: syscall.EOPNOTSUPP}},
		{"EINVAL", &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: syscall.EINVAL}},
		{"ENOSYS", &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: syscall.ENOSYS}},
		{"ErrUnsupported", &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: errors.ErrUnsupported}},
	}

	for _, tc := range unsupportedErrors {
		t.Run(tc.name, func(t *testing.T) {
			origLink := linkFileFunc
			linkFileFunc = func(_, _ string) error {
				return tc.err
			}
			t.Cleanup(func() { linkFileFunc = origLink })

			dir := t.TempDir()
			v1, err := OpenVault(dir, "")
			if err != nil {
				t.Fatalf("不支持硬链接（%s）时 OpenVault 应安全回退独占创建，实际失败: %v", tc.name, err)
			}
			cipher, err := v1.Encrypt("FAKE-PAYLOAD-TEST-ONLY")
			if err != nil {
				t.Fatalf("回退创建主密钥后加密失败: %v", err)
			}

			// 再次打开必须复用同一份 master.key 且可正确解密。
			v2, err := OpenVault(dir, "")
			if err != nil {
				t.Fatalf("二次打开保险箱失败: %v", err)
			}
			plain, err := v2.Decrypt(cipher)
			if err != nil || plain != "FAKE-PAYLOAD-TEST-ONLY" {
				t.Fatalf("二次打开主密钥不一致导致解密失败: plain=%q err=%v", plain, err)
			}

			// 严禁残留任何 .vault-* 临时文件。
			if leftovers := listVaultTempFiles(t, dir); len(leftovers) != 0 {
				t.Fatalf("回退发布完成后残留临时文件: %v", leftovers)
			}
		})
	}
}

func TestPublishMasterKeyConcurrentColdStartBothLinkAndFallback(t *testing.T) {
	modes := []struct {
		name     string
		linkHook func(oldname, newname string) error
	}{
		{name: "原生硬链接", linkHook: os.Link},
		{
			name: "不支持硬链接回退独占创建",
			linkHook: func(_, _ string) error {
				return &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: syscall.ENOTSUP}
			},
		},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			origLink := linkFileFunc
			linkFileFunc = mode.linkHook
			t.Cleanup(func() { linkFileFunc = origLink })

			dir := t.TempDir()
			const workers = 12
			vaults := make([]*Vault, workers)
			errs := make([]error, workers)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					vaults[idx], errs[idx] = OpenVault(dir, "")
				}(i)
			}
			close(start)
			wg.Wait()

			for i, err := range errs {
				if err != nil {
					t.Fatalf("并发冷启动协程 %d 失败: %v", i, err)
				}
			}

			cipher, err := vaults[0].Encrypt("CONCURRENT-SECRET-TEST-ONLY")
			if err != nil {
				t.Fatalf("加密校验数据失败: %v", err)
			}
			for i := 1; i < workers; i++ {
				got, decErr := vaults[i].Decrypt(cipher)
				if decErr != nil || got != "CONCURRENT-SECRET-TEST-ONLY" {
					t.Fatalf("并发冷启动协程 %d 读到了不一致的主密钥: got=%q err=%v", i, got, decErr)
				}
			}
			if leftovers := listVaultTempFiles(t, dir); len(leftovers) != 0 {
				t.Fatalf("并发冷启动后残留临时文件: %v", leftovers)
			}
		})
	}
}

func TestPublishMasterKeyCleansTempOnErrorPanicAndStaleOrphans(t *testing.T) {
	// 1. 遇到非“不支持硬链接”的真实 I/O 故障时，应返回错误且不残留 .vault-* 临时文件。
	t.Run("底层IO报错必须返回错误并清理临时文件", func(t *testing.T) {
		origLink := linkFileFunc
		linkFileFunc = func(_, _ string) error {
			return &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: syscall.EIO}
		}
		t.Cleanup(func() { linkFileFunc = origLink })

		dir := t.TempDir()
		if _, err := OpenVault(dir, ""); err == nil {
			t.Fatal("底层 EIO 错误不应被静默忽略")
		}
		if leftovers := listVaultTempFiles(t, dir); len(leftovers) != 0 {
			t.Fatalf("发布报错后残留临时文件: %v", leftovers)
		}
	})

	// 2. 发布阶段发生恐慌异常退出时，defer 必须彻底删除 .vault-* 临时文件。
	t.Run("异常恐慌退出必须清理临时文件", func(t *testing.T) {
		origLink := linkFileFunc
		linkFileFunc = func(_, _ string) error {
			panic("模拟发布阶段异常中断")
		}
		t.Cleanup(func() { linkFileFunc = origLink })

		dir := t.TempDir()
		panicked := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicked = true
				}
			}()
			_, _ = OpenVault(dir, "")
		}()
		if !panicked {
			t.Fatal("预期触发模拟恐慌")
		}
		if leftovers := listVaultTempFiles(t, dir); len(leftovers) != 0 {
			t.Fatalf("恐慌异常退出后残留临时文件: %v", leftovers)
		}
	})

	// 3. 强杀遗留的过期 .vault-* 文件会在下次 OpenVault 时被清理；冷启动并发在途的新鲜 .vault-* 不被误删。
	t.Run("启动时安全清理强杀遗留的过期临时文件", func(t *testing.T) {
		dir := t.TempDir()
		staleTmp := filepath.Join(dir, ".vault-crashed-stale")
		freshTmp := filepath.Join(dir, ".vault-inflight-fresh")
		if err := os.WriteFile(staleTmp, []byte("FAKE-ORPHAN-KEY\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(freshTmp, []byte("FAKE-INFLIGHT-KEY\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-10 * time.Minute)
		if err := os.Chtimes(staleTmp, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		if _, err := OpenVault(dir, ""); err != nil {
			t.Fatalf("冷启动 OpenVault 失败: %v", err)
		}
		if _, err := os.Stat(staleTmp); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("过期强杀残留临时文件未被清理: err=%v", err)
		}
		if _, err := os.Stat(freshTmp); err != nil {
			t.Fatalf("冷启动期新鲜在途临时文件不应被误删: err=%v", err)
		}

		// 当 master.key 已稳定落盘超过宽限期后，再次 OpenVault 应将目录内残留临时文件全部扫清。
		keyFile := filepath.Join(dir, "master.key")
		if err := os.Chtimes(keyFile, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenVault(dir, ""); err != nil {
			t.Fatalf("二次 OpenVault 失败: %v", err)
		}
		if leftovers := listVaultTempFiles(t, dir); len(leftovers) != 0 {
			t.Fatalf("主密钥已稳定落盘后不应再残留临时文件: %v", leftovers)
		}
	})
}
