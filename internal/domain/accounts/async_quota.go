// 包 accounts 实现官方命令行账号的异步抢卡配额项目自动引导、解析优先级、并发单飞去重与管理接口。
package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	// AsyncQuotaStatusReady 表示该账号的谷歌云配额项目已启用并可直接走异步抢卡接口。
	AsyncQuotaStatusReady = "ready"
	// AsyncQuotaStatusTOSRequired 表示该谷歌账号尚未同意谷歌云服务条款，需前往控制台确认后启用。
	AsyncQuotaStatusTOSRequired = "tos_required"
	// AsyncQuotaStatusUnavailable 表示当前配额项目不可用或探测失败，抢卡自动平滑回退旧同步接口。
	AsyncQuotaStatusUnavailable = "unavailable"
	// AsyncQuotaStatusDisabled 表示该账号不适用异步配额项目（非官方命令行账号、存储号或演练模式）。
	AsyncQuotaStatusDisabled = "disabled"

	// AsyncQuotaSourceAuto 表示由自动引导发现或创建的隔离谷歌云配额项目。
	AsyncQuotaSourceAuto = "auto"
	// AsyncQuotaSourceManual 表示由管理员为单个账号显式指定的配额项目。
	AsyncQuotaSourceManual = "manual"
	// AsyncQuotaSourceGlobal 表示来自系统设置全局兜底配置的配额项目。
	AsyncQuotaSourceGlobal = "global"

	// GlobalAsyncQuotaSettingKey 是系统设置表中保存全局兜底谷歌云配额项目的键名。
	GlobalAsyncQuotaSettingKey = "colab_async_quota_project"
	// GoogleCloudConsoleURL 是谷歌云控制台入口地址，用于服务条款确认或项目管理。
	GoogleCloudConsoleURL = "https://console.cloud.google.com/"

	asyncQuotaReadyCooldown       = 12 * time.Hour
	asyncQuotaTOSCooldown         = 6 * time.Hour
	asyncQuotaUnavailableCooldown = 1 * time.Hour
	asyncQuotaTimeoutCooldown     = 5 * time.Minute
	asyncQuotaBackgroundTimeout   = 55 * time.Second
	asyncQuotaDefaultSilentWait   = 1500 * time.Millisecond
)

// AsyncQuotaBootstrapResult 描述底层配额项目引导器返回的探测、建项或服务启用结果。
type AsyncQuotaBootstrapResult struct {
	ProjectID string
	Source    string // "auto" 或 "manual"
	Status    string // ready / tos_required / unavailable / disabled
	Message   string
}

// AsyncQuotaBootstrapper 解耦账号域与底层谷歌云配额项目引导实现，确保本包独立编译与测试。
type AsyncQuotaBootstrapper interface {
	BootstrapCLIQuotaProject(ctx context.Context, accountID, preferredProjectID string) (*AsyncQuotaBootstrapResult, error)
}

// AsyncQuotaSetupInputBody 是管理员手动检测、指定或清空异步抢卡配额项目的请求体。
type AsyncQuotaSetupInputBody struct {
	Action         string `json:"action,omitempty" doc:"操作类型：auto（自动探测并启用，默认）、set（手动指定配额项目）或 clear（清除手动覆盖并恢复自动）"`
	QuotaProjectID string `json:"quota_project_id,omitempty" doc:"当 action 为 set 时必填的谷歌云配额项目编号"`
}

// AsyncQuotaSetupOutputBody 是异步抢卡配额项目引导与配置接口的统一响应体。
type AsyncQuotaSetupOutputBody struct {
	AccountID         string `json:"account_id" doc:"目标账号唯一标识"`
	AsyncQuotaProject string `json:"async_quota_project,omitempty" doc:"当前生效或已配置的谷歌云配额项目编号"`
	AsyncQuotaSource  string `json:"async_quota_source,omitempty" doc:"配额项目来源：auto、manual 或 global"`
	AsyncAPIStatus    string `json:"async_api_status,omitempty" doc:"异步抢卡通道状态：ready、tos_required、unavailable、disabled"`
	AsyncAPIMessage   string `json:"async_api_message,omitempty" doc:"异步抢卡通道最近一次检测或引导说明"`
	AsyncCheckedAt    string `json:"async_checked_at,omitempty" doc:"上次检查异步抢卡通道的时间，UTC"`
	ConsoleURL        string `json:"console_url,omitempty" doc:"谷歌云控制台地址，用于同意服务条款或管理配额项目"`
}

type asyncQuotaFlight struct {
	done       chan struct{}
	preferred  string
	clearMan   bool
	force      bool
	saveManual bool
	out        *AsyncQuotaSetupOutputBody
	err        error
}

type asyncQuotaAccountRow struct {
	alias         string
	cliProfileDir string
	role          string
	status        string
	rightsJSON    string
	publicBinding bool
}

var asyncQuotaProjectIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

// ValidateAsyncQuotaProjectID 严格校验并规范化谷歌云配额项目编号，禁止控制字符与请求头注入。
func ValidateAsyncQuotaProjectID(raw string) (string, error) {
	for _, r := range raw {
		if r < 32 || r == 127 {
			return "", fmt.Errorf("%w：谷歌云配额项目编号不允许包含换行符或控制字符", ErrInvalidInput)
		}
	}
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return "", fmt.Errorf("%w：谷歌云配额项目编号不能为空", ErrInvalidInput)
	}
	if !asyncQuotaProjectIDPattern.MatchString(clean) {
		return "", fmt.Errorf("%w：谷歌云配额项目编号格式无效（须为 6 至 30 位小写字母、数字或连字符，以小写字母开头且不能以连字符结尾）", ErrInvalidInput)
	}
	return clean, nil
}

// SetAsyncQuotaBootstrapper 注册谷歌云配额项目自动引导实现（线程安全）。
func (s *Service) SetAsyncQuotaBootstrapper(b AsyncQuotaBootstrapper) {
	s.asyncQuotaMu.Lock()
	s.asyncQuotaBootstrapper = b
	s.asyncQuotaMu.Unlock()
}

func (s *Service) getAsyncQuotaBootstrapper() AsyncQuotaBootstrapper {
	s.asyncQuotaMu.RLock()
	b := s.asyncQuotaBootstrapper
	s.asyncQuotaMu.RUnlock()
	return b
}

