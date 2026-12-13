// 包 auth 实现管理员认证、PBKDF2 口令校验、多端会话管控、滑动窗口防爆破限流与一次性短时流票据。
package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	// ErrStreamTicketLimitReached 表示待消费流票据数量达到上限。
	ErrStreamTicketLimitReached = errors.New("待使用的流票据过多，请稍后重试")

	errSessionPrefixLength = errors.New("会话前缀长度必须为 8 至 64 位")
	errSessionPrefixFormat = errors.New("会话前缀仅允许包含十六进制字符")
)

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
		UsingDefaultPassword: authenticated && usingDefault == 1,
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
	s.writeAuthAudit(ctx, "auth.setup", "admin", "ok", "完成管理员初始化")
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
		s.writeAuthAudit(ctx, "auth.login", MaskClientSource(clientKey), "ok", "管理员登录成功")
		// 顺带回收超过 24 小时的过期或已吊销历史会话，防止数据库长期堆积。
		_, _ = s.CleanupStaleSessions(ctx)
	}
	return tok, exp, 0, err
}

// ChangePassword 校验旧口令并更新为新口令，同时吊销所有其余历史会话与待消费流票据。
func (s *Service) ChangePassword(ctx context.Context, currentPassword, newPassword, keepRawToken string) error {
	cleanNew := strings.TrimSpace(newPassword)
	if utf8.RuneCountInString(cleanNew) < minAdminPasswordChars || utf8.RuneCountInString(currentPassword) > 128 || utf8.RuneCountInString(newPassword) > 128 {
		return ErrWeakPassword
	}
	var storedHash, storedSalt string
	if err := s.store.SQL.QueryRowContext(ctx, `SELECT password_hash, password_salt FROM admin_auth WHERE id = 1`).Scan(&storedHash, &storedSalt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotInitialized
		}
		return err
	}
	source := normalizeLimitKey(clientSourceFromCtx(ctx))
	if s.reserveLoginAttempt(source) > 0 {
		return ErrRateLimited
	}
	if !core.VerifyPassword(currentPassword, storedHash, storedSalt) {
		s.writeAuthAudit(ctx, "auth.password_failed", MaskClientSource(source), "failed", "当前口令校验失败")
		return ErrInvalidCredentials
	}

	s.ClearLoginFailures(source)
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
		if s.shared() {
			if _, execErr := tx.ExecContext(ctx, `DELETE FROM control_stream_tickets`); execErr != nil {
				return execErr
			}
		}
		return tx.Commit()
	})
	if err == nil {
		s.ResetStreamTickets()
		s.writeAuthAudit(ctx, "auth.password_changed", "admin", "ok", "已修改管理员口令")
	}
	return err
}

func (s *Service) writeAuthAudit(ctx context.Context, action, resource, status, detail string) {
	if s.store == nil || s.store.SQL == nil {
		return
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_, _ = s.store.SQL.ExecContext(
		auditCtx,
		`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
		 VALUES (?, 'admin', ?, ?, ?, ?, '{}', ?)`,
		"aud-"+uuid.NewString()[:12], action, resource, status, detail, core.UTCNowISO(),
	)
}

// ExtractBearerToken 从认证请求头提取令牌原文。
func ExtractBearerToken(headerValue string) string {
	trimmed := strings.TrimSpace(headerValue)
	if len(trimmed) > 7 && strings.EqualFold(trimmed[:7], "Bearer ") {
		return strings.TrimSpace(trimmed[7:])
	}
	return ""
}
