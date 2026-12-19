package auth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	sessionTokenPrefix = "nxs_"
	minSessionTokenLen = 20
	maxSessionTokenLen = 128

	sqlVerifyCallerSession         = `SELECT 1 FROM admin_sessions WHERE token_hash = ? AND revoked = 0 AND expires_at > ?`
	sqlVerifyCallerSessionPGUpdate = `SELECT 1 FROM admin_sessions WHERE token_hash = ? AND revoked = 0 AND expires_at > ? FOR UPDATE`
	sqlVerifyCallerSessionPGShare  = `SELECT 1 FROM admin_sessions WHERE token_hash = ? AND revoked = 0 AND expires_at > ? FOR SHARE`
)

// isPlausibleSessionToken 预检管理员会话令牌基本格式（nxs_ 前缀、合法长度与安全字符集），
// 在公开注销入口提前拦截明显伪造的垃圾令牌，杜绝匿名洪泛打入数据库。
func isPlausibleSessionToken(raw string) bool {
	if !strings.HasPrefix(raw, sessionTokenPrefix) {
		return false
	}
	if len(raw) < minSessionTokenLen || len(raw) > maxSessionTokenLen {
		return false
	}
	for i := len(sessionTokenPrefix); i < len(raw); i++ {
		ch := raw[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}

func validateSessionPrefix(prefix string) (string, error) {
	clean := strings.ToLower(strings.TrimSpace(prefix))
	if len(clean) < 8 || len(clean) > 64 {
		return "", errSessionPrefixLength
	}
	for _, ch := range clean {
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return "", errSessionPrefixFormat
		}
	}
	return clean, nil
}

func (s *Service) createSession(ctx context.Context, verifiedHash, verifiedSalt string) (token, expiresAt string, err error) {
	err = db.RunWithRetry(ctx, 5, func() error {
		var insertErr error
		token, expiresAt, insertErr = s.insertVerifiedSession(ctx, verifiedHash, verifiedSalt, s.store.SQL.ExecContext)
		return insertErr
	})
	return token, expiresAt, err
}

// 首装在创建管理员的事务内签发，普通登录沿用独立的受保护写入。
func (s *Service) insertVerifiedSession(ctx context.Context, verifiedHash, verifiedSalt string, exec func(context.Context, string, ...any) (sql.Result, error)) (string, string, error) {
	rawToken, err := core.GenerateSessionToken()
	if err != nil {
		return "", "", err
	}
	tokenHash := core.HashToken(rawToken)
	now := time.Now().UTC()
	nowISO := now.Format("2006-01-02T15:04:05Z")
	expISO := now.Add(s.sessionTTL).Format("2006-01-02T15:04:05Z")

	// 校验口令摘要未在签发前被并发改密或恢复变更。
	query := `INSERT INTO admin_sessions (token_hash, created_at, expires_at, revoked)
		SELECT ?,?,?,0 FROM admin_auth WHERE id=1 AND password_hash=? AND password_salt=?`
	if s.isRealPostgres() {
		query += " FOR SHARE"
	}
	res, err := exec(ctx, query, tokenHash, nowISO, expISO, verifiedHash, verifiedSalt)
	if err == nil {
		var changed int64
		changed, err = res.RowsAffected()
		if err == nil && changed == 0 {
			err = ErrInvalidCredentials
		}
	}
	if err != nil {
		return "", "", fmt.Errorf("创建管理员会话失败: %w", err)
	}
	return rawToken, expISO, nil
}

// VerifySession 校验会话令牌是否有效且未吊销、未过期。
func (s *Service) VerifySession(ctx context.Context, rawToken string) (bool, error) {
	clean := strings.TrimSpace(rawToken)
	if clean == "" {
		return false, nil
	}
	tokenHash := core.HashToken(clean)
	return s.verifySessionHash(ctx, tokenHash)
}

func (s *Service) verifySessionHash(ctx context.Context, tokenHash string) (bool, error) {
	return verifySessionHashQuery(ctx, s.store.Reader(), tokenHash)
}

func verifySessionHashQuery(ctx context.Context, q sqlQueryRower, tokenHash string) (bool, error) {
	var expiresAt string
	var revoked int
	err := q.QueryRowContext(
		ctx,
		`SELECT expires_at, revoked FROM admin_sessions WHERE token_hash = ?`,
		tokenHash,
	).Scan(&expiresAt, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if revoked != 0 {
		return false, nil
	}
	return expiresAt > core.UTCNowISO(), nil
}

// Logout 吊销指定会话令牌，同时在同事务内清理该会话关联的共享流票据并写入安全审计。
// 先通过令牌格式预检与只读库存在性校验拦截匿名伪造洪泛，严禁伪造令牌占用主写连接或扫删流票据表。
func (s *Service) Logout(ctx context.Context, rawToken string) error {
	clean := strings.TrimSpace(rawToken)
	if !isPlausibleSessionToken(clean) {
		return nil
	}
	tokenHash := core.HashToken(clean)

	// 只读预检确认该会话真实存在且尚未吊销，避免伪造 nxs_ 令牌洪泛阻塞 SQLite 单写连接。
	var revoked int
	readErr := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT revoked FROM admin_sessions WHERE token_hash = ?`,
		tokenHash,
	).Scan(&revoked)
	if errors.Is(readErr, sql.ErrNoRows) {
		return nil
	}
	if readErr != nil {
		return readErr
	}
	if revoked != 0 {
		return nil
	}

	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		affected = 0
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		res, execErr := tx.ExecContext(ctx, `UPDATE admin_sessions SET revoked = 1, revoked_at=? WHERE token_hash = ? AND revoked = 0`, core.UTCNowISO(), tokenHash)
		if execErr != nil {
			return execErr
		}
		n, affErr := res.RowsAffected()
		if affErr != nil {
			return affErr
		}
		// 仅当确实吊销了有效会话时才清理共享流票据表，且合并进同一事务。
		if n > 0 && s.shared() {
			if _, delErr := tx.ExecContext(ctx, `DELETE FROM control_stream_tickets WHERE session_hash = ?`, tokenHash); delErr != nil {
				return delErr
			}
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return commitErr
		}
		affected = n
		return nil
	})
	if err != nil {
		return err
	}
	if affected > 0 {
		s.evictMemoryTicketsBySessionHash(tokenHash, false)
		s.signalRevoked(tokenHash, false)
		prefix := tokenHash
		if len(prefix) > 12 {
			prefix = prefix[:12]
		}
		s.writeAuthAudit(ctx, "auth.logout", prefix, "ok", "管理员主动注销当前登录会话")
	}
	return nil
}

// SessionItem 描述单条脱敏的活跃管理员会话。
type SessionItem struct {
	TokenPrefix string `json:"token_prefix" doc:"脱敏会话哈希前缀"`
	CreatedAt   string `json:"created_at" doc:"创建时间"`
	ExpiresAt   string `json:"expires_at" doc:"到期时间"`
	IsCurrent   bool   `json:"is_current" doc:"是否为当前登录设备会话"`
}

// ListSessions 列出当前所有有效未吊销会话。
func (s *Service) ListSessions(ctx context.Context, currentRawToken string) ([]SessionItem, error) {
	currentHash := core.HashToken(strings.TrimSpace(currentRawToken))
	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT token_hash, created_at, expires_at FROM admin_sessions WHERE revoked = 0 AND expires_at > ? ORDER BY created_at DESC`,
		core.UTCNowISO(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]SessionItem, 0)
	for rows.Next() {
		var h, createdAt, expiresAt string
		if scanErr := rows.Scan(&h, &createdAt, &expiresAt); scanErr != nil {
			return nil, scanErr
		}
		prefix := h
		if len(prefix) > 12 {
			prefix = prefix[:12]
		}
		items = append(items, SessionItem{
			TokenPrefix: prefix,
			CreatedAt:   createdAt,
			ExpiresAt:   expiresAt,
			IsCurrent:   subtle.ConstantTimeCompare([]byte(h), []byte(currentHash)) == 1,
		})
	}
	return items, rows.Err()
}

// verifyCallerSessionTx 在写事务内复核调用方自身会话仍未吊销且未过期，消除鉴权与写提交之间的 TOCTOU 竞态。
// forUpdate=true 用于改密事务（在锁定 admin_auth 后持排他行锁）；forUpdate=false 用于会话吊销事务（持共享行锁防并发互踢归零）。
func (s *Service) verifyCallerSessionTx(ctx context.Context, tx *sql.Tx, tokenHash, nowISO string, forUpdate bool) error {
	query := sqlVerifyCallerSession
	if s.isRealPostgres() {
		if forUpdate {
			query = sqlVerifyCallerSessionPGUpdate
		} else {
			query = sqlVerifyCallerSessionPGShare
		}
	}
	var alive int
	err := tx.QueryRowContext(ctx, query, tokenHash, nowISO).Scan(&alive)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnauthorized
	}
	return err
}

