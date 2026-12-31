package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// VerifyGatewayKey 校验 sk-nexus-... 密钥哈希、启用态、作用域权限与每分钟滑动窗口限流。
func (s *Service) VerifyGatewayKey(ctx context.Context, rawKey, requiredScope string) (GatewayKey, error) {
	var allowed []string
	if strings.TrimSpace(requiredScope) != "" {
		allowed = []string{strings.TrimSpace(requiredScope)}
	}
	return s.VerifyGatewayKeyAnyScope(ctx, rawKey, allowed)
}

// VerifyGatewayKeyAnyScope 校验网关密钥是否启用、命中任一允许作用域并扣减每分钟推理滑动窗口配额。
func (s *Service) VerifyGatewayKeyAnyScope(ctx context.Context, rawKey string, allowedScopes []string) (GatewayKey, error) {
	return s.verifyGatewayKeyCore(ctx, rawKey, allowedScopes, true)
}

// VerifyGatewayKeyAnyScopeNoRPM 校验网关密钥是否启用且命中任一允许作用域，但不消耗每分钟推理 RPM 配额（供 /v1/models 只读发现使用）。
func (s *Service) VerifyGatewayKeyAnyScopeNoRPM(ctx context.Context, rawKey string, allowedScopes []string) (GatewayKey, error) {
	return s.verifyGatewayKeyCore(ctx, rawKey, allowedScopes, false)
}

func (s *Service) verifyGatewayKeyCore(ctx context.Context, rawKey string, allowedScopes []string, consumeRPM bool) (GatewayKey, error) {
	clean := strings.TrimSpace(rawKey)
	if !strings.HasPrefix(clean, "sk-nexus-") || len(clean) > 256 || strings.ContainsRune(clean, 0) {
		return GatewayKey{}, ErrKeyUnauthorized
	}
	for _, r := range clean {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return GatewayKey{}, ErrKeyUnauthorized
		}
	}
	return s.verifyGatewayKeyHash(ctx, core.HashToken(clean), allowedScopes, consumeRPM)
}

