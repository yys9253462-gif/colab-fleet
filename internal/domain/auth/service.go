// 包 auth 实现管理员认证、PBKDF2 口令校验、多端会话管控、滑动窗口防爆破限流与一次性短时流票据。
package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	loginMaxFailures         = 10
	loginWindowDuration      = 5 * time.Minute
	loginMaxTrackedKeys      = 2048
	privilegedMaxTrackedKeys = 256
	defaultPBKDF2WaitTimeout = 5 * time.Second
	streamTicketTTL          = 30 * time.Second
	streamTicketMaxItems     = 2048
	maxStreamTicketBytes     = 128
	minAdminPasswordChars    = 8
	maxAdminPasswordChars    = 128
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
	// ErrPasswordTooLong 表示口令长度超过上限。
	ErrPasswordTooLong = errors.New("管理员口令长度不能超过 128 位")
	// ErrInvalidPasswordChars 表示口令包含非法编码或控制字符。
	ErrInvalidPasswordChars = errors.New("管理员口令须为有效 UTF-8 且不能包含控制字符")
	// ErrUnauthorized 表示会话令牌无效或已失效。
	ErrUnauthorized = errors.New("会话无效或已过期，请重新登录")
	// ErrRateLimited 表示触发防爆破登录限流。
	ErrRateLimited = errors.New("失败尝试过多，已触发防爆破临时锁定")
	// ErrRateLimitUnavailable 表示共享防爆破存储因高并发竞争或异常暂时未能完成记账（失效关闭）。
	ErrRateLimitUnavailable = errors.New("认证防爆破服务暂时繁忙，请稍后重试")
	// ErrInvalidPurpose 表示不支持的流票据用途。
	ErrInvalidPurpose = errors.New("不支持的流票据用途，仅允许 racer_sse 或 workbench_ws")
	// ErrStreamTicketLimitReached 表示待消费流票据数量达到上限。
	ErrStreamTicketLimitReached = errors.New("待使用的流票据过多，请稍后重试")

	errSessionPrefixLength = errors.New("会话前缀长度必须为 8 至 64 位")
	errSessionPrefixFormat = errors.New("会话前缀仅允许包含十六进制字符")
)

// RateLimitError 携带防爆破建议等待秒数的结构化限流错误，支持 errors.Is(err, ErrRateLimited)。
type RateLimitError struct {
	RetryAfterSeconds int
}

func (e *RateLimitError) Error() string {
	if e != nil && e.RetryAfterSeconds > 0 {
		return fmt.Sprintf("失败尝试过多，已触发防爆破临时锁定，请 %d 秒后重试", e.RetryAfterSeconds)
	}
	return ErrRateLimited.Error()
}

func (e *RateLimitError) Unwrap() error {
	return ErrRateLimited
}

func validateAdminPassword(password string, minChars int) error {
	if !utf8.ValidString(password) || strings.IndexFunc(password, unicode.IsControl) >= 0 {
		return ErrInvalidPasswordChars
	}
	if utf8.RuneCountInString(password) > maxAdminPasswordChars {
		return ErrPasswordTooLong
	}
	if utf8.RuneCountInString(strings.TrimSpace(password)) < minChars {
		return ErrWeakPassword
	}
	return nil
}

func validateCurrentPasswordInput(password string) error {
	if !utf8.ValidString(password) || strings.IndexFunc(password, unicode.IsControl) >= 0 {
		return ErrInvalidPasswordChars
	}
	if utf8.RuneCountInString(password) > maxAdminPasswordChars {
		return ErrPasswordTooLong
	}
	return nil
}

