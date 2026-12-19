//go:build unix

package ipcert

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const accountLockFile = ".ipcert.lock"

// lockAccountDir 按证书账号目录加跨进程非阻塞文件锁（flock），
// 防止绕过 install.sh 直接并发调用签发/续期接口时互相清除共享 Caddy 临时验证路由。
func lockAccountDir(dir string) (func(), error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return func() {}, nil
	}
	clean := filepath.Clean(dir)
	info, err := os.Lstat(clean)
	if err != nil || !info.IsDir() || !privateAccountPath(clean, info) {
		// 目录尚未校验通过时交由后续 accountKey 给出统一中文提示，此处不重复报错。
		return func() {}, nil
	}
	root, err := os.OpenRoot(clean)
	if err != nil {
		return func() {}, nil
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
