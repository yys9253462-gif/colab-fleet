package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/deployments"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type keyReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type modelCredential struct {
	id, prefix, hash, encrypted, allowed, scopes, expires, mode string
	enabled                                                     int
}

func (s *Service) newModelCredential() (modelCredential, string, error) {
	plain, hash, prefix, err := core.GenerateGatewayAPIKey()
	if err != nil {
		return modelCredential{}, "", fmt.Errorf("签发专属网关密钥失败: %w", err)
	}
	enc, err := s.encryptGatewayKey(plain)
	if err != nil {
		return modelCredential{}, "", fmt.Errorf("加密专属网关密钥失败: %w", err)
	}
	return modelCredential{id: "gwk-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10], prefix: prefix, hash: hash, encrypted: enc}, plain, nil
}

func (s *Service) beginReadSnapshotTx(ctx context.Context) (*sql.Tx, error) {
	opts := &sql.TxOptions{ReadOnly: true}
	if s.store.Dialect == db.DialectPostgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	return s.store.Reader().BeginTx(ctx, opts)
}

func readModelKeyClause(dialect db.Dialect, byID string, forUpdate bool) string {
	clause := "fixed_model<>'' AND fixed_mode=? AND fixed_model=?"
	if byID != "" {
		clause = "id=? AND fixed_model=''"
	}
	// 仅显式写事务允许拼接 FOR UPDATE；只读快照事务在 PostgreSQL 上拼 FOR UPDATE 会触发 25006 错误。
	if forUpdate && dialect == db.DialectPostgres {
		clause += " FOR UPDATE"
	}
	return clause
}

func (s *Service) readModelKey(ctx context.Context, q keyReader, mode, model, byID string) (modelCredential, error) {
	return s.readModelKeyWithLock(ctx, q, mode, model, byID, false)
}

func (s *Service) readModelKeyForUpdate(ctx context.Context, tx *sql.Tx, mode, model, byID string) (modelCredential, error) {
	return s.readModelKeyWithLock(ctx, tx, mode, model, byID, true)
}

func (s *Service) readModelKeyWithLock(ctx context.Context, q keyReader, mode, model, byID string, forUpdate bool) (modelCredential, error) {
	var k modelCredential
	args := []any{mode, model}
	if byID != "" {
		args = []any{byID}
	}
	clause := readModelKeyClause(s.store.Dialect, byID, forUpdate)
	err := q.QueryRowContext(ctx, `SELECT id,key_prefix,key_hash,key_encrypted,allowed_models_json,scopes_json,COALESCE(expires_at,''),enabled,fixed_mode
 FROM gateway_keys WHERE `+clause, args...).Scan(&k.id, &k.prefix, &k.hash, &k.encrypted, &k.allowed, &k.scopes, &k.expires, &k.enabled, &k.mode)
	if errors.Is(err, sql.ErrNoRows) {
		return modelCredential{}, nil
	}
	return k, err
}

// 与网关白名单解析保持一致，避免生成无法通过鉴权的固定密钥。
func validateFixedModelName(model string) error {
	if len(model) > 200 || model == "" || model != strings.TrimSpace(model) || strings.IndexFunc(model, unicode.IsControl) >= 0 {
		return fmt.Errorf("%w: 网关密钥要求模型标识为 1 至 200 字节，不含首尾空白或控制字符", ErrBadRequest)
	}
	return nil
}

// 只根据状态和到期时间判断能否使用，重签不依赖旧密文可解密。
func modelKeyBlockReason(enabled int, expires string, now time.Time) string {
	if enabled != 1 {
		return "密钥已停用。"
	}
	if value := strings.TrimSpace(expires); value != "" {
		at, err := time.Parse(time.RFC3339Nano, value)
		if err != nil || !at.After(now) {
			return "密钥已过期或有效期无效。"
		}
	}
	return ""
}

const keyUnreadable = "无法读取原密钥，请核对加密配置或手动重签。"

func (s *Service) validateModelKey(k modelCredential, model string, protocols ...string) error {
	if err := validateFixedModelName(model); err != nil {
		return err
	}
	if reason := modelKeyBlockReason(k.enabled, k.expires, s.nowUTC()); reason != "" {
		return fmt.Errorf("%w: %s", ErrConflict, reason)
	}
	if k.id == "" || s.decryptGatewayKey(k.encrypted, k.hash) == "" {
		return fmt.Errorf("%w: %s", ErrConflict, keyUnreadable)
	}
	var allowed, scopes []string
	if json.Unmarshal([]byte(k.allowed), &allowed) != nil || len(allowed) != 1 || allowed[0] != model || json.Unmarshal([]byte(k.scopes), &scopes) != nil || len(scopes) == 0 {
		return fmt.Errorf("%w: 固定密钥必须只授权当前模型，请先核对网关密钥权限", ErrConflict)
	}
	for _, scope := range scopes {
		switch scope {
		case "chat", "messages", "embeddings", "audio", "images", "videos":
		default:
			return fmt.Errorf("%w: 仅支持固定模型推理权限的密钥", ErrConflict)
		}
	}
	// 同样的 model_id 也可能被用于不同模态。不能把其它卡换成无权调用的密钥，
	// 也不应在合并时自动扩大用户原有的授权范围。
	for _, protocol := range protocols {
		required := scopesForProtocol(protocol)[0]
		if !slices.Contains(scopes, required) {
			return fmt.Errorf("%w: 当前密钥缺少 %s 权限，无法在这些部署间共用。请核对密钥权限或使用不同模型标识", ErrConflict, required)
		}
	}
	return nil
}

// 返回预检时的固定密钥版本。真正绑定在下发成功后的事务里按最新状态决定。
// replaced 为本次将被替换下线的部署，它们不参与选取首个活跃成员。
func (s *Service) checkModelKey(ctx context.Context, mode, model, protocol string, want bool, expected string, replaced []string) (string, error) {
	if err := validateFixedModelName(model); err != nil {
		return "", err
	}
	if want && s.vault == nil {
		return "", fmt.Errorf("%w: 需要启用密钥加密存储才能固定密钥", ErrConflict)
	}
	roTx, err := s.beginReadSnapshotTx(ctx)
	if err != nil {
		return "", err
	}
	defer roTx.Rollback()
	k, err := s.readModelKey(ctx, roTx, mode, model, "")
	if err != nil {
		return "", err
	}
	if err := checkDeployBinding(expected, want, k.id != ""); err != nil {
		return "", err
	}
	if k.id != "" {
		return core.GatewayKeyVersion(k.id, k.hash), s.validateModelKey(k, model, protocol)
	}
	if !want {
		return "", nil
	}
	members, err := s.modelMembers(ctx, roTx, mode, model)
	if err != nil {
		return "", err
	}
	members = slices.DeleteFunc(members, func(m modelMember) bool { return slices.Contains(replaced, m.id) })
	if len(members) == 0 {
		return "", nil
	}
	_, err = s.checkSharedKey(ctx, roTx, mode, model, members, members[0], protocol)
	return "", err
}

type modelMember struct{ id, key, protocol string }

func modelMembersQuery(dialect db.Dialect, forUpdate bool) string {
	query := `SELECT id,COALESCE(api_key_id,''),gateway_protocol FROM recipe_deployments WHERE mode=? AND model_name=? AND status IN (` + core.ActiveDeploymentStatusSQLIn + `) ORDER BY created_at,id`
	if forUpdate && dialect == db.DialectPostgres {
		query += " FOR UPDATE"
	}
	return query
}

func (s *Service) modelMembers(ctx context.Context, q keyReader, mode, model string) ([]modelMember, error) {
	return s.modelMembersWithLock(ctx, q, mode, model, false)
}

func (s *Service) modelMembersForUpdate(ctx context.Context, tx *sql.Tx, mode, model string) ([]modelMember, error) {
	return s.modelMembersWithLock(ctx, tx, mode, model, true)
}

func (s *Service) modelMembersWithLock(ctx context.Context, q keyReader, mode, model string, forUpdate bool) ([]modelMember, error) {
	rows, err := q.QueryContext(ctx, modelMembersQuery(s.store.Dialect, forUpdate), mode, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []modelMember
	for rows.Next() {
		var m modelMember
		if err := rows.Scan(&m.id, &m.key, &m.protocol); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

func (s *Service) checkSharedKey(ctx context.Context, q keyReader, mode, model string, members []modelMember, chosen modelMember, incomingProtocol string) (modelCredential, error) {
	return s.checkSharedKeyWithLock(ctx, q, mode, model, members, chosen, incomingProtocol, false)
}

func (s *Service) checkSharedKeyWithLock(ctx context.Context, q keyReader, mode, model string, members []modelMember, chosen modelMember, incomingProtocol string, forUpdate bool) (modelCredential, error) {
	var k modelCredential
	if chosen.key == "" {
		return k, fmt.Errorf("%w: 当前部署缺少专属密钥，请先重签", ErrConflict)
	}
	protocols := make([]string, 0, len(members)+1)
	if incomingProtocol != "" {
		protocols = append(protocols, incomingProtocol)
	}
	for _, m := range members {
		protocols = append(protocols, m.protocol)
	}
	k, err := s.readModelKeyWithLock(ctx, q, mode, model, chosen.key, forUpdate)
	if err != nil {
		return k, err
	}
	if k.id == "" {
		// 显式拦截查无普通密钥行：若因并发已升级为当前模型固定密钥则按固定密钥核验，
		// 否则返回明确状态变化冲突，绝不以零值（enabled=0）落入 validateModelKey 误报「密钥已停用」。
		fixed, fErr := s.readModelKeyWithLock(ctx, q, mode, model, "", forUpdate)
		if fErr != nil {
			return k, fErr
		}
		if fixed.id != "" && fixed.id == chosen.key {
			if err = s.validateModelKey(fixed, model, protocols...); err != nil {
				return k, err
			}
			return fixed, nil
		}
		return k, fmt.Errorf("%w: 当前部署引用的密钥已删除或绑定状态已变化，请刷新后重试", ErrConflict)
	}
	if k.mode != "" && k.mode != mode {
		return k, fmt.Errorf("%w: 不能将其它运行模式的密钥设为当前模型的固定密钥", ErrConflict)
	}
	if err = s.validateModelKey(k, model, protocols...); err != nil {
		return k, err
	}
	var other int
	if err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM recipe_deployments WHERE api_key_id=? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`) AND (mode<>? OR model_name<>?)`, k.id, mode, model).Scan(&other); err != nil {
		return k, err
	}
	if other > 0 {
		return k, fmt.Errorf("%w: 密钥仍由其他模型或模式使用，请先重签独立密钥", ErrConflict)
	}
	return k, nil
}

// 先保留选定部署的密钥，再将同模型所有活跃部署切换到同一行。未提交时不得露出部分切换结果。
func (s *Service) pinModelKey(ctx context.Context, tx *sql.Tx, mode, model string, members []modelMember, chosen modelMember, incomingProtocol string) (modelCredential, error) {
	k, err := s.checkSharedKeyWithLock(ctx, tx, mode, model, members, chosen, incomingProtocol, true)
	if err != nil {
		return k, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE gateway_keys SET fixed_mode=?,fixed_model=? WHERE id=?", mode, model, k.id); err != nil {
		return k, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE recipe_deployments SET api_key_id=?,api_key_prefix=? WHERE mode=? AND model_name=? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, k.id, k.prefix, mode, model); err != nil {
		return k, err
	}
	expectedAllowed := deployments.SingleModelAllowedNormalized(model)
	for _, m := range members {
		if m.key == "" || m.key == k.id {
			continue
		}
		if _, err = tx.ExecContext(ctx, `UPDATE gateway_keys SET enabled=0 WHERE id=? AND fixed_model='' AND NOT EXISTS(
   SELECT 1 FROM recipe_deployments WHERE api_key_id=gateway_keys.id AND status IN (`+core.ActiveDeploymentStatusSQLIn+`))
   AND NOT `+deployments.UpgradedOrReboundKeyConditionSQL, m.key, expectedAllowed); err != nil {
			return k, err
		}
	}
	return k, nil
}

// 关闭时当前卡保留原密钥，其他卡各自签发，全程继承原来的白名单、有效期、禁用状态和频率限制。
func (s *Service) unpinModelKey(ctx context.Context, tx *sql.Tx, members []modelMember, chosen modelMember, k modelCredential) error {
	for _, m := range members {
		if m.id == chosen.id || m.key != k.id {
			continue
		}
		child, _, err := s.newModelCredential()
		if err != nil {
			return err
		}
		if child.encrypted == "" {
			return fmt.Errorf("%w: 无法加密保存新密钥", ErrConflict)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO gateway_keys (id,name,key_hash,key_prefix,key_encrypted,scopes_json,allowed_models_json,expires_at,rate_limit_rpm,enabled,created_at,fixed_mode)
   SELECT ?,?,?,?,?,scopes_json,allowed_models_json,expires_at,rate_limit_rpm,enabled,?,fixed_mode FROM gateway_keys WHERE id=?`,
			child.id, fmt.Sprintf("模型专属 · %s", m.id), child.hash, child.prefix, child.encrypted, s.nowISO(), k.id)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE recipe_deployments SET api_key_id=?,api_key_prefix=? WHERE id=?", child.id, child.prefix, m.id); err != nil {
			return err
		}
	}
	// 原密钥可能已分发给多台客户端，取消共享不能导致可访问的运行模式或模型扩大。
	_, err := tx.ExecContext(ctx, "UPDATE gateway_keys SET fixed_model='' WHERE id=?", k.id)
	return err
}

// SetFixedModelKey 只改变密钥绑定。用户不必重启或重新部署模型。
func (s *Service) SetFixedModelKey(ctx context.Context, depID string, enabled bool, origin, actor string) (RecipeDeploymentOut, error) {
	return s.setFixedModelKey(ctx, depID, enabled, origin, actor, "", "")
}

func checkExpectedBinding(expected string, fixed bool) error {
	if expected != "" && ((expected == "fixed") != fixed) {
		return fmt.Errorf("%w: 密钥的固定状态已变化，请刷新后重新确认操作范围", ErrConflict)
	}
	return nil
}

// 固定状态不变时，另一个会话仍可能已经轮换过密钥。锁内核对确认时的版本。
func checkKeyVersion(ctx context.Context, tx *sql.Tx, keyID, expected string) error {
	if expected == "" {
		return nil
	}
	var hash string
	err := tx.QueryRowContext(ctx, "SELECT key_hash FROM gateway_keys WHERE id=?", keyID).Scan(&hash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if core.GatewayKeyVersion(keyID, hash) != expected {
		return fmt.Errorf("%w: 密钥已变更，请刷新后重新确认", ErrConflict)
	}
	return nil
}

func (s *Service) setFixedModelKey(ctx context.Context, depID string, enabled bool, origin, actor, expected, expectedVersion string) (RecipeDeploymentOut, error) {
	mode := s.currentMode(ctx)
	depID = strings.TrimSpace(depID)
	var total int
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = db.LockModelGatewayKeys(ctx, tx, s.store); err != nil {
			return err
		}
		var model string
		err = tx.QueryRowContext(ctx, "SELECT model_name FROM recipe_deployments WHERE id=? AND mode=?", depID, mode).Scan(&model)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if strings.TrimSpace(model) == "" {
			return fmt.Errorf("%w: 当前部署没有可用的模型标识", ErrConflict)
		}
		members, err := s.modelMembersForUpdate(ctx, tx, mode, model)
		if err != nil {
			return err
		}
		total = len(members)
		var chosen modelMember
		for _, m := range members {
			if m.id == depID {
				chosen = m
				break
			}
		}
		if chosen.id == "" {
			return errDeploymentNoLongerActive
		}
		k, err := s.readModelKeyForUpdate(ctx, tx, mode, model, "")
		if err != nil {
			return err
		}
		// 重载时固定密钥失效，本卡可能已单独签发，其他卡仍引用原固定密钥。
		usesFixed := k.id != "" && chosen.key == k.id
		if err = checkExpectedBinding(expected, usesFixed); err != nil {
			return err
		}
		if err = checkKeyVersion(ctx, tx, chosen.key, expectedVersion); err != nil {
			return err
		}
		if enabled && !usesFixed {
			if k.id != "" {
				// 用户明确确认将本卡密钥用于整个模型。先释放唯一绑定，合并失败会一并回滚。
				if _, err = tx.ExecContext(ctx, "UPDATE gateway_keys SET fixed_model='',enabled=0 WHERE id=?", k.id); err != nil {
					return err
				}
			}
			_, err = s.pinModelKey(ctx, tx, mode, model, members, chosen, "")
		}
		if !enabled && usesFixed {
			err = s.unpinModelKey(ctx, tx, members, chosen, k)
		}
		if err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return RecipeDeploymentOut{}, err
	}
	s.writeAudit(ctx, actor, "deployment.fixed_key", depID, "ok", fmt.Sprintf("模型密钥固定=%t，活跃部署 %d 个", enabled, total))
	return s.getDeploymentOut(ctx, depID, origin, nil)
}
