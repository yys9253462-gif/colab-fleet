package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// ListKeys 列出全部网关密钥元数据（管理员态下对已加密存储的密钥解密回填 RawKey；历史未加密存量密钥留空回退前缀）。
func (s *Service) ListKeys(ctx context.Context) ([]GatewayKey, error) {
	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT id, name, key_prefix, key_hash, COALESCE(key_encrypted, ''), scopes_json,
		        COALESCE(allowed_models_json, '[]'), COALESCE(expires_at, ''),
		        rate_limit_rpm, enabled, COALESCE(last_used_at, ''), created_at
		 FROM gateway_keys ORDER BY created_at DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("查询网关密钥列表失败: %w", err)
	}
	defer rows.Close()

	nowUTC := time.Now().UTC()
	items := make([]GatewayKey, 0)
	for rows.Next() {
		var item GatewayKey
		var keyHash, keyEnc, scopesJSON, allowedJSON string
		var enabled int
		if scanErr := rows.Scan(
			&item.ID, &item.Name, &item.KeyPrefix, &keyHash, &keyEnc, &scopesJSON,
			&allowedJSON, &item.ExpiresAt,
			&item.RateLimitRPM, &enabled, &item.LastUsedAt, &item.CreatedAt,
		); scanErr != nil {
			return nil, scanErr
		}
		item.RawKey = s.decryptKeyCiphertext(keyEnc, keyHash)
		item.Enabled = enabled != 0
		_ = json.Unmarshal([]byte(scopesJSON), &item.Scopes)
		if item.Scopes == nil {
			item.Scopes = []string{}
		}
		item.AllowedModels = parseAllowedModelsJSON(allowedJSON)
		item.IsExpired = isKeyExpiredAt(item.ExpiresAt, nowUTC)
		items = append(items, item)
	}
	return items, rows.Err()
}

