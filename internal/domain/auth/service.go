// 包 auth 实现管理员认证、PBKDF2 口令校验、多端会话管控、滑动窗口防爆破限流与一次性短时流票据。
package auth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	loginMaxFailures      = 10
	loginWindowDuration   = 5 * time.Minute
	loginMaxTrackedKeys   = 2048
	streamTicketTTL       = 30 * time.Second
	streamTicketMaxItems  = 2048
	minAdminPasswordChars = 8
)

var (
	// ErrAlreadyInitialized 表示管理员口令已初始化过，禁止重复设置。
	ErrAlreadyInitialized = errors.New("管理员口令已完成初始化，请直接登录")
	// ErrNotInitialized 表示尚未完成首次管理员口令设置。
	ErrNotInitialized = errors.New("系统尚未初始化管理员口令，请先设置初始口令")
	// ErrInvalidCredentials 表示登录口令错误。
	ErrInvalidCredentials = errors.New("管理员口令不正确")
	// ErrWeakPassword 表示口令长度不足。
	ErrWeakPassword = errors.New("管理员口令长度不能少于 8 位")
	// ErrUnauthorized 表示会话令牌无效或已失效。
	ErrUnauthorized = errors.New("会话无效或已过期，请重新登录")
	// ErrRateLimited 表示触发防爆破登录限流。
	ErrRateLimited = errors.New("失败尝试过多，已触发防爆破临时锁定")
	// ErrInvalidPurpose 表示不支持的流票据用途。
	ErrInvalidPurpose = errors.New("不支持的流票据用途，仅允许 racer_sse 或 workbench_ws")

	errSessionPrefixLength = errors.New("会话前缀长度必须为 8 至 64 位")
	errSessionPrefixFormat = errors.New("会话前缀仅允许包含十六进制字符")
)

type streamTicketEntry struct {
	purpose     string
	expiresAt   time.Time
	sessionHash string
}

// Service 承载管理员安全认证与会话生命周期业务。
type Service struct {
	store      *db.Store
	sessionTTL time.Duration

	limitMu  sync.Mutex
	failures map[string][]time.Time

	ticketMu sync.Mutex
	tickets  map[string]streamTicketEntry

	defaultMode core.RuntimeMode
	distLock    bus.DistLock
}

// SetDistLock 注入可选分布式互斥锁，防止多 worker 实例并发重复清理过期管理员会话。
func (s *Service) SetDistLock(lock bus.DistLock) {
	s.distLock = lock
}

// SetDefaultMode 设置当 system_settings 未指定运行模式时的默认回退模式（供认证态与登录接口统一返回）。
func (s *Service) SetDefaultMode(mode core.RuntimeMode) {
	if mode == core.ModeLive || mode == core.ModeSimulation {
		s.defaultMode = mode
	}
}

