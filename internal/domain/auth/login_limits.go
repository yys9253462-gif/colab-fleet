package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"sort"
	"strings"
	"time"
)

// CheckRateLimit 检查指定来源是否处于防爆破锁定中，返回建议等待秒数。
func (s *Service) CheckRateLimit(clientKey string) int {
	retry, err := s.checkRateLimitCtx(context.Background(), clientKey)
	if err != nil {
		log.Printf("[星穹二代] 检查防爆破限流状态失败（来源=%s）：%v", MaskClientSource(clientKey), err)
		return 0
	}
	return retry
}

func isLoopbackLimitKey(raw string) bool {
	clean := strings.TrimSpace(raw)
	if strings.EqualFold(clean, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(clean)
	return err == nil && addr.Unmap().IsLoopback()
}

func loopbackPrivKey(clientKey string) string {
	return "loopback:" + normalizeLimitKey(clientKey)
}

func (s *Service) checkRateLimitCtx(ctx context.Context, clientKey string) (int, error) {
	clientKey = normalizeLimitKey(clientKey)
	if s.shared() {
		retry, err := s.sharedCheckRateLimit(ctx, clientKey)
		if err != nil {
			return 0, err
		}
		if isLoopbackLimitKey(clientKey) {
			if privRetry := s.checkPrivilegedRateLimit(loopbackPrivKey(clientKey)); privRetry > retry {
				retry = privRetry
			}
		}
		return retry, nil
	}
	s.syncLocalRecoveryState(ctx)
	now := time.Now()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	retry := s.lockedRetrySecondsLocked(clientKey, now)
	if isLoopbackLimitKey(clientKey) {
		if privRetry := s.privilegedLockedRetrySecondsLocked(loopbackPrivKey(clientKey), now); privRetry > retry {
			retry = privRetry
		}
	}
	return retry, nil
}

// RecordLoginFailure 记录一次口令失败尝试（对跟踪表执行硬容量上限淘汰，严防随机源洪泛并保护已锁定条目）。
func (s *Service) RecordLoginFailure(clientKey string) int {
	clientKey = normalizeLimitKey(clientKey)
	if s.shared() {
		_, _ = s.sharedReserveAttempt(context.Background(), clientKey)
		cnt, err := s.sharedFailureCount(context.Background(), clientKey)
		if err != nil {
			return 0
		}
		return cnt
	}
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	count, _ := s.recordFailureLocked(clientKey, time.Now())
	return count
}

// reserveLoginAttempt 保留供既有单测调用的兼容入口，内部委派至带上下文与错误区分的实现。
func (s *Service) reserveLoginAttempt(clientKey string) int {
	retry, err := s.reserveLoginAttemptCtx(context.Background(), clientKey)
	if err != nil {
		log.Printf("[星穹二代] 预占防爆破失败名额出错（来源=%s）：%v", MaskClientSource(clientKey), err)
		return 1
	}
	return retry
}

// reserveLoginAttemptCtx 在同一把锁或原子事务内完成“检查锁定 + 预占一次失败名额”，防止并发请求集体穿透。
// 返回 (0, nil) 表示已可靠记账；返回 (>0, nil) 表示处于防爆破锁定或全表保护退避；返回 (0, err) 表示数据库存储故障。
func (s *Service) reserveLoginAttemptCtx(ctx context.Context, clientKey string) (int, error) {
	clientKey = normalizeLimitKey(clientKey)
	isLoopback := isLoopbackLimitKey(clientKey)
	if s.shared() {
		if isLoopback {
			if privRetry := s.checkPrivilegedRateLimit(loopbackPrivKey(clientKey)); privRetry > 0 {
				return privRetry, nil
			}
		}
		retry, err := s.sharedReserveAttempt(ctx, clientKey)
		if err != nil {
			return 0, err
		}
		if retry > 0 && isLoopback {
			// 本机回环源自身若未在共享主表被锁（仅受 2048 公网全锁保护退避影响），切换至独立预留桶记账。
			selfRetry, selfErr := s.sharedCheckRateLimit(ctx, clientKey)
			if selfErr != nil {
				return 0, selfErr
			}
			if selfRetry == 0 {
				return s.reservePrivilegedAttempt(loopbackPrivKey(clientKey)), nil
			}
		}
		return retry, nil
	}
	s.syncLocalRecoveryState(ctx)
	now := time.Now()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	if retry := s.lockedRetrySecondsLocked(clientKey, now); retry > 0 {
		return retry, nil
	}
	if isLoopback {
		if privRetry := s.privilegedLockedRetrySecondsLocked(loopbackPrivKey(clientKey), now); privRetry > 0 {
			return privRetry, nil
		}
	}
	_, backoff := s.recordFailureLocked(clientKey, now)
	if backoff > 0 && isLoopback {
		// 主表 2048 槽均被公网已锁定来源占满时，本机回环源走独立预留桶（仍执行 10 次/5 分钟锁定且不淘汰主表锁定行）。
		_, privBackoff := s.recordPrivilegedFailureLocked(loopbackPrivKey(clientKey), now)
		return privBackoff, nil
	}
	return backoff, nil
}

func (s *Service) reservePrivilegedAttempt(key string) int {
	now := time.Now()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	if retry := s.privilegedLockedRetrySecondsLocked(key, now); retry > 0 {
		return retry
	}
	_, backoff := s.recordPrivilegedFailureLocked(key, now)
	return backoff
}

func (s *Service) checkPrivilegedRateLimit(key string) int {
	now := time.Now()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	return s.privilegedLockedRetrySecondsLocked(key, now)
}

func (s *Service) releasePrivilegedReservation(key string) {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	bucket := s.privFailures[key]
	if len(bucket) <= 1 {
		delete(s.privFailures, key)
		delete(s.privLockedUntil, key)
		return
	}
	bucket = bucket[:len(bucket)-1]
	s.privFailures[key] = bucket
	if len(bucket) < loginMaxFailures {
		delete(s.privLockedUntil, key)
	}
}

func (s *Service) clearPrivilegedFailures(key string) {
	s.limitMu.Lock()
	delete(s.privFailures, key)
	delete(s.privLockedUntil, key)
	s.limitMu.Unlock()
}

func (s *Service) privilegedLockedRetrySecondsLocked(key string, now time.Time) int {
	if until, ok := s.privLockedUntil[key]; ok {
		if until.After(now) {
			return ceilSeconds(until.Sub(now))
		}
		delete(s.privLockedUntil, key)
		pruned := pruneFailureSlice(s.privFailures[key], now)
		if len(pruned) == 0 || len(pruned) >= loginMaxFailures {
			delete(s.privFailures, key)
			return 0
		}
		s.privFailures[key] = pruned
		return 0
	}
	bucket := pruneFailureSlice(s.privFailures[key], now)
	if len(bucket) == 0 {
		delete(s.privFailures, key)
		return 0
	}
	s.privFailures[key] = bucket
	if len(bucket) >= loginMaxFailures {
		until := bucket[len(bucket)-1].Add(loginWindowDuration)
		if until.After(now) {
			s.privLockedUntil[key] = until
			return ceilSeconds(until.Sub(now))
		}
		delete(s.privFailures, key)
	}
	return 0
}

func (s *Service) recordPrivilegedFailureLocked(key string, now time.Time) (int, int) {
	if s.privFailures == nil {
		s.privFailures = make(map[string][]time.Time)
	}
	if s.privLockedUntil == nil {
		s.privLockedUntil = make(map[string]time.Time)
	}
	if _, exists := s.privFailures[key]; !exists && len(s.privFailures) >= privilegedMaxTrackedKeys {
		for k, v := range s.privFailures {
			if until, ok := s.privLockedUntil[k]; ok {
				if until.After(now) {
					continue
				}
				delete(s.privLockedUntil, k)
			}
			pruned := pruneFailureSlice(v, now)
			if len(pruned) == 0 {
				delete(s.privFailures, k)
			} else {
				s.privFailures[k] = pruned
			}
		}
		for len(s.privFailures) >= privilegedMaxTrackedKeys {
			evictKey := ""
			evictAttempts := 0
			var oldest time.Time
			for k, v := range s.privFailures {
				if u, ok := s.privLockedUntil[k]; ok && u.After(now) {
					continue
				}
				if len(v) >= loginMaxFailures {
					continue
				}
				if len(v) == 0 {
					evictKey = k
					break
				}
				attempts := len(v)
				lastSeen := v[len(v)-1]
				if evictKey == "" || attempts < evictAttempts || (attempts == evictAttempts && lastSeen.Before(oldest)) {
					evictKey = k
					evictAttempts = attempts
					oldest = lastSeen
				}
			}
			if evictKey == "" {
				return 0, 3
			}
			delete(s.privFailures, evictKey)
			delete(s.privLockedUntil, evictKey)
		}
	}
	bucket := append(pruneFailureSlice(s.privFailures[key], now), now)
	s.privFailures[key] = bucket
	if len(bucket) >= loginMaxFailures {
		s.privLockedUntil[key] = now.Add(loginWindowDuration)
	}
	return len(bucket), 0
}

func (s *Service) lockedRetrySecondsLocked(clientKey string, now time.Time) int {
	if until, ok := s.lockedUntil[clientKey]; ok {
		if until.After(now) {
			return ceilSeconds(until.Sub(now))
		}
		delete(s.lockedUntil, clientKey)
		// 完整锁定周期结束后若原记录不再达到阈值则顺带清理。
		pruned := pruneFailureSlice(s.failures[clientKey], now)
		if len(pruned) == 0 || len(pruned) >= loginMaxFailures {
			delete(s.failures, clientKey)
			return 0
		}
		s.failures[clientKey] = pruned
		return 0
	}
	bucket := pruneFailureSlice(s.failures[clientKey], now)
	if len(bucket) == 0 {
		delete(s.failures, clientKey)
		return 0
	}
	s.failures[clientKey] = bucket
	if len(bucket) >= loginMaxFailures {
		// 兜底：若历史直接写入 failures 达阈值，按最近一次失败起补齐完整锁定窗口，防末秒 1 秒闪解。
		until := bucket[len(bucket)-1].Add(loginWindowDuration)
		if until.After(now) {
			s.lockedUntil[clientKey] = until
			return ceilSeconds(until.Sub(now))
		}
		delete(s.failures, clientKey)
	}
	return 0
}

func (s *Service) isKeyLockedLocked(k string, v []time.Time, now time.Time) bool {
	if until, ok := s.lockedUntil[k]; ok && until.After(now) {
		return true
	}
	return len(v) >= loginMaxFailures
}

// recordFailureLocked 需在持有 limitMu 时调用。返回（当前累计失败次数，若因全表已锁定无法入表时的保护退避秒数）。
func (s *Service) recordFailureLocked(clientKey string, now time.Time) (int, int) {
	if s.lockedUntil == nil {
		s.lockedUntil = make(map[string]time.Time)
	}
	if _, exists := s.failures[clientKey]; !exists && len(s.failures) >= loginMaxTrackedKeys {
		// 1. 优先清理所有已过期且不在锁定有效期内的条目。
		for k, v := range s.failures {
			if until, ok := s.lockedUntil[k]; ok {
				if until.After(now) {
					continue
				}
				delete(s.lockedUntil, k)
			}
			pruned := pruneFailureSlice(v, now)
			if len(pruned) == 0 {
				delete(s.failures, k)
			} else {
				s.failures[k] = pruned
			}
		}

		// 2. 若仍达上限，仅淘汰未锁定条目：按最低失败次数优先、同次数按最久未活跃优先，绝不淘汰活跃已锁定行。
		for len(s.failures) >= loginMaxTrackedKeys {
			evictKey := ""
			evictAttempts := 0
			var oldest time.Time
			for k, v := range s.failures {
				if s.isKeyLockedLocked(k, v, now) {
					continue
				}
				if len(v) == 0 {
					evictKey = k
					break
				}
				attempts := len(v)
				lastSeen := v[len(v)-1]
				if evictKey == "" ||
					attempts < evictAttempts ||
					(attempts == evictAttempts && lastSeen.Before(oldest)) ||
					(attempts == evictAttempts && lastSeen.Equal(oldest) && k < evictKey) {
					evictKey = k
					evictAttempts = attempts
					oldest = lastSeen
				}
			}
			if evictKey == "" {
				// 全表 2048 条均为仍在有效期内的已锁定攻击源：严格保护全部已锁定行，返回短时保护退避。
				return 0, s.earliestLockedBackoffLocked(now)
			}
			delete(s.failures, evictKey)
			delete(s.lockedUntil, evictKey)
		}
	}

	bucket := append(pruneFailureSlice(s.failures[clientKey], now), now)
	s.failures[clientKey] = bucket
	if len(bucket) >= loginMaxFailures {
		s.lockedUntil[clientKey] = now.Add(loginWindowDuration)
	}
	return len(bucket), 0
}

func (s *Service) earliestLockedBackoffLocked(now time.Time) int {
	var earliest time.Time
	for k, v := range s.failures {
		var until time.Time
		if u, ok := s.lockedUntil[k]; ok && u.After(now) {
			until = u
		} else if len(v) >= loginMaxFailures {
			until = v[len(v)-1].Add(loginWindowDuration)
		}
		if until.After(now) && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
	}
	if earliest.IsZero() {
		return 3
	}
	wait := ceilSeconds(earliest.Sub(now))
	if wait > sharedFullCapBackoffMax {
		wait = sharedFullCapBackoffMax
	}
	return wait
}

func ceilSeconds(d time.Duration) int {
	if d <= 0 {
		return 1
	}
	sec := int((d + time.Second - 1) / time.Second)
	if sec < 1 {
		return 1
	}
	return sec
}

// releaseLoginReservation 归还一次未进入口令校验的预占名额（如库未初始化或读库失败）；归零后立即删除占位行防垃圾行占满配额。
func (s *Service) releaseLoginReservation(clientKey string) {
	s.releaseLoginReservationCtx(context.Background(), clientKey)
}

func (s *Service) releaseLoginReservationCtx(ctx context.Context, clientKey string) {
	clientKey = normalizeLimitKey(clientKey)
	if isLoopbackLimitKey(clientKey) {
		s.releasePrivilegedReservation(loopbackPrivKey(clientKey))
	}
	if s.shared() {
		s.releaseSharedLimit(ctx, clientKey)
		return
	}
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	bucket := s.failures[clientKey]
	if len(bucket) <= 1 {
		delete(s.failures, clientKey)
		delete(s.lockedUntil, clientKey)
		return
	}
	bucket = bucket[:len(bucket)-1]
	s.failures[clientKey] = bucket
	if len(bucket) < loginMaxFailures {
		delete(s.lockedUntil, clientKey)
	}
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
	s.ClearLoginFailuresCtx(context.Background(), clientKey)
}

// ClearLoginFailuresCtx 在指定上下文中清空来源失败计数。
func (s *Service) ClearLoginFailuresCtx(ctx context.Context, clientKey string) {
	clientKey = normalizeLimitKey(clientKey)
	if isLoopbackLimitKey(clientKey) {
		s.clearPrivilegedFailures(loopbackPrivKey(clientKey))
	}
	if s.shared() {
		if err := s.clearSharedLoginFailures(ctx, clientKey); err != nil {
			log.Printf("[星穹二代] 清除共享防爆破失败计数出错（来源=%s）：%v", MaskClientSource(clientKey), err)
		}
		return
	}
	s.limitMu.Lock()
	delete(s.failures, clientKey)
	delete(s.lockedUntil, clientKey)
	s.limitMu.Unlock()
}

// recordLocalAdminRevision 在本进程完成管理员口令写入后同步记录修订标识，避免误判为外部恢复而清空他人锁定。
func (s *Service) recordLocalAdminRevision(passHash, updatedAt string) {
	if s.shared() {
		return
	}
	rev := updatedAt + "|" + passHash
	s.limitMu.Lock()
	s.lastAdminRev = rev
	s.limitMu.Unlock()
}

// syncLocalRecoveryState 在单机 SQLite 模式下检测管理员口令是否被外部 CLI 恢复工具修改，
// 一旦检测到修订变化即自动清空运行中进程的内存防爆破锁定与流票据。
func (s *Service) syncLocalRecoveryState(ctx context.Context) {
	if s.shared() || s.store == nil || s.store.SQL == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.revisionMu.Lock()
	defer s.revisionMu.Unlock()
	var passHash, updatedAt string
	err := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT password_hash, updated_at FROM admin_auth WHERE id = 1`,
	).Scan(&passHash, &updatedAt)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return
		}
		return
	}
	rev := updatedAt + "|" + passHash
	changed := false
	s.limitMu.Lock()
	if s.lastAdminRev == "" {
		s.lastAdminRev = rev
	} else if s.lastAdminRev != rev {
		s.lastAdminRev = rev
		clear(s.failures)
		clear(s.lockedUntil)
		clear(s.privFailures)
		clear(s.privLockedUntil)
		changed = true
	}
	s.limitMu.Unlock()
	if changed {
		s.clearMemoryStreamTickets()
	}
}

// LockoutEntry 描述单条脱敏的防爆破限流来源态势。
type LockoutEntry struct {
	MaskedSource      string `json:"masked_source" doc:"脱敏来源地址"`
	FailedAttempts    int    `json:"failed_attempts" doc:"窗口内失败次数"`
	IsLocked          bool   `json:"is_locked" doc:"是否已触发锁定"`
	RetryAfterSeconds int    `json:"retry_after_seconds" doc:"预计解锁剩余秒数"`
}

// LockoutsSnapshot 返回当前活跃防爆破限流快照（兼容旧签名；接口层应使用 LockoutsSnapshotContext 以区分存储故障）。
func (s *Service) LockoutsSnapshot() []LockoutEntry {
	items, err := s.LockoutsSnapshotContext(context.Background())
	if err != nil {
		log.Printf("[星穹二代] 读取防爆破限流快照失败：%v", err)
		return []LockoutEntry{}
	}
	return items
}

// LockoutsSnapshotContext 返回当前活跃防爆破限流快照，数据库异常时返回真实错误而不静默返回空列表。
func (s *Service) LockoutsSnapshotContext(ctx context.Context) ([]LockoutEntry, error) {
	if s.shared() {
		return s.sharedSnapshot(ctx)
	}
	s.syncLocalRecoveryState(ctx)
	now := time.Now()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()

	out := make([]LockoutEntry, 0)
	for k := range s.failures {
		retry := s.lockedRetrySecondsLocked(k, now)
		if retry > 0 {
			attempts := len(s.failures[k])
			if attempts < loginMaxFailures {
				attempts = loginMaxFailures
			}
			out = append(out, LockoutEntry{
				MaskedSource:      MaskClientSource(k),
				FailedAttempts:    attempts,
				IsLocked:          true,
				RetryAfterSeconds: retry,
			})
			continue
		}
		pruned := s.failures[k]
		if len(pruned) == 0 {
			continue
		}
		out = append(out, LockoutEntry{
			MaskedSource:      MaskClientSource(k),
			FailedAttempts:    len(pruned),
			IsLocked:          false,
			RetryAfterSeconds: 0,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsLocked != out[j].IsLocked {
			return out[i].IsLocked
		}
		return out[i].FailedAttempts > out[j].FailedAttempts
	})
	return out, nil
}

// ClearAllLockouts 清空全部活跃防爆破计数并返回清理条数（兼容旧签名；接口层应使用 ClearAllLockoutsContext）。
func (s *Service) ClearAllLockouts() int {
	cleared, err := s.ClearAllLockoutsContext(context.Background())
	if err != nil {
		log.Printf("[星穹二代] 清空防爆破锁定记录失败：%v", err)
		return 0
	}
	return cleared
}

// ClearAllLockoutsContext 清空全部活跃防爆破计数并返回清理条数，数据库故障时显式返回错误。
func (s *Service) ClearAllLockoutsContext(ctx context.Context) (int, error) {
	now := time.Now()
	clearPriv := func() int {
		s.limitMu.Lock()
		defer s.limitMu.Unlock()
		cnt := 0
		for k, v := range s.privFailures {
			activeLock := false
			if u, ok := s.privLockedUntil[k]; ok && u.After(now) {
				activeLock = true
			}
			if activeLock || len(pruneFailureSlice(v, now)) > 0 {
				cnt++
			}
			delete(s.privFailures, k)
			delete(s.privLockedUntil, k)
		}
		clear(s.privLockedUntil)
		return cnt
	}
	if s.shared() {
		n, err := s.sharedClearAllLockouts(ctx)
		if err != nil {
			return 0, err
		}
		return n + clearPriv(), nil
	}
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	count := 0
	for k, v := range s.failures {
		activeLock := false
		if u, ok := s.lockedUntil[k]; ok && u.After(now) {
			activeLock = true
		}
		if activeLock || len(pruneFailureSlice(v, now)) > 0 {
			count++
		}
		delete(s.failures, k)
		delete(s.lockedUntil, k)
	}
	clear(s.lockedUntil)
	for k, v := range s.privFailures {
		activeLock := false
		if u, ok := s.privLockedUntil[k]; ok && u.After(now) {
			activeLock = true
		}
		if activeLock || len(pruneFailureSlice(v, now)) > 0 {
			count++
		}
		delete(s.privFailures, k)
		delete(s.privLockedUntil, k)
	}
	clear(s.privLockedUntil)
	return count, nil
}

func pruneFailureSlice(ts []time.Time, now time.Time) []time.Time {
	cut := 0
	for cut < len(ts) && now.Sub(ts[cut]) >= loginWindowDuration {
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