// Service 承载管理员安全认证与会话生命周期业务。
type Service struct {
	onSessionRevoked func(hash string, others bool)
	store            *db.Store
	sessionTTL       time.Duration

	revisionMu       sync.Mutex
	lastRevCheckNano atomic.Int64
	limitMu          sync.Mutex
	failures         map[string][]time.Time
	lockedUntil      map[string]time.Time
	privFailures     map[string][]time.Time
	privLockedUntil  map[string]time.Time
	lastAdminRev     string

	lockedCountCacheMu   sync.Mutex
	lockedCountCachedVal int
	lockedCountCachedAt  time.Time

	setupMu              sync.Mutex
	setupSem             chan struct{}
	pbkdf2Sem            chan struct{}
	pbkdf2AcquireTimeout time.Duration

	ticketMu          sync.Mutex
	tickets           map[string]streamTicketEntry
	ticketRevokeEpoch uint64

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

func defaultPBKDF2Concurrency() int {
	n := runtime.GOMAXPROCS(0)
	if n < 2 {
		return 2
	}
	if n > 4 {
		return 4
	}
	return n
}

func (s *Service) acquireSetupSlot(ctx context.Context) (func(), error) {
	s.setupMu.Lock()
	if s.setupSem == nil {
		s.setupSem = make(chan struct{}, 1)
	}
	sem := s.setupSem
	s.setupMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) acquirePBKDF2Slot(ctx context.Context) (func(), error) {
	s.setupMu.Lock()
	if s.pbkdf2Sem == nil {
		s.pbkdf2Sem = make(chan struct{}, defaultPBKDF2Concurrency())
	}
	sem := s.pbkdf2Sem
	timeout := s.pbkdf2AcquireTimeout
	s.setupMu.Unlock()
	if timeout <= 0 {
		timeout = defaultPBKDF2WaitTimeout
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("%w: 口令校验并发队列繁忙", ErrRateLimitUnavailable)
	}
}

// NewService 创建认证领域服务。
func NewService(store *db.Store, sessionTTLHours int) *Service {
	if sessionTTLHours <= 0 {
		sessionTTLHours = 168
	}
	return &Service{
		store:                store,
		sessionTTL:           time.Duration(sessionTTLHours) * time.Hour,
		failures:             make(map[string][]time.Time),
		lockedUntil:          make(map[string]time.Time),
		privFailures:         make(map[string][]time.Time),
		privLockedUntil:      make(map[string]time.Time),
		setupSem:             make(chan struct{}, 1),
		pbkdf2Sem:            make(chan struct{}, defaultPBKDF2Concurrency()),
		pbkdf2AcquireTimeout: defaultPBKDF2WaitTimeout,
		tickets:              make(map[string]streamTicketEntry),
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
	if err := validateAdminPassword(password, minAdminPasswordChars); err != nil {
		return "", "", err
	}

	// 预检改走只读连接池，防止已初始化系统遭遇匿名 /api/auth/setup 洪泛抢占 SQLite 唯一写连接。
	var existing int
	if scanErr := s.store.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM admin_auth WHERE id = 1`).Scan(&existing); scanErr != nil {
		return "", "", scanErr
	}
	if existing > 0 {
		return "", "", ErrAlreadyInitialized
	}

	// 未初始化窗口内串行化首次设密，防止并发匿名请求同时进入高成本 PBKDF2 耗尽 CPU。
	releaseSetup, slotErr := s.acquireSetupSlot(ctx)
	if slotErr != nil {
		return "", "", slotErr
	}
	defer releaseSetup()
	if scanErr := s.store.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM admin_auth WHERE id = 1`).Scan(&existing); scanErr != nil {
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
	s.recordLocalAdminRevision(hashHex, now)
	maskedSource := MaskClientSource(normalizeLimitKey(clientSourceFromCtx(ctx)))
	s.writeAuthAuditWithMeta(ctx, "auth.setup", maskedSource, "ok", "完成管理员初始化", map[string]any{
		"source": maskedSource,
	})
	return token, expiresAt, nil
}

type mainTableSaturatedCtxKey struct{}

// WithMainTableSaturated 标记当前公网登录请求处于主防爆破表高水位保护期：
// 已由外层极低速全局应急令牌桶限速放行，登录校验阶段不得占用最后 32 个回环/改密急救槽，
// 若口令正确仍放行签发会话（杜绝远程合法管理员被永久饿死），若口令错误则记录失败审计并直接返回 429。
func WithMainTableSaturated(ctx context.Context, saturated bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, mainTableSaturatedCtxKey{}, saturated)
}

func isMainTableSaturated(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(mainTableSaturatedCtxKey{}).(bool)
	return v
}

// Login 校验管理员口令并实施滑动窗口防爆破保护。
func (s *Service) Login(ctx context.Context, password, clientKey string) (token string, expiresAt string, retryAfterSec int, err error) {
	clientKey = normalizeLimitKey(clientKey)
	// WithMainTableSaturated 仅由外层守卫在排除了“真直连且无任何转发头的本机回环”之后才注入；
	// 此处严禁再凭 clientKey == 127.0.0.1 豁免，防止未开 TrustProxyHeaders 时携带 X-Forwarded-For 的本机反代流量绕过保护。
	saturatedPublic := isMainTableSaturated(ctx)
	usedPriv := false
	if saturatedPublic {
		// 主表处于满 2016 槽高水位保护期：先核验本来源自身是否已锁定，绝不写主表占用最后 32 个急救槽。
		selfRetry, chkErr := s.checkRateLimitCtx(ctx, clientKey)
		if chkErr != nil {
			return "", "", 0, chkErr
		}
		if selfRetry > 0 {
			return "", "", selfRetry, &RateLimitError{RetryAfterSeconds: selfRetry}
		}
	} else {
		retry, priv, limitErr := s.reserveLoginAttemptTracked(ctx, clientKey)
		if limitErr != nil {
			return "", "", 0, limitErr
		}
		if retry > 0 {
			return "", "", retry, &RateLimitError{RetryAfterSeconds: retry}
		}
		usedPriv = priv
	}

	releaseOnEarlyExit := func(c context.Context) {
		if saturatedPublic {
			return
		}
		s.releaseLoginReservationTracked(c, clientKey, usedPriv)
	}

	var storedHash, storedSalt, updatedAt string
	scanErr := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT password_hash, password_salt, updated_at FROM admin_auth WHERE id = 1`,
	).Scan(&storedHash, &storedSalt, &updatedAt)
	if errors.Is(scanErr, sql.ErrNoRows) {
		releaseOnEarlyExit(ctx)
		return "", "", 0, ErrNotInitialized
	}
	if scanErr != nil {
		releaseOnEarlyExit(ctx)
		return "", "", 0, fmt.Errorf("读取管理员口令记录失败: %w", scanErr)
	}
	s.observeLocalAdminRevision(storedHash, updatedAt)

	// 预检非法控制字符、无效 UTF-8 或超长口令，直接跳过高成本 PBKDF2 并保留失败计次防绕过。
	verified := false
	if validateCurrentPasswordInput(password) == nil {
		releaseHash, slotErr := s.acquirePBKDF2Slot(ctx)
		if slotErr != nil {
			releaseOnEarlyExit(ctx)
			return "", "", 0, slotErr
		}
		verified = core.VerifyPassword(password, storedHash, storedSalt)
		releaseHash()
	}
	if !verified {
		// 失败名额已在 reserveLoginAttemptTracked 中预占，这里不再重复记账，且免去重复同步数据库修订。
		s.writeAuthAudit(ctx, "auth.login_failed", MaskClientSource(clientKey), "failed", "管理员口令校验未通过")
		if saturatedPublic {
			// 高水位保护期内公网错误口令绝不占用急救槽，直接返回 429 防爆破退避。
			return "", "", 60, &RateLimitError{RetryAfterSeconds: 60}
		}
		retry, chkErr := s.checkRateLimitNoSyncCtx(ctx, clientKey)
		if chkErr != nil {
			return "", "", 0, chkErr
		}
		if retry > 0 {
			return "", "", retry, &RateLimitError{RetryAfterSeconds: retry}
		}
		return "", "", 0, ErrInvalidCredentials
	}

	tok, exp, err := s.createSession(ctx, storedHash, storedSalt)
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		releaseOnEarlyExit(cleanup)
		return "", "", 0, err
	}
	// 仅在会话创建落盘成功后再清空失败计数，并移除热路径 24h 清理以保护后台 Worker 的 7 天吊销审计窗口。
	s.ClearLoginFailuresCtx(ctx, clientKey)
	s.writeAuthAudit(ctx, "auth.login", MaskClientSource(clientKey), "ok", "管理员登录成功")
	return tok, exp, 0, nil
}

// ChangePassword 校验旧口令并更新为新口令，同时吊销所有其余历史会话与待消费流票据。
func (s *Service) ChangePassword(ctx context.Context, currentPassword, newPassword, keepRawToken string) error {
	if err := validateCurrentPasswordInput(currentPassword); err != nil {
		return err
	}
	if err := validateAdminPassword(newPassword, minAdminPasswordChars); err != nil {
		return err
	}

	// 先完成防爆破限流预占，再经只读连接查库，避免已锁定来源继续冲击主写连接。
	// 若 2048 主表全被公网攻击源占满、但本来源自身未被锁定且调用方持有有效活跃管理员会话，
	// 切入已认证改密独立预留防爆破池（同样执行 10 次/5 分钟锁定），避免匿名洪泛锁死在会话中的管理员改密。
	source := normalizeLimitKey(clientSourceFromCtx(ctx))
	keepToken := strings.TrimSpace(keepRawToken)
	privKey := ""
	retry, usedLoopbackPriv, limitErr := s.reserveLoginAttemptTracked(ctx, source)
	if limitErr != nil {
		return limitErr
	}
	if retry > 0 {
		selfRetry, selfErr := s.checkRateLimitCtx(ctx, source)
		if selfErr != nil {
			return selfErr
		}
		if selfRetry > 0 || keepToken == "" {
			if selfRetry > 0 {
				retry = selfRetry
			}
			return &RateLimitError{RetryAfterSeconds: retry}
		}
		sessionOK, verifyErr := s.VerifySession(ctx, keepToken)
		if verifyErr != nil {
			return verifyErr
		}
		if !sessionOK {
			return ErrUnauthorized
		}
		privKey = "chgpwd:" + core.HashToken(keepToken)
		privRetry, privErr := s.reservePrivilegedAttemptCtx(ctx, privKey, 0)
		if privErr != nil {
			return privErr
		}
		if privRetry > 0 {
			return &RateLimitError{RetryAfterSeconds: privRetry}
		}
	}
	releaseLimit := func(c context.Context) {
		if privKey != "" {
			s.releasePrivilegedReservationCtx(c, privKey)
			return
		}
		s.releaseLoginReservationTracked(c, source, usedLoopbackPriv)
	}
	checkLimit := func(c context.Context) (int, error) {
		if privKey != "" {
			return s.checkPrivilegedRateLimitCtx(c, privKey)
		}
		return s.checkRateLimitNoSyncCtx(c, source)
	}
	clearLimit := func(c context.Context) {
		if privKey != "" {
			s.clearPrivilegedFailuresCtx(c, privKey)
			return
		}
		s.ClearLoginFailuresCtx(c, source)
	}

	var storedHash, storedSalt, updatedAt string
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT password_hash, password_salt, updated_at FROM admin_auth WHERE id = 1`).Scan(&storedHash, &storedSalt, &updatedAt); err != nil {
		releaseLimit(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotInitialized
		}
		return err
	}
	s.observeLocalAdminRevision(storedHash, updatedAt)
	releaseHash, slotErr := s.acquirePBKDF2Slot(ctx)
	if slotErr != nil {
		releaseLimit(ctx)
		return slotErr
	}
	pwdMatched := core.VerifyPassword(currentPassword, storedHash, storedSalt)
	releaseHash()
	if !pwdMatched {
		s.writeAuthAudit(ctx, "auth.password_failed", MaskClientSource(source), "failed", "当前口令校验失败")
		retry, chkErr := checkLimit(ctx)
		if chkErr != nil {
			return chkErr
		}
		if retry > 0 {
			return &RateLimitError{RetryAfterSeconds: retry}
		}
		return ErrInvalidCredentials
	}

	nextHash, nextSalt, err := core.HashPassword(newPassword, "")
	if err != nil {
		releaseLimit(ctx)
		return err
	}
	keepHash := ""
	if keepToken != "" {
		keepHash = core.HashToken(keepToken)
	}
	var nowISO string
	var revokedSessions int64

	// 仅在提交和修订登记期间互斥。包括驱动异常在内的所有退出路径都释放锁。
	err = func() error {
		if !s.shared() {
			s.revisionMu.Lock()
			defer s.revisionMu.Unlock()
		}
		// 严格保持全局统一锁序：admin_auth -> admin_sessions -> control_stream_tickets（与 RecoverAdminPassword 对齐防 AB-BA 死锁）。
		commitErr := db.RunWithRetry(ctx, 5, func() error {
			revokedSessions = 0
			nowISO = core.UTCNowISO()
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
				// 锁住 admin_auth 后在事务内复核调用方自身会话仍未吊销且未过期，阻断 PBKDF2 窗口内的已失效会话改密并反杀正常会话。
				if verifyErr := s.verifyCallerSessionTx(ctx, tx, keepHash, nowISO, true); verifyErr != nil {
					return verifyErr
				}
				revRes, execErr := tx.ExecContext(ctx, `UPDATE admin_sessions SET revoked = 1, revoked_at=? WHERE revoked = 0 AND token_hash <> ?`, nowISO, keepHash)
				if execErr != nil {
					return execErr
				}
				revokedSessions, _ = revRes.RowsAffected()
			} else {
				revRes, execErr := tx.ExecContext(ctx, `UPDATE admin_sessions SET revoked = 1, revoked_at=? WHERE revoked = 0`, nowISO)
				if execErr != nil {
					return execErr
				}
				revokedSessions, _ = revRes.RowsAffected()
			}
			if s.shared() {
				if _, execErr := tx.ExecContext(ctx, `DELETE FROM control_stream_tickets`); execErr != nil {
					return execErr
				}
			}
			return tx.Commit()
		})
		if commitErr == nil {
			s.recordLocalAdminRevision(nextHash, nowISO)
		}
		return commitErr
	}()
	if err != nil {
		if !errors.Is(err, ErrInvalidCredentials) {
			releaseLimit(ctx)
		}
		return err
	}

	// 仅在改密事务成功提交后再清空失败计数；且不再重复执行 PG 全表删票据，防止误杀提交瞬间新签发的合法流票据。
	clearLimit(ctx)
	s.clearMemoryStreamTickets()
	s.signalRevoked(keepHash, true)
	maskedSource := MaskClientSource(source)
	s.writeAuthAuditWithMeta(ctx, "auth.password_changed", maskedSource, "ok", "已修改管理员口令", map[string]any{
		"source":           maskedSource,
		"revoked_sessions": revokedSessions,
	})
	return nil
}

