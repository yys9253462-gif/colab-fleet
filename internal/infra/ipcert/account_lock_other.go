//go:build !unix

package ipcert

import (
	"errors"
	"path/filepath"
	"sync"
)

var accountDirLocks struct {
	mu     sync.Mutex
	active map[string]struct{}
}

// lockAccountDir 在非 Unix 平台上提供进程内账号目录互斥保护。
func lockAccountDir(dir string) (func(), error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return func() {}, nil
	}
	key := filepath.Clean(dir)
	accountDirLocks.mu.Lock()
	if accountDirLocks.active == nil {
		accountDirLocks.active = make(map[string]struct{})
	}
	if _, busy := accountDirLocks.active[key]; busy {
		accountDirLocks.mu.Unlock()
		return nil, errors.New("已有另一任务正在使用该证书账号目录执行签发或续期，请稍后重试")
	}
	accountDirLocks.active[key] = struct{}{}
	accountDirLocks.mu.Unlock()
	return func() {
		accountDirLocks.mu.Lock()
		delete(accountDirLocks.active, key)
		accountDirLocks.mu.Unlock()
	}, nil
}