// PublicMeta 读取面向前端首屏的轻量公开元数据（实时运行模式与站点标题），消除登录前额外的 /api/health 串行往返。
func (s *Service) PublicMeta(ctx context.Context) (mode string, siteTitle string) {
	fallback := s.defaultMode
	if fallback == "" {
		fallback = core.ModeLive
	}
	siteTitle = "星穹算力台"
	if s.store == nil || s.store.SQL == nil {
		return string(fallback), siteTitle
	}
	reader := s.store.Reader()
	mode = string(core.ResolveRuntimeMode(ctx, reader, fallback))
	var rawTitle string
	if err := reader.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'site_title'`).Scan(&rawTitle); err == nil {
		var parsed string
		if json.Unmarshal([]byte(rawTitle), &parsed) == nil && strings.TrimSpace(parsed) != "" {
			siteTitle = strings.TrimSpace(parsed)
		}
	}
	return mode, siteTitle
}

// NewService 创建认证领域服务。
func NewService(store *db.Store, sessionTTLHours int) *Service {
	if sessionTTLHours <= 0 {
		sessionTTLHours = 168
	}
	return &Service{
		store:      store,
		sessionTTL: time.Duration(sessionTTLHours) * time.Hour,
		failures:   make(map[string][]time.Time),
		tickets:    make(map[string]streamTicketEntry),
	}
}

// AuthStatus 描述当前初始化状态与登录态信息。
type AuthStatus struct {
	Initialized          bool   `json:"initialized" doc:"是否已完成首次管理员口令设置"`
	Authenticated        bool   `json:"authenticated" doc:"当前请求是否已通过有效会话认证"`
	UsingDefaultPassword bool   `json:"using_default_password" doc:"是否仍在使用默认初始口令"`
	SessionCount         int    `json:"session_count" doc:"当前活跃有效会话总数（未认证态恒为 0 防泄露）"`
	Version              string `json:"version" doc:"后端程序版本号"`
	Mode                 string `json:"mode" doc:"当前实时运行模式（live 或 simulation）"`
	SiteTitle            string `json:"site_title" doc:"站点展示标题"`
}

// Status 查询初始化态与当前令牌是否有效。
func (s *Service) Status(ctx context.Context, rawToken string) (AuthStatus, error) {
	var initialized bool
	var usingDefault int
	reader := s.store.Reader()
	err := reader.QueryRowContext(ctx, `SELECT using_default_password FROM admin_auth WHERE id = 1`).Scan(&usingDefault)
	if err == nil {
		initialized = true
	} else if !errors.Is(err, sql.ErrNoRows) {
		return AuthStatus{}, fmt.Errorf("查询管理员初始化态失败: %w", err)
	}

	authenticated := false
	if rawToken != "" && initialized {
		authenticated, err = s.VerifySession(ctx, rawToken)
		if err != nil {
			return AuthStatus{}, fmt.Errorf("核验管理员会话失败: %w", err)
		}
	}

	var activeCount int
	if authenticated {
		err = reader.QueryRowContext(
			ctx,
			`SELECT COUNT(1) FROM admin_sessions WHERE revoked = 0 AND expires_at > ?`,
			core.UTCNowISO(),
		).Scan(&activeCount)
		if err != nil {
			return AuthStatus{}, fmt.Errorf("统计有效会话失败: %w", err)
		}
	}
	mode, siteTitle := s.PublicMeta(ctx)

	return AuthStatus{
		Initialized:          initialized,
		Authenticated:        authenticated,
		UsingDefaultPassword: usingDefault == 1,
		SessionCount:         activeCount,
		Version:              core.Version,
		Mode:                 mode,
		SiteTitle:            siteTitle,
	}, nil
}

// SetupAdmin 执行首次管理员口令初始化并签发登录会话。
func (s *Service) SetupAdmin(ctx context.Context, password string) (token string, expiresAt string, err error) {
	clean := strings.TrimSpace(password)
	if utf8.RuneCountInString(clean) < minAdminPasswordChars {
		return "", "", ErrWeakPassword
	}

	var existing int
	if scanErr := s.store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM admin_auth WHERE id = 1`).Scan(&existing); scanErr != nil {
		return "", "", scanErr
	}
	if existing > 0 {
		return "", "", ErrAlreadyInitialized
	}

	hashHex, salt, err := core.HashPassword(password, "")
	if err != nil {
		return "", "", err
	}
	now := core.UTCNowISO()
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		result, execErr := tx.ExecContext(
			ctx,
			`INSERT INTO admin_auth (id, password_hash, password_salt, using_default_password, updated_at)
			 VALUES (1, ?, ?, 0, ?) ON CONFLICT (id) DO NOTHING`,
			hashHex, salt, now,
		)
		if execErr != nil {
			return execErr
		}
		changed, execErr := result.RowsAffected()
		if execErr == nil && changed == 0 {
			return ErrAlreadyInitialized
		}
		if execErr != nil {
			return execErr
		}
		token, expiresAt, execErr = s.insertVerifiedSession(ctx, hashHex, salt, tx.ExecContext)
		if execErr != nil {
			return execErr
		}
		return tx.Commit()
	})
	if err != nil {
		return "", "", fmt.Errorf("保存管理员初始口令和首个会话失败: %w", err)
	}
	return token, expiresAt, nil
}

