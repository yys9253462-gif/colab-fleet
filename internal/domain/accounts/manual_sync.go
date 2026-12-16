package accounts

import (
	"fmt"
	"sync"
	"time"
)

const manualSyncInterval = 30 * time.Second

type manualSyncCooldown int

func (seconds manualSyncCooldown) Error() string {
	return fmt.Sprintf("该账号刚刚发起过同步，请 %d 秒后重试", seconds)
}

// 只限制当前服务的手动操作。不能写入账号 cooldown_until，那会阻止抢卡和后台补查。
type manualSyncLimiter struct {
	mu      sync.Mutex
	until   map[string]time.Time
	cleanAt time.Time
}

func (l *manualSyncLimiter) remaining(id string, now time.Time) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.remainingLocked(id, now)
}

func (l *manualSyncLimiter) remainingLocked(id string, now time.Time) int {
	wait := l.until[id].Sub(now)
	if wait <= 0 {
		return 0
	}
	return int((wait + time.Second - 1) / time.Second)
}

// 在等待账号锁或发出上游请求之前原子占位，错误和取消都不允许立即重发。
func (l *manualSyncLimiter) begin(id string, now time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := l.remainingLocked(id, now); n > 0 {
		return manualSyncCooldown(n)
	}
	if l.until == nil {
		l.until = make(map[string]time.Time)
	}
	if !now.Before(l.cleanAt) {
		for key, deadline := range l.until {
			if !deadline.After(now) {
				delete(l.until, key)
			}
		}
		l.cleanAt = now.Add(manualSyncInterval)
	}
	l.until[id] = now.Add(manualSyncInterval)
	return nil
}
