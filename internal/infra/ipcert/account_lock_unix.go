//go:build unix

package ipcert

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

const accountLockFile = ".ipcert.lock"

var caddyTargetLocks struct {
	mu     sync.Mutex
	active map[string]struct{}
}

// lockCaddyTarget 按目标 Caddy 管理接口地址加跨目录、跨进程非阻塞互斥锁，
// 防止不同证书账号目录并发共享同一宿主机/容器 Caddy 时互相清理在途临时验证路由。
func lockCaddyTarget(adminBase string) (func(), error) {
	norm := strings.ToLower(strings.TrimRight(strings.TrimSpace(adminBase), "/"))
	if norm == "" {
		norm = "http://" + caddyAdminAddr
	}
	sum := sha256.Sum256([]byte(norm))
	key := hex.EncodeToString(sum[:8])

	caddyTargetLocks.mu.Lock()
	if caddyTargetLocks.active == nil {
		caddyTargetLocks.active = make(map[string]struct{})
	}
	if _, busy := caddyTargetLocks.active[key]; busy {
		caddyTargetLocks.mu.Unlock()
		return nil, errors.New("已有另一任务正在通过该 Caddy 反代执行证书签发或续期，请稍后重试")
	}
	caddyTargetLocks.active[key] = struct{}{}
	caddyTargetLocks.mu.Unlock()

	releaseMem := func() {
		caddyTargetLocks.mu.Lock()
		delete(caddyTargetLocks.active, key)
		caddyTargetLocks.mu.Unlock()
	}

	lockDir := os.TempDir()
	if st, err := os.Lstat("/run/lock"); err == nil && st.IsDir() && st.Mode()&os.ModeSymlink == 0 {
		if probe, pErr := os.OpenFile(filepath.Join("/run/lock", fmt.Sprintf("colab-nexus-ipcert-caddy-%d-%s.lock", os.Geteuid(), key)), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0600); pErr == nil {
			_ = probe.Close()
			lockDir = "/run/lock"
		}
	}
	lockPath := filepath.Join(lockDir, fmt.Sprintf("colab-nexus-ipcert-caddy-%d-%s.lock", os.Geteuid(), key))
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		releaseMem()
		return nil, errors.New("无法创建共享 Caddy 互斥锁文件，请检查临时目录权限")
	}
	info, statErr := f.Stat()
	st, ok := info.Sys().(*syscall.Stat_t)
	if statErr != nil || !info.Mode().IsRegular() || !ok || st.Uid != uint32(os.Geteuid()) {
		_ = f.Close()
		releaseMem()
		return nil, errors.New("共享 Caddy 互斥锁文件属主或类型异常，已安全中止")
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		releaseMem()
		return nil, errors.New("已有另一进程正在通过该 Caddy 反代执行证书签发或续期，请稍后重试")
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
			_ = f.Close()
			releaseMem()
		})
	}, nil
}

// lockAccountDir 按证书账号目录加跨进程非阻塞文件锁（flock），
// 防止绕过 install.sh 直接并发调用签发/续期接口时互相清除共享 Caddy 临时验证路由。
func lockAccountDir(dir string) (func(), error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return nil, errors.New("证书账号目录必须使用绝对路径")
	}
	clean := filepath.Clean(dir)
	info, err := os.Lstat(clean)
	if err != nil || !info.IsDir() || !privateAccountPath(clean, info) {
		return nil, errors.New("证书账号目录必须是独立私有目录，权限为 0700")
	}
	root, err := os.OpenRoot(clean)
	if err != nil {
		return nil, errors.New("无法打开证书账号目录")
	}
	f, err := root.OpenFile(accountLockFile, os.O_RDWR|os.O_CREATE, 0600)
	_ = root.Close()
	if err != nil {
		return nil, errors.New("无法创建证书签发互斥锁文件，请检查账号目录权限")
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errors.New("已有另一进程正在使用该证书账号目录执行签发或续期，请稍后重试")
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}