// resolveAsyncQuotaEffective 以统一的三级优先级规则（账号手动覆盖 > 账号自动就绪 > 全局默认兜底）
// 计算账号当前实际生效的配额项目、来源与状态，供调度解析与列表/详情展示共用，确保前后端口径完全一致。
func resolveAsyncQuotaEffective(c entitlementCache, globalProject string) (projectID, source, status string) {
	// 优先级 1：账号显式手动覆盖项目（已就绪或显式落盘且未被标为失效/条款阻塞）。
	if manualID, err := ValidateAsyncQuotaProjectID(c.ManualQuotaProject); err == nil {
		if c.AsyncAPIStatus == "" || c.AsyncAPIStatus == AsyncQuotaStatusReady {
			return manualID, AsyncQuotaSourceManual, AsyncQuotaStatusReady
		}
	}
	// 优先级 2：账号自动发现并验证就绪的配额项目。
	if c.AsyncAPIStatus == AsyncQuotaStatusReady {
		if autoID, err := ValidateAsyncQuotaProjectID(c.AsyncQuotaProject); err == nil {
			src := normalizeAsyncQuotaSource(c.AsyncQuotaSource, AsyncQuotaSourceAuto)
			return autoID, src, AsyncQuotaStatusReady
		}
	}
	// 优先级 3：system_settings 中配置的全局兜底配额项目。
	if validGlobal, err := ValidateAsyncQuotaProjectID(globalProject); err == nil {
		return validGlobal, AsyncQuotaSourceGlobal, AsyncQuotaStatusReady
	}
	return "", "", strings.TrimSpace(c.AsyncAPIStatus)
}

func (a *AccountOut) applyGlobalAsyncQuotaFallback(mode, globalProject string) {
	if a == nil || a.Entitlements == nil || mode != string(core.ModeLive) || a.Role == "storage" {
		return
	}
	if !a.CLIManaged || a.CLIWebOAuth {
		return
	}
	// 若账号自身已经通过手动覆盖或自动发现处于可用就绪态，则优先使用账号独立项目。
	if a.Entitlements.AsyncAPIStatus == AsyncQuotaStatusReady {
		if _, err := ValidateAsyncQuotaProjectID(a.Entitlements.AsyncQuotaProject); err == nil {
			return
		}
	}
	validGlobal, err := ValidateAsyncQuotaProjectID(globalProject)
	if err != nil {
		return
	}
	prevStatus := strings.TrimSpace(a.Entitlements.AsyncAPIStatus)
	prevMsg := strings.TrimSpace(a.Entitlements.AsyncAPIMessage)
	a.Entitlements.AsyncQuotaProject = validGlobal
	a.Entitlements.AsyncQuotaSource = AsyncQuotaSourceGlobal
	a.Entitlements.AsyncAPIStatus = AsyncQuotaStatusReady
	switch prevStatus {
	case AsyncQuotaStatusTOSRequired:
		a.Entitlements.AsyncAPIMessage = "账号独立项目需同意谷歌云服务条款，当前已自动回退使用全局默认配额项目（可在账号中覆盖或同意条款后切回隔离项目）"
	case AsyncQuotaStatusUnavailable:
		if prevMsg != "" {
			a.Entitlements.AsyncAPIMessage = truncateRunes("账号独立项目暂不可用（"+prevMsg+"），当前已自动回退使用全局默认配额项目", 240)
		} else {
			a.Entitlements.AsyncAPIMessage = "账号独立项目暂不可用，当前已自动回退使用全局默认配额项目"
		}
	default:
		a.Entitlements.AsyncAPIMessage = "当前使用全局默认配额项目（可在账号中单独覆盖）"
	}
}

func parseGlobalAsyncQuotaProjectSetting(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == `""` || trimmed == "null" {
		return ""
	}
	var direct string
	if json.Unmarshal([]byte(trimmed), &direct) == nil {
		if valid, err := ValidateAsyncQuotaProjectID(direct); err == nil {
			return valid
		}
		return ""
	}
	var obj struct {
		QuotaProjectID string `json:"quota_project_id"`
		ProjectID      string `json:"project_id"`
		Value          string `json:"value"`
	}
	if json.Unmarshal([]byte(trimmed), &obj) == nil {
		for _, cand := range []string{obj.QuotaProjectID, obj.ProjectID, obj.Value} {
			if valid, err := ValidateAsyncQuotaProjectID(cand); err == nil {
				return valid
			}
		}
		return ""
	}
	if valid, err := ValidateAsyncQuotaProjectID(trimmed); err == nil {
		return valid
	}
	return ""
}

