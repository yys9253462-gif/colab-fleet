// 包 auth 注册系统探针与管理员鉴权全部强类型 OpenAPI 3.1 接口。
package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// ReadinessProvider 提供系统就绪检查所需的运行态回调。
type ReadinessProvider struct {
	InstanceID     string
	StartedAt      time.Time
	Settings       core.Settings
	Store          *db.Store
	BusPing        func(ctx context.Context) error
	BusKind        string
	IsShuttingDown func() bool
}

// HealthOutput 定义公开存活探针返回结构。
type HealthOutput struct {
	Body struct {
		Status     string `json:"status" doc:"服务存活状态"`
		InstanceID string `json:"instance_id,omitempty" doc:"本次面板启动的公开随机编号，供安装器核对目标实例。"`
		Version    string `json:"version" doc:"程序版本号"`
		Role       string `json:"role" doc:"当前进程角色"`
		Mode       string `json:"mode" doc:"当前运行模式"`
		UptimeSec  int64  `json:"uptime_sec" doc:"已连续运行秒数"`
		CheckedAt  string `json:"checked_at" doc:"检查时间"`
	}
}

// ReadyOutput 定义生产就绪探针返回结构。
type ReadyOutput struct {
	Body struct {
		Status    string            `json:"status" doc:"就绪状态"`
		Ready     bool              `json:"ready" doc:"是否可承接流量"`
		Checks    map[string]string `json:"checks" doc:"分项就绪检查结果"`
		CheckedAt string            `json:"checked_at" doc:"检查时间"`
	}
}

type authHeaderInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
}

type clientSourceContextKey struct{}

// WithClientSource 将经代理头安全清洗后的客户端来源标识注入请求上下文。
func WithClientSource(ctx context.Context, source string) context.Context {
	return context.WithValue(ctx, clientSourceContextKey{}, source)
}

func clientSourceFromCtx(ctx context.Context) string {
	if v, ok := ctx.Value(clientSourceContextKey{}).(string); ok && v != "" {
		return v
	}
	return "unknown"
}

func isPasswordValidationError(err error) bool {
	return errors.Is(err, ErrWeakPassword) || errors.Is(err, ErrPasswordTooLong) || errors.Is(err, ErrInvalidPasswordChars)
}