// verifyGatewayKeyHash is internal only. Queued work retains the accepted hash in memory,
// so rotation, revocation and scope updates can be checked without retaining plaintext.
func (s *Service) verifyGatewayKeyHash(ctx context.Context, keyHash string, allowedScopes []string, consumeRPM bool) (GatewayKey, error) {
	var item GatewayKey
	var scopesJSON, allowedJSON string
	var enabled int
	err := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT id, name, key_prefix, scopes_json,
		        COALESCE(allowed_models_json, '[]'), COALESCE(expires_at, ''),
		        rate_limit_rpm, enabled, COALESCE(last_used_at, ''), created_at, fixed_model, fixed_mode
		 FROM gateway_keys WHERE key_hash = ?`,
		keyHash,
	).Scan(&item.ID, &item.Name, &item.KeyPrefix, &scopesJSON, &allowedJSON, &item.ExpiresAt, &item.RateLimitRPM, &enabled, &item.LastUsedAt, &item.CreatedAt, &item.FixedModel, &item.FixedMode)
	if errors.Is(err, sql.ErrNoRows) {
		return GatewayKey{}, ErrKeyUnauthorized
	}
	if err != nil {
		slog.Warn("校验网关密钥查询数据库失败", "error", RedactSecretText(err.Error()))
		return GatewayKey{}, ErrKeyVerifyUnavailable
	}
	// ① 先验启用
	item.Enabled = enabled != 0
	if !item.Enabled {
		return GatewayKey{}, ErrKeyUnauthorized
	}
	scopesErr := json.Unmarshal([]byte(scopesJSON), &item.Scopes)
	if item.Scopes == nil {
		item.Scopes = []string{}
	}
	if item.FixedModel != "" || item.FixedMode != "" {
		// 绑定范围必须直接来自唯一的原始标识，不能先去空格、忽略大小写去重或采用部分解码的权限。
		if enabled != 1 || scopesErr != nil || len(item.Scopes) == 0 ||
			json.Unmarshal([]byte(allowedJSON), &item.AllowedModels) != nil || len(item.AllowedModels) != 1 {
			return GatewayKey{}, ErrKeyUnauthorized
		}
		model, _, invalid := validateRequestModelName(item.AllowedModels[0])
		if invalid != "" || len(model) > 200 || model != item.AllowedModels[0] || item.FixedModel != "" && model != item.FixedModel {
			return GatewayKey{}, ErrKeyUnauthorized
		}
		for _, scope := range item.Scopes {
			if !slices.Contains(allModelInferenceScopes, scope) {
				return GatewayKey{}, ErrKeyUnauthorized
			}
		}
		mode, modeErr := core.ReadRuntimeMode(ctx, s.store.Reader(), s.defaultMode)
		if modeErr != nil {
			return GatewayKey{}, ErrKeyVerifyUnavailable
		}
		if string(mode) != item.FixedMode {
			return GatewayKey{}, ErrKeyUnauthorized
		}
	} else {
		item.AllowedModels = parseAllowedModelsJSON(allowedJSON)
		if len(item.AllowedModels) == 1 && item.AllowedModels[0] == "" {
			return GatewayKey{}, ErrKeyUnauthorized
		}
	}
	now := time.Now()
	// ② 再验过期：已过期严格返回 ErrKeyExpired 且绝不消耗每分钟 RPM 配额
	item.IsExpired = isKeyExpiredAt(item.ExpiresAt, now.UTC())
	if item.IsExpired {
		return item, ErrKeyExpired
	}
	// ③ 验作用域
	if len(allowedScopes) > 0 {
		matched := false
		for _, sc := range allowedScopes {
			if slices.Contains(item.Scopes, sc) {
				matched = true
				break
			}
		}
		if !matched {
			return item, fmt.Errorf("%w（需要 %s 之一权限）", ErrKeyScopeDenied, strings.Join(allowedScopes, "/"))
		}
	}
	// ④ 验 RPM 滑动窗口限流
	if consumeRPM {
		if allowed, retryAfter := s.allowRPM(item.ID, item.RateLimitRPM); !allowed {
			// 限流时保留真实命中的密钥身份与精确等待秒数，供数据面回写 Retry-After 与审计归因
			return item, &RateLimitError{Key: item, RetryAfterSeconds: retryAfter}
		}
	}
	nowISO := core.UTCNowISO()
	s.recordKeyLastUsed(ctx, item.ID, now, nowISO)
	item.LastUsedAt = nowISO
	return item, nil
}

// recordKeyLastUsed 记录密钥最近活跃时间：
// 1）生产启用异步日志写入器（logWriter != nil）时仅写入内存脏映射，由后台协程定时短事务批量落盘，彻底脱离同步写锁热路径；
// 2）同步模式下仅在写库真正成功后才推进内存节流戳，避免锁冲突或取消失败后跳过整个 60 秒刷新窗口。
func (s *Service) recordKeyLastUsed(ctx context.Context, keyID string, now time.Time, nowISO string) {
	if keyID == "" {
		return
	}
	if s.logWriter != nil && !s.logWriter.stopped.Load() {
		interval := s.lastUsedInterval
		s.lastUsedMu.Lock()
		if interval > 0 {
			if prev, ok := s.lastUsedAt[keyID]; ok && now.Sub(prev) < interval {
				s.lastUsedMu.Unlock()
				return
			}
		}
		if s.lastUsedDirty == nil {
			s.lastUsedDirty = make(map[string]string)
		}
		s.lastUsedDirty[keyID] = nowISO
		s.lastUsedMu.Unlock()
		return
	}

	if !s.isLastUsedDue(keyID, now) {
		return
	}
	writeErr := db.RunWithRetry(ctx, 3, func() error {
		_, uErr := s.store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET last_used_at = ? WHERE id = ?`, nowISO, keyID)
		return uErr
	})
	if writeErr == nil {
		s.markLastUsedFlushed(keyID, now)
	}
}

func (s *Service) isLastUsedDue(keyID string, now time.Time) bool {
	interval := s.lastUsedInterval
	if interval <= 0 {
		return true
	}
	s.lastUsedMu.Lock()
	defer s.lastUsedMu.Unlock()
	if prev, ok := s.lastUsedAt[keyID]; ok && now.Sub(prev) < interval {
		return false
	}
	return true
}