func (s *Service) resolveGlobalAsyncQuotaProject(ctx context.Context, exec sqlExecutor) string {
	if s == nil || exec == nil {
		return ""
	}
	var raw string
	if err := exec.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = ?`, GlobalAsyncQuotaSettingKey).Scan(&raw); err != nil {
		return ""
	}
	return parseGlobalAsyncQuotaProjectSetting(raw)
}

func (s *Service) loadAsyncQuotaAccountRow(ctx context.Context, exec sqlExecutor, accountID string) (*asyncQuotaAccountRow, error) {
	if s == nil || exec == nil {
		return nil, ErrNotFound
	}
	var row asyncQuotaAccountRow
	err := exec.QueryRowContext(
		ctx,
		`SELECT alias, COALESCE(cli_profile_dir, ''), role, status, colab_entitlements, `+publicAccountBindingSQL+`
		 FROM accounts WHERE id = ?`,
		accountID,
	).Scan(&row.alias, &row.cliProfileDir, &row.role, &row.status, &row.rightsJSON, &row.publicBinding)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func asyncQuotaDisabledReason(mode core.RuntimeMode, row *asyncQuotaAccountRow) (bool, string) {
	if mode != core.ModeLive {
		return true, "当前为离线演练模式，未启用云端异步抢卡通道"
	}
	if row == nil || strings.TrimSpace(row.cliProfileDir) == "" {
		return true, "仅官方命令行账号需要配置异步抢卡配额项目"
	}
	if row.publicBinding {
		return true, "该账号已使用站点网页公开异步接口，无需单独配置命令行配额项目"
	}
	if strings.EqualFold(strings.TrimSpace(row.role), "storage") {
		return true, "存储账号不参与显卡抢卡，无需启用异步抢卡通道"
	}
	return false, ""
}

func normalizeAsyncQuotaStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case AsyncQuotaStatusReady:
		return AsyncQuotaStatusReady
	case AsyncQuotaStatusTOSRequired:
		return AsyncQuotaStatusTOSRequired
	case AsyncQuotaStatusUnavailable:
		return AsyncQuotaStatusUnavailable
	case AsyncQuotaStatusDisabled:
		return AsyncQuotaStatusDisabled
	default:
		return AsyncQuotaStatusUnavailable
	}
}

func normalizeAsyncQuotaSource(raw, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case AsyncQuotaSourceAuto:
		return AsyncQuotaSourceAuto
	case AsyncQuotaSourceManual:
		return AsyncQuotaSourceManual
	case AsyncQuotaSourceGlobal:
		return AsyncQuotaSourceGlobal
	default:
		return fallback
	}
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// resetStaleSubscriptionCooldownOnAsyncReady 仅在账号异步配额项目由非就绪态切换为就绪态，
// 或就绪态的配额项目编号发生变更（且新项目编号非空）时，若历史订阅探测状态非 ok，
// 清空订阅探测冷却时间戳以立即刷新真实官方订阅档位；已持续就绪且项目号未变时保留 24 小时冷却。
func resetStaleSubscriptionCooldownOnAsyncReady(c *entitlementCache, prevStatus, prevProject string) {
	if c == nil || c.AsyncAPIStatus != AsyncQuotaStatusReady {
		return
	}
	nextProject := strings.TrimSpace(c.AsyncQuotaProject)
	if nextProject == "" {
		return
	}
	if strings.TrimSpace(prevStatus) == AsyncQuotaStatusReady && strings.TrimSpace(prevProject) == nextProject {
		return
	}
	if strings.TrimSpace(c.SubscriptionStatus) != "ok" {
		c.SubscriptionAttemptedAt = ""
		c.SubscriptionQuotaProject = ""
	}
}

func cloneAsyncQuotaOutput(in *AsyncQuotaSetupOutputBody) *AsyncQuotaSetupOutputBody {
	if in == nil {
		return nil
	}
	cp := *in
	return &cp
}

func buildAsyncQuotaOutput(accountID string, c entitlementCache) *AsyncQuotaSetupOutputBody {
	return &AsyncQuotaSetupOutputBody{
		AccountID:         accountID,
		AsyncQuotaProject: strings.TrimSpace(c.AsyncQuotaProject),
		AsyncQuotaSource:  strings.TrimSpace(c.AsyncQuotaSource),
		AsyncAPIStatus:    strings.TrimSpace(c.AsyncAPIStatus),
		AsyncAPIMessage:   strings.TrimSpace(c.AsyncAPIMessage),
		AsyncCheckedAt:    strings.TrimSpace(c.AsyncCheckedAt),
		ConsoleURL:        GoogleCloudConsoleURL,
	}
}

func (c entitlementCache) asyncQuotaWithinCooldown(now time.Time) bool {
	if until, ok := parseISOUTC(c.AsyncBackoffUntil); ok && now.Before(until) {
		if until.Sub(now) <= 2*asyncQuotaTimeoutCooldown {
			return true
		}
	}
	status := strings.TrimSpace(c.AsyncAPIStatus)
	switch status {
	case AsyncQuotaStatusReady:
		validProj, err := ValidateAsyncQuotaProjectID(c.AsyncQuotaProject)
		if err != nil {
			return false
		}
		if manualProj, mErr := ValidateAsyncQuotaProjectID(c.ManualQuotaProject); mErr == nil && manualProj != validProj {
			return false
		}
		stamp := firstNonEmptyString(c.AsyncAttemptedAt, c.AsyncCheckedAt)
		return recentObservation(stamp, now, asyncQuotaReadyCooldown)
	case AsyncQuotaStatusTOSRequired:
		stamp := firstNonEmptyString(c.AsyncAttemptedAt, c.AsyncCheckedAt)
		return recentObservation(stamp, now, asyncQuotaTOSCooldown)
	case AsyncQuotaStatusUnavailable:
		// 仅使用 AsyncAttemptedAt 控制退避：MarkAccountQuotaProjectStale 会刻意清空它，确保下次立即重引导。
		return recentObservation(c.AsyncAttemptedAt, now, asyncQuotaUnavailableCooldown)
	case "":
		// 首次自动引导若因外部短超时/取消中止，会记录 AsyncAttemptedAt 短退避以防止连续轮次重复建项。
		return recentObservation(c.AsyncAttemptedAt, now, asyncQuotaTimeoutCooldown)
	default:
		return false
	}
}

// ResolveAccountQuotaProject 按「账号手动覆盖 > 账号自动发现就绪 > 全局默认兜底」优先级解析可用配额项目。
// 若未配置任何可用项目，返回空项目编号而不报错，调用方据此平滑回退旧同步接口。
func (s *Service) ResolveAccountQuotaProject(ctx context.Context, accountID string) (projectID, source, status string) {
	if s == nil || s.store == nil || s.store.SQL == nil || strings.TrimSpace(accountID) == "" {
		return "", "", ""
	}
	reader := s.store.Reader()
	row, err := s.loadAsyncQuotaAccountRow(ctx, reader, accountID)
	if err != nil {
		return "", "", ""
	}
	mode := s.ResolveRuntimeMode(ctx)
	if disabled, _ := asyncQuotaDisabledReason(mode, row); disabled {
		return "", "", AsyncQuotaStatusDisabled
	}

	c := decodeEntitlements(row.rightsJSON)
	if pid, src, st := resolveAsyncQuotaEffective(c, ""); pid != "" {
		return pid, src, st
	}
	return resolveAsyncQuotaEffective(c, s.resolveGlobalAsyncQuotaProject(ctx, reader))
}

// EnsureAccountAsyncQuota 为官方命令行账号自动检测并引导异步抢卡配额项目。
// 同账号并发调用通过单飞表合并去重；非强制模式下严格遵循状态冷却退避周期。
func (s *Service) EnsureAccountAsyncQuota(ctx context.Context, accountID string, force bool) (*AsyncQuotaSetupOutputBody, error) {
	if s == nil || s.store == nil || s.store.SQL == nil {
		return nil, ErrNotFound
	}
	row, err := s.loadAsyncQuotaAccountRow(ctx, s.store.Reader(), accountID)
	if err != nil {
		return nil, err
	}
	if disabled, reason := asyncQuotaDisabledReason(s.ResolveRuntimeMode(ctx), row); disabled {
		return &AsyncQuotaSetupOutputBody{
			AccountID:       accountID,
			AsyncAPIStatus:  AsyncQuotaStatusDisabled,
			AsyncAPIMessage: reason,
			ConsoleURL:      GoogleCloudConsoleURL,
		}, nil
	}

	cache := decodeEntitlements(row.rightsJSON)
	if !force && cache.asyncQuotaWithinCooldown(s.now()) {
		return buildAsyncQuotaOutput(accountID, cache), nil
	}

	preferred := ""
	fromPendingAuto := false
	if manualID, mErr := ValidateAsyncQuotaProjectID(cache.ManualQuotaProject); mErr == nil {
		preferred = manualID
	} else if pendingID, pErr := ValidateAsyncQuotaProjectID(cache.PendingAutoQuotaProject); pErr == nil {
		preferred = pendingID
		fromPendingAuto = true
	}
	return s.runAsyncQuotaBootstrap(ctx, accountID, preferred, force, false, false, fromPendingAuto)
}

// SetupAccountAsyncQuota 供管理员界面执行自动探测（auto）、手动指定（set）或清除恢复自动（clear）。
func (s *Service) SetupAccountAsyncQuota(ctx context.Context, accountID string, input AsyncQuotaSetupInputBody, actor string) (*AsyncQuotaSetupOutputBody, error) {
	if s == nil || s.store == nil || s.store.SQL == nil {
		return nil, ErrNotFound
	}
	action := strings.ToLower(strings.TrimSpace(input.Action))
	if action == "" {
		action = "auto"
	}
	switch action {
	case "auto", "set", "clear":
	default:
		return nil, fmt.Errorf("%w：不支持的配额项目操作类型 %q（仅支持 auto、set 或 clear）", ErrInvalidInput, input.Action)
	}

	var manualProject string
	if action == "set" {
		cleanID, err := ValidateAsyncQuotaProjectID(input.QuotaProjectID)
		if err != nil {
			return nil, err
		}
		manualProject = cleanID
	}

	row, err := s.loadAsyncQuotaAccountRow(ctx, s.store.Reader(), accountID)
	if err != nil {
		return nil, err
	}
	if disabled, reason := asyncQuotaDisabledReason(s.ResolveRuntimeMode(ctx), row); disabled {
		return &AsyncQuotaSetupOutputBody{
			AccountID:       accountID,
			AsyncAPIStatus:  AsyncQuotaStatusDisabled,
			AsyncAPIMessage: reason,
			ConsoleURL:      GoogleCloudConsoleURL,
		}, nil
	}

	switch action {
	case "set":
		bootstrapper := s.getAsyncQuotaBootstrapper()
		if bootstrapper == nil {
			updated, err := s.mutateAccountAsyncQuotaCache(ctx, accountID, func(c *entitlementCache) {
				prevStatus := strings.TrimSpace(c.AsyncAPIStatus)
				prevProject := strings.TrimSpace(c.AsyncQuotaProject)
				c.ManualQuotaProject = manualProject
				c.AsyncQuotaProject = manualProject
				c.AsyncQuotaSource = AsyncQuotaSourceManual
				c.AsyncAPIStatus = AsyncQuotaStatusReady
				c.AsyncAPIMessage = "已保存手动配额项目，将在运行期按需校验启用"
				c.AsyncCheckedAt = ""
				c.AsyncAttemptedAt = ""
				c.AsyncBackoffUntil = ""
				c.PendingAutoQuotaProject = ""
				resetStaleSubscriptionCooldownOnAsyncReady(c, prevStatus, prevProject)
			})
			if err != nil {
				return nil, err
			}
			out := buildAsyncQuotaOutput(accountID, updated)
			s.writeAuditLog(ctx, actor, "account.async_quota_setup", accountID, "ok",
				fmt.Sprintf("为账号「%s」手动配置异步抢卡配额项目 %s", row.alias, manualProject),
				map[string]any{"action": action, "project_id": manualProject, "status": out.AsyncAPIStatus})
			return out, nil
		}
		out, err := s.runAsyncQuotaBootstrap(ctx, accountID, manualProject, true, false, true, false)
		s.auditAsyncQuotaSetup(ctx, actor, accountID, row.alias, action, out, err)
		return out, err

	case "clear":
		// 将清空写库与后续自动重建统一纳入同账号 asyncQuotaFlights 单飞互斥，
		// 杜绝在途旧引导尚未落库时抢在清空之后反写覆盖，也避免清空与重启间隙被并发插队。
		out, err := s.runAsyncQuotaClearExclusive(ctx, accountID, row.rightsJSON)
		s.auditAsyncQuotaSetup(ctx, actor, accountID, row.alias, action, out, err)
		return out, err

	default: // "auto"
		if s.getAsyncQuotaBootstrapper() == nil {
			// 引导器未就绪时不清空管理员已显式配置的 ManualQuotaProject，仅返回当前可用态或回退提示。
			cache := decodeEntitlements(row.rightsJSON)
			if manualID, mErr := ValidateAsyncQuotaProjectID(cache.ManualQuotaProject); mErr == nil {
				out := &AsyncQuotaSetupOutputBody{
					AccountID:         accountID,
					AsyncQuotaProject: manualID,
					AsyncQuotaSource:  AsyncQuotaSourceManual,
					AsyncAPIStatus:    AsyncQuotaStatusReady,
					AsyncAPIMessage:   "异步引导器尚未就绪，已保留当前手动配额项目",
					AsyncCheckedAt:    strings.TrimSpace(cache.AsyncCheckedAt),
					ConsoleURL:        GoogleCloudConsoleURL,
				}
				s.auditAsyncQuotaSetup(ctx, actor, accountID, row.alias, action, out, nil)
				return out, nil
			}
			out := &AsyncQuotaSetupOutputBody{
				AccountID:       accountID,
				AsyncAPIStatus:  AsyncQuotaStatusUnavailable,
				AsyncAPIMessage: "异步配额项目引导器尚未就绪，暂走同步抢卡通道",
				ConsoleURL:      GoogleCloudConsoleURL,
			}
			if globalID := s.resolveGlobalAsyncQuotaProject(ctx, s.store.Reader()); globalID != "" {
				out.AsyncQuotaProject = globalID
				out.AsyncQuotaSource = AsyncQuotaSourceGlobal
				out.AsyncAPIStatus = AsyncQuotaStatusReady
				out.AsyncAPIMessage = "异步引导器尚未就绪，当前使用全局默认配额项目"
			}
			s.auditAsyncQuotaSetup(ctx, actor, accountID, row.alias, action, out, nil)
			return out, nil
		}
		cache := decodeEntitlements(row.rightsJSON)
		preferred := ""
		fromPendingAuto := false
		if pendingID, pErr := ValidateAsyncQuotaProjectID(cache.PendingAutoQuotaProject); pErr == nil {
			preferred = pendingID
			fromPendingAuto = true
		}
		out, err := s.runAsyncQuotaBootstrap(ctx, accountID, preferred, true, true, false, fromPendingAuto)
		s.auditAsyncQuotaSetup(ctx, actor, accountID, row.alias, action, out, err)
		return out, err
	}
}

func (s *Service) auditAsyncQuotaSetup(ctx context.Context, actor, accountID, alias, action string, out *AsyncQuotaSetupOutputBody, callErr error) {
	status := "ok"
	meta := map[string]any{"action": action}
	detail := fmt.Sprintf("调整账号「%s」异步抢卡配额项目（%s）", alias, action)
	if out != nil {
		meta["status"] = out.AsyncAPIStatus
		if out.AsyncQuotaProject != "" {
			meta["project_id"] = out.AsyncQuotaProject
		}
		if out.AsyncQuotaSource != "" {
			meta["source"] = out.AsyncQuotaSource
		}
		if out.AsyncAPIStatus == AsyncQuotaStatusUnavailable || out.AsyncAPIStatus == AsyncQuotaStatusTOSRequired {
			status = "warning"
		}
	}
	if callErr != nil {
		status = "failed"
		meta["error"] = truncateRunes(colab.RedactSecrets(callErr.Error()), 200)
	}
	s.writeAuditLog(ctx, actor, "account.async_quota_setup", accountID, status, detail, meta)
}

// MarkAccountQuotaProjectStale 在抢卡运行期遭遇配额项目 403/失效降级时标记缓存失效并清空退避时钟，
// 保留手动覆盖项目编号但清空就绪标记，使下一次引导立即尝试重新验证或启用服务。
func (s *Service) MarkAccountQuotaProjectStale(ctx context.Context, accountID, reason string) {
	s.MarkAccountQuotaProjectStaleForProject(ctx, accountID, "", reason)
}

// MarkAccountQuotaProjectStaleForProject 按触发降级的具体配额项目编号精准标记失效：
// 若管理员已显式指定与 staleProjectID 不同的 ManualQuotaProject、当前已切换至其他项目，
// 或报错来源于全局兜底项目（非账号自身项目），则严禁覆盖或屏蔽管理员显式 ManualQuotaProject。
func (s *Service) MarkAccountQuotaProjectStaleForProject(ctx context.Context, accountID, staleProjectID, reason string) {
	if s == nil || s.store == nil || s.store.SQL == nil || strings.TrimSpace(accountID) == "" {
		return
	}
	cleanStale := strings.TrimSpace(staleProjectID)
	msg := strings.TrimSpace(colab.RedactSecrets(reason))
	if msg == "" {
		msg = "配额项目暂不可用（谷歌返回服务未启用或权限不足），已自动降级回退同步通道并等待下次重新引导"
	} else {
		msg = truncateRunes(msg, 240)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	globalProj := ""
	if cleanStale != "" {
		globalProj = s.resolveGlobalAsyncQuotaProject(writeCtx, s.store.Reader())
	}
	stamp := formatISOUTC(s.now())
	if _, err := s.mutateAccountAsyncQuotaCache(writeCtx, accountID, func(c *entitlementCache) {
		if cleanStale != "" {
			// 保护管理员显式手动配额项目：仅当报错项目确为当前手动项目本身时才允许标记失效。
			if manualID, mErr := ValidateAsyncQuotaProjectID(c.ManualQuotaProject); mErr == nil && manualID != cleanStale {
				return
			}
			effProj, effSrc, _ := resolveAsyncQuotaEffective(*c, globalProj)
			if effProj == "" || effProj != cleanStale || effSrc == AsyncQuotaSourceGlobal {
				return
			}
		}
		// 保留 c.ManualQuotaProject，清空就绪项目编号、来源与退避时间戳，确保下次立即重新引导。
		c.AsyncQuotaProject = ""
		c.AsyncQuotaSource = ""
		c.AsyncAPIStatus = AsyncQuotaStatusUnavailable
		c.AsyncAPIMessage = msg
		c.AsyncCheckedAt = stamp
		c.AsyncAttemptedAt = ""
		c.AsyncBackoffUntil = ""
	}); err != nil && !errors.Is(err, ErrNotFound) {
		slog.Warn("标记账号异步配额项目失效时落库失败", "account_id", accountID, "error", colab.RedactSecrets(err.Error()))
	}
}

func (s *Service) shutdownAsyncQuotaBackground() {
	if s == nil {
		return
	}
	s.asyncQuotaBgMu.Lock()
	s.asyncQuotaBgClosed = true
	cancel := s.asyncQuotaBgCancel
	s.asyncQuotaBgMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.asyncQuotaBgWG.Wait()
}

// maybeSilentEnsureAsyncQuota 在同步/权益刷新完成后以异步非阻塞方式触发配额项目引导：
// 后台协程脱离单次同步请求上下文，使用与抢卡懒引导一致的 35 秒完整预算执行，
// 前台仅温和等待极短窗口以便快路径即时呈现，慢路径立即放行且绝不取消后台任务、绝不写入 5 分钟退避阻塞抢卡懒引导。
func (s *Service) maybeSilentEnsureAsyncQuota(ctx context.Context, accountID string) {
	if s == nil || s.getAsyncQuotaBootstrapper() == nil || ctx.Err() != nil {
		return
	}
	cleanID := strings.TrimSpace(accountID)
	if cleanID == "" {
		return
	}
	// 快速预检禁用态与冷却态，已在冷却期内无需起后台协程。
	if row, err := s.loadAsyncQuotaAccountRow(ctx, s.store.Reader(), cleanID); err != nil {
		return
	} else if disabled, _ := asyncQuotaDisabledReason(s.ResolveRuntimeMode(ctx), row); disabled {
		return
	} else if decodeEntitlements(row.rightsJSON).asyncQuotaWithinCooldown(s.now()) {
		return
	}

	s.asyncQuotaBgMu.Lock()
	if s.asyncQuotaBgClosed {
		s.asyncQuotaBgMu.Unlock()
		return
	}
	if s.asyncQuotaBgDone == nil {
		s.asyncQuotaBgDone = make(map[string]chan struct{})
	}
	done, running := s.asyncQuotaBgDone[cleanID]
	if !running {
		done = make(chan struct{})
		s.asyncQuotaBgDone[cleanID] = done
		baseCtx := s.asyncQuotaBgCtx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		s.asyncQuotaBgWG.Add(1)
		go func() {
			defer func() {
				s.asyncQuotaBgMu.Lock()
				if s.asyncQuotaBgDone[cleanID] == done {
					delete(s.asyncQuotaBgDone, cleanID)
				}
				s.asyncQuotaBgMu.Unlock()
				close(done)
				s.asyncQuotaBgWG.Done()
			}()
			bgCtx, cancel := context.WithTimeout(baseCtx, asyncQuotaBackgroundTimeout)
			defer cancel()
			if _, err := s.EnsureAccountAsyncQuota(bgCtx, cleanID, false); err != nil && bgCtx.Err() == nil {
				slog.Warn("官方命令行账号后台静默引导异步配额项目暂未完成，将在下次同步重试",
					"account_id", cleanID,
					"error", colab.RedactSecrets(err.Error()),
				)
			}
		}()
	}
	waitBudget := s.asyncQuotaSilentWait
	if waitBudget <= 0 {
		waitBudget = asyncQuotaDefaultSilentWait
	}
	s.asyncQuotaBgMu.Unlock()

	// 若调用方上下文剩余时间不足，为后续收尾读库留出安全余量，直接 0 阻塞交由后台 35 秒协程完成。
	if dl, ok := ctx.Deadline(); ok {
		const tailReserve = 2 * time.Second
		rem := time.Until(dl) - tailReserve
		if rem <= 0 {
			return
		}
		if rem < waitBudget {
			waitBudget = rem
		}
	}

	timer := time.NewTimer(waitBudget)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (s *Service) runAsyncQuotaBootstrap(
	ctx context.Context,
	accountID string,
	preferred string,
	force bool,
	clearManual bool,
	saveManual bool,
	fromPendingAuto bool,
) (*AsyncQuotaSetupOutputBody, error) {
	bootstrapper := s.getAsyncQuotaBootstrapper()
	if bootstrapper == nil {
		row, err := s.loadAsyncQuotaAccountRow(ctx, s.store.Reader(), accountID)
		if err != nil {
			return nil, err
		}
		c := decodeEntitlements(row.rightsJSON)
		if c.AsyncAPIStatus == AsyncQuotaStatusReady && c.AsyncQuotaProject != "" {
			return buildAsyncQuotaOutput(accountID, c), nil
		}
		if globalID := s.resolveGlobalAsyncQuotaProject(ctx, s.store.Reader()); globalID != "" {
			return &AsyncQuotaSetupOutputBody{
				AccountID:         accountID,
				AsyncQuotaProject: globalID,
				AsyncQuotaSource:  AsyncQuotaSourceGlobal,
				AsyncAPIStatus:    AsyncQuotaStatusReady,
				AsyncAPIMessage:   "异步引导器尚未就绪，当前使用全局默认配额项目",
				ConsoleURL:        GoogleCloudConsoleURL,
			}, nil
		}
		return &AsyncQuotaSetupOutputBody{
			AccountID:         accountID,
			AsyncQuotaProject: strings.TrimSpace(c.AsyncQuotaProject),
			AsyncQuotaSource:  strings.TrimSpace(c.AsyncQuotaSource),
			AsyncAPIStatus:    AsyncQuotaStatusUnavailable,
			AsyncAPIMessage:   "异步配额项目引导器尚未就绪，暂走同步抢卡通道",
			AsyncCheckedAt:    strings.TrimSpace(c.AsyncCheckedAt),
			ConsoleURL:        GoogleCloudConsoleURL,
		}, nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.asyncQuotaFlightMu.Lock()
		if s.asyncQuotaFlights == nil {
			s.asyncQuotaFlights = make(map[string]*asyncQuotaFlight)
		}
		if existing, ok := s.asyncQuotaFlights[accountID]; ok {
			s.asyncQuotaFlightMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-existing.done:
			}
			// 仅当在途单飞与当前意图完全兼容（不吞掉并发强制刷新 force=true 或手动落库 saveManual=true）
			// 且非他人上下文取消导致时，才复用结果实现并发去重。
			sameIntent := existing.preferred == preferred &&
				existing.clearMan == clearManual &&
				(!force || existing.force) &&
				(!saveManual || existing.saveManual)
			otherCtxCancel := (errors.Is(existing.err, context.Canceled) || errors.Is(existing.err, context.DeadlineExceeded)) && ctx.Err() == nil
			if sameIntent && !otherCtxCancel {
				return cloneAsyncQuotaOutput(existing.out), existing.err
			}
			continue
		}
		flight := &asyncQuotaFlight{
			done:       make(chan struct{}),
			preferred:  preferred,
			clearMan:   clearManual,
			force:      force,
			saveManual: saveManual,
		}
		s.asyncQuotaFlights[accountID] = flight
		s.asyncQuotaFlightMu.Unlock()

		var out *AsyncQuotaSetupOutputBody
		var runErr error
		func() {
			defer func() {
				flight.out = out
				flight.err = runErr
				s.asyncQuotaFlightMu.Lock()
				if s.asyncQuotaFlights[accountID] == flight {
					delete(s.asyncQuotaFlights, accountID)
				}
				s.asyncQuotaFlightMu.Unlock()
				close(flight.done)
			}()
			out, runErr = s.executeAsyncQuotaBootstrap(ctx, bootstrapper, accountID, preferred, force, clearManual, saveManual, fromPendingAuto)
		}()
		return cloneAsyncQuotaOutput(out), runErr
	}
}

// runAsyncQuotaClearExclusive 在同账号 asyncQuotaFlights 单飞独占槽位内先排空任何在途旧引导，
// 再执行清空写库与后续自动重建，彻底杜绝旧引导在清空后反写覆盖或并发插队竞态。
func (s *Service) runAsyncQuotaClearExclusive(ctx context.Context, accountID, priorRightsJSON string) (*AsyncQuotaSetupOutputBody, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.asyncQuotaFlightMu.Lock()
		if s.asyncQuotaFlights == nil {
			s.asyncQuotaFlights = make(map[string]*asyncQuotaFlight)
		}
		if existing, ok := s.asyncQuotaFlights[accountID]; ok {
			s.asyncQuotaFlightMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-existing.done:
			}
			continue
		}
		bootstrapper := s.getAsyncQuotaBootstrapper()
		flight := &asyncQuotaFlight{
			done:       make(chan struct{}),
			clearMan:   true,
			force:      true,
			saveManual: false,
		}
		s.asyncQuotaFlights[accountID] = flight
		s.asyncQuotaFlightMu.Unlock()

		var out *AsyncQuotaSetupOutputBody
		var runErr error
		func() {
			defer func() {
				flight.out = out
				flight.err = runErr
				s.asyncQuotaFlightMu.Lock()
				if s.asyncQuotaFlights[accountID] == flight {
					delete(s.asyncQuotaFlights, accountID)
				}
				s.asyncQuotaFlightMu.Unlock()
				close(flight.done)
			}()
			latestPending := decodeEntitlements(priorRightsJSON).PendingAutoQuotaProject
			if _, err := s.mutateAccountAsyncQuotaCache(ctx, accountID, func(c *entitlementCache) {
				if strings.TrimSpace(c.PendingAutoQuotaProject) != "" {
					latestPending = c.PendingAutoQuotaProject
				}
				c.ManualQuotaProject = ""
				c.AsyncQuotaProject = ""
				c.AsyncQuotaSource = ""
				c.AsyncAPIStatus = ""
				c.AsyncAPIMessage = ""
				c.AsyncCheckedAt = ""
				c.AsyncAttemptedAt = ""
				c.AsyncBackoffUntil = ""
				c.PendingAutoQuotaProject = ""
			}); err != nil {
				runErr = err
				return
			}
			if bootstrapper == nil {
				res := &AsyncQuotaSetupOutputBody{
					AccountID:       accountID,
					AsyncAPIMessage: "已清除手动配额项目，已恢复自动模式",
					ConsoleURL:      GoogleCloudConsoleURL,
				}
				if globalID := s.resolveGlobalAsyncQuotaProject(ctx, s.store.Reader()); globalID != "" {
					res.AsyncQuotaProject = globalID
					res.AsyncQuotaSource = AsyncQuotaSourceGlobal
					res.AsyncAPIStatus = AsyncQuotaStatusReady
					res.AsyncAPIMessage = "已清除手动配额项目，当前回退使用全局默认配额项目"
				}
				out = res
				return
			}
			preferred := ""
			fromPendingAuto := false
			if pendingID, pErr := ValidateAsyncQuotaProjectID(latestPending); pErr == nil {
				preferred = pendingID
				fromPendingAuto = true
			}
			out, runErr = s.executeAsyncQuotaBootstrap(ctx, bootstrapper, accountID, preferred, true, true, false, fromPendingAuto)
		}()
		return cloneAsyncQuotaOutput(out), runErr
	}
}

func (s *Service) executeAsyncQuotaBootstrap(
	ctx context.Context,
	bootstrapper AsyncQuotaBootstrapper,
	accountID string,
	preferred string,
	force bool,
	clearManual bool,
	saveManual bool,
	fromPendingAuto bool,
) (*AsyncQuotaSetupOutputBody, error) {
	// 拿到单飞槽位后再复核一次数据库状态，避免上一轮刚刚落库后重复打谷歌接口。
	row, err := s.loadAsyncQuotaAccountRow(ctx, s.store.Reader(), accountID)
	if err != nil {
		return nil, err
	}
	if disabled, reason := asyncQuotaDisabledReason(s.ResolveRuntimeMode(ctx), row); disabled {
		return &AsyncQuotaSetupOutputBody{
			AccountID:       accountID,
			AsyncAPIStatus:  AsyncQuotaStatusDisabled,
			AsyncAPIMessage: reason,
			ConsoleURL:      GoogleCloudConsoleURL,
		}, nil
	}
	current := decodeEntitlements(row.rightsJSON)
	if !force && current.asyncQuotaWithinCooldown(s.now()) {
		return buildAsyncQuotaOutput(accountID, current), nil
	}

	res, callErr := bootstrapper.BootstrapCLIQuotaProject(ctx, accountID, preferred)
	returnedPID := ""
	if res != nil {
		if validPID, vErr := ValidateAsyncQuotaProjectID(res.ProjectID); vErr == nil {
			returnedPID = validPID
		}
	}
	if callErr != nil && (errors.Is(callErr, context.Canceled) || errors.Is(callErr, context.DeadlineExceeded)) && ctx.Err() != nil {
		// 外部短超时或上下文取消放弃时，在不覆盖既有有效状态与项目的前提下写入短退避窗口，
		// 若底层已回传新建项目编号则同步记入 PendingAutoQuotaProject，避免后续重复建出孤儿空项目。
		backoffNow := s.now()
		backoffStamp := formatISOUTC(backoffNow)
		backoffUntil := formatISOUTC(backoffNow.Add(asyncQuotaTimeoutCooldown))
		backoffCtx, backoffCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		_, _ = s.mutateAccountAsyncQuotaCache(backoffCtx, accountID, func(c *entitlementCache) {
			c.AsyncBackoffUntil = backoffUntil
			if strings.TrimSpace(c.AsyncAPIStatus) == "" {
				c.AsyncAttemptedAt = backoffStamp
			}
			if !saveManual && returnedPID != "" {
				c.PendingAutoQuotaProject = returnedPID
			}
		})
		backoffCancel()
		return nil, callErr
	}

	now := s.now()
	stamp := formatISOUTC(now)
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	var updated entitlementCache
	if callErr != nil {
		safeErr := truncateRunes(strings.TrimSpace(colab.RedactSecrets(callErr.Error())), 200)
		status := AsyncQuotaStatusUnavailable
		msg := "检测或启用异步抢卡配额项目失败，已自动回退旧同步通道"
		if safeErr != "" {
			msg = truncateRunes("检测或启用异步抢卡配额项目失败："+safeErr, 240)
		}
		if res != nil {
			if strings.TrimSpace(res.Status) != "" {
				status = normalizeAsyncQuotaStatus(res.Status)
			}
			if m := strings.TrimSpace(colab.RedactSecrets(res.Message)); m != "" {
				msg = truncateRunes(m, 240)
			}
		}
		var dbErr error
		updated, dbErr = s.mutateAccountAsyncQuotaCache(writeCtx, accountID, func(c *entitlementCache) {
			if clearManual {
				c.ManualQuotaProject = ""
			}
			if saveManual && preferred != "" {
				c.ManualQuotaProject = preferred
				c.AsyncQuotaProject = preferred
				c.AsyncQuotaSource = AsyncQuotaSourceManual
				c.PendingAutoQuotaProject = ""
			} else {
				c.AsyncQuotaProject = ""
				c.AsyncQuotaSource = ""
				if returnedPID != "" {
					c.PendingAutoQuotaProject = returnedPID
				}
			}
			c.AsyncAPIStatus = status
			c.AsyncAPIMessage = msg
			c.AsyncCheckedAt = stamp
			c.AsyncAttemptedAt = stamp
			c.AsyncBackoffUntil = ""
		})
		if dbErr != nil {
			return nil, dbErr
		}
		return buildAsyncQuotaOutput(accountID, updated), callErr
	}

	if res == nil {
		res = &AsyncQuotaBootstrapResult{
			Status:  AsyncQuotaStatusUnavailable,
			Message: "异步配额项目引导未返回有效结果，已自动回退旧同步通道",
		}
	}

	status := normalizeAsyncQuotaStatus(res.Status)
	defaultSource := AsyncQuotaSourceAuto
	if saveManual || (preferred != "" && !fromPendingAuto) {
		defaultSource = AsyncQuotaSourceManual
	}
	source := normalizeAsyncQuotaSource(res.Source, defaultSource)
	if saveManual {
		source = AsyncQuotaSourceManual
	} else if clearManual || fromPendingAuto {
		source = AsyncQuotaSourceAuto
	}

	msg := truncateRunes(strings.TrimSpace(colab.RedactSecrets(res.Message)), 240)
	projectID := ""
	if status == AsyncQuotaStatusReady {
		cand := strings.TrimSpace(res.ProjectID)
		if cand == "" {
			cand = preferred
		}
		validID, vErr := ValidateAsyncQuotaProjectID(cand)
		if vErr != nil {
			status = AsyncQuotaStatusUnavailable
			msg = "引导器返回了无效的谷歌云配额项目编号，已自动回退同步通道"
		} else {
			projectID = validID
			if msg == "" {
				if source == AsyncQuotaSourceManual {
					msg = "手动指定的谷歌云配额项目已验证并启用异步抢卡通道"
				} else {
					msg = "已自动启用隔离谷歌云配额项目，异步抢卡通道已就绪"
				}
			}
		}
	} else {
		if msg == "" {
			switch status {
			case AsyncQuotaStatusTOSRequired:
				msg = "该谷歌账号尚未同意谷歌云服务条款，请先前往谷歌云控制台同意条款后再一键启用"
			case AsyncQuotaStatusDisabled:
				msg = "当前账号未启用异步抢卡通道"
			default:
				msg = "暂未能启用异步抢卡配额项目，已自动回退旧同步通道"
			}
		}
		if saveManual && preferred != "" {
			projectID = preferred
		}
	}

	updated, dbErr := s.mutateAccountAsyncQuotaCache(writeCtx, accountID, func(c *entitlementCache) {
		prevStatus := strings.TrimSpace(c.AsyncAPIStatus)
		prevProject := strings.TrimSpace(c.AsyncQuotaProject)
		if clearManual {
			c.ManualQuotaProject = ""
		}
		if saveManual && preferred != "" {
			c.ManualQuotaProject = preferred
		}
		if status == AsyncQuotaStatusReady || saveManual {
			c.PendingAutoQuotaProject = ""
		} else if fromPendingAuto && status == AsyncQuotaStatusUnavailable {
			// 上次留存的自动建项复检仍不可用时清空，允许下轮重新扫描发现可用项目。
			c.PendingAutoQuotaProject = ""
		} else if !saveManual && returnedPID != "" {
			// 自动建项成功但尚未启用/验证通过时留存项目编号，下轮优先复用而不再重复新建孤儿项目。
			c.PendingAutoQuotaProject = returnedPID
		}
		c.AsyncQuotaProject = projectID
		if projectID == "" && !saveManual {
			c.AsyncQuotaSource = ""
		} else {
			c.AsyncQuotaSource = source
		}
		c.AsyncAPIStatus = status
		c.AsyncAPIMessage = msg
		c.AsyncCheckedAt = stamp
		c.AsyncAttemptedAt = stamp
		c.AsyncBackoffUntil = ""
		resetStaleSubscriptionCooldownOnAsyncReady(c, prevStatus, prevProject)
	})
	if dbErr != nil {
		return nil, dbErr
	}
	return buildAsyncQuotaOutput(accountID, updated), nil
}

// mutateAccountAsyncQuotaCache 在独立写事务内以读改写 + CAS 方式原子合入异步配额字段，
// 完整保留并发写入的硬件资格、官方订阅与算力余额推断状态。
func (s *Service) mutateAccountAsyncQuotaCache(ctx context.Context, accountID string, mutate func(c *entitlementCache)) (entitlementCache, error) {
	var finalCache entitlementCache
	err := db.RunWithRetry(ctx, 5, func() error {
		for attempt := 0; attempt < 5; attempt++ {
			tx, txErr := s.store.SQL.BeginTx(ctx, nil)
			if txErr != nil {
				return txErr
			}
			var raw string
			query := `SELECT colab_entitlements FROM accounts WHERE id = ?`
			if s.store.Dialect == db.DialectPostgres {
				query += ` FOR UPDATE`
			}
			scanErr := tx.QueryRowContext(ctx, query, accountID).Scan(&raw)
			if errors.Is(scanErr, sql.ErrNoRows) {
				_ = tx.Rollback()
				return ErrNotFound
			}
			if scanErr != nil {
				_ = tx.Rollback()
				return scanErr
			}

			c := decodeEntitlements(raw)
			mutate(&c)
			encoded, marshalErr := json.Marshal(c)
			if marshalErr != nil {
				_ = tx.Rollback()
				return marshalErr
			}

			res, execErr := tx.ExecContext(
				ctx,
				`UPDATE accounts SET colab_entitlements = ?, updated_at = ? WHERE id = ? AND colab_entitlements = ?`,
				string(encoded), formatISOUTC(s.now()), accountID, raw,
			)
			if execErr != nil {
				_ = tx.Rollback()
				return execErr
			}
			affected, affErr := res.RowsAffected()
			if affErr != nil {
				_ = tx.Rollback()
				return affErr
			}
			if affected == 0 {
				_ = tx.Rollback()
				continue
			}
			if commitErr := tx.Commit(); commitErr != nil {
				return commitErr
			}
			finalCache = c
			return nil
		}
		return fmt.Errorf("%w：异步配额状态并发更新冲突，请稍后重试", ErrConflict)
	})
	return finalCache, err
}
