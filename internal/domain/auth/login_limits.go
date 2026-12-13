package auth

import (
	"fmt"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"net/netip"
	"sort"
	"strings"
	"time"
)

// CheckRateLimit 检查指定来源是否处于防爆破锁定中，返回建议等待秒数。
func (s *Service) CheckRateLimit(clientKey string) int {
	if s.shared() {
		return s.sharedAttempt(clientKey, false)
	}
	now := time.Now()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	bucket := pruneFailureSlice(s.failures[clientKey], now)
	if len(bucket) == 0 {
		delete(s.failures, clientKey)
		return 0
	}
	s.failures[clientKey] = bucket
	if len(bucket) >= loginMaxFailures {
		rem := int(loginWindowDuration.Seconds() - now.Sub(bucket[0]).Seconds())
		if rem < 1 {
			rem = 1
		}
		return rem
	}
	return 0
}

// RecordLoginFailure 记录一次口令失败尝试（对内存跟踪表执行硬容量上限淘汰，严防随机源洪泛撑爆内存）。
func (s *Service) RecordLoginFailure(clientKey string) int {
	if s.shared() {
		if retry := s.sharedAttempt(clientKey, true); retry > 0 {
			return retry
		}
		return s.sharedAttempt(clientKey, false)
	}
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	return s.recordFailureLocked(clientKey, time.Now())
}

// reserveLoginAttempt 在同一把锁内完成"检查锁定 + 预占一次失败名额"，防止并发请求在记账前集体穿过限流检查。
// 返回 >0 表示已锁定（建议等待秒数）；登录成功时由 ClearLoginFailures 清空预占。
func (s *Service) reserveLoginAttempt(clientKey string) int {
	if s.shared() {
		return s.sharedAttempt(clientKey, true)
	}
	now := time.Now()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	bucket := pruneFailureSlice(s.failures[clientKey], now)
	if len(bucket) >= loginMaxFailures {
		s.failures[clientKey] = bucket
		rem := int(loginWindowDuration.Seconds() - now.Sub(bucket[0]).Seconds())
		if rem < 1 {
			rem = 1
		}
		return rem
	}
	s.recordFailureLocked(clientKey, now)
	return 0
}

// recordFailureLocked 需在持有 limitMu 时调用。
func (s *Service) recordFailureLocked(clientKey string, now time.Time) int {
	if _, exists := s.failures[clientKey]; !exists && len(s.failures) >= loginMaxTrackedKeys {
		for k, v := range s.failures {
			pruned := pruneFailureSlice(v, now)
			if len(pruned) == 0 {
				delete(s.failures, k)
			} else {
				s.failures[k] = pruned
			}
		}
		// 若全为未过期热点条目仍达到上限，按最近活动时间优先淘汰最老未锁定条目（无未锁定再淘汰最老条目），保证硬容量不超过 loginMaxTrackedKeys。
		for len(s.failures) >= loginMaxTrackedKeys {
			evictKey := ""
			var oldest time.Time
			foundUnlocked := false
			for k, v := range s.failures {
				if len(v) == 0 {
					evictKey = k
					break
				}
				lastSeen := v[len(v)-1]
				unlocked := len(v) < loginMaxFailures
				if unlocked && !foundUnlocked {
					foundUnlocked = true
					evictKey = k
					oldest = lastSeen
					continue
				}
				if unlocked == foundUnlocked && (evictKey == "" || lastSeen.Before(oldest)) {
					evictKey = k
					oldest = lastSeen
				}
			}
			if evictKey == "" {
				break
			}
			delete(s.failures, evictKey)
		}
	}
	bucket := append(pruneFailureSlice(s.failures[clientKey], now), now)
	s.failures[clientKey] = bucket
	return len(bucket)
}

// releaseLoginReservation 归还一次未进入口令校验的预占名额（如库未初始化或读库失败）。
func (s *Service) releaseLoginReservation(clientKey string) {
	if s.shared() {
		s.editLimits("UPDATE control_login_limits SET attempts=attempts-1 WHERE source_hash=? AND attempts>0", core.HashToken(clientKey))
		return
	}
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	bucket := s.failures[clientKey]
	if len(bucket) <= 1 {
		delete(s.failures, clientKey)
		return
	}
	s.failures[clientKey] = bucket[:len(bucket)-1]
}