func (s *Service) markLastUsedFlushed(keyID string, now time.Time) {
	interval := s.lastUsedInterval
	s.lastUsedMu.Lock()
	s.lastUsedAt[keyID] = now
	if len(s.lastUsedAt) > 512 && interval > 0 {
		cutoff := now.Add(-interval * 2)
		for k, ts := range s.lastUsedAt {
			if ts.Before(cutoff) {
				delete(s.lastUsedAt, k)
			}
		}
	}
	s.lastUsedMu.Unlock()
}

// flushDirtyLastUsed 将内存累积的密钥 last_used_at 脏记录打包为单个短事务批量落盘，成功后才推进节流戳；
// 若写库失败则保留脏项待下轮重试，绝不丢更新也不阻塞推理热路径。
func (s *Service) flushDirtyLastUsed(ctx context.Context) {
	if s.store == nil || s.store.SQL == nil {
		return
	}
	s.lastUsedMu.Lock()
	if len(s.lastUsedDirty) == 0 {
		s.lastUsedMu.Unlock()
		return
	}
	snapshot := s.lastUsedDirty
	s.lastUsedDirty = make(map[string]string)
	s.lastUsedMu.Unlock()

	err := db.RunWithRetry(ctx, 2, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()
		for kid, tsISO := range snapshot {
			if _, execErr := tx.ExecContext(ctx, `UPDATE gateway_keys SET last_used_at = ? WHERE id = ?`, tsISO, kid); execErr != nil {
				return execErr
			}
		}
		return tx.Commit()
	})
	now := time.Now()
	if err != nil {
		// 写库失败时将未被新请求覆盖的脏项回填，留待下次周期重试。
		s.lastUsedMu.Lock()
		for kid, tsISO := range snapshot {
			if _, newer := s.lastUsedDirty[kid]; !newer {
				s.lastUsedDirty[kid] = tsISO
			}
		}
		s.lastUsedMu.Unlock()
		return
	}
	interval := s.lastUsedInterval
	s.lastUsedMu.Lock()
	for kid := range snapshot {
		s.lastUsedAt[kid] = now
	}
	if len(s.lastUsedAt) > 512 && interval > 0 {
		cutoff := now.Add(-interval * 2)
		for k, ts := range s.lastUsedAt {
			if ts.Before(cutoff) {
				delete(s.lastUsedAt, k)
			}
		}
	}
	s.lastUsedMu.Unlock()
}

// shouldFlushLastUsed 保留包内兼容辅助（供需要直接查询节流状态的调用方）。
func (s *Service) shouldFlushLastUsed(keyID string, now time.Time) bool {
	if !s.isLastUsedDue(keyID, now) {
		return false
	}
	s.markLastUsedFlushed(keyID, now)
	return true
}

func rpmShardIndex(keyID string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(keyID); i++ {
		h ^= uint32(keyID[i])
		h *= 16777619
	}
	return h % rpmShardCount
}

func (r *rpmRingBuffer) evictBefore(cutoffNano int64) {
	n := len(r.buf)
	if n == 0 || r.count == 0 {
		return
	}
	for r.count > 0 && r.buf[r.head] < cutoffNano {
		r.head++
		if r.head == n {
			r.head = 0
		}
		r.count--
	}
	if r.count == 0 {
		r.head = 0
	}
}

func (r *rpmRingBuffer) last() int64 {
	if r.count == 0 || len(r.buf) == 0 {
		return 0
	}
	idx := r.head + r.count - 1
	if idx >= len(r.buf) {
		idx -= len(r.buf)
	}
	return r.buf[idx]
}

func (r *rpmRingBuffer) at(offset int) int64 {
	idx := r.head + offset
	if idx >= len(r.buf) {
		idx -= len(r.buf)
	}
	return r.buf[idx]
}

func (r *rpmRingBuffer) push(tsNano int64, limit int) {
	if r.count == len(r.buf) {
		newCap := len(r.buf) * 2
		if newCap < 16 {
			newCap = 16
		}
		if limit > 0 && newCap > limit {
			newCap = limit
		}
		if newCap <= r.count {
			newCap = r.count + 1
		}
		next := make([]int64, newCap)
		if r.count > 0 {
			firstPart := min(r.count, len(r.buf)-r.head)
			copy(next, r.buf[r.head:r.head+firstPart])
			if rem := r.count - firstPart; rem > 0 {
				copy(next[firstPart:], r.buf[:rem])
			}
		}
		r.buf = next
		r.head = 0
	}
	tail := r.head + r.count
	if tail >= len(r.buf) {
		tail -= len(r.buf)
	}
	r.buf[tail] = tsNano
	r.count++
}