// RevokeSessionByPrefix 按脱敏哈希前缀吊销单个会话（仅接受十六进制字符防通配符注入），并同事务清理该会话未过期共享流票据。
func (s *Service) RevokeSessionByPrefix(ctx context.Context, prefix string) (int64, error) {
	return s.revokeSessionByPrefix(ctx, "", prefix)
}

// RevokeSessionByPrefixWithCaller 在校验调用方自身会话仍存活的同一写事务内，按脱敏哈希前缀吊销指定他端会话。
// 若调用方会话已吊销或已过期，则整体回滚并返回 ErrUnauthorized（映射为 HTTP 401）。
func (s *Service) RevokeSessionByPrefixWithCaller(ctx context.Context, callerRawToken, prefix string) (int64, error) {
	cleanCaller := strings.TrimSpace(callerRawToken)
	if cleanCaller == "" {
		return 0, ErrUnauthorized
	}
	return s.revokeSessionByPrefix(ctx, core.HashToken(cleanCaller), prefix)
}

func (s *Service) revokeSessionByPrefix(ctx context.Context, callerHash, prefix string) (int64, error) {
	clean, err := validateSessionPrefix(prefix)
	if err != nil {
		return 0, err
	}
	var revokedHashes []string
	err = db.RunWithRetry(ctx, 5, func() error {
		revokedHashes = nil
		nowISO := core.UTCNowISO()
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		// 严格按 admin_sessions -> control_stream_tickets 锁序：写事务首步复核调用方会话存活，阻断已失效设备反踢他人。
		if callerHash != "" {
			if verifyErr := s.verifyCallerSessionTx(ctx, tx, callerHash, nowISO, false); verifyErr != nil {
				return verifyErr
			}
		}

		var (
			rows     *sql.Rows
			queryErr error
		)
		if callerHash != "" {
			rows, queryErr = tx.QueryContext(ctx,
				`UPDATE admin_sessions SET revoked = 1, revoked_at=? WHERE revoked = 0 AND expires_at > ? AND token_hash LIKE ? AND token_hash <> ? RETURNING token_hash`,
				nowISO, nowISO, clean+"%", callerHash)
		} else {
			rows, queryErr = tx.QueryContext(ctx,
				`UPDATE admin_sessions SET revoked = 1, revoked_at=? WHERE revoked = 0 AND expires_at > ? AND token_hash LIKE ? RETURNING token_hash`,
				nowISO, nowISO, clean+"%")
		}
		if queryErr != nil {
			return queryErr
		}
		for rows.Next() {
			var h string
			if scanErr := rows.Scan(&h); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			revokedHashes = append(revokedHashes, h)
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return rowsErr
		}

		if s.shared() && len(revokedHashes) > 0 {
			for batch := range slices.Chunk(revokedHashes, 128) {
				placeholders := strings.Repeat("?,", len(batch)-1) + "?"
				args := make([]any, len(batch))
				for i, h := range batch {
					args[i] = h
				}
				if _, delErr := tx.ExecContext(ctx, `DELETE FROM control_stream_tickets WHERE session_hash IN (`+placeholders+`)`, args...); delErr != nil {
					return delErr
				}
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return 0, err
	}
	for _, h := range revokedHashes {
		s.evictMemoryTicketsBySessionHash(h, false)
		s.signalRevoked(h, false)
	}
	return int64(len(revokedHashes)), nil
}

// CleanupStaleSessions 清理已自然过期以及已吊销超过 7 天的历史管理员会话行，保护 7 天吊销审计窗口。
func (s *Service) CleanupStaleSessions(ctx context.Context) (int64, error) {
	return s.CleanupExpiredAndRevokedSessions(ctx, 7*24*time.Hour)
}

// CleanupExpiredAndRevokedSessions 安全清理已自然过期的会话以及已吊销超过指定保留期的历史会话，绝不触碰有效会话。
func (s *Service) CleanupExpiredAndRevokedSessions(ctx context.Context, revokedRetention time.Duration) (int64, error) {
	if s.store == nil || s.store.SQL == nil {
		return 0, nil
	}
	if revokedRetention <= 0 {
		revokedRetention = 7 * 24 * time.Hour
	}
	now := time.Now().UTC()
	nowISO := now.Format("2006-01-02T15:04:05Z")
	revokedCutoff := now.Add(-revokedRetention).Format("2006-01-02T15:04:05Z")
	var affected int64
	err := db.RunWithRetry(ctx, 3, func() error {
		res, execErr := s.store.SQL.ExecContext(
			ctx,
			`DELETE FROM admin_sessions WHERE ((revoked=0 OR revoked_at='') AND expires_at < ?) OR (revoked = 1 AND COALESCE(NULLIF(revoked_at,''),created_at) < ?)`,
			nowISO, revokedCutoff,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	return affected, err
}

// runScheduledSessionCleanupOnce 在分布式互斥锁保护下执行单轮过期/历史吊销会话清理（锁被他机占用时跳过）。
func (s *Service) runScheduledSessionCleanupOnce(ctx context.Context) (int64, bool, error) {
	if s.distLock != nil {
		release, acquired, lockErr := s.distLock.TryLock(ctx, "auth:session_cleanup", 2*time.Minute)
		if lockErr != nil || !acquired {
			return 0, false, lockErr
		}
		defer release()
	}
	affected, err := s.CleanupExpiredAndRevokedSessions(ctx, 7*24*time.Hour)
	return affected, true, err
}

// StartSessionCleanupWorker 后台定期清理已过期与超 7 天已吊销的管理员会话，收到上下文取消时优雅退出。
func (s *Service) StartSessionCleanupWorker(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Hour
	}
	_, _, _ = s.runScheduledSessionCleanupOnce(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _, _ = s.runScheduledSessionCleanupOnce(ctx)
		}
	}
}

// RevokeOtherSessions 吊销除当前会话外的全部其余设备会话，并在同事务内复核调用方会话存活、清理其余会话共享流票据后写入审计日志。
func (s *Service) RevokeOtherSessions(ctx context.Context, currentRawToken string) (int64, error) {
	cleanToken := strings.TrimSpace(currentRawToken)
	if cleanToken == "" {
		return 0, ErrUnauthorized
	}
	keepHash := core.HashToken(cleanToken)
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		affected = 0
		nowISO := core.UTCNowISO()
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		// 严格按 admin_sessions -> control_stream_tickets 锁序：首步校验调用方会话仍存活，阻断并发互踢归零。
		if verifyErr := s.verifyCallerSessionTx(ctx, tx, keepHash, nowISO, false); verifyErr != nil {
			return verifyErr
		}

		res, execErr := tx.ExecContext(ctx,
			`UPDATE admin_sessions SET revoked = 1, revoked_at=? WHERE revoked = 0 AND expires_at > ? AND token_hash <> ?`,
			nowISO, nowISO, keepHash)
		if execErr != nil {
			return execErr
		}
		n, affErr := res.RowsAffected()
		if affErr != nil {
			return affErr
		}
		if s.shared() {
			if _, delErr := tx.ExecContext(ctx, `DELETE FROM control_stream_tickets WHERE session_hash <> ?`, keepHash); delErr != nil {
				return delErr
			}
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return commitErr
		}
		affected = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	s.evictMemoryTicketsBySessionHash(keepHash, true)
	if affected > 0 {
		s.signalRevoked(keepHash, true)
	}
	s.writeAuthAudit(ctx, "auth.sessions_revoked_others", "sessions", "ok", fmt.Sprintf("已一键吊销其余 %d 台设备登录会话", affected))
	return affected, nil
}

// VerifySessionHash 按会话令牌哈希复核会话是否仍有效（未过期、未吊销）。
func (s *Service) VerifySessionHash(ctx context.Context, tokenHash string) (bool, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return false, nil
	}
	return s.verifySessionHash(ctx, tokenHash)
}

// SetSessionRevokedHook 仅在服务装配期注册。事务提交后通知长连接，避免在鉴权前查库或凭 HTTP 状态猜测。
func (s *Service) SetSessionRevokedHook(hook func(string, bool)) { s.onSessionRevoked = hook }
func (s *Service) signalRevoked(hash string, others bool) {
	if s.onSessionRevoked != nil {
		s.onSessionRevoked(hash, others)
	}
}
