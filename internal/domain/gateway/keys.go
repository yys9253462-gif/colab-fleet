package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 同模式、同模型的独立回退卡也算活跃部署。另按密钥编号检查，保护历史数据中的其他引用。
const activeFixedDeploymentSQL = `(EXISTS (
	SELECT 1 FROM recipe_deployments d WHERE d.mode=gateway_keys.fixed_mode AND d.model_name=gateway_keys.fixed_model
	AND d.status IN (` + core.ActiveDeploymentStatusSQLIn + `)) OR EXISTS (
	SELECT 1 FROM recipe_deployments d WHERE d.api_key_id=gateway_keys.id
	AND d.status IN (` + core.ActiveDeploymentStatusSQLIn + `)))`

// 普通独立部署的密钥按编号引用。仍有活跃部署时不能物理删除，否则重载、重签和开启固定密钥都会因引用悬空失败。
const activeKeyReferenceSQL = `EXISTS (SELECT 1 FROM recipe_deployments d WHERE d.api_key_id=gateway_keys.id
	AND d.status IN (` + core.ActiveDeploymentStatusSQLIn + `))`

const gatewayKeyColumns = `id, name, key_prefix, key_hash, COALESCE(key_encrypted, ''), scopes_json,
	COALESCE(allowed_models_json, '[]'), COALESCE(expires_at, ''), rate_limit_rpm, enabled,
	COALESCE(last_used_at, ''), created_at, fixed_model, fixed_mode,
	CASE WHEN fixed_model<>'' THEN ` + activeFixedDeploymentSQL + ` END,
	` + activeKeyReferenceSQL

// 管理员读取与更新返回同一套字段，确保所有入口保留固定标识。
func (s *Service) scanAdminKey(row interface{ Scan(...any) error }, now time.Time) (GatewayKey, error) {
	var item GatewayKey
	var keyHash, keyEnc, scopesJSON, allowedJSON string
	var enabled int
	err := row.Scan(
		&item.ID, &item.Name, &item.KeyPrefix, &keyHash, &keyEnc, &scopesJSON,
		&allowedJSON, &item.ExpiresAt, &item.RateLimitRPM, &enabled,
		&item.LastUsedAt, &item.CreatedAt, &item.FixedModel, &item.FixedMode,
		&item.HasActiveDeployments, &item.ReferencedByActiveDeployment,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return GatewayKey{}, ErrKeyNotFound
	}
	if err != nil {
		return GatewayKey{}, err
	}
	item.Enabled = enabled != 0
	item.IsExpired = isKeyExpiredAt(item.ExpiresAt, now)
	item.KeyVersion = core.GatewayKeyVersion(item.ID, keyHash)
	if item.Enabled {
		item.RawKey = s.decryptKeyCiphertext(keyEnc, keyHash)
	}
	_ = json.Unmarshal([]byte(scopesJSON), &item.Scopes)
	if item.Scopes == nil {
		item.Scopes = []string{}
	}
	item.AllowedModels = parseAllowedModelsJSON(allowedJSON)
	return item, nil
}

