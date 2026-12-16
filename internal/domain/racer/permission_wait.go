package racer

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"maps"
	"net"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

const permissionRefreshInterval = 30 * time.Minute
const maxPermissionWarnings = 4096

type permissionWarningKey struct {
	accountID, reason string
}

// 命令输出、接口响应和网络错误都可能包含敏感信息，只允许固定分类进入日志和限频记录。
func permissionFailureReason(err error) string {
	var network net.Error
	var api *colab.APIError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return "请求超时"
	case errors.Is(err, colab.ErrAuth), errors.Is(err, colab.ErrOAuthExchangeFailed):
		return "授权失败"
	case errors.Is(err, colab.ErrRateLimit):
		return "请求受限"
	case errors.Is(err, colab.ErrCLIProfileBusy):
		return "命令行环境忙"
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, accounts.ErrNotFound), errors.Is(err, accounts.ErrAccountFrozen):
		return "账号不可用"
	case errors.Is(err, accounts.ErrConflict), errors.Is(err, colab.ErrCLIIdentityMismatch):
		return "账号状态冲突"
	case errors.Is(err, colab.ErrBillingRestricted):
		return "账单受限"
	case errors.Is(err, colab.ErrGeoRestricted):
		return "地区受限"
	case network != nil, errors.Is(err, colab.ErrCLIProxyFailed):
		return "网络连接失败"
	case errors.As(err, &api):
		return "上游接口异常"
	default:
		return "其他错误"
	}
}

// 同一服务下的任务共享限频。满时只清理过期项，避免驱逐仍在限频的账号导致重复告警。
func (s *Service) allowPermissionWarning(id, reason string) bool {
	now := s.nowUTC()
	key := permissionWarningKey{id, reason}
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Before(s.permissionWarnings[key]) {
		return false
	}
	if s.permissionWarnings == nil {
		s.permissionWarnings = make(map[permissionWarningKey]time.Time)
	}
	if len(s.permissionWarnings) >= maxPermissionWarnings {
		maps.DeleteFunc(s.permissionWarnings, func(_ permissionWarningKey, until time.Time) bool {
			return !until.After(now)
		})
		if len(s.permissionWarnings) >= maxPermissionWarnings {
			return false
		}
	}
	s.permissionWarnings[key] = now.Add(time.Hour)
	return true
}

func (c *continuousRun) warnPermissionFailure(id string, err error) {
	if c.ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return
	}
	reason := permissionFailureReason(err)
	if c.svc.allowPermissionWarning(id, reason) {
		slog.Warn("抢卡权限补查失败", "account_id", id, "reason", reason)
	}
}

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
			if err := refresh(ctx, id); err != nil {
				c.warnPermissionFailure(id, err)
				return
			}
			select {
			case c.permissionReady <- struct{}{}:
			default:
			}
		})
	}
	return delay
}