// normalizeLimitKey 将 IPv6 来源归并到 /64 网段（单个用户通常持有整段 /64，逐地址计数可被轻易绕过）；IPv4 与非法输入原样返回。
func normalizeLimitKey(raw string) string {
	clean := strings.TrimSpace(raw)
	addr, err := netip.ParseAddr(clean)
	if err != nil {
		return clean
	}
	addr = addr.Unmap()
	if addr.Is4() || addr.IsLoopback() {
		return addr.String()
	}
	if pfx, pErr := addr.WithZone("").Prefix(64); pErr == nil {
		return pfx.Addr().String()
	}
	return addr.String()
}

// ClearLoginFailures 登录成功后清空该来源失败计数。
func (s *Service) ClearLoginFailures(clientKey string) {
	if s.shared() {
		s.editLimits("DELETE FROM control_login_limits WHERE source_hash=?", core.HashToken(clientKey))
		return
	}
	s.limitMu.Lock()
	delete(s.failures, clientKey)
	s.limitMu.Unlock()
}

// LockoutEntry 描述单条脱敏的防爆破限流来源态势。
type LockoutEntry struct {
	MaskedSource      string `json:"masked_source" doc:"脱敏来源地址"`
	FailedAttempts    int    `json:"failed_attempts" doc:"窗口内失败次数"`
	IsLocked          bool   `json:"is_locked" doc:"是否已触发锁定"`
	RetryAfterSeconds int    `json:"retry_after_seconds" doc:"预计解锁剩余秒数"`
}

// LockoutsSnapshot 返回当前活跃防爆破限流快照。
func (s *Service) LockoutsSnapshot() []LockoutEntry {
	if s.shared() {
		return s.sharedSnapshot()
	}
	now := time.Now()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()

	out := make([]LockoutEntry, 0)
	for k, v := range s.failures {
		pruned := pruneFailureSlice(v, now)
		if len(pruned) == 0 {
			delete(s.failures, k)
			continue
		}
		s.failures[k] = pruned
		locked := len(pruned) >= loginMaxFailures
		retry := 0
		if locked {
			retry = max(1, int(loginWindowDuration.Seconds()-now.Sub(pruned[0]).Seconds()))
		}
		out = append(out, LockoutEntry{
			MaskedSource:      MaskClientSource(k),
			FailedAttempts:    len(pruned),
			IsLocked:          locked,
			RetryAfterSeconds: retry,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsLocked != out[j].IsLocked {
			return out[i].IsLocked
		}
		return out[i].FailedAttempts > out[j].FailedAttempts
	})
	return out
}

// ClearAllLockouts 清空全部活跃防爆破计数并返回清理条数。
func (s *Service) ClearAllLockouts() int {
	if s.shared() {
		return s.editLimits("DELETE FROM control_login_limits WHERE expires_ms>? AND attempts>0", time.Now().UnixMilli())
	}
	now := time.Now()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	count := 0
	for k, v := range s.failures {
		if len(pruneFailureSlice(v, now)) > 0 {
			count++
		}
		delete(s.failures, k)
	}
	return count
}

func pruneFailureSlice(ts []time.Time, now time.Time) []time.Time {
	cut := 0
	for cut < len(ts) && now.Sub(ts[cut]) > loginWindowDuration {
		cut++
	}
	if cut == 0 {
		return ts
	}
	if cut >= len(ts) {
		return nil
	}
	return append([]time.Time(nil), ts[cut:]...)
}

// MaskClientSource 对客户端来源地址执行强脱敏，绝不暴露完整公网地址。
func MaskClientSource(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return "未知来源"
	}
	if clean == "localhost" || clean == "127.0.0.1" || clean == "::1" {
		return "本机回环"
	}
	if addr, err := netip.ParseAddr(clean); err == nil {
		addr = addr.Unmap()
		if addr.IsLoopback() {
			return "本机回环"
		}
		if addr.Is4() {
			b := addr.As4()
			return fmt.Sprintf("%d.%d.%d.*", b[0], b[1], b[2])
		}
		parts := strings.Split(addr.StringExpanded(), ":")
		if len(parts) >= 3 {
			return parts[0] + ":" + parts[1] + ":" + parts[2] + ":*"
		}
	}
	if len(clean) <= 3 {
		return "***"
	}
	return clean[:3] + "***"
}