// ListKeys 列出管理员可见的网关密钥。
func (s *Service) ListKeys(ctx context.Context) ([]GatewayKey, error) {
	rows, err := s.store.Reader().QueryContext(ctx, "SELECT "+gatewayKeyColumns+" FROM gateway_keys ORDER BY created_at DESC")
	if err != nil {
		return nil, fmt.Errorf("查询网关密钥列表失败: %w", err)
	}
	defer rows.Close()

	nowUTC := time.Now().UTC()
	items := make([]GatewayKey, 0)
	for rows.Next() {
		item, scanErr := s.scanAdminKey(rows, nowUTC)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// GetKey 按编号查询管理员可见的网关密钥。
func (s *Service) GetKey(ctx context.Context, id string) (GatewayKey, error) {
	row := s.store.Reader().QueryRowContext(ctx, "SELECT "+gatewayKeyColumns+" FROM gateway_keys WHERE id = ?", strings.TrimSpace(id))
	return s.scanAdminKey(row, time.Now().UTC())
}

type keyConfirmation struct{ binding, version string }

func (expected keyConfirmation) check(fixedModel, version string) error {
	if expected.binding != "" && (expected.binding == "fixed") != (fixedModel != "") ||
		expected.version != "" && expected.version != version {
		return ErrKeyBindingChanged
	}
	return nil
}

type keyBeforeEdit struct{ allowedJSON string }

// 在锁内核对修改前的绑定和凭据，不解密旧密钥。旧客户端不传确认参数时保持兼容。
func (s *Service) withKeyTransaction(ctx context.Context, id string, expected keyConfirmation, fn func(*sql.Tx, keyBeforeEdit) error) error {
	return db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := db.LockModelGatewayKeys(ctx, tx, s.store); err != nil {
			return err
		}
		var before keyBeforeEdit
		var fixedModel, hash string
		query := `SELECT fixed_model, key_hash, COALESCE(allowed_models_json,'[]') FROM gateway_keys WHERE id=?`
		if s.store.Dialect == db.DialectPostgres {
			query += " FOR UPDATE"
		}
		err = tx.QueryRowContext(ctx, query, id).Scan(&fixedModel, &hash, &before.allowedJSON)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrKeyNotFound
		}
		if err != nil {
			return err
		}
		if err := expected.check(fixedModel, core.GatewayKeyVersion(id, hash)); err != nil {
			return err
		}
		if err := fn(tx, before); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// CreateKey 签发新的 sk-nexus-... 密钥（支持模型白名单、过期时间与 mcp_read；数据库中存储 SHA-256 哈希与 AES-256-GCM 静态密文，绝不裸存明文）。
func (s *Service) CreateKey(ctx context.Context, in GatewayKeyCreateInput) (GatewayKeyCreateResult, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return GatewayKeyCreateResult{}, fmt.Errorf("%w: 密钥名称不能为空", ErrInvalidRequest)
	}
	if utf8.RuneCountInString(name) > 80 {
		return GatewayKeyCreateResult{}, fmt.Errorf("%w: 密钥名称长度不能超过 80 字符", ErrInvalidRequest)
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
			KeyVersion:    core.GatewayKeyVersion(keyID, keyHash),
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
	return s.updateKey(ctx, id, patch, keyConfirmation{})
}

func (s *Service) updateKey(ctx context.Context, id string, patch GatewayKeyPatchInput, expected keyConfirmation) (GatewayKey, error) {
	cleanID := strings.TrimSpace(id)
	var columns []string
	var args []any
	set := func(column string, value any) { columns = append(columns, column+"=?"); args = append(args, value) }
	if patch.Name != nil {
		nextName := strings.TrimSpace(*patch.Name)
		if nextName == "" {
			return GatewayKey{}, fmt.Errorf("%w: 密钥名称不能为空", ErrInvalidRequest)
		}
		if utf8.RuneCountInString(nextName) > 80 {
			return GatewayKey{}, fmt.Errorf("%w: 密钥名称长度不能超过 80 字符", ErrInvalidRequest)
		}
		set("name", nextName)
	}
	if patch.Scopes != nil {
		// 局部更新显式传入空权限范围时严禁回退默认全权，必须直接拦截返回 400。
		nextScopes, scErr := normalizeScopes(patch.Scopes, false)
		if scErr != nil {
			return GatewayKey{}, scErr
		}
		data, _ := json.Marshal(nextScopes)
		set("scopes_json", string(data))
	}
	if patch.AllowedModels != nil {
		nextAllowed, amErr := normalizeAllowedModels(*patch.AllowedModels)
		if amErr != nil {
			return GatewayKey{}, amErr
		}
		data, _ := json.Marshal(nextAllowed)
		set("allowed_models_json", string(data))
	}
	if patch.ExpiresAt != nil {
		nextExp, expErr := normalizeExpiresAt(*patch.ExpiresAt)
		if expErr != nil {
			return GatewayKey{}, expErr
		}
		set("expires_at", expiresAtSQLArg(nextExp))
	}
	if patch.RateLimitRPM != nil {
		if *patch.RateLimitRPM < 1 || *patch.RateLimitRPM > 100000 {
			return GatewayKey{}, fmt.Errorf("%w: 每分钟限流范围需在 1~100000 之间", ErrInvalidRequest)
		}
		set("rate_limit_rpm", *patch.RateLimitRPM)
	}
	if patch.Enabled != nil {
		enabled := 0
		if *patch.Enabled {
			enabled = 1
		}
		set("enabled", enabled)
	}

	where := " WHERE id=?"
	if patch.Unpin {
		if patch.Enabled == nil || *patch.Enabled || len(columns) != 1 || expected.binding != "fixed" || expected.version == "" {
			return GatewayKey{}, fmt.Errorf("%w: 解除固定需确认绑定和密钥版本，同时停用且不能混合其他修改", ErrInvalidRequest)
		}
		// 在修改时复核活跃部署，避免确认后新登记的卡被误停。保留模式限制以免重新启用时扩大授权。
		where += " AND fixed_model<>'' AND NOT " + activeFixedDeploymentSQL
		set("fixed_model", "")
	}
	if len(columns) == 0 {
		item, err := s.GetKey(ctx, cleanID)
		if err != nil {
			return GatewayKey{}, err
		}
		if err := expected.check(item.FixedModel, item.KeyVersion); err != nil {
			return GatewayKey{}, err
		}
		return item, nil
	}
	args = append(args, cleanID)
	var item GatewayKey
	err := s.withKeyTransaction(ctx, cleanID, expected, func(tx *sql.Tx, before keyBeforeEdit) error {
		row := tx.QueryRowContext(ctx, "UPDATE gateway_keys SET "+strings.Join(columns, ",")+where+" RETURNING "+gatewayKeyColumns, args...)
		updated, err := s.scanAdminKey(row, time.Now().UTC())
		if patch.Unpin && errors.Is(err, ErrKeyNotFound) {
			return ErrKeyBindingChanged
		}
		if err != nil {
			return err
		}
		addsMCP := patch.Scopes != nil && (slices.Contains(updated.Scopes, "mcp") || slices.Contains(updated.Scopes, "mcp_read"))
		if updated.FixedModel != "" {
			if patch.AllowedModels != nil && !slices.Equal(updated.AllowedModels, []string{updated.FixedModel}) {
				return fmt.Errorf("%w: 固定密钥仅限绑定模型，不能更改白名单", ErrInvalidRequest)
			}
			if addsMCP {
				return fmt.Errorf("%w: 固定密钥仅用于模型调用，不能授权智能体工具", ErrInvalidRequest)
			}
			if patch.Scopes != nil {
				if err := checkActiveDeploymentRequiredScopes(ctx, tx, updated); err != nil {
					return err
				}
			}
		} else if updated.FixedMode != "" {
			if patch.Scopes != nil {
				if err := checkActiveDeploymentRequiredScopes(ctx, tx, updated); err != nil {
					return err
				}
			}
			if addsMCP || patch.AllowedModels != nil && !slices.Equal(updated.AllowedModels, parseAllowedModelsJSON(before.allowedJSON)) {
				// 编辑器保存备注时也会原样带回白名单。只在实际改变授权范围时解除旧密钥的限制。
				if _, err := tx.ExecContext(ctx, `UPDATE gateway_keys SET fixed_mode='' WHERE id=?`, cleanID); err != nil {
					return err
				}
				updated.FixedMode = ""
			}
		}
		item = updated
		return nil
	})
	if err != nil {
		return GatewayKey{}, fmt.Errorf("更新网关密钥失败: %w", err)
	}
	return item, nil
}

// primaryScopeForProtocol 返回部署协议对应的必选主作用域，与模型部署侧 scopesForProtocol[0] 保持一致。
func primaryScopeForProtocol(protocol string) string {
	switch protocolToModality(protocol) {
	case "image":
		return "images"
	case "video":
		return "videos"
	case "audio":
		return "audio"
	default:
		return "chat"
	}
}

// checkActiveDeploymentRequiredScopes 核验固定密钥或已解绑受限密钥修改作用域后仍保留所有关联活跃部署的主作用域，
// 防止收窄后导致同模型原地重载或扩容报 409 冲突。
func checkActiveDeploymentRequiredScopes(ctx context.Context, tx *sql.Tx, key GatewayKey) error {
	var (
		rows *sql.Rows
		err  error
	)
	if key.FixedModel != "" {
		rows, err = tx.QueryContext(
			ctx,
			`SELECT DISTINCT gateway_protocol FROM recipe_deployments
			 WHERE status IN (`+core.ActiveDeploymentStatusSQLIn+`)
			   AND ((mode = ? AND model_name = ?) OR api_key_id = ?)`,
			key.FixedMode, key.FixedModel, key.ID,
		)
	} else {
		rows, err = tx.QueryContext(
			ctx,
			`SELECT DISTINCT gateway_protocol FROM recipe_deployments
			 WHERE status IN (`+core.ActiveDeploymentStatusSQLIn+`)
			   AND api_key_id = ?`,
			key.ID,
		)
	}
	if err != nil {
		return err
	}
	protocols := make([]string, 0, 2)
	for rows.Next() {
		var proto string
		if scanErr := rows.Scan(&proto); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		protocols = append(protocols, proto)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		_ = rows.Close()
		return rowsErr
	}
	if closeErr := rows.Close(); closeErr != nil {
		return closeErr
	}
	for _, proto := range protocols {
		required := primaryScopeForProtocol(proto)
		if !slices.Contains(key.Scopes, required) {
			return fmt.Errorf("%w: 当前密钥存在活跃部署依赖 %s 权限，不能移除该作用域", ErrInvalidRequest, required)
		}
	}
	return nil
}

// DeleteKey 永久删除指定密钥。固定密钥可随时停用，无活跃部署后方可单独删除并解除绑定；普通密钥仍被活跃部署引用时同样拒绝删除。
func (s *Service) DeleteKey(ctx context.Context, id string) error {
	return s.deleteKey(ctx, id, keyConfirmation{})
}

func (s *Service) deleteKey(ctx context.Context, id string, expected keyConfirmation) error {
	cleanID := strings.TrimSpace(id)
	err := s.withKeyTransaction(ctx, cleanID, expected, func(tx *sql.Tx, _ keyBeforeEdit) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM gateway_keys WHERE id = ? AND (
			(fixed_model = '' AND NOT `+activeKeyReferenceSQL+`) OR (enabled = 0 AND NOT `+activeFixedDeploymentSQL+`))`, cleanID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return err
		}
		var fixedModel string
		if err := tx.QueryRowContext(ctx, `SELECT fixed_model FROM gateway_keys WHERE id = ?`, cleanID).Scan(&fixedModel); err != nil {
			return err
		}
		if fixedModel == "" {
			return fmt.Errorf("%w: 该密钥仍被在线部署使用。请先停用以撤销访问，或在「在线模型」中重签替换或停止部署后再删除", ErrInvalidRequest)
		}
		return fmt.Errorf("%w: 请先停用固定密钥以立即撤销访问。有活跃部署时，请先在「在线模型」中关闭「固定密钥」", ErrInvalidRequest)
	})
	if err != nil {
		return err
	}
	s.deleteRPMKey(cleanID)
	s.lastUsedMu.Lock()
	delete(s.lastUsedAt, cleanID)
	delete(s.lastUsedDirty, cleanID)
	s.lastUsedMu.Unlock()
	return nil
}

// RotateKey 原地轮换指定启用态网关密钥：在单个事务内以 UPDATE ... RETURNING 原子更新并读取最新档案，拒绝已停用密钥，旧密钥立即失效。
func (s *Service) RotateKey(ctx context.Context, id string) (GatewayKeyCreateResult, error) {
	return s.rotateKey(ctx, id, keyConfirmation{})
}

func (s *Service) rotateKey(ctx context.Context, id string, expected keyConfirmation) (GatewayKeyCreateResult, error) {
	cleanID := strings.TrimSpace(id)
	rawKey, keyHash, keyPrefix, err := core.GenerateGatewayAPIKey()
	if err != nil {
		return GatewayKeyCreateResult{}, fmt.Errorf("生成轮换网关密钥失败: %w", err)
	}
	keyEnc, err := s.encryptKeyPlaintext(rawKey)
	if err != nil {
		return GatewayKeyCreateResult{}, err
	}

	var cur GatewayKey
	err = s.withKeyTransaction(ctx, cleanID, expected, func(tx *sql.Tx, _ keyBeforeEdit) error {
		row := tx.QueryRowContext(ctx, `UPDATE gateway_keys SET key_hash = ?, key_prefix = ?, key_encrypted = ?
			WHERE id = ? RETURNING `+gatewayKeyColumns, keyHash, keyPrefix, keyEnc, cleanID)
		updated, err := s.scanAdminKey(row, time.Now().UTC())
		if err != nil {
			return err
		}
		if !updated.Enabled {
			return fmt.Errorf("%w: 已停用的网关密钥不允许轮换，请先启用后再操作", ErrInvalidRequest)
		}
		if updated.IsExpired && (updated.FixedModel != "" || updated.FixedMode != "") {
			return fmt.Errorf("%w: 密钥已过期，请先续期再轮换", ErrInvalidRequest)
		}
		if updated.FixedModel != "" || updated.FixedMode != "" {
			// 固定密钥与受限密钥必须能被后续部署及重配解密复用。静态加密缺失或回读校验失败时回滚保留原密钥。
			if updated.RawKey == "" {
				return fmt.Errorf("%w: 无法加密保存新的固定或受限密钥，请检查密钥加密配置", ErrInvalidRequest)
			}
		}
		// 统一仅同步活跃部署的密钥前缀，绝不篡改已停服历史部署的前缀快照。
		query := "UPDATE recipe_deployments SET api_key_prefix = ? WHERE api_key_id = ? AND status IN (" + core.ActiveDeploymentStatusSQLIn + ")"
		if _, err := tx.ExecContext(ctx, query, keyPrefix, updated.ID); err != nil {
			return err
		}
		cur = updated
		return nil
	})
	if err != nil {
		return GatewayKeyCreateResult{}, fmt.Errorf("持久化轮换网关密钥失败: %w", err)
	}
	// 原地轮换保持同一密钥 ID，统一沿用本分钟限流配额，与共享限流器口径保持一致。
	cur.RawKey = rawKey
	return GatewayKeyCreateResult{
		Key:    cur,
		RawKey: rawKey,
	}, nil
}

// PurgeDisabledKeys 通过单条原子 DELETE ... RETURNING id 物理清理已停用、且没有活跃部署引用的非固定密钥，精准清理对应限流桶与活跃时间缓存。
func (s *Service) PurgeDisabledKeys(ctx context.Context) (int, error) {
	deleted, _, err := s.PurgeDisabledKeysDetailed(ctx)
	return deleted, err
}

// PurgeDisabledKeysDetailed 在同一写事务内原子清理无活跃部署引用的已停用非固定密钥，
// 并返回本次因仍被活跃部署（含跨运行模式）引用而跳过保留的已停用非固定密钥数量。
func (s *Service) PurgeDisabledKeysDetailed(ctx context.Context) (int, int, error) {
	var deletedIDs []string
	var skippedActive int
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := db.LockModelGatewayKeys(ctx, tx, s.store); err != nil {
			return err
		}
		rows, execErr := tx.QueryContext(ctx, `DELETE FROM gateway_keys WHERE enabled = 0 AND fixed_model = ''
			AND NOT `+activeKeyReferenceSQL+` RETURNING id`)
		if execErr != nil {
			return execErr
		}
		defer rows.Close()
		ids := make([]string, 0)
		for rows.Next() {
			var kid string
			if scanErr := rows.Scan(&kid); scanErr != nil {
				return scanErr
			}
			ids = append(ids, kid)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			return rowsErr
		}
		if err := rows.Close(); err != nil {
			return err
		}
		var skipped int
		if err := tx.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM gateway_keys WHERE enabled = 0 AND fixed_model = '' AND `+activeKeyReferenceSQL,
		).Scan(&skipped); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		deletedIDs = ids
		skippedActive = skipped
		return nil
	})
	if err != nil {
		return 0, 0, fmt.Errorf("清理已停用网关密钥失败: %w", err)
	}
	if len(deletedIDs) > 0 {
		for _, kid := range deletedIDs {
			s.deleteRPMKey(kid)
		}
		s.lastUsedMu.Lock()
		for _, kid := range deletedIDs {
			delete(s.lastUsedAt, kid)
			delete(s.lastUsedDirty, kid)
		}
		s.lastUsedMu.Unlock()
	}
	return len(deletedIDs), skippedActive, nil
}
