//go:build !unix

package ipcert

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"sync"
)

var accountDirLocks struct {
	mu     sync.Mutex
	active map[string]struct{}
}

var caddyTargetLocks struct {
	mu     sync.Mutex
	active map[string]struct{}
}

// lockCaddyTarget 在非 Unix 平台上按目标 Caddy 管理接口地址提供进程内跨账号目录互斥保护。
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
	var once sync.Once
	return func() {
		once.Do(func() {
			caddyTargetLocks.mu.Lock()
			delete(caddyTargetLocks.active, key)
			caddyTargetLocks.mu.Unlock()
		})
	}, nil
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