func (s *Service) deleteRPMKey(keyID string) {
	shard := &s.rpmShards[rpmShardIndex(keyID)]
	shard.mu.Lock()
	delete(shard.windows, keyID)
	shard.mu.Unlock()
	s.rpmMu.Lock()
	delete(s.rpmWindows, keyID)
	s.rpmMu.Unlock()
}

// SweepExpiredRPMWindows 清理超过 1 分钟滑动窗口的闲置密钥限流桶，防止长期运行内存慢漏。
func (s *Service) SweepExpiredRPMWindows(now time.Time) int {
	cutoffNano := now.Add(-time.Minute).UnixNano()
	evicted := 0
	var evictedKeys []string
	for i := range s.rpmShards {
		shard := &s.rpmShards[i]
		shard.mu.Lock()
		for kid, ring := range shard.windows {
			if ring == nil || ring.count == 0 || ring.last() < cutoffNano {
				delete(shard.windows, kid)
				evicted++
				evictedKeys = append(evictedKeys, kid)
			}
		}
		shard.lastSweep = now
		shard.mu.Unlock()
	}
	s.rpmMu.Lock()
	for _, kid := range evictedKeys {
		delete(s.rpmWindows, kid)
	}
	// 同时清理仅在兼容旧表 s.rpmWindows 中直接注入的过期桶。
	cutoff := now.Add(-time.Minute)
	for kid, ts := range s.rpmWindows {
		if len(ts) > 0 && ts[len(ts)-1].Before(cutoff) {
			delete(s.rpmWindows, kid)
		}
	}
	s.rpmLastSweep = now
	s.rpmMu.Unlock()
	return evicted
}

// RPMWindowCountForTest 返回当前驻留内存中的限流窗口桶数（供内存止漏单测校验）。
func (s *Service) RPMWindowCountForTest() int {
	total := 0
	for i := range s.rpmShards {
		shard := &s.rpmShards[i]
		shard.mu.Lock()
		total += len(shard.windows)
		shard.mu.Unlock()
	}
	return total
}

func (s *Service) warnSharedRateDegraded(err error) {
	nowUnix := time.Now().Unix()
	last := s.sharedRateLastWarn.Load()
	if nowUnix-last >= 30 && s.sharedRateLastWarn.CompareAndSwap(last, nowUnix) {
		slog.Warn("跨副本共享限流不可用，已降级为进程内滑动窗口限流", "cooldown_seconds", 20, "error", RedactSecretText(err.Error()))
	}
}

func (s *Service) rpmNow() time.Time {
	if s != nil && s.rpmNowFn != nil {
		return s.rpmNowFn()
	}
	return time.Now()
}

func clampRetryAfterSeconds(wait time.Duration) int {
	retrySec := int(math.Ceil(wait.Seconds()))
	if retrySec < 1 {
		return 1
	}
	if retrySec > 60 {
		return 60
	}
	return retrySec
}

