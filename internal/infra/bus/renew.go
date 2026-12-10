package bus

import (
	"context"
	"strings"
	"sync"
	"time"
)

// RenewingLocker 由支持自动续租的锁实现提供：持有期间按 ttl/3 周期续期，直到释放或达到 maxHold 上限。
// 用于单轮耗时可能超过租期的后台任务（保活扫描、启动态巡检），防止锁过期后另一实例或下一轮重复执行。
type RenewingLocker interface {
	TryLockRenewing(ctx context.Context, key string, ttl, maxHold time.Duration) (release func(), acquired bool, err error)
}

// TryLockRenewing 在实现支持时获取自动续租锁，否则退化为普通 TryLock。
func TryLockRenewing(ctx context.Context, l DistLock, key string, ttl, maxHold time.Duration) (func(), bool, error) {
	if rl, ok := l.(RenewingLocker); ok {
		return rl.TryLockRenewing(ctx, key, ttl, maxHold)
	}
	return l.TryLock(ctx, key, ttl)
}

// startRenewal 启动续租协程；extend 返回 false 表示锁已不属于本持有者，停止续租。
func startRenewal(ttl, maxHold time.Duration, extend func() bool) (stop func()) {
	interval := ttl / 3
	if interval < 50*time.Millisecond {
		interval = 50 * time.Millisecond
	}
	done := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		var deadline <-chan time.Time
		if maxHold > 0 {
			t := time.NewTimer(maxHold)
			defer t.Stop()
			deadline = t.C
		}
		for {
			select {
			case <-done:
				return
			case <-deadline:
				// 超过最长持有上限不再续租，交由租期自然过期，防止卡死的持有者永久占锁。
				return
			case <-ticker.C:
				if !extend() {
					return
				}
			}
		}
	}()
	return func() { once.Do(func() { close(done) }) }
}

// TryLockRenewing 进程内锁的自动续租版本。
func (b *MemoryBus) TryLockRenewing(ctx context.Context, key string, ttl, maxHold time.Duration) (func(), bool, error) {
	key = strings.TrimSpace(key) // 与 TryLock 内部存储键一致
	release, ok, err := b.TryLock(ctx, key, ttl)
	if err != nil || !ok {
		return release, ok, err
	}
	b.lockMu.Lock()
	token := b.locks[key].token
	b.lockMu.Unlock()
	stop := startRenewal(ttl, maxHold, func() bool {
		b.lockMu.Lock()
		defer b.lockMu.Unlock()
		cur, exists := b.locks[key]
		if !exists || cur.token != token {
			return false
		}
		cur.expiresAt = time.Now().Add(ttl)
		b.locks[key] = cur
		return true
	})
	return func() { stop(); release() }, true, nil
}

// SharedRateCounter 提供跨实例共享的固定窗口计数（多副本网关共享每把密钥的每分钟限额）。
type SharedRateCounter interface {
	// IncrWindow 对 key 在当前 window 窗口内计数加一，返回加一后的计数与窗口剩余时长。
	IncrWindow(ctx context.Context, key string, window time.Duration) (count int64, remaining time.Duration, err error)
}
