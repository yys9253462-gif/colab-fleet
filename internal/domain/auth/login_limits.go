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

const (
	// loginMaxLockedIPv6SubnetsPer48 限制同一公网 IPv6 /48 前缀下同时允许的活跃锁定 /64 子网数，
	// 防止攻击者用单个低成本 IPv6 /48 段以 2016 个 /64 瞬间占满防爆破主表。
	loginMaxLockedIPv6SubnetsPer48 = 8
	mainTableLockedCountCacheTTL   = time.Second
)

func ipv6Prefix48(raw string) (string, bool) {
	clean := strings.TrimSpace(raw)
	addr, err := netip.ParseAddr(clean)
	if err != nil {
		return "", false
	}
	addr = addr.Unmap()
	if addr.Is4() || addr.IsLoopback() {
		return "", false
	}
	pfx, err := addr.WithZone("").Prefix(48)
	if err != nil {
		return "", false
	}
	return pfx.String(), true
}

func (s *Service) invalidateLockedCountCache() {
	if s == nil {
		return
	}
	s.lockedCountCacheMu.Lock()
	s.lockedCountCachedAt = time.Time{}
	s.lockedCountCacheMu.Unlock()
}

func (s *Service) checkRateLimitCtx(ctx context.Context, clientKey string) (int, error) {
	clientKey = normalizeLimitKey(clientKey)
	if s.shared() {
		retry, err := s.sharedCheckRateLimit(ctx, clientKey)
		if err != nil {
			return 0, err
		}
		if isLoopbackLimitKey(clientKey) {
			privRetry, privErr := s.sharedCheckPrivilegedRateLimit(ctx, loopbackPrivKey(clientKey))
			if privErr != nil {
				return 0, privErr
			}
			if privRetry > retry {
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

func (s *Service) checkRateLimitNoSyncCtx(ctx context.Context, clientKey string) (int, error) {
	clientKey = normalizeLimitKey(clientKey)
	if s.shared() {
		retry, err := s.sharedCheckRateLimit(ctx, clientKey)
		if err != nil {
			return 0, err
		}
		if isLoopbackLimitKey(clientKey) {
			privRetry, privErr := s.sharedCheckPrivilegedRateLimit(ctx, loopbackPrivKey(clientKey))
			if privErr != nil {
				return 0, privErr
			}
			if privRetry > retry {
				retry = privRetry
			}
		}
		return retry, nil
	}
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

// reserveLoginAttemptCtx 兼容旧签名，内部委派至带桶归属追踪的 reserveLoginAttemptTracked。
func (s *Service) reserveLoginAttemptCtx(ctx context.Context, clientKey string) (int, error) {
	retry, _, err := s.reserveLoginAttemptTracked(ctx, clientKey)
	return retry, err
}

// reserveLoginAttemptTracked 在同一把锁或原子事务内完成“检查锁定 + 预占一次失败名额”，并返回本次预占是否落入独立预留桶。
// 返回 (0, usedPriv, nil) 表示已可靠记账；返回 (>0, false, nil) 表示处于防爆破锁定或全表保护退避；返回 (0, false, err) 表示存储故障。
func (s *Service) reserveLoginAttemptTracked(ctx context.Context, clientKey string) (int, bool, error) {
	clientKey = normalizeLimitKey(clientKey)
	isLoopback := isLoopbackLimitKey(clientKey)
	privKey := ""
	if isLoopback {
		privKey = loopbackPrivKey(clientKey)
	}
	if s.shared() {
		if isLoopback {
			privRetry, privErr := s.sharedCheckPrivilegedRateLimit(ctx, privKey)
			if privErr != nil {
				return 0, false, privErr
			}
			if privRetry > 0 {
				return privRetry, false, nil
			}
		}
		retry, err := s.sharedReserveAttempt(ctx, clientKey)
		if err != nil {
			return 0, false, err
		}
		if retry == 0 && isLoopback {
			// 若回环源先前在共享预留桶已积攒窗口内失败，现在切回共享主表后将其与主表合并判定，严防切换突破 10 次上限。
			privCnt, pCntErr := s.sharedFailureCountByHash(ctx, sharedPrivSourceHash(privKey))
			if pCntErr == nil && privCnt > 0 {
				sharedCnt, cntErr := s.sharedFailureCount(ctx, clientKey)
				if cntErr == nil && sharedCnt+privCnt >= loginMaxFailures {
					s.sharedLockPrivilegedBucket(ctx, privKey, time.Now().Add(loginWindowDuration).UnixMilli())
				}
			}
			return 0, false, nil
		}
		if retry > 0 && isLoopback {
			// 本机回环源自身若未在共享主表被锁（仅受 2048 公网全锁保护退避影响），切换至跨副本共享预留桶记账。
			selfRetry, selfErr := s.sharedCheckRateLimit(ctx, clientKey)
			if selfErr != nil {
				return 0, false, selfErr
			}
			if selfRetry == 0 {
				sharedCnt, _ := s.sharedFailureCount(ctx, clientKey)
				privRetry, privErr := s.sharedReservePrivilegedAttempt(ctx, privKey, sharedCnt)
				if privErr != nil {
					return 0, false, privErr
				}
				if privRetry > 0 {
					return privRetry, false, nil
				}
				return 0, true, nil
			}
		}
		return retry, false, nil
	}

	s.syncLocalRecoveryStateThrottled(ctx, localRecoverySyncInterval)
	tryLocal := func() (int, bool, bool) {
		now := time.Now()
		s.limitMu.Lock()
		defer s.limitMu.Unlock()
		if retry := s.lockedRetrySecondsLocked(clientKey, now); retry > 0 {
			return retry, false, true
		}
		if isLoopback {
			if privRetry := s.privilegedLockedRetrySecondsLocked(privKey, now); privRetry > 0 {
				return privRetry, false, true
			}
		}
		// 若回环源先前在独立预留桶已有窗口内失败记录，先尝试把预留桶记录与本次失败合并写入主表，
		// 杜绝主表腾出空槽后计数归零而突破 10 次/5 分钟上限。
		var carriedPriv []time.Time
		if isLoopback {
			carriedPriv = pruneFailureSlice(s.privFailures[privKey], now)
			if len(carriedPriv) == 0 {
				delete(s.privFailures, privKey)
				delete(s.privLockedUntil, privKey)
			}
		}
		_, backoff := s.recordFailureLocked(clientKey, now)
		if backoff == 0 {
			if len(carriedPriv) > 0 {
				merged := mergeFailureSlices(s.failures[clientKey], carriedPriv, now)
				s.failures[clientKey] = merged
				delete(s.privFailures, privKey)
				delete(s.privLockedUntil, privKey)
				if len(merged) >= loginMaxFailures {
					s.lockedUntil[clientKey] = now.Add(loginWindowDuration)
				}
			}
			return 0, false, false
		}
		if isLoopback {
			// 主表 2048 槽均被公网已锁定来源占满时，切入独立预留桶并吸收主表可能残留的窗口内记录。
			if existingMain := pruneFailureSlice(s.failures[clientKey], now); len(existingMain) > 0 {
				s.privFailures[privKey] = mergeFailureSlices(s.privFailures[privKey], existingMain, now)
				delete(s.failures, clientKey)
				delete(s.lockedUntil, clientKey)
			}
			_, privBackoff := s.recordPrivilegedFailureLocked(privKey, now)
			if privBackoff > 0 {
				return privBackoff, false, false
			}
			return 0, true, false
		}
		return backoff, false, false
	}

	retry, usedPriv, selfLocked := tryLocal()
	if selfLocked {
		// 对已锁定来源立即强制核验一次外部 CLI 恢复修订，保证紧急恢复口令 0 延迟生效。
		s.syncLocalRecoveryState(ctx)
		retry, usedPriv, _ = tryLocal()
	}
	return retry, usedPriv, nil
}

func mergeFailureSlices(a, b []time.Time, now time.Time) []time.Time {
	pa := pruneFailureSlice(a, now)
	pb := pruneFailureSlice(b, now)
	out := make([]time.Time, 0, len(pa)+len(pb))
	out = append(out, pa...)
	out = append(out, pb...)
	sort.Slice(out, func(i, j int) bool { return out[i].Before(out[j]) })
	return out
}

func (s *Service) reservePrivilegedAttemptCtx(ctx context.Context, key string, extraBase int) (int, error) {
	if s.shared() {
		return s.sharedReservePrivilegedAttempt(ctx, key, extraBase)
	}
	return s.reservePrivilegedAttemptWithBase(key, extraBase), nil
}

func (s *Service) checkPrivilegedRateLimitCtx(ctx context.Context, key string) (int, error) {
	if s.shared() {
		return s.sharedCheckPrivilegedRateLimit(ctx, key)
	}
	return s.checkPrivilegedRateLimit(key), nil
}

func (s *Service) releasePrivilegedReservationCtx(ctx context.Context, key string) {
	if s.shared() {
		s.sharedReleasePrivilegedReservation(ctx, key)
		return
	}
	s.releasePrivilegedReservation(key)
}

func (s *Service) clearPrivilegedFailuresCtx(ctx context.Context, key string) {
	if s.shared() {
		if err := s.sharedClearPrivilegedFailures(ctx, key); err != nil {
			log.Printf("[星穹二代] 清除共享预留防爆破桶失败计数出错（键=%s）：%v", maskPrivBucketKey(key), err)
		}
		return
	}
	s.clearPrivilegedFailures(key)
}

func (s *Service) reservePrivilegedAttemptWithBase(key string, extraBase int) int {
	now := time.Now()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	if retry := s.privilegedLockedRetrySecondsLocked(key, now); retry > 0 {
		return retry
	}
	cnt, backoff := s.recordPrivilegedFailureLocked(key, now)
	if backoff > 0 {
		return backoff
	}
	if extraBase > 0 && cnt+extraBase >= loginMaxFailures {
		s.privLockedUntil[key] = now.Add(loginWindowDuration)
	}
	return 0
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

func (s *Service) checkIPv6Slash48LockedLocked(clientKey string, now time.Time) int {
	pfx48, isV6 := ipv6Prefix48(clientKey)
	if !isV6 {
		return 0
	}
	if _, exists := s.failures[clientKey]; exists {
		return 0
	}
	lockedSubnets := 0
	var earliest time.Time
	for k, v := range s.failures {
		kPfx, ok := ipv6Prefix48(k)
		if !ok || kPfx != pfx48 {
			continue
		}
		var until time.Time
		if u, ok := s.lockedUntil[k]; ok && u.After(now) {
			until = u
		} else {
			pruned := pruneFailureSlice(v, now)
			if len(pruned) >= loginMaxFailures {
				until = pruned[len(pruned)-1].Add(loginWindowDuration)
			}
		}
		if until.After(now) {
			lockedSubnets++
			if earliest.IsZero() || until.Before(earliest) {
				earliest = until
			}
		}
	}
	if lockedSubnets < loginMaxLockedIPv6SubnetsPer48 {
		return 0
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

// recordFailureLocked 需在持有 limitMu 时调用。返回（当前累计失败次数，若因同 IPv6 /48 聚合护栏或全表已锁定无法入表时的保护退避秒数）。
func (s *Service) recordFailureLocked(clientKey string, now time.Time) (int, int) {
	if s.lockedUntil == nil {
		s.lockedUntil = make(map[string]time.Time)
	}
	if v6Backoff := s.checkIPv6Slash48LockedLocked(clientKey, now); v6Backoff > 0 {
		return 0, v6Backoff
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

func (s *Service) releaseLoginReservationTracked(ctx context.Context, clientKey string, usedPriv bool) {
	clientKey = normalizeLimitKey(clientKey)
	if usedPriv && isLoopbackLimitKey(clientKey) {
		s.releasePrivilegedReservationCtx(ctx, loopbackPrivKey(clientKey))
		return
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

func (s *Service) releaseLoginReservationCtx(ctx context.Context, clientKey string) {
	clientKey = normalizeLimitKey(clientKey)
	if s.shared() {
		if isLoopbackLimitKey(clientKey) {
			if cnt, err := s.sharedFailureCountByHash(ctx, sharedPrivSourceHash(loopbackPrivKey(clientKey))); err == nil && cnt > 0 {
				s.sharedReleasePrivilegedReservation(ctx, loopbackPrivKey(clientKey))
				return
			}
		}
		s.releaseSharedLimit(ctx, clientKey)
		return
	}
	s.limitMu.Lock()
	if bucket, ok := s.failures[clientKey]; ok && len(bucket) > 0 {
		if len(bucket) <= 1 {
			delete(s.failures, clientKey)
			delete(s.lockedUntil, clientKey)
		} else {
			bucket = bucket[:len(bucket)-1]
			s.failures[clientKey] = bucket
			if len(bucket) < loginMaxFailures {
				delete(s.lockedUntil, clientKey)
			}
		}
		s.limitMu.Unlock()
		return
	}
	s.limitMu.Unlock()
	if isLoopbackLimitKey(clientKey) {
		s.releasePrivilegedReservation(loopbackPrivKey(clientKey))
	}
}

// NormalizeLimitKey 对外导出与管理员防爆破同源的来源地址归并（IPv6 统一归并至 /64 网段，IPv4 与回环保持原样）。
func NormalizeLimitKey(raw string) string {
	return normalizeLimitKey(raw)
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
		s.clearPrivilegedFailuresCtx(ctx, loopbackPrivKey(clientKey))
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

const localRecoverySyncInterval = 500 * time.Millisecond

// recordLocalAdminRevision 在本进程完成管理员口令写入后同步记录修订标识，避免误判为外部恢复而清空他人锁定。
func (s *Service) recordLocalAdminRevision(passHash, updatedAt string) {
	if s.shared() {
		return
	}
	rev := updatedAt + "|" + passHash
	s.limitMu.Lock()
	s.lastAdminRev = rev
	s.limitMu.Unlock()
	s.lastRevCheckNano.Store(time.Now().UnixNano())
}

// observeLocalAdminRevision 利用登录/改密已读到的 admin_auth 记录原地核对修订变化，避免额外查库竞争。
func (s *Service) observeLocalAdminRevision(passHash, updatedAt string) {
	if s.shared() || passHash == "" {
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
	s.lastRevCheckNano.Store(time.Now().UnixNano())
	if changed {
		s.clearMemoryStreamTickets()
	}
}

func (s *Service) syncLocalRecoveryStateThrottled(ctx context.Context, minInterval time.Duration) {
	if s.shared() || s.store == nil || s.store.SQL == nil {
		return
	}
	if minInterval > 0 {
		last := s.lastRevCheckNano.Load()
		if last > 0 && time.Since(time.Unix(0, last)) < minInterval {
			return
		}
	}
	s.syncLocalRecoveryState(ctx)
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
	s.observeLocalAdminRevision(passHash, updatedAt)
}

func maskPrivBucketKey(k string) string {
	if strings.HasPrefix(k, "loopback:") {
		return MaskClientSource(strings.TrimPrefix(k, "loopback:"))
	}
	if strings.HasPrefix(k, "chgpwd:") {
		return "已认证会话改密"
	}
	return MaskClientSource(k)
}

// MainTableLockedCountContext 返回主防爆破表（2048 槽，不含 priv: 预留桶）当前处于活跃锁定态的来源数量，
// 共享模式下带 1 秒短缓存（写入时即时失效）并在查库故障时显式返回错误（严禁静默返回 0 触发失效开放）。
func (s *Service) MainTableLockedCountContext(ctx context.Context) (int, error) {
	if s == nil {
		return 0, nil
	}
	if s.shared() {
		now := time.Now()
		s.lockedCountCacheMu.Lock()
		if !s.lockedCountCachedAt.IsZero() && now.Sub(s.lockedCountCachedAt) < mainTableLockedCountCacheTTL {
			val := s.lockedCountCachedVal
			s.lockedCountCacheMu.Unlock()
			return val, nil
		}
		s.lockedCountCacheMu.Unlock()

		cnt, err := s.sharedActiveLockedCount(ctx)
		if err != nil {
			return 0, err
		}
		s.lockedCountCacheMu.Lock()
		s.lockedCountCachedVal = cnt
		s.lockedCountCachedAt = time.Now()
		s.lockedCountCacheMu.Unlock()
		return cnt, nil
	}
	s.syncLocalRecoveryStateThrottled(ctx, localRecoverySyncInterval)
	now := time.Now()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	locked := 0
	for k := range s.failures {
		if s.lockedRetrySecondsLocked(k, now) > 0 {
			locked++
		}
	}
	return locked, nil
}

// MainTableLockedCount 返回主防爆破表（2048 槽）当前处于活跃锁定态的来源数量。
// 共享查库故障时严格失效关闭返回满槽水位（loginMaxTrackedKeys），绝不静默返回 0 放行公网流量。
func (s *Service) MainTableLockedCount(ctx context.Context) int {
	cnt, err := s.MainTableLockedCountContext(ctx)
	if err != nil {
		log.Printf("[星穹二代] 统计共享防爆破主表锁定数失败（按失效关闭处理）：%v", err)
		return loginMaxTrackedKeys
	}
	return cnt
}

// ActiveLockedCount 返回当前全部活跃锁定来源总数（含主表与独立预留桶），零脱敏零排序，供系统体检使用。
func (s *Service) ActiveLockedCount(ctx context.Context) int {
	if s == nil {
		return 0
	}
	if s.shared() {
		cnt, err := s.sharedTotalActiveLockedCount(ctx)
		if err != nil {
			log.Printf("[星穹二代] 统计共享防爆破全表锁定数失败（按失效关闭处理）：%v", err)
			return loginMaxTrackedKeys
		}
		return cnt
	}
	base := s.MainTableLockedCount(ctx)
	now := time.Now()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	for k := range s.privFailures {
		if s.privilegedLockedRetrySecondsLocked(k, now) > 0 {
			base++
		}
	}
	return base
}

func (s *Service) appendPrivilegedSnapshotLocked(out []LockoutEntry, now time.Time) []LockoutEntry {
	for k := range s.privFailures {
		retry := s.privilegedLockedRetrySecondsLocked(k, now)
		if retry > 0 {
			attempts := len(s.privFailures[k])
			if attempts < loginMaxFailures {
				attempts = loginMaxFailures
			}
			out = append(out, LockoutEntry{
				MaskedSource:      maskPrivBucketKey(k),
				FailedAttempts:    attempts,
				IsLocked:          true,
				RetryAfterSeconds: retry,
			})
			continue
		}
		pruned := s.privFailures[k]
		if len(pruned) == 0 {
			continue
		}
		out = append(out, LockoutEntry{
			MaskedSource:      maskPrivBucketKey(k),
			FailedAttempts:    len(pruned),
			IsLocked:          false,
			RetryAfterSeconds: 0,
		})
	}
	return out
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
		out, err := s.sharedSnapshot(ctx)
		if err != nil {
			return nil, err
		}
		now := time.Now()
		s.limitMu.Lock()
		out = s.appendPrivilegedSnapshotLocked(out, now)
		s.limitMu.Unlock()
		sort.Slice(out, func(i, j int) bool {
			if out[i].IsLocked != out[j].IsLocked {
				return out[i].IsLocked
			}
			return out[i].FailedAttempts > out[j].FailedAttempts
		})
		return out, nil
	}
	s.syncLocalRecoveryState(ctx)
	now := time.Now()
	s.limitMu.Lock()
	defer s.limitMu.Unlock()

	out := make([]LockoutEntry, 0, len(s.failures)+len(s.privFailures))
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
	out = s.appendPrivilegedSnapshotLocked(out, now)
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