// RegisterRoutes 向 Huma 注册健康探针与完整管理员认证路由。
func RegisterRoutes(api huma.API, svc *Service, ready ReadinessProvider) {
	instanceID := ready.InstanceID
	if instanceID == "" {
		instanceID = uuid.NewString()
	}
	if svc != nil {
		svc.SetDefaultMode(ready.Settings.Mode)
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-health",
		Method:      http.MethodGet,
		Path:        "/api/health",
		Summary:     "公开存活探针",
		Tags:        []string{"系统探针"},
	}, func(ctx context.Context, _ *struct{}) (*HealthOutput, error) {
		mode := ready.Settings.Mode
		if ready.Store != nil && ready.Store.SQL != nil {
			mode = core.ResolveRuntimeMode(ctx, ready.Store.Reader(), mode)
		}
		out := &HealthOutput{}
		out.Body.Status = "ok"
		out.Body.InstanceID = instanceID
		out.Body.Version = core.Version
		out.Body.Role = string(ready.Settings.Role)
		out.Body.Mode = string(mode)
		out.Body.UptimeSec = int64(time.Since(ready.StartedAt).Seconds())
		out.Body.CheckedAt = core.UTCNowISO()
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "get-ready",
		Method:      http.MethodGet,
		Path:        "/api/ready",
		Summary:     "生产级就绪探针",
		Tags:        []string{"系统探针"},
	}, func(ctx context.Context, _ *struct{}) (*ReadyOutput, error) {
		checks := map[string]string{"database": "ok", "shutdown": "running"}
		isReady := true
		redisFailed := false
		if ready.IsShuttingDown != nil && ready.IsShuttingDown() {
			checks["shutdown"] = "draining"
			isReady = false
		}
		if ready.Store == nil || ready.Store.Ping(ctx) != nil {
			checks["database"] = "error"
			isReady = false
		}
		if ready.BusPing != nil {
			if err := ready.BusPing(ctx); err != nil {
				checks["redis"] = "error"
				redisFailed = true
				isReady = false
			} else if strings.EqualFold(strings.TrimSpace(ready.BusKind), "redis") || strings.TrimSpace(ready.Settings.RedisURL) != "" {
				checks["redis"] = "ok"
			}
		}
		if !isReady {
			if redisFailed {
				return nil, huma.Error503ServiceUnavailable("服务未就绪：Redis 分布式总线连接异常或服务不可用")
			}
			return nil, huma.Error503ServiceUnavailable("服务正在停机排水或数据库连接异常")
		}
		out := &ReadyOutput{}
		out.Body.Status = "ready"
		out.Body.Ready = true
		out.Body.Checks = checks
		out.Body.CheckedAt = core.UTCNowISO()
		return out, nil
	})

	// 空服务或非控制面角色不注册管理员鉴权路由，防止误装配引发空指针崩溃。
	if svc == nil || (ready.Settings.Role != "" && !ready.Settings.HasControl()) {
		return
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-auth-status",
		Method:      http.MethodGet,
		Path:        "/api/auth/status",
		Summary:     "查询初始化状态与当前会话登录态",
		Tags:        []string{"管理员鉴权"},
	}, func(ctx context.Context, input *authHeaderInput) (*struct{ Body AuthStatus }, error) {
		st, err := svc.Status(ctx, ExtractBearerToken(input.Authorization))
		if err != nil {
			return nil, huma.Error500InternalServerError("查询认证状态失败")
		}
		return &struct{ Body AuthStatus }{Body: st}, nil
	})

	type setupInput struct {
		Body struct {
			Password string `json:"password" minLength:"8" maxLength:"128" doc:"首次设置的管理员强口令（至少 8 位）"`
		}
	}
	type loginTokenOutput struct {
		Body struct {
			AccessToken string `json:"access_token" doc:"管理员会话令牌"`
			TokenType   string `json:"token_type" doc:"令牌类型"`
			ExpiresAt   string `json:"expires_at" doc:"令牌到期时间"`
			Mode        string `json:"mode" doc:"当前实时运行模式（live 或 simulation）"`
			SiteTitle   string `json:"site_title" doc:"站点展示标题"`
		}
	}

	huma.Register(api, huma.Operation{
		OperationID: "post-auth-setup",
		Method:      http.MethodPost,
		Path:        "/api/auth/setup",
		Summary:     "首次初始化管理员口令",
		Tags:        []string{"管理员鉴权"},
	}, func(ctx context.Context, input *setupInput) (*loginTokenOutput, error) {
		tok, exp, err := svc.SetupAdmin(ctx, input.Body.Password)
		if err != nil {
			if errors.Is(err, ErrAlreadyInitialized) {
				return nil, huma.Error409Conflict(err.Error())
			}
			if isPasswordValidationError(err) {
				return nil, huma.Error400BadRequest(err.Error())
			}
			return nil, huma.Error500InternalServerError("初始化管理员口令失败")
		}
		mode, siteTitle := svc.PublicMeta(ctx)
		out := &loginTokenOutput{}
		out.Body.AccessToken = tok
		out.Body.TokenType = "bearer"
		out.Body.ExpiresAt = exp
		out.Body.Mode = mode
		out.Body.SiteTitle = siteTitle
		return out, nil
	})

	type loginInput struct {
		Body struct {
			Password string `json:"password" minLength:"1" maxLength:"128" doc:"管理员登录口令"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-auth-login",
		Method:      http.MethodPost,
		Path:        "/api/auth/login",
		Summary:     "管理员口令登录",
		Tags:        []string{"管理员鉴权"},
	}, func(ctx context.Context, input *loginInput) (*loginTokenOutput, error) {
		tok, exp, retrySec, err := svc.Login(ctx, input.Body.Password, clientSourceFromCtx(ctx))
		if err != nil {
			switch {
			case errors.Is(err, ErrRateLimited):
				if retrySec < 1 {
					retrySec = 1
				}
				msg := fmt.Sprintf("登录失败次数过多，请 %d 秒后重试", retrySec)
				return nil, huma.ErrorWithHeaders(
					huma.NewError(http.StatusTooManyRequests, msg),
					http.Header{"Retry-After": []string{strconv.Itoa(retrySec)}},
				)
			case errors.Is(err, ErrRateLimitUnavailable):
				return nil, huma.Error503ServiceUnavailable(ErrRateLimitUnavailable.Error())
			case errors.Is(err, ErrNotInitialized):
				return nil, huma.Error412PreconditionFailed(err.Error())
			case errors.Is(err, ErrInvalidCredentials):
				return nil, huma.Error401Unauthorized(err.Error())
			default:
				return nil, huma.Error500InternalServerError("登录校验异常")
			}
		}
		mode, siteTitle := svc.PublicMeta(ctx)
		out := &loginTokenOutput{}
		out.Body.AccessToken = tok
		out.Body.TokenType = "bearer"
		out.Body.ExpiresAt = exp
		out.Body.Mode = mode
		out.Body.SiteTitle = siteTitle
		return out, nil
	})

	type simpleOkOutput struct {
		Body struct {
			OK      bool   `json:"ok" doc:"操作是否成功"`
			Message string `json:"message" doc:"中文操作回执"`
		}
	}

	huma.Register(api, huma.Operation{
		OperationID: "post-auth-logout",
		Method:      http.MethodPost,
		Path:        "/api/auth/logout",
		Summary:     "注销当前登录会话",
		Tags:        []string{"管理员鉴权"},
	}, func(ctx context.Context, input *authHeaderInput) (*simpleOkOutput, error) {
		raw := ExtractBearerToken(input.Authorization)
		if isPlausibleSessionToken(raw) {
			if err := svc.Logout(ctx, raw); err != nil {
				return nil, huma.Error500InternalServerError("注销当前会话失败")
			}
		}
		out := &simpleOkOutput{}
		out.Body.OK = true
		out.Body.Message = "已安全注销当前会话"
		return out, nil
	})

	type changePwdInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          struct {
			CurrentPassword string `json:"current_password" minLength:"1" maxLength:"128" doc:"当前口令"`
			NewPassword     string `json:"new_password" minLength:"8" maxLength:"128" doc:"新口令（至少 8 位）"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-auth-change-password",
		Method:      http.MethodPost,
		Path:        "/api/auth/change-password",
		Summary:     "修改管理员口令并吊销其余历史会话",
		Description: "当前口令填写错误时返回 400，可以在原会话中修正后重试。登录会话失效时返回 401，连续输错触发防爆破锁定时返回 429。",
		Errors:      []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusTooManyRequests},
		Tags:        []string{"管理员鉴权"},
	}, func(ctx context.Context, input *changePwdInput) (*simpleOkOutput, error) {
		raw, err := MustAuth(ctx, svc, input.Authorization)
		if err != nil {
			return nil, err
		}
		if err := svc.ChangePassword(ctx, input.Body.CurrentPassword, input.Body.NewPassword, raw); err != nil {
			switch {
			case errors.Is(err, ErrRateLimited):
				retrySec := 1
				var rlErr *RateLimitError
				if errors.As(err, &rlErr) && rlErr.RetryAfterSeconds > 0 {
					retrySec = rlErr.RetryAfterSeconds
				}
				msg := fmt.Sprintf("当前口令尝试过多，请 %d 秒后重试", retrySec)
				return nil, huma.ErrorWithHeaders(
					huma.NewError(http.StatusTooManyRequests, msg),
					http.Header{"Retry-After": []string{strconv.Itoa(retrySec)}},
				)
			case errors.Is(err, ErrRateLimitUnavailable):
				return nil, huma.Error503ServiceUnavailable(ErrRateLimitUnavailable.Error())
			case errors.Is(err, ErrUnauthorized):
				return nil, huma.Error401Unauthorized(ErrUnauthorized.Error())
			case errors.Is(err, ErrInvalidCredentials):
				return nil, huma.Error400BadRequest("当前管理员口令不正确，请重新输入")
			case isPasswordValidationError(err):
				return nil, huma.Error400BadRequest(err.Error())
			default:
				return nil, huma.Error500InternalServerError("修改管理员口令失败")
			}
		}
		out := &simpleOkOutput{}
		out.Body.OK = true
		out.Body.Message = "管理员口令已更新，其余历史会话均已失效"
		return out, nil
	})

	type sessionsOutput struct {
		Body struct {
			ServerTime string        `json:"server_time,omitempty" doc:"服务端当前 UTC 时间"`
			Items      []SessionItem `json:"items" doc:"当前有效管理员会话列表"`
			Total      int           `json:"total" doc:"活跃会话总数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-auth-sessions",
		Method:      http.MethodGet,
		Path:        "/api/auth/sessions",
		Summary:     "查看全部活跃登录会话",
		Tags:        []string{"管理员鉴权"},
	}, func(ctx context.Context, input *authHeaderInput) (*sessionsOutput, error) {
		raw, err := MustAuth(ctx, svc, input.Authorization)
		if err != nil {
			return nil, err
		}
		items, err := svc.ListSessions(ctx, raw)
		if err != nil {
			return nil, huma.Error500InternalServerError("读取会话列表失败")
		}
		out := &sessionsOutput{}
		out.Body.ServerTime = core.UTCNowISO()
		out.Body.Items = items
		out.Body.Total = len(items)
		return out, nil
	})

	type revokeOtherOutput struct {
		Body struct {
			RevokedCount int64  `json:"revoked_count" doc:"已吊销其余会话数"`
			Message      string `json:"message" doc:"操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-auth-revoke-others",
		Method:      http.MethodPost,
		Path:        "/api/auth/sessions/revoke-others",
		Summary:     "一键踢出其余全部设备会话",
		Tags:        []string{"管理员鉴权"},
	}, func(ctx context.Context, input *authHeaderInput) (*revokeOtherOutput, error) {
		raw, err := MustAuth(ctx, svc, input.Authorization)
		if err != nil {
			return nil, err
		}
		n, err := svc.RevokeOtherSessions(ctx, raw)
		if err != nil {
			if errors.Is(err, ErrUnauthorized) {
				return nil, huma.Error401Unauthorized(ErrUnauthorized.Error())
			}
			return nil, huma.Error500InternalServerError("吊销其余会话失败")
		}
		out := &revokeOtherOutput{}
		out.Body.RevokedCount = n
		out.Body.Message = "已吊销其余设备登录会话"
		return out, nil
	})

	type streamTicketInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          struct {
			Purpose string `json:"purpose,omitempty" default:"racer_sse" required:"false" doc:"流票据用途（racer_sse 或 workbench_ws，省略时默认 racer_sse）"`
		}
	}
	type streamTicketOutput struct {
		Body struct {
			Ticket     string `json:"ticket" doc:"一次性短时流连接票据"`
			Purpose    string `json:"purpose" doc:"用途标识"`
			ExpiresAt  string `json:"expires_at" doc:"过期时间"`
			TTLSeconds int    `json:"ttl_seconds" doc:"有效秒数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-auth-stream-ticket",
		Method:      http.MethodPost,
		Path:        "/api/auth/stream-ticket",
		Summary:     "签发一次性短时实时流票据",
		Tags:        []string{"管理员鉴权"},
	}, func(ctx context.Context, input *streamTicketInput) (*streamTicketOutput, error) {
		raw, err := MustAuth(ctx, svc, input.Authorization)
		if err != nil {
			return nil, err
		}
		purpose := strings.TrimSpace(input.Body.Purpose)
		if purpose == "" {
			purpose = "racer_sse"
		}
		t, exp, ttl, err := svc.IssueStreamTicketContext(ctx, purpose, raw)
		if err != nil {
			switch {
			case errors.Is(err, ErrInvalidPurpose):
				return nil, huma.Error400BadRequest(err.Error())
			case errors.Is(err, ErrStreamTicketLimitReached):
				return nil, huma.NewError(http.StatusTooManyRequests, err.Error())
			default:
				return nil, huma.Error500InternalServerError("签发实时流票据失败")
			}
		}
		out := &streamTicketOutput{}
		out.Body.Ticket = t
		out.Body.Purpose = purpose
		out.Body.ExpiresAt = exp
		out.Body.TTLSeconds = ttl
		return out, nil
	})

	type lockoutsOutput struct {
		Body struct {
			WindowSeconds int            `json:"window_seconds" doc:"滑动统计窗口秒数"`
			MaxAttempts   int            `json:"max_attempts" doc:"锁定失败次数阈值"`
			Items         []LockoutEntry `json:"items" doc:"脱敏来源锁定列表"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-auth-lockouts",
		Method:      http.MethodGet,
		Path:        "/api/auth/lockouts",
		Summary:     "查看防爆破登录限流态势",
		Tags:        []string{"管理员鉴权"},
	}, func(ctx context.Context, input *authHeaderInput) (*lockoutsOutput, error) {
		if _, err := MustAuth(ctx, svc, input.Authorization); err != nil {
			return nil, err
		}
		items, err := svc.LockoutsSnapshotContext(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("查询防爆破登录限流态势失败")
		}
		out := &lockoutsOutput{}
		out.Body.WindowSeconds = int(loginWindowDuration.Seconds())
		out.Body.MaxAttempts = loginMaxFailures
		out.Body.Items = items
		return out, nil
	})

	type clearLockoutsOutput struct {
		Body struct {
			OK             bool   `json:"ok" doc:"清除是否成功"`
			ClearedSources int    `json:"cleared_sources" doc:"已清除的防爆破限流来源数"`
			Message        string `json:"message" doc:"中文操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-auth-lockouts-clear",
		Method:      http.MethodPost,
		Path:        "/api/auth/lockouts/clear",
		Summary:     "一键清除全部防爆破登录锁定记录",
		Tags:        []string{"管理员鉴权"},
	}, func(ctx context.Context, input *authHeaderInput) (*clearLockoutsOutput, error) {
		if _, err := MustAuth(ctx, svc, input.Authorization); err != nil {
			return nil, err
		}
		cleared, err := svc.ClearAllLockoutsContext(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("清除防爆破登录锁定记录失败")
		}
		msg := fmt.Sprintf("已清除 %d 条防爆破登录锁定记录", cleared)
		if cleared == 0 {
			msg = "当前没有活跃的防爆破登录锁定记录"
		}
		svc.writeAuthAudit(ctx, "auth.lockouts_cleared", "lockouts", "ok", msg)
		out := &clearLockoutsOutput{}
		out.Body.OK = true
		out.Body.ClearedSources = cleared
		out.Body.Message = msg
		return out, nil
	})

	type revokeSingleSessionInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Prefix        string `path:"prefix" minLength:"8" maxLength:"64" doc:"脱敏会话哈希前缀"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "delete-auth-session",
		Method:      http.MethodDelete,
		Path:        "/api/auth/sessions/{prefix}",
		Summary:     "按脱敏前缀吊销指定单台设备登录会话",
		Tags:        []string{"管理员鉴权"},
	}, func(ctx context.Context, input *revokeSingleSessionInput) (*simpleOkOutput, error) {
		raw, err := MustAuth(ctx, svc, input.Authorization)
		if err != nil {
			return nil, err
		}
		cleanPrefix, valErr := validateSessionPrefix(input.Prefix)
		if valErr != nil {
			return nil, huma.Error400BadRequest(valErr.Error())
		}
		currentHash := core.HashToken(raw)
		if strings.HasPrefix(currentHash, cleanPrefix) {
			return nil, huma.Error409Conflict("不能直接踢出当前正在使用的会话，如需退出请点击安全注销")
		}
		affected, err := svc.RevokeSessionByPrefixWithCaller(ctx, raw, cleanPrefix)
		if err != nil {
			if errors.Is(err, ErrUnauthorized) {
				return nil, huma.Error401Unauthorized(ErrUnauthorized.Error())
			}
			if errors.Is(err, errSessionPrefixLength) || errors.Is(err, errSessionPrefixFormat) {
				return nil, huma.Error400BadRequest(err.Error())
			}
			return nil, huma.Error500InternalServerError("吊销指定设备会话失败")
		}
		if affected == 0 {
			return nil, huma.Error404NotFound("未找到匹配的活跃登录会话")
		}
		svc.writeAuthAudit(ctx, "auth.session_revoked", cleanPrefix, "ok", "已吊销指定设备登录会话")
		out := &simpleOkOutput{}
		out.Body.OK = true
		out.Body.Message = "已安全吊销指定设备登录会话"
		return out, nil
	})
}

// MustAuth 供全站各领域接口统一校验管理员会话令牌，未通过直接返回 401。
func MustAuth(ctx context.Context, svc *Service, authHeader string) (string, error) {
	if svc == nil {
		return "", huma.Error500InternalServerError("认证服务未初始化")
	}
	raw := ExtractBearerToken(authHeader)
	if raw == "" {
		return "", huma.Error401Unauthorized(ErrUnauthorized.Error())
	}
	ok, err := svc.VerifySession(ctx, raw)
	if err != nil {
		return "", huma.Error500InternalServerError("核验管理员会话失败")
	}
	if !ok {
		return "", huma.Error401Unauthorized(ErrUnauthorized.Error())
	}
	return raw, nil
}
