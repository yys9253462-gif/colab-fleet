package racer

import (
	"context"
	"time"
)

const permissionRefreshInterval = 30 * time.Minute

// 只有派发协程维护各账号的下次补查时间。成功时唤醒主循环，重新检查任务、权限、占用与冷却。
// 不等待所有账号完成，避免单个账号的网络故障拖住已恢复的账号。
func (c *continuousRun) refreshPermissions(ids []string, delay time.Duration) time.Duration {
	c.svc.mu.RLock()
	refresh := c.svc.permissionRefresh
	c.svc.mu.RUnlock()
	if refresh == nil {
		return delay
	}
	now := c.svc.nowUTC()
	for _, id := range ids {
		if c.ctx.Err() != nil || c.blocked(id) {
			continue
		}
		if due := c.permissionDue[id]; due.After(now) {
			delay = min(delay, due.Sub(now))
			continue
		}
		// 失败也限频。保留账号服务上次读取的权限，不根据补查结果直接派发。
		c.permissionDue[id] = now.Add(permissionRefreshInterval)
		delay = min(delay, permissionRefreshInterval)
		c.wg.Go(func() {
			ctx, cancel := context.WithTimeout(c.ctx, time.Minute)
			defer cancel()
			if refresh(ctx, id) == nil {
				select {
				case c.permissionReady <- struct{}{}:
				default:
				}
			}
		})
	}
	return delay
}
