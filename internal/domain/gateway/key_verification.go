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
	keyHash := core.HashToken(clean)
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
	if s.shouldFlushLastUsed(item.ID, now) {
		_ = db.RunWithRetry(ctx, 3, func() error {
			_, uErr := s.store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET last_used_at = ? WHERE id = ?`, nowISO, item.ID)
			return uErr
		})
	}
	item.LastUsedAt = nowISO
	return item, nil
}

// shouldFlushLastUsed 对高频推理热路径的 last_used_at 写库执行 60 秒节流，大幅缓解 SQLite 单连接写锁争用。
func (s *Service) shouldFlushLastUsed(keyID string, now time.Time) bool {
	interval := s.lastUsedInterval
	if interval <= 0 {
		return true
	}
	s.lastUsedMu.Lock()
	defer s.lastUsedMu.Unlock()
	if prev, ok := s.lastUsedAt[keyID]; ok && now.Sub(prev) < interval {
		return false
	}
	s.lastUsedAt[keyID] = now
	if len(s.lastUsedAt) > 512 {
		cutoff := now.Add(-interval * 2)
		for k, ts := range s.lastUsedAt {
			if ts.Before(cutoff) {
				delete(s.lastUsedAt, k)
			}
		}
	}
	return true
}

// SweepExpiredRPMWindows 清理超过 1 分钟滑动窗口的闲置密钥限流桶，防止长期运行内存慢漏。
func (s *Service) SweepExpiredRPMWindows(now time.Time) int {
	cutoff := now.Add(-time.Minute)
	s.rpmMu.Lock()
	defer s.rpmMu.Unlock()
	return s.sweepExpiredRPMWindowsLocked(now, cutoff)
}

func (s *Service) sweepExpiredRPMWindowsLocked(now, cutoff time.Time) int {
	evicted := 0
	for kid, ts := range s.rpmWindows {
		if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
			delete(s.rpmWindows, kid)
			evicted++
		}
	}
	s.rpmLastSweep = now
	return evicted
}

// RPMWindowCountForTest 返回当前驻留内存中的限流窗口桶数（供内存止漏单测校验）。
func (s *Service) RPMWindowCountForTest() int {
	s.rpmMu.Lock()
	defer s.rpmMu.Unlock()
	return len(s.rpmWindows)
}

func (s *Service) allowRPM(keyID string, limit int) (bool, int) {
	if limit <= 0 {
		return true, 0
	}
	if s.sharedRate != nil && time.Now().UnixNano() >= s.sharedRateDownUntil.Load() {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		n, remaining, err := s.sharedRate.IncrWindow(ctx, "gwkey:"+keyID, time.Minute)
		cancel()
		if err != nil {
			s.sharedRateDownUntil.Store(time.Now().Add(20 * time.Second).UnixNano())
		}
		if err == nil {
			if n > int64(limit) {
				retrySec := int(math.Ceil(remaining.Seconds()))
				if retrySec < 1 {
					retrySec = 1
				}
				if retrySec > 60 {
					retrySec = 60
				}
				return false, retrySec
			}
			return true, 0
		}
		// 共享计数暂不可用（如 Redis 抖动）时回退进程内滑动窗口，不阻断推理请求。
	}
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	s.rpmMu.Lock()
	defer s.rpmMu.Unlock()
	sweepInterval := rpmWindowSweepInterval
	if len(s.rpmWindows) > rpmWindowHighWatermark {
		sweepInterval = rpmWindowHighWatermarkSweepInterval
	}
	if now.Sub(s.rpmLastSweep) >= sweepInterval {
		s.sweepExpiredRPMWindowsLocked(now, cutoff)
	}
	ts := s.rpmWindows[keyID]
	cut := 0
	for cut < len(ts) && ts[cut].Before(cutoff) {
		cut++
	}
	if cut > 0 {
		if cut >= len(ts) {
			ts = nil
		} else {
			ts = append([]time.Time(nil), ts[cut:]...)
		}
	}
	if len(ts) >= limit {
		s.rpmWindows[keyID] = ts
		oldest := ts[len(ts)-limit]
		wait := oldest.Add(time.Minute).Sub(now)
		retrySec := int(math.Ceil(wait.Seconds()))
		if retrySec < 1 {
			retrySec = 1
		}
		if retrySec > 60 {
			retrySec = 60
		}
		return false, retrySec
	}
	s.rpmWindows[keyID] = append(ts, now)
	return true, 0
}