func (s *Service) writeAuthAudit(ctx context.Context, action, resource, status, detail string) {
	s.writeAuthAuditWithMeta(ctx, action, resource, status, detail, nil)
}

func (s *Service) writeAuthAuditWithMeta(ctx context.Context, action, resource, status, detail string, metadata map[string]any) {
	if s.store == nil || s.store.SQL == nil {
		return
	}
	metaJSON := "{}"
	if len(metadata) > 0 {
		if raw, err := json.Marshal(metadata); err == nil {
			metaJSON = string(raw)
		}
	}
	base := ctx
	if base == nil {
		base = context.Background()
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(base), 3*time.Second)
	defer cancel()
	auditID := "aud-" + uuid.NewString()[:12]
	nowISO := core.UTCNowISO()
	err := db.RunWithRetry(auditCtx, 3, func() error {
		_, execErr := s.store.SQL.ExecContext(
			auditCtx,
			`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			 VALUES (?, 'admin', ?, ?, ?, ?, ?, ?)`,
			auditID, action, resource, status, detail, metaJSON, nowISO,
		)
		return execErr
	})
	if err != nil {
		log.Printf("[星穹二代] 写入认证安全审计失败（动作=%s，资源=%s，状态=%s）：%v", action, resource, status, err)
	}
}

// ExtractBearerToken 从认证请求头提取令牌原文。
func ExtractBearerToken(headerValue string) string {
	trimmed := strings.TrimSpace(headerValue)
	if len(trimmed) > 7 && strings.EqualFold(trimmed[:7], "Bearer ") {
		return strings.TrimSpace(trimmed[7:])
	}
	return ""
}