// Login 校验管理员口令并实施滑动窗口防爆破保护。
func (s *Service) Login(ctx context.Context, password, clientKey string) (token string, expiresAt string, retryAfterSec int, err error) {
	clientKey = normalizeLimitKey(clientKey)
	if retry := s.reserveLoginAttempt(clientKey); retry > 0 {
		return "", "", retry, ErrRateLimited
	}

	var storedHash, storedSalt string
	scanErr := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT password_hash, password_salt FROM admin_auth WHERE id = 1`,
	).Scan(&storedHash, &storedSalt)
	if errors.Is(scanErr, sql.ErrNoRows) {
		s.releaseLoginReservation(clientKey)
		return "", "", 0, ErrNotInitialized
	}
	if scanErr != nil {
		s.releaseLoginReservation(clientKey)
		return "", "", 0, fmt.Errorf("读取管理员口令记录失败: %w", scanErr)
	}

	if !core.VerifyPassword(password, storedHash, storedSalt) {
		// 失败名额已在 reserveLoginAttempt 中预占，这里不再重复记账。
		s.writeAuthAudit(ctx, "auth.login_failed", MaskClientSource(clientKey), "failed", "管理员口令校验未通过")
		if retry := s.CheckRateLimit(clientKey); retry > 0 {
			return "", "", retry, ErrRateLimited
		}
		return "", "", 0, ErrInvalidCredentials
	}

	s.ClearLoginFailures(clientKey)
	tok, exp, err := s.createSession(ctx, storedHash, storedSalt)
	if err == nil {
		// 顺带回收超过 24 小时的过期或已吊销历史会话，防止数据库长期堆积。
		_, _ = s.CleanupStaleSessions(ctx)
	}
	return tok, exp, 0, err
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

	// Do not issue a session against a password that changed after verification.
	query := `INSERT INTO admin_sessions (token_hash, created_at, expires_at, revoked)
		SELECT ?,?,?,0 FROM admin_auth WHERE id=1 AND password_hash=? AND password_salt=?`
	if s.store.Dialect == db.DialectPostgres {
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
	var expiresAt string
	var revoked int
	err := s.store.Reader().QueryRowContext(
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

// Logout 吊销指定会话令牌，同时清理该会话关联的内存流票据并写入安全审计。
// 仅当确实命中一条尚未吊销的真实会话（RowsAffected > 0）时才写审计，彻底杜绝伪造随机 Bearer 淹没审计日志表。
func (s *Service) Logout(ctx context.Context, rawToken string) error {
	clean := strings.TrimSpace(rawToken)
	if clean == "" {
		return nil
	}
	tokenHash := core.HashToken(clean)
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx, `UPDATE admin_sessions SET revoked = 1 WHERE token_hash = ? AND revoked = 0`, tokenHash)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return err
	}
	s.evictTicketsBySessionHash(tokenHash, false)
	if affected > 0 {
		prefix := tokenHash
		if len(prefix) > 12 {
			prefix = prefix[:12]
		}
		s.writeAuthAudit(ctx, "auth.logout", prefix, "ok", "管理员主动注销当前登录会话")
	}
	return nil
}

// ChangePassword 校验旧口令并更新为新口令，同时吊销所有其余历史会话与待消费流票据。
func (s *Service) ChangePassword(ctx context.Context, currentPassword, newPassword, keepRawToken string) error {
	cleanNew := strings.TrimSpace(newPassword)
	if utf8.RuneCountInString(cleanNew) < minAdminPasswordChars {
		return ErrWeakPassword
	}
	var storedHash, storedSalt string
	if err := s.store.SQL.QueryRowContext(ctx, `SELECT password_hash, password_salt FROM admin_auth WHERE id = 1`).Scan(&storedHash, &storedSalt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotInitialized
		}
		return err
	}
	if !core.VerifyPassword(currentPassword, storedHash, storedSalt) {
		return ErrInvalidCredentials
	}

	nextHash, nextSalt, err := core.HashPassword(newPassword, "")
	if err != nil {
		return err
	}
	keepHash := core.HashToken(strings.TrimSpace(keepRawToken))
	nowISO := core.UTCNowISO()

	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		result, execErr := tx.ExecContext(
			ctx,
			`UPDATE admin_auth SET password_hash = ?, password_salt = ?, using_default_password = 0, updated_at = ?
			 WHERE id = 1 AND password_hash = ? AND password_salt = ?`,
			nextHash, nextSalt, nowISO, storedHash, storedSalt,
		)
		if execErr != nil {
			return execErr
		}
		n, execErr := result.RowsAffected()
		if execErr != nil {
			return execErr
		}
		if n == 0 {
			return ErrInvalidCredentials
		}
		if keepHash != "" {
			if _, execErr := tx.ExecContext(ctx, `UPDATE admin_sessions SET revoked = 1 WHERE token_hash <> ?`, keepHash); execErr != nil {
				return execErr
			}
		}
		return tx.Commit()
	})
	if err == nil {
		s.ResetStreamTickets()
	}
	return err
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

// RevokeSessionByPrefix 按脱敏哈希前缀吊销单个会话（仅接受十六进制字符防通配符注入）。
func (s *Service) RevokeSessionByPrefix(ctx context.Context, prefix string) (int64, error) {
	clean := strings.ToLower(strings.TrimSpace(prefix))
	if len(clean) < 8 || len(clean) > 64 {
		return 0, errSessionPrefixLength
	}
	for _, ch := range clean {
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return 0, errSessionPrefixFormat
		}
	}
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx,
			`UPDATE admin_sessions SET revoked = 1 WHERE revoked = 0 AND expires_at > ? AND token_hash LIKE ?`,
			core.UTCNowISO(), clean+"%")
		if execErr != nil {
			return execErr
		}
		affected, execErr = res.RowsAffected()
		return execErr
	})
	return affected, err
}

// CleanupStaleSessions 清理已过期或已吊销超过 24 小时的历史管理员会话行，防数据库膨胀。
func (s *Service) CleanupStaleSessions(ctx context.Context) (int64, error) {
	return s.CleanupExpiredAndRevokedSessions(ctx, 24*time.Hour)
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
			`DELETE FROM admin_sessions WHERE expires_at < ? OR (revoked = 1 AND created_at < ?)`,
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

func (s *Service) writeAuthAudit(ctx context.Context, action, resource, status, detail string) {
	if s.store == nil || s.store.SQL == nil {
		return
	}
	_, _ = s.store.SQL.ExecContext(
		ctx,
		`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
		 VALUES (?, 'admin', ?, ?, ?, ?, '{}', ?)`,
		"aud-"+uuid.NewString()[:12], action, resource, status, detail, core.UTCNowISO(),
	)
}

// RevokeOtherSessions 吊销除当前会话外的全部其余设备会话，同步清理其余会话内存流票据并写入审计日志。
func (s *Service) RevokeOtherSessions(ctx context.Context, currentRawToken string) (int64, error) {
	keepHash := core.HashToken(strings.TrimSpace(currentRawToken))
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx,
			`UPDATE admin_sessions SET revoked = 1 WHERE revoked = 0 AND expires_at > ? AND token_hash <> ?`,
			core.UTCNowISO(), keepHash)
		if execErr != nil {
			return execErr
		}
		affected, execErr = res.RowsAffected()
		return execErr
	})
	if err != nil {
		return 0, err
	}
	s.evictTicketsBySessionHash(keepHash, true)
	s.writeAuthAudit(ctx, "auth.sessions_revoked_others", "sessions", "ok", fmt.Sprintf("已一键吊销其余 %d 台设备登录会话", affected))
	return affected, nil
}

// evictTicketsBySessionHash 清理内存短时流票据：keepOnly=false 仅清目标会话票据；keepOnly=true 清除除目标外其余全部会话票据。
func (s *Service) evictTicketsBySessionHash(targetHash string, keepOnly bool) {
	s.ticketMu.Lock()
	for k, entry := range s.tickets {
		if keepOnly {
			if entry.sessionHash != targetHash {
				delete(s.tickets, k)
			}
		} else {
			if entry.sessionHash == targetHash {
				delete(s.tickets, k)
			}
		}
	}
	s.ticketMu.Unlock()
}

// IssueStreamTicket 签发 30 秒有效、仅可原子单次消费的一次性流票据。
func (s *Service) IssueStreamTicket(purpose, sessionToken string) (ticket string, expiresAt string, ttlSec int, err error) {
	clean := strings.TrimSpace(purpose)
	if clean == "" {
		clean = "racer_sse"
	}
	if clean != "racer_sse" && clean != "workbench_ws" {
		return "", "", 0, ErrInvalidPurpose
	}
	raw, err := core.GenerateStreamTicket()
	if err != nil {
		return "", "", 0, err
	}
	now := time.Now().UTC()
	exp := now.Add(streamTicketTTL)

	s.ticketMu.Lock()
	s.pruneTicketsLocked(now)
	s.tickets[core.HashToken(raw)] = streamTicketEntry{
		purpose:     clean,
		expiresAt:   exp,
		sessionHash: core.HashToken(sessionToken),
	}
	s.ticketMu.Unlock()

	return raw, exp.Format("2006-01-02T15:04:05Z"), int(streamTicketTTL.Seconds()), nil
}

// ConsumeStreamTicket 原子校验并单次销毁短时流票据。
func (s *Service) ConsumeStreamTicket(ctx context.Context, rawTicket, expectedPurpose string) bool {
	clean := strings.TrimSpace(rawTicket)
	if !strings.HasPrefix(clean, "nxt_") {
		return false
	}
	h := core.HashToken(clean)
	now := time.Now().UTC()

	s.ticketMu.Lock()
	entry, ok := s.tickets[h]
	delete(s.tickets, h)
	s.ticketMu.Unlock()
	if !ok {
		return false
	}
	if !entry.expiresAt.After(now) {
		return false
	}
	if expectedPurpose != "" && entry.purpose != expectedPurpose {
		return false
	}
	valid, err := s.verifySessionHash(ctx, entry.sessionHash)
	return err == nil && valid
}

// ConsumeStreamTicketSession 与 ConsumeStreamTicket 相同，额外返回票据所属会话哈希，供长连接在后续操作前复核会话仍有效。
func (s *Service) ConsumeStreamTicketSession(ctx context.Context, rawTicket, expectedPurpose string) (string, bool) {
	clean := strings.TrimSpace(rawTicket)
	if !strings.HasPrefix(clean, "nxt_") {
		return "", false
	}
	h := core.HashToken(clean)
	s.ticketMu.Lock()
	entry, ok := s.tickets[h]
	s.ticketMu.Unlock()
	if !ok || !s.ConsumeStreamTicket(ctx, clean, expectedPurpose) {
		return "", false
	}
	return entry.sessionHash, true
}

// VerifySessionHash 按会话令牌哈希复核会话是否仍有效（未过期、未吊销）。
func (s *Service) VerifySessionHash(ctx context.Context, tokenHash string) (bool, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return false, nil
	}
	return s.verifySessionHash(ctx, tokenHash)
}

// ResetStreamTickets 清空待消费流票据。
func (s *Service) ResetStreamTickets() {
	s.ticketMu.Lock()
	clear(s.tickets)
	s.ticketMu.Unlock()
}

func (s *Service) pruneTicketsLocked(now time.Time) {
	for k, v := range s.tickets {
		if !v.expiresAt.After(now) {
			delete(s.tickets, k)
		}
	}
	if len(s.tickets) > streamTicketMaxItems {
		clear(s.tickets)
	}
}

// CheckRateLimit 检查指定来源是否处于防爆破锁定中，返回建议等待秒数。
func (s *Service) CheckRateLimit(clientKey string) int {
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
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	return s.recordFailureLocked(clientKey, time.Now())
}

// reserveLoginAttempt 在同一把锁内完成"检查锁定 + 预占一次失败名额"，防止并发请求在记账前集体穿过限流检查。
// 返回 >0 表示已锁定（建议等待秒数）；登录成功时由 ClearLoginFailures 清空预占。
func (s *Service) reserveLoginAttempt(clientKey string) int {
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

// ExtractBearerToken 从认证请求头提取令牌原文。
func ExtractBearerToken(headerValue string) string {
	trimmed := strings.TrimSpace(headerValue)
	if len(trimmed) > 7 && strings.EqualFold(trimmed[:7], "Bearer ") {
		return strings.TrimSpace(trimmed[7:])
	}
	return ""
}
