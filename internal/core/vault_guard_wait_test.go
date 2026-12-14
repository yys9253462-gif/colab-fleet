package core

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

// 模拟其他进程已经完成原子发布，仍在同步父目录或回收临时文件，尚未释放保护锁。
func TestVaultWaitersReadPublishedKeyBeforeGuardRelease(t *testing.T) {
	dir := t.TempDir()
	active, err := openVaultGuard(dir)
	if err != nil || active == nil {
		t.Fatalf("取得发布锁失败 %v", err)
	}
	defer active.Close()
	originalLink, originalTry := linkFileFunc, vaultLockFileFunc
	t.Cleanup(func() { linkFileFunc, vaultLockFileFunc = originalLink, originalTry })
	linkFileFunc = func(_, _ string) error { return syscall.ENOTSUP }
	const fixture = "FAKE-PUBLISHED-BEFORE-UNLOCK-TEST-ONLY"
	key := filepath.Join(dir, "master.key")
	pending := filepath.Join(dir, "candidate")
	if err := os.WriteFile(pending, []byte(fixture+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var publish sync.Once
	var publishErr error
	vaultLockFileFunc = func(f *os.File) (bool, error) {
		ok, err := originalTry(f)
		if !ok && err == nil {
			publish.Do(func() { publishErr = os.Rename(pending, key) })
		}
		return ok, err
	}
	const workers = 16
	var wg sync.WaitGroup
	var results [workers]*Vault
	var errs [workers]error
	ready := make(chan struct{})
	for i := range workers {
		wg.Go(func() { <-ready; results[i], errs[i] = OpenVault(dir, "") })
	}
	close(ready)
	wg.Wait()
	if publishErr != nil {
		t.Fatal(publishErr)
	}
	ciphertext, err := NewVaultWithSecret(dir, fixture).Encrypt("fixture")
	if err != nil {
		t.Fatal(err)
	}
	for i, v := range results {
		if errs[i] != nil {
			t.Fatalf("已发布完整文件仍等待保护锁，读取者 %d：%v", i, errs[i])
		}
		if plain, err := v.Decrypt(ciphertext); err != nil || plain != "fixture" {
			t.Fatal("并发读取者未采用已发布的同一密钥")
		}
	}
	if leftovers := listVaultTempFiles(t, dir); len(leftovers) > 0 {
		t.Fatal("候选文件未回收")
	}
	if check, err := openVaultGuard(dir); err != nil || check != nil {
		if check != nil {
			check.Close()
		}
		t.Fatal("读者不应抢占保护锁")
	}
	if _, err := os.Stat(pending); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("未按预期模拟外部发布")
	}
}