func (s *Service) allowRPM(keyID string, limit int) (bool, int) {
	if limit <= 0 {
		return true, 0
	}
	now := s.rpmNow()
	if s.sharedRate != nil {
		nowNano := now.UnixNano()
		downUntil := s.sharedRateDownUntil.Load()
		shouldCall := false
		isProbe := false
		if downUntil == 0 {
			shouldCall = true
		} else if nowNano >= downUntil {
			// 冷却到期瞬间仅放行 1 个单飞探活请求，其余并发零等待走进程内回退，消除每 20 秒尾延迟尖峰。
			if s.sharedRateProbing.CompareAndSwap(false, true) {
				shouldCall = true
				isProbe = true
			}
		}
		if shouldCall {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			var allowed bool
			var remaining time.Duration
			var err error
			if sliding, ok := s.sharedRate.(bus.SharedSlidingRateLimiter); ok {
				// 优先走跨实例原子精确滑动窗口，与进程内环形滑动窗口保持完全一致的准入与 Retry-After 语义。
				allowed, remaining, err = sliding.AllowSlidingWindow(ctx, "gwkey:"+keyID, limit, time.Minute)
			} else {
				var n int64
				n, remaining, err = s.sharedRate.IncrWindow(ctx, "gwkey:"+keyID, time.Minute)
				allowed = n <= int64(limit)
			}
			cancel()
			if err != nil {
				s.sharedRateDownUntil.Store(s.rpmNow().Add(20 * time.Second).UnixNano())
				s.warnSharedRateDegraded(err)
			} else if isProbe {
				s.sharedRateDownUntil.Store(0)
			}
			if isProbe {
				s.sharedRateProbing.Store(false)
			}
			if err == nil {
				if !allowed {
					return false, clampRetryAfterSeconds(remaining)
				}
				return true, 0
			}
			// 共享计数暂不可用（如 Redis 抖动）时回退进程内滑动窗口，不阻断推理请求。
		}
	}

	nowNano := now.UnixNano()
	cutoffNano := now.Add(-time.Minute).UnixNano()

	shard := &s.rpmShards[rpmShardIndex(keyID)]
	shard.mu.Lock()
	sweepInterval := rpmWindowSweepInterval
	if len(shard.windows) > rpmWindowHighWatermark/rpmShardCount+4 {
		sweepInterval = rpmWindowHighWatermarkSweepInterval
	}
	var expiredKeys []string
	if !shard.lastSweep.IsZero() && now.Sub(shard.lastSweep) >= sweepInterval {
		for kid, ring := range shard.windows {
			if ring == nil || ring.count == 0 || ring.last() < cutoffNano {
				delete(shard.windows, kid)
				expiredKeys = append(expiredKeys, kid)
			}
		}
		shard.lastSweep = now
	} else if shard.lastSweep.IsZero() {
		shard.lastSweep = now
	}

	ring, exists := shard.windows[keyID]
	createdBucket := false
	if !exists || ring == nil {
		// 冷路径建桶：兼容白盒单测往 s.rpmWindows 直接注入的历史样本，同时避免热路径触碰全局 rpmMu。
		var legacy []time.Time
		s.rpmMu.Lock()
		if old, ok := s.rpmWindows[keyID]; ok && len(old) > 0 {
			legacy = old
		}
		s.rpmWindows[keyID] = nil
		s.rpmMu.Unlock()

		initCap := min(limit, 16)
		if len(legacy) > initCap {
			initCap = min(max(limit, len(legacy)), len(legacy))
		}
		ring = &rpmRingBuffer{buf: make([]int64, initCap)}
		for _, ts := range legacy {
			if tsNano := ts.UnixNano(); tsNano >= cutoffNano {
				ring.push(tsNano, max(limit, len(legacy)))
			}
		}
		shard.windows[keyID] = ring
		createdBucket = true
	}
	_ = createdBucket

	ring.evictBefore(cutoffNano)
	// 高 RPM 密钥配额下调且窗口冷却后主动缩容底层环形切片，避免历史峰值大数组长期占住内存。
	shrinkThreshold := max(limit*2, 1024)
	if len(ring.buf) > shrinkThreshold && ring.count <= limit {
		newCap := max(limit, 16)
		nextBuf := make([]int64, newCap)
		for i := 0; i < ring.count; i++ {
			nextBuf[i] = ring.at(i)
		}
		ring.buf = nextBuf
		ring.head = 0
	}
	if ring.count >= limit {
		oldestNano := ring.at(ring.count - limit)
		shard.mu.Unlock()
		if len(expiredKeys) > 0 {
			s.rpmMu.Lock()
			for _, kid := range expiredKeys {
				delete(s.rpmWindows, kid)
			}
			s.rpmMu.Unlock()
		}
		wait := time.Unix(0, oldestNano).Add(time.Minute).Sub(now)
		return false, clampRetryAfterSeconds(wait)
	}

	ring.push(nowNano, limit)
	shard.mu.Unlock()

	if len(expiredKeys) > 0 {
		s.rpmMu.Lock()
		for _, kid := range expiredKeys {
			delete(s.rpmWindows, kid)
		}
		s.rpmMu.Unlock()
	}
	return true, 0
}