// GetKey 按编号查询单个网关密钥信息（管理员态下解密回填 RawKey，历史未加密密钥留空回退前缀）。
func (s *Service) GetKey(ctx context.Context, id string) (GatewayKey, error) {
	cleanID := strings.TrimSpace(id)
	var item GatewayKey
	var keyHash, keyEnc, scopesJSON, allowedJSON string
	var enabled int
	err := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT id, name, key_prefix, key_hash, COALESCE(key_encrypted, ''), scopes_json,
		        COALESCE(allowed_models_json, '[]'), COALESCE(expires_at, ''),
		        rate_limit_rpm, enabled, COALESCE(last_used_at, ''), created_at
		 FROM gateway_keys WHERE id = ?`,
		cleanID,
	).Scan(
		&item.ID, &item.Name, &item.KeyPrefix, &keyHash, &keyEnc, &scopesJSON,
		&allowedJSON, &item.ExpiresAt,
		&item.RateLimitRPM, &enabled, &item.LastUsedAt, &item.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return GatewayKey{}, ErrKeyNotFound
	}
	if err != nil {
		return GatewayKey{}, err
	}
	item.RawKey = s.decryptKeyCiphertext(keyEnc, keyHash)
	item.Enabled = enabled != 0
	_ = json.Unmarshal([]byte(scopesJSON), &item.Scopes)
	if item.Scopes == nil {
		item.Scopes = []string{}
	}
	item.AllowedModels = parseAllowedModelsJSON(allowedJSON)
	item.IsExpired = isKeyExpiredAt(item.ExpiresAt, time.Now().UTC())
	return item, nil
}

// CreateKey 签发新的 sk-nexus-... 密钥（支持模型白名单、过期时间与 mcp_read；数据库中存储 SHA-256 哈希与 AES-256-GCM 静态密文，绝不裸存明文）。
func (s *Service) CreateKey(ctx context.Context, in GatewayKeyCreateInput) (GatewayKeyCreateResult, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return GatewayKeyCreateResult{}, fmt.Errorf("%w: 密钥名称不能为空", ErrInvalidRequest)
	}
	scopes, err := normalizeScopes(in.Scopes, true)
	if err != nil {
		return GatewayKeyCreateResult{}, err
	}
	allowedModels, err := normalizeAllowedModels(in.AllowedModels)
	if err != nil {
		return GatewayKeyCreateResult{}, err
	}
	expiresAt, err := normalizeExpiresAt(in.ExpiresAt)
	if err != nil {
		return GatewayKeyCreateResult{}, err
	}
	rpm := in.RateLimitRPM
	if rpm <= 0 {
		rpm = 60
	}
	if rpm > 100000 {
		rpm = 100000
	}

	rawKey, keyHash, keyPrefix, err := core.GenerateGatewayAPIKey()
	if err != nil {
		return GatewayKeyCreateResult{}, fmt.Errorf("生成网关密钥失败: %w", err)
	}
	keyEnc, err := s.encryptKeyPlaintext(rawKey)
	if err != nil {
		return GatewayKeyCreateResult{}, err
	}
	keyID := "gwk-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	nowISO := core.UTCNowISO()
	scopesBytes, _ := json.Marshal(scopes)
	allowedBytes, _ := json.Marshal(allowedModels)

	err = db.RunWithRetry(ctx, 5, func() error {
		_, execErr := s.store.SQL.ExecContext(
			ctx,
			`INSERT INTO gateway_keys (id, name, key_hash, key_prefix, key_encrypted, scopes_json, allowed_models_json, expires_at, rate_limit_rpm, enabled, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)`,
			keyID, name, keyHash, keyPrefix, keyEnc, string(scopesBytes), string(allowedBytes), expiresAtSQLArg(expiresAt), rpm, nowISO,
		)
		return execErr
	})
	if err != nil {
		return GatewayKeyCreateResult{}, fmt.Errorf("持久化网关密钥失败: %w", err)
	}

	return GatewayKeyCreateResult{
		Key: GatewayKey{
			ID:            keyID,
			Name:          name,
			KeyPrefix:     keyPrefix,
			RawKey:        rawKey,
			Scopes:        scopes,
			AllowedModels: allowedModels,
			ExpiresAt:     expiresAt,
			IsExpired:     isKeyExpiredAt(expiresAt, time.Now().UTC()),
			RateLimitRPM:  rpm,
			Enabled:       true,
			CreatedAt:     nowISO,
		},
		RawKey: rawKey,
	}, nil
}

// UpdateKey 局部修改指定密钥的名称、作用域、模型白名单、过期时间、限速或启停状态。
func (s *Service) UpdateKey(ctx context.Context, id string, patch GatewayKeyPatchInput) (GatewayKey, error) {
	cleanID := strings.TrimSpace(id)
	var cur GatewayKey
	var keyHash, keyEnc, scopesJSON, allowedJSON string
	var enabled int
	err := s.store.SQL.QueryRowContext(
		ctx,
		`SELECT id, name, key_prefix, key_hash, COALESCE(key_encrypted, ''), scopes_json,
		        COALESCE(allowed_models_json, '[]'), COALESCE(expires_at, ''),
		        rate_limit_rpm, enabled, COALESCE(last_used_at, ''), created_at
		 FROM gateway_keys WHERE id = ?`,
		cleanID,
	).Scan(&cur.ID, &cur.Name, &cur.KeyPrefix, &keyHash, &keyEnc, &scopesJSON, &allowedJSON, &cur.ExpiresAt, &cur.RateLimitRPM, &enabled, &cur.LastUsedAt, &cur.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return GatewayKey{}, ErrKeyNotFound
	}
	if err != nil {
		return GatewayKey{}, err
	}
	cur.RawKey = s.decryptKeyCiphertext(keyEnc, keyHash)
	cur.Enabled = enabled != 0
	_ = json.Unmarshal([]byte(scopesJSON), &cur.Scopes)
	if cur.Scopes == nil {
		cur.Scopes = []string{}
	}
	cur.AllowedModels = parseAllowedModelsJSON(allowedJSON)

	if patch.Name != nil {
		nextName := strings.TrimSpace(*patch.Name)
		if nextName == "" {
			return GatewayKey{}, fmt.Errorf("%w: 密钥名称不能为空", ErrInvalidRequest)
		}
		cur.Name = nextName
	}
	if patch.Scopes != nil {
		// 局部更新显式传入空权限范围时严禁回退默认全权，必须直接拦截返回 400。
		nextScopes, scErr := normalizeScopes(patch.Scopes, false)
		if scErr != nil {
			return GatewayKey{}, scErr
		}
		cur.Scopes = nextScopes
	}
	if patch.AllowedModels != nil {
		nextAllowed, amErr := normalizeAllowedModels(*patch.AllowedModels)
		if amErr != nil {
			return GatewayKey{}, amErr
		}
		cur.AllowedModels = nextAllowed
	}
	if patch.ExpiresAt != nil {
		nextExp, expErr := normalizeExpiresAt(*patch.ExpiresAt)
		if expErr != nil {
			return GatewayKey{}, expErr
		}
		cur.ExpiresAt = nextExp
	}
	if patch.RateLimitRPM != nil {
		if *patch.RateLimitRPM < 1 || *patch.RateLimitRPM > 100000 {
			return GatewayKey{}, fmt.Errorf("%w: 每分钟限流范围需在 1~100000 之间", ErrInvalidRequest)
		}
		cur.RateLimitRPM = *patch.RateLimitRPM
	}
	if patch.Enabled != nil {
		cur.Enabled = *patch.Enabled
	}

	scopesBytes, _ := json.Marshal(cur.Scopes)
	allowedBytes, _ := json.Marshal(cur.AllowedModels)
	enabledInt := 0
	if cur.Enabled {
		enabledInt = 1
	}
	err = db.RunWithRetry(ctx, 5, func() error {
		_, execErr := s.store.SQL.ExecContext(
			ctx,
			`UPDATE gateway_keys
			 SET name = ?, scopes_json = ?, allowed_models_json = ?, expires_at = ?, rate_limit_rpm = ?, enabled = ?
			 WHERE id = ?`,
			cur.Name, string(scopesBytes), string(allowedBytes), expiresAtSQLArg(cur.ExpiresAt), cur.RateLimitRPM, enabledInt, cur.ID,
		)
		return execErr
	})
	if err != nil {
		return GatewayKey{}, fmt.Errorf("更新网关密钥失败: %w", err)
	}
	cur.IsExpired = isKeyExpiredAt(cur.ExpiresAt, time.Now().UTC())
	return cur, nil
}

// DeleteKey 永久吊销并删除指定网关密钥。
func (s *Service) DeleteKey(ctx context.Context, id string) error {
	cleanID := strings.TrimSpace(id)
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx, `DELETE FROM gateway_keys WHERE id = ?`, cleanID)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrKeyNotFound
	}
	s.rpmMu.Lock()
	delete(s.rpmWindows, cleanID)
	s.rpmMu.Unlock()
	s.lastUsedMu.Lock()
	delete(s.lastUsedAt, cleanID)
	s.lastUsedMu.Unlock()
	return nil
}

// RotateKey 原地轮换指定网关密钥：生成新 sk-nexus-... 密钥并替换哈希与脱敏前缀，完整继承原名称、作用域、模型白名单、过期时间与限速配置，旧密钥立即失效。
func (s *Service) RotateKey(ctx context.Context, id string) (GatewayKeyCreateResult, error) {
	cleanID := strings.TrimSpace(id)
	var cur GatewayKey
	var scopesJSON, allowedJSON string
	var enabled int
	err := s.store.SQL.QueryRowContext(
		ctx,
		`SELECT id, name, key_prefix, scopes_json,
		        COALESCE(allowed_models_json, '[]'), COALESCE(expires_at, ''),
		        rate_limit_rpm, enabled, COALESCE(last_used_at, ''), created_at
		 FROM gateway_keys WHERE id = ?`,
		cleanID,
	).Scan(&cur.ID, &cur.Name, &cur.KeyPrefix, &scopesJSON, &allowedJSON, &cur.ExpiresAt, &cur.RateLimitRPM, &enabled, &cur.LastUsedAt, &cur.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return GatewayKeyCreateResult{}, ErrKeyNotFound
	}
	if err != nil {
		return GatewayKeyCreateResult{}, err
	}
	cur.Enabled = enabled != 0
	_ = json.Unmarshal([]byte(scopesJSON), &cur.Scopes)
	if cur.Scopes == nil {
		cur.Scopes = []string{}
	}
	cur.AllowedModels = parseAllowedModelsJSON(allowedJSON)
	cur.IsExpired = isKeyExpiredAt(cur.ExpiresAt, time.Now().UTC())

	rawKey, keyHash, keyPrefix, err := core.GenerateGatewayAPIKey()
	if err != nil {
		return GatewayKeyCreateResult{}, fmt.Errorf("生成轮换网关密钥失败: %w", err)
	}
	keyEnc, err := s.encryptKeyPlaintext(rawKey)
	if err != nil {
		return GatewayKeyCreateResult{}, err
	}
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		res, err := tx.ExecContext(ctx, `UPDATE gateway_keys SET key_hash = ?, key_prefix = ?, key_encrypted = ? WHERE id = ?`, keyHash, keyPrefix, keyEnc, cur.ID)
		if err != nil {
			return err
		}
		if n, e := res.RowsAffected(); e != nil {
			return e
		} else if n == 0 {
			return ErrKeyNotFound
		}
		if _, err = tx.ExecContext(ctx, `UPDATE recipe_deployments SET api_key_prefix=? WHERE api_key_id=?`, keyPrefix, cur.ID); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return GatewayKeyCreateResult{}, fmt.Errorf("持久化轮换网关密钥失败: %w", err)
	}
	s.rpmMu.Lock()
	delete(s.rpmWindows, cur.ID)
	s.rpmMu.Unlock()
	cur.KeyPrefix = keyPrefix
	cur.RawKey = rawKey
	return GatewayKeyCreateResult{
		Key:    cur,
		RawKey: rawKey,
	}, nil
}

// PurgeDisabledKeys 批量物理清理全部已停用（enabled = 0）的历史网关密钥，铁血保护全部启用密钥。
func (s *Service) PurgeDisabledKeys(ctx context.Context) (int, error) {
	var disabledIDs []string
	if rows, qErr := s.store.SQL.QueryContext(ctx, `SELECT id FROM gateway_keys WHERE enabled = 0`); qErr == nil {
		for rows.Next() {
			var kid string
			if rows.Scan(&kid) == nil {
				disabledIDs = append(disabledIDs, kid)
			}
		}
		_ = rows.Close()
	}
	var deleted int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx, `DELETE FROM gateway_keys WHERE enabled = 0`)
		if execErr != nil {
			return execErr
		}
		deleted, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("清理已停用网关密钥失败: %w", err)
	}
	if len(disabledIDs) > 0 {
		s.rpmMu.Lock()
		for _, kid := range disabledIDs {
			delete(s.rpmWindows, kid)
		}
		s.rpmMu.Unlock()
		s.lastUsedMu.Lock()
		for _, kid := range disabledIDs {
			delete(s.lastUsedAt, kid)
		}
		s.lastUsedMu.Unlock()
	}
	return int(deleted), nil
}
