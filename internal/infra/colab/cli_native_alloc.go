package colab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const (
	// cliAsyncAllocEnv 允许通过环境变量一键关闭官方命令行异步公开接口抢卡通道，立即切回纯同步 /tun/m/assign。
	// 默认开启（空串 / auto / on / true）；设为 off / 0 / false / no / disabled 时强制关闭。
	cliAsyncAllocEnv = "COLAB_NEXUS_CLI_ASYNC_ALLOC"
	// cliAsyncRateLimitFallbackReason 谷歌异步通道触发每分钟配额限流后独立退避并回退同步通道时的中文说明。
	cliAsyncRateLimitFallbackReason = "谷歌异步通道触发每分钟配额限流，已退避 65 秒并自动切回同步通道"
)

// 异步公开接口长轮询、配额节流与防双扣清理预算（生产默认覆盖 G4 35~75 秒冷启动与 1/min 硬配额，供单测覆写缩短）。
var (
	cliAsyncMinWaitBudget        = 95 * time.Second
	cliAsyncPostTimeout          = 45 * time.Second
	cliAsyncOpPollTimeout        = 15 * time.Second
	cliAsyncAbandonWaitBudget    = 90 * time.Second
	cliAsyncAbandonDeleteTimeout = 15 * time.Second
	cliAsyncCooldownInterval     = 62 * time.Second
	cliAsyncRateLimitBackoff     = 65 * time.Second
	cliAsyncMaxInFlight          = 1
	cliAsyncQuotaNow             = time.Now
	cliAsyncEndpointResolveWaits = []time.Duration{
		0,
		400 * time.Millisecond,
		800 * time.Millisecond,
		1200 * time.Millisecond,
		1700 * time.Millisecond,
	}
)

type cliAsyncQuotaState struct {
	mu            sync.Mutex
	inFlight      int
	nextAllowedAt time.Time
}

// cliAsyncQuotaLimiter 按账号目录（filepath.Clean(home)）索引，保证同账号多区域并发及 directRunner() 克隆
// 共享同一把异步创建配额锁，严格踩稳谷歌 1/min/{project}/{user} 官方硬限流。
type cliAsyncQuotaLimiter struct {
	byHome sync.Map // cleanHome -> *cliAsyncQuotaState
}

var defaultCLIAsyncQuotaLimiter cliAsyncQuotaLimiter

type cliAsyncSlotLease struct {
	state *cliAsyncQuotaState
	once  sync.Once
}

func normalizeAsyncQuotaHome(home string) string {
	clean := strings.TrimSpace(home)
	if clean == "" {
		return ""
	}
	return filepath.Clean(clean)
}

func (l *cliAsyncQuotaLimiter) stateFor(home string) *cliAsyncQuotaState {
	key := normalizeAsyncQuotaHome(home)
	if key == "" {
		return nil
	}
	if v, ok := l.byHome.Load(key); ok {
		return v.(*cliAsyncQuotaState)
	}
	st := &cliAsyncQuotaState{}
	actual, _ := l.byHome.LoadOrStore(key, st)
	return actual.(*cliAsyncQuotaState)
}

func (l *cliAsyncQuotaLimiter) tryAcquireAsyncSlot(home string, now time.Time) (*cliAsyncSlotLease, bool) {
	st := l.stateFor(home)
	if st == nil {
		return &cliAsyncSlotLease{}, true
	}
	maxInFlight := cliAsyncMaxInFlight
	if maxInFlight <= 0 {
		maxInFlight = 1
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.inFlight >= maxInFlight || now.Before(st.nextAllowedAt) {
		return nil, false
	}
	st.inFlight++
	return &cliAsyncSlotLease{state: st}, true
}

func (l *cliAsyncQuotaLimiter) canAttempt(home string, now time.Time) bool {
	key := normalizeAsyncQuotaHome(home)
	if key == "" {
		return true
	}
	v, ok := l.byHome.Load(key)
	if !ok {
		return true
	}
	st := v.(*cliAsyncQuotaState)
	maxInFlight := cliAsyncMaxInFlight
	if maxInFlight <= 0 {
		maxInFlight = 1
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.inFlight < maxInFlight && !now.Before(st.nextAllowedAt)
}

func (l *cliAsyncQuotaLimiter) remaining(home string, now time.Time) time.Duration {
	key := normalizeAsyncQuotaHome(home)
	if key == "" {
		return 0
	}
	v, ok := l.byHome.Load(key)
	if !ok {
		return 0
	}
	st := v.(*cliAsyncQuotaState)
	st.mu.Lock()
	defer st.mu.Unlock()
	if !now.Before(st.nextAllowedAt) {
		return 0
	}
	return st.nextAllowedAt.Sub(now)
}

// AsyncQuotaRemaining 返回指定账号目录异步公开通道的精确剩余冷却/退避时长（未冷却则返回 0），
// 供上层调度器在 62 秒冷却或 65 秒限流退避期间展示准确倒计时与分流决策。
func AsyncQuotaRemaining(home string) time.Duration {
	return defaultCLIAsyncQuotaLimiter.remaining(home, cliAsyncQuotaNow())
}

func (l *cliAsyncQuotaLimiter) deleteHome(home string) {
	key := normalizeAsyncQuotaHome(home)
	if key == "" {
		return
	}
	if val, ok := l.byHome.LoadAndDelete(key); ok {
		if st, ok := val.(*cliAsyncQuotaState); ok && st != nil {
			st.mu.Lock()
			st.nextAllowedAt = time.Time{}
			st.mu.Unlock()
		}
	}
}

func (l *cliAsyncQuotaLimiter) reset() {
	l.byHome.Range(func(key, val any) bool {
		if st, ok := val.(*cliAsyncQuotaState); ok {
			st.mu.Lock()
			st.inFlight = 0
			st.nextAllowedAt = time.Time{}
			st.mu.Unlock()
		}
		l.byHome.Delete(key)
		return true
	})
}

func (s *cliAsyncSlotLease) release() {
	if s == nil || s.state == nil {
		return
	}
	s.once.Do(func() {
		s.state.mu.Lock()
		if s.state.inFlight > 0 {
			s.state.inFlight--
		}
		s.state.mu.Unlock()
	})
}

func (s *cliAsyncSlotLease) markConsumed(postSentAt time.Time) {
	if s == nil || s.state == nil {
		return
	}
	interval := cliAsyncCooldownInterval
	if interval <= 0 {
		return
	}
	until := postSentAt.Add(interval)
	s.state.mu.Lock()
	if until.After(s.state.nextAllowedAt) {
		s.state.nextAllowedAt = until
	}
	s.state.mu.Unlock()
}

func (s *cliAsyncSlotLease) markRateLimited(now time.Time) {
	if s == nil || s.state == nil {
		return
	}
	backoff := cliAsyncRateLimitBackoff
	if backoff <= 0 {
		backoff = 65 * time.Second
	}
	until := now.Add(backoff)
	s.state.mu.Lock()
	if until.After(s.state.nextAllowedAt) {
		s.state.nextAllowedAt = until
	}
	s.state.mu.Unlock()
}

// isPublicAsyncRateLimitAPIError 判断公开异步创建 POST 返回的结构化 HTTP 错误是否属于每分钟配额限流，
// 严格排除 HTTP 412（活跃实例数量满），避免把并发实例上限误判为瞬时频率限流。
func isPublicAsyncRateLimitAPIError(apiErr *APIError) bool {
	if apiErr == nil || apiErr.unstructuredBody {
		return false
	}
	if apiErr.StatusCode == http.StatusPreconditionFailed || errors.Is(apiErr, ErrTooManyAssignments) {
		return false
	}
	if apiErr.StatusCode == http.StatusTooManyRequests || errors.Is(apiErr, ErrRateLimit) {
		return true
	}
	for _, reason := range apiErr.publicErrorReasons {
		if reason == "RATE_LIMIT_EXCEEDED" || reason == "USER_RATE_LIMIT_EXCEEDED" {
			return true
		}
	}
	return false
}

// isPublicAsyncRateLimitOpError 判断后台操作错误封套是否明确表示谷歌每分钟创建请求限流，
// 绝不将无库存（NO_RUNTIMES / 普通无卡）、区域 GPU 静态配额或活跃实例上限误判为瞬时频率限流。
// 与 RuntimeOperationError.isRateLimit 共享统一 RPC 8 限流词表，杜绝两端分裂。
func isPublicAsyncRateLimitOpError(opErr *RuntimeOperationError) bool {
	if opErr == nil || opErr.HasReason("NO_RUNTIMES") || errors.Is(opErr, ErrTooManyAssignments) {
		return false
	}
	return opErr.isRateLimit()
}

func fallbackSyncOnAsyncRateLimit(receipt *AllocationReceipt, lease *cliAsyncSlotLease, anchor time.Time) (bool, error) {
	now := cliAsyncQuotaNow()
	if anchor.IsZero() || anchor.After(now) {
		anchor = now
	}
	lease.markRateLimited(anchor)
	if receipt != nil {
		receipt.Started = false
		receipt.HTTPStatus = 0
		receipt.HTTPComplete = false
		receipt.AllocChannel = ""
		receipt.AsyncRateLimited = true
		receipt.AsyncFallbackReason = cliAsyncRateLimitFallbackReason
	}
	if err := receipt.record("", ""); err != nil {
		return false, err
	}
	return true, nil
}

// CLIAsyncAllocDisabled 判断环境变量是否已显式关闭官方命令行异步公开接口抢卡通道。
// 默认开启（空串 / auto / on / true）；设为 off / 0 / false / no / disabled 时强制关闭。
func CLIAsyncAllocDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(cliAsyncAllocEnv))) {
	case "off", "0", "false", "no", "disabled":
		return true
	default:
		return false
	}
}

// cliAsyncUnconfirmedError 表示异步公开接口创建在取消、代理断流或异常后未能通过 DELETE + GET 404 确认云端无残留。
// 严禁在 Unwrap() 链中直接暴露 ErrCLIProxyFailed（避免被应用层代理路由分类吞掉待核对哨兵），
// 而是通过 ProxyFailed() 鸭子类型通知引擎同步熔断坏代理，并通过 HasUnconfirmed()/UnconfirmedPeer() 隔离账号防双计费。
type cliAsyncUnconfirmedError struct {
	msg         string
	proxyFailed bool
	canceled    bool
}

func (e *cliAsyncUnconfirmedError) Error() string         { return e.msg }
func (e *cliAsyncUnconfirmedError) ProxyFailed() bool     { return e.proxyFailed }
func (e *cliAsyncUnconfirmedError) HasUnconfirmed() bool  { return true }
func (e *cliAsyncUnconfirmedError) UnconfirmedPeer() bool { return true }
func (e *cliAsyncUnconfirmedError) Unwrap() []error {
	if e.canceled {
		return []error{ErrRuntimeCleanupUnconfirmed, context.Canceled}
	}
	return []error{ErrRuntimeCleanupUnconfirmed}
}

var (
	_ ProxyFailedError    = (*cliAsyncUnconfirmedError)(nil)
	_ HasUnconfirmedError = (*cliAsyncUnconfirmedError)(nil)
)

func hasProxyFailedSignal(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrCLIProxyFailed) {
		return true
	}
	var pf ProxyFailedError
	return errors.As(err, &pf) && pf.ProxyFailed()
}

func buildAsyncUnconfirmedError(runtimeID string, cause, delErr error) error {
	proxyFailed := hasProxyFailedSignal(cause) || hasProxyFailedSignal(delErr)
	canceled := errors.Is(cause, context.Canceled)
	parts := make([]string, 0, 3)
	parts = append(parts, ErrRuntimeCleanupUnconfirmed.Error())
	if cause != nil {
		if detail := strings.TrimSpace(redactAndTruncate(cause.Error(), 180)); detail != "" {
			parts = append(parts, detail)
		}
	}
	if delErr != nil && delErr != cause {
		if detail := strings.TrimSpace(redactAndTruncate(delErr.Error(), 180)); detail != "" {
			parts = append(parts, "补删核验失败："+detail)
		}
	}
	parts = append(parts, fmt.Sprintf("请检查 runtimes/%s", runtimeID))
	return &cliAsyncUnconfirmedError{
		msg:         strings.Join(parts, "；"),
		proxyFailed: proxyFailed,
		canceled:    canceled,
	}
}

// isPublicQuotaProjectFallbackErr 判断公开异步接口返回的结构化 403/404 是否属于谷歌云配额项目级故障
// （如 SERVICE_DISABLED、CONSUMER_INVALID、BILLING_DISABLED、USER_PROJECT_DENIED 或项目被删），
// 应失效配额缓存并当场无缝降级旧同步通道；严禁因未知 403/404、权限范围不足、限流或地区限制误清空健康项目。
func isPublicQuotaProjectFallbackErr(apiErr *APIError) bool {
	if apiErr == nil || apiErr.unstructuredBody {
		return false
	}
	if apiErr.StatusCode != http.StatusForbidden && apiErr.StatusCode != http.StatusNotFound {
		return false
	}
	if errors.Is(apiErr, ErrGeoRestricted) {
		return false
	}
	// 先校验谷歌结构化原因码（含 BILLING_DISABLED），绝不让外层 classifyTunnelHTTPError 对 403 结算短语的
	// ErrBillingRestricted 分类短路配额项目级降级，使健康官方 CLI 账号能无缝回退旧同步通道。
	for _, reason := range apiErr.publicErrorReasons {
		switch reason {
		case "SERVICE_DISABLED",
			"CONSUMER_INVALID",
			"BILLING_DISABLED",
			"USER_PROJECT_DENIED",
			"SERVICE_NOT_ACTIVATED",
			"PROJECT_DELETED",
			"RESOURCE_NOT_FOUND",
			"IAM_PERMISSION_DENIED",
			"API_KEY_SERVICE_BLOCKED":
			return true
		case "RATE_LIMIT_EXCEEDED",
			"USER_RATE_LIMIT_EXCEEDED",
			"DAILY_LIMIT_EXCEEDED",
			"QUOTA_EXCEEDED",
			"ACCESS_TOKEN_SCOPE_INSUFFICIENT",
			"LOCATION_POLICY_VIOLATED":
			return false
		}
	}
	lowerMsg := strings.ToLower(apiErr.rawMessage)
	if lowerMsg == "" {
		lowerMsg = strings.ToLower(apiErr.Message)
	}
	// 账号级封禁或滥用绝不触发配额项目降级。
	if strings.Contains(lowerMsg, "account suspended") ||
		strings.Contains(lowerMsg, "abuse detected") ||
		strings.Contains(lowerMsg, "account has been suspended") ||
		strings.Contains(lowerMsg, "account has been disabled") {
		return false
	}
	if apiErr.StatusCode == http.StatusForbidden &&
		(strings.Contains(lowerMsg, "enable billing on project") ||
			strings.Contains(lowerMsg, "billing to be enabled") ||
			strings.Contains(lowerMsg, "billing_disabled") ||
			strings.Contains(lowerMsg, "cloud billing disabled") ||
			strings.Contains(lowerMsg, "billing disabled for project") ||
			strings.Contains(lowerMsg, "consumer_invalid") ||
			strings.Contains(lowerMsg, "service_disabled") ||
			strings.Contains(lowerMsg, "has not been used in project")) {
		return true
	}
	if errors.Is(apiErr, ErrBillingRestricted) {
		return false
	}
	if apiErr.StatusCode == http.StatusNotFound &&
		(strings.Contains(lowerMsg, "project does not exist") ||
			strings.Contains(lowerMsg, "project not found") ||
			strings.Contains(lowerMsg, "project has been deleted") ||
			(strings.Contains(lowerMsg, "project") && strings.Contains(lowerMsg, "deleted"))) {
		return true
	}
	return false
}

func shouldFallbackAbandonToDefaultRoute(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if hasProxyFailedSignal(err) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		// 代理网关返回非结构化正文或 502/503/504 视为通道故障可切默认出口重试；
		// 谷歌明确结构化 4xx 业务错误不因通道切换改变。
		return apiErr.unstructuredBody || apiErr.StatusCode >= 502
	}
	return true
}

// cliVerifiedCleanupError 标识异步分配在中断/超时后已通过 DELETE + GET 404（或操作明确失败）
// 铁证确认云端无残留实例，保留底层原始原因供上层熔断代理或按无库存继续，绝不误报待核对。
type cliVerifiedCleanupError struct {
	cause error
}

func (e *cliVerifiedCleanupError) Error() string         { return e.cause.Error() }
func (e *cliVerifiedCleanupError) Unwrap() error         { return e.cause }
func (e *cliVerifiedCleanupError) VerifiedNoExtra() bool { return true }

var _ VerifiedNoExtraError = (*cliVerifiedCleanupError)(nil)

func isVerifiedNoExtraError(err error) bool {
	var verified VerifiedNoExtraError
	return errors.As(err, &verified) && verified.VerifiedNoExtra()
}

// cliSessionStateFileEntry 与官方 colab_cli 0.8.1 的 SessionState 字段逐一对齐，
// 确保原生 Go 引擎写入的 sessions.json 可被官方 colab ssh / colab stop 无缝接管。
type cliSessionStateFileEntry struct {
	Name           string  `json:"name"`
	Token          string  `json:"token"`
	URL            string  `json:"url"`
	Endpoint       string  `json:"endpoint"`
	TokenExpiresAt string  `json:"token_expires_at"`
	Variant        string  `json:"variant"`
	Accelerator    string  `json:"accelerator"`
	MachineShape   string  `json:"machine_shape"`
	KernelID       *string `json:"kernel_id"`
	SessionID      *string `json:"session_id"`
	LastExecution  *string `json:"last_execution"`
	Running        *string `json:"running"`
}

// cliHistoryEventRecord 按官方 colab_cli 0.8.1 字段顺序（timestamp、event_type 置顶）写出历史事件。
type cliHistoryEventRecord struct {
	Timestamp    string `json:"timestamp"`
	EventType    string `json:"event_type"`
	Endpoint     string `json:"endpoint"`
	Variant      string `json:"variant,omitempty"`
	Accelerator  string `json:"accelerator,omitempty"`
	MachineShape string `json:"machine_shape,omitempty"`
}

var (
	cliSessionsFileLocks sync.Map // cleanHome -> *sync.Mutex
	cliSidecarFileLocks  sync.Map // cleanHome -> *sync.Mutex
)

func cliSessionsMutex(home string) *sync.Mutex {
	clean := filepath.Clean(home)
	if v, ok := cliSessionsFileLocks.Load(clean); ok {
		return v.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := cliSessionsFileLocks.LoadOrStore(clean, mu)
	return actual.(*sync.Mutex)
}

func cliSidecarMutex(home string) *sync.Mutex {
	clean := filepath.Clean(home)
	if v, ok := cliSidecarFileLocks.Load(clean); ok {
		return v.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := cliSidecarFileLocks.LoadOrStore(clean, mu)
	return actual.(*sync.Mutex)
}

// WithPublicRuntimeSidecarLock 在进程内按账号目录互斥锁 + 跨进程 .nexus-public-runtimes.json.lock 文件锁下执行 fn，
// 供 colab 与上层 app 统一串行访问 .nexus-public-runtimes.json 旁路映射文件（绝不嵌套在 sessions.json.lock 内）。
func WithPublicRuntimeSidecarLock(home string, fn func() error) error {
	clean := strings.TrimSpace(home)
	if clean == "" {
		return errors.New("账号目录为空，无法获取旁路映射文件锁")
	}
	clean = filepath.Clean(clean)
	if fn == nil {
		return nil
	}
	mu := cliSidecarMutex(clean)
	mu.Lock()
	defer mu.Unlock()

	lockPath := filepath.Join(clean, ".nexus-public-runtimes.json.lock")
	lf, err := openCLILockFile(lockPath)
	if err != nil {
		return fmt.Errorf("打开旁路映射锁文件失败: %w", err)
	}
	defer lf.Close()
	acquired := false
	for range 100 {
		ok, lErr := tryCLIFileLock(lf)
		if lErr != nil {
			return fmt.Errorf("获取旁路映射文件锁失败: %w", lErr)
		}
		if ok {
			acquired = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !acquired {
		return errors.New("获取旁路映射文件锁超时")
	}
	return fn()
}

// WithCLISessionsLock 在进程内按账号目录互斥锁 + 跨进程 sessions.json.lock 文件锁下执行 fn，
// 供上层账号原地刷新与定向重授权安全读取或迁移 sessions.json（严禁与 WithPublicRuntimeSidecarLock 嵌套）。
func WithCLISessionsLock(home string, fn func() error) error {
	clean := strings.TrimSpace(home)
	if clean == "" {
		return errors.New("账号目录为空，无法获取会话文件锁")
	}
	clean = filepath.Clean(clean)
	if fn == nil {
		return nil
	}
	mu := cliSessionsMutex(clean)
	mu.Lock()
	defer mu.Unlock()

	unlock, err := acquireCLISessionsFileLock(clean)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

func acquireCLISessionsFileLock(home string) (func(), error) {
	lockPath := filepath.Join(home, "sessions.json.lock")
	lf, err := openCLILockFile(lockPath)
	if err != nil {
		return nil, err
	}
	for range 100 {
		ok, lErr := tryCLIFileLock(lf)
		if lErr != nil {
			_ = lf.Close()
			return nil, lErr
		}
		if ok {
			return func() { _ = lf.Close() }, nil
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = lf.Close()
	return nil, errors.New("获取官方命令行 sessions.json.lock 超时")
}

// persistNativeSessionState 原子写入新胜出会话到 sessions.json 并追加 session_created 历史事件，
// 持进程内互斥锁 + sessions.json.lock 跨进程文件锁，避免同号并发多区域同时胜出写盘竞争；
// 若已有 sessions.json 读取失败或 JSON 损坏，严禁静默清空覆写。
func (p *CLIProfile) persistNativeSessionState(entry cliSessionStateFileEntry) error {
	mu := cliSessionsMutex(p.home)
	mu.Lock()
	defer mu.Unlock()

	unlock, err := acquireCLISessionsFileLock(p.home)
	if err != nil {
		return err
	}
	defer unlock()

	sessionsPath := filepath.Join(p.home, "sessions.json")
	doc := make(map[string]json.RawMessage)
	raw, rErr := os.ReadFile(sessionsPath)
	if rErr != nil {
		if !errors.Is(rErr, os.ErrNotExist) {
			return fmt.Errorf("读取本地 sessions.json 失败，拒绝覆盖: %w", rErr)
		}
	} else if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
			return errors.New("本地 sessions.json 格式损坏，拒绝清空覆写以免丢失活跃会话映射")
		}
	}
	encodedEntry, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	doc[entry.Name] = encodedEntry
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if err := atomicWritePrivateFile(sessionsPath, out); err != nil {
		return err
	}

	// 追加 session_created 历史记录，保持 SessionCreatedAt 10 分钟归属与过期别名判定完全兼容。
	_ = p.appendCLIHistoryLocked(entry.Name, cliHistoryEventRecord{
		Timestamp:    time.Now().UTC().Format(time.RFC3339Nano),
		EventType:    "session_created",
		Endpoint:     entry.Endpoint,
		Variant:      entry.Variant,
		Accelerator:  entry.Accelerator,
		MachineShape: entry.MachineShape,
	})
	return nil
}

// removeNativeSessionState 从本地 sessions.json 原子移除已释放会话，并追加 session_terminated 历史记录。
func (p *CLIProfile) removeNativeSessionState(name, endpoint string) {
	mu := cliSessionsMutex(p.home)
	mu.Lock()
	defer mu.Unlock()

	unlock, err := acquireCLISessionsFileLock(p.home)
	if err != nil {
		return
	}
	defer unlock()

	sessionsPath := filepath.Join(p.home, "sessions.json")
	removedNames := make([]string, 0, 2)
	raw, rErr := os.ReadFile(sessionsPath)
	if rErr == nil && len(bytes.TrimSpace(raw)) > 0 {
		var doc map[string]json.RawMessage
		if json.Unmarshal(raw, &doc) == nil && doc != nil {
			changed := false
			if name != "" {
				if _, ok := doc[name]; ok {
					delete(doc, name)
					removedNames = append(removedNames, name)
					changed = true
				}
			}
			if endpoint != "" {
				for k, v := range doc {
					var item struct {
						Endpoint string `json:"endpoint"`
					}
					if json.Unmarshal(v, &item) == nil && strings.TrimSpace(item.Endpoint) == endpoint {
						delete(doc, k)
						if k != name {
							removedNames = append(removedNames, k)
						}
						changed = true
					}
				}
			}
			if changed {
				if out, mErr := json.MarshalIndent(doc, "", "  "); mErr == nil {
					out = append(out, '\n')
					_ = atomicWritePrivateFile(sessionsPath, out)
				}
			}
		}
	}

	if endpoint != "" {
		if name != "" && len(removedNames) == 0 {
			removedNames = append(removedNames, name)
		}
		for _, histName := range removedNames {
			if histName == "" {
				continue
			}
			_ = p.appendCLIHistoryLocked(histName, cliHistoryEventRecord{
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				EventType: "session_terminated",
				Endpoint:  endpoint,
			})
		}
	}
}

func (p *CLIProfile) appendCLIHistoryLocked(name string, ev cliHistoryEventRecord) error {
	if !cliName.MatchString(name) {
		return nil
	}
	histDir := filepath.Join(p.home, ".config", "colab-cli", "history")
	if err := os.MkdirAll(histDir, 0o700); err != nil {
		return err
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	f, err := os.OpenFile(filepath.Join(histDir, name+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(line); err != nil {
		return err
	}
	return f.Sync()
}

// nativeAssignSession 优先在账号配置了谷歌云配额项目且未关闭异步开关时走公开异步接口（POST /v1beta/runtimes + 长轮询），
// 彻底跨过旧同步 /tun/m/assign 约 30 秒 503 截断线；遇 403/404 配额失效时当场无缝降级回退旧同步通道。
// - sentPost=false 表示确凿未在云端创建任何实例（如 0 字节拨号失败、GET 失败或已明确业务拒绝），上层可零核对秒切备胎；
// - sentPost=true 表示已提交分配字节且结果未明（同步断流/超时或异步清理未确认），进入既有核对闭环防双计费；
// - 胜出后原子落盘 sessions.json 与 history/<name>.jsonl，与官方 colab ssh/stop 100% 兼容。
const publicRuntimeSidecarMaxBytes = 64 * 1024

// readPublicRuntimeSidecarFile 在单次已打开并校验的常规文件句柄上执行有界读取，
// 消除校验句柄后按路径二次读盘的切换窗口，并统一上限为 64KiB。
func readPublicRuntimeSidecarFile(sidecar string) ([]byte, bool) {
	linfo, err := os.Lstat(sidecar)
	if err != nil || !linfo.Mode().IsRegular() || linfo.Size() > publicRuntimeSidecarMaxBytes {
		return nil, false
	}
	f, err := os.Open(sidecar)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > publicRuntimeSidecarMaxBytes {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, publicRuntimeSidecarMaxBytes+1))
	if err != nil || int64(len(raw)) > publicRuntimeSidecarMaxBytes || len(bytes.TrimSpace(raw)) == 0 {
		return nil, false
	}
	return raw, true
}

// lookupSidecarEndpointsForPublicRuntime 在旁路映射文件锁保护下只读反查指向指定公开运行时编号的真实隧道端点列表，
// 释锁后再交由调用方清理本地 sessions.json，严格维持单锁不嵌套顺序。
func lookupSidecarEndpointsForPublicRuntime(home, runtimeID string) []string {
	cleanID := strings.TrimSpace(runtimeID)
	if strings.TrimSpace(home) == "" || cleanID == "" {
		return nil
	}
	var matched []string
	_ = WithPublicRuntimeSidecarLock(home, func() error {
		sidecar := filepath.Join(home, ".nexus-public-runtimes.json")
		raw, ok := readPublicRuntimeSidecarFile(sidecar)
		if !ok {
			return nil
		}
		var doc map[string]string
		if json.Unmarshal(raw, &doc) != nil || len(doc) == 0 {
			return nil
		}
		for ep, rtID := range doc {
			if strings.EqualFold(strings.TrimSpace(rtID), cleanID) {
				if cleanEP := strings.TrimSpace(ep); cleanEP != "" {
					matched = append(matched, cleanEP)
				}
			}
		}
		return nil
	})
	return matched
}

// pruneExpiredPublicRuntimeSidecar 在旁路映射文件锁保护下同步移除旁路映射中对应死端点键。
// 严格校验普通文件与大小上限、0600 原子写入（含 fsync）；未命中任何键时零磁盘副作用。
func pruneExpiredPublicRuntimeSidecar(home string, endpoints map[string]bool) {
	if strings.TrimSpace(home) == "" || len(endpoints) == 0 {
		return
	}
	_ = WithPublicRuntimeSidecarLock(home, func() error {
		sidecar := filepath.Join(home, ".nexus-public-runtimes.json")
		raw, ok := readPublicRuntimeSidecarFile(sidecar)
		if !ok {
			return nil
		}
		var doc map[string]string
		if json.Unmarshal(raw, &doc) != nil || len(doc) == 0 {
			return nil
		}
		changed := false
		for ep := range endpoints {
			if _, ok := doc[ep]; ok {
				delete(doc, ep)
				changed = true
			}
		}
		if !changed {
			return nil
		}
		if len(doc) == 0 {
			_ = os.Remove(sidecar)
			syncParentDir(sidecar)
			return nil
		}
		out, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		return atomicWritePrivateFile(sidecar, out)
	})
}

// pruneNativeExpiredLocalAliases 在进程内互斥锁 + sessions.json.lock 双锁保护下复读磁盘 sessions.json，
// 仅删除 name 与 endpoint 均与先前核验的过期死别名精确匹配的条目；
// 释放 sessions 锁后再获取旁路映射锁清理死端点（杜绝嵌套锁顺序风险），返回实际落盘删掉的会话名集合。
func (p *CLIProfile) pruneNativeExpiredLocalAliases(expired map[string]string) map[string]bool {
	if p == nil || len(expired) == 0 {
		return nil
	}
	var (
		prunedNames     map[string]bool
		prunedEndpoints map[string]bool
	)
	func() {
		mu := cliSessionsMutex(p.home)
		mu.Lock()
		defer mu.Unlock()

		unlock, err := acquireCLISessionsFileLock(p.home)
		if err != nil {
			return
		}
		defer unlock()

		sessionsPath := filepath.Join(p.home, "sessions.json")
		raw, rErr := os.ReadFile(sessionsPath)
		if rErr != nil || len(bytes.TrimSpace(raw)) == 0 {
			return
		}
		var doc map[string]json.RawMessage
		if json.Unmarshal(raw, &doc) != nil || doc == nil {
			return
		}
		candNames := make(map[string]bool, len(expired))
		candEndpoints := make(map[string]bool, len(expired))
		changed := false
		for name, expectEP := range expired {
			entryRaw, ok := doc[name]
			if !ok {
				continue
			}
			var item struct {
				Endpoint string `json:"endpoint"`
			}
			if json.Unmarshal(entryRaw, &item) != nil {
				continue
			}
			if strings.TrimSpace(item.Endpoint) != strings.TrimSpace(expectEP) {
				// 磁盘条目已变更（如刚复用同名建出新实例），严禁误删。
				continue
			}
			delete(doc, name)
			candNames[name] = true
			if ep := strings.TrimSpace(expectEP); ep != "" {
				candEndpoints[ep] = true
			}
			changed = true
		}
		if !changed {
			return
		}
		if out, mErr := json.MarshalIndent(doc, "", "  "); mErr == nil {
			out = append(out, '\n')
			if atomicWritePrivateFile(sessionsPath, out) == nil {
				prunedNames = candNames
				prunedEndpoints = candEndpoints
			}
		}
	}()

	if len(prunedEndpoints) > 0 {
		pruneExpiredPublicRuntimeSidecar(p.home, prunedEndpoints)
	}
	return prunedNames
}

// endpointKnownFunc 动态判断候选端点是否属于先验已有或已被本批兄弟路认领/预占的端点。
type endpointKnownFunc func(endpoint string) bool

// allowUniqueNewFunc 动态判断是否允许启用同型号「唯一新增」弱启发式（存在在途并发兄弟路时必须返回 false）。
type allowUniqueNewFunc func() bool

// sessionBeforePersistFunc 在将新胜出端点持久化写入 sessions.json 之前执行原子冲突校验与占位。
type sessionBeforePersistFunc func(endpoint string) error

func normalizeRuntimeProxyURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + strings.TrimRight(u.Path, "/")
}

// resolveTunnelEndpointForPublicRuntime 在谷歌公开异步接口未返回 connectionInfo.endpoint
// （导致 Endpoint 暂为 runtimeID）时，反查 /tun/m/assignments 解析真实隧道端点（如 gpu-g4-s-...）。
// 1）优先按代理地址或令牌精确匹配（同时排除先验/已认领端点）；
// 2）仅当调用方显式提供完整先验/已认领查询回调且 allowUniqueNew=true 时，才允许同型号唯一新增兜底；
//
//	无先验集合（如 CheckPublicOperation）时严禁启用 len(uniqueNew)==1 弱启发式，杜绝将老卡误认领为新卡；
//
// 3）未命中则保留原回退值，绝不误删刚刚抢到的运行中实例。
func (p *CLIProfile) resolveTunnelEndpointForPublicRuntime(
	ctx context.Context,
	dialFn DialContextFunc,
	token string,
	runtimeID string,
	item ListedAssignment,
	allowUniqueNew allowUniqueNewFunc,
	isKnown endpointKnownFunc,
) (string, RuntimeProxyInfo) {
	return p.resolveTunnelEndpointForPublicRuntimeWithCtx(ctx, false, dialFn, token, runtimeID, item, allowUniqueNew, isKnown)
}

func (p *CLIProfile) resolveTunnelEndpointForPublicRuntimeWithCtx(
	ctx context.Context,
	respectCallerCtx bool,
	dialFn DialContextFunc,
	token string,
	runtimeID string,
	item ListedAssignment,
	allowUniqueNew allowUniqueNewFunc,
	isKnown endpointKnownFunc,
) (string, RuntimeProxyInfo) {
	if p == nil || item.Endpoint != runtimeID || strings.TrimSpace(runtimeID) == "" {
		return item.Endpoint, item.RuntimeProxyInfo
	}
	wantURL := normalizeRuntimeProxyURL(item.RuntimeProxyInfo.URL)
	wantTok := strings.TrimSpace(item.RuntimeProxyInfo.Token)
	activeDial := dialFn
	lifeCtx := ctx
	if !respectCallerCtx {
		lifeCtx = cliLifetime(ctx)
	}
	waits := cliAsyncEndpointResolveWaits
	if len(waits) == 0 {
		waits = []time.Duration{0}
	}

	queryOnce := func(dial DialContextFunc, tok string) ([]ListedAssignment, string, error) {
		qCtx, cancel := context.WithTimeout(lifeCtx, 10*time.Second)
		defer cancel()
		client, cleanup, err := p.nativeColabClient(dial, 10*time.Second)
		if err != nil {
			return nil, tok, err
		}
		defer cleanup()
		rows, err := client.ListAssignments(qCtx, tok)
		if err != nil && isNativeHTTP401(err) {
			if refreshed, rErr := p.nativeAccessToken(qCtx, dial, true); rErr == nil {
				tok = refreshed
				rows, err = client.ListAssignments(qCtx, tok)
			}
		}
		return rows, tok, err
	}

	for _, wait := range waits {
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-lifeCtx.Done():
				timer.Stop()
				return item.Endpoint, item.RuntimeProxyInfo
			}
		}
		if lifeCtx.Err() != nil {
			return item.Endpoint, item.RuntimeProxyInfo
		}
		canUniqueBefore := allowUniqueNew != nil && allowUniqueNew()
		rows, nextTok, err := queryOnce(activeDial, token)
		if nextTok != "" {
			token = nextTok
		}
		if err != nil && activeDial != nil {
			activeDial = nil
			rows, nextTok, err = queryOnce(nil, token)
			if nextTok != "" {
				token = nextTok
			}
		}
		if err != nil || len(rows) == 0 {
			continue
		}
		canUnique := canUniqueBefore && allowUniqueNew != nil && allowUniqueNew()
		var (
			exactMatch *ListedAssignment
			uniqueNew  []ListedAssignment
		)
		for i := range rows {
			a := rows[i]
			ep := strings.TrimSpace(a.Endpoint)
			if ep == "" || ep == runtimeID || !cliEndpointValue.MatchString(ep) {
				continue
			}
			if item.Accelerator != "" && a.Accelerator != "" && !strings.EqualFold(a.Accelerator, item.Accelerator) {
				continue
			}
			candURL := normalizeRuntimeProxyURL(a.RuntimeProxyInfo.URL)
			candTok := strings.TrimSpace(a.RuntimeProxyInfo.Token)
			// 代理地址或令牌精确命中时，直接证明该隧道端点即 runtimeID 对应的真实实例（即便它刚被游离扫描提前入池），
			// 不得被 isKnown 跳过而退化为 nexus- 化名导致绕过入池保护或误删在池真卡。
			if (wantURL != "" && candURL != "" && candURL == wantURL) || (wantTok != "" && candTok != "" && candTok == wantTok) {
				cp := a
				cp.Endpoint = ep
				exactMatch = &cp
				break
			}
			if isKnown != nil && isKnown(ep) {
				continue
			}
			if canUnique && isKnown != nil {
				cp := a
				cp.Endpoint = ep
				uniqueNew = append(uniqueNew, cp)
			}
		}
		chosen := exactMatch
		if chosen == nil && canUnique && isKnown != nil && len(uniqueNew) == 1 {
			chosen = &uniqueNew[0]
		}
		if chosen != nil {
			proxy := item.RuntimeProxyInfo
			if strings.TrimSpace(proxy.URL) == "" {
				proxy.URL = chosen.RuntimeProxyInfo.URL
			}
			if strings.TrimSpace(proxy.Token) == "" {
				proxy.Token = chosen.RuntimeProxyInfo.Token
				if proxy.TokenExpiresInSeconds <= 0 {
					proxy.TokenExpiresInSeconds = chosen.RuntimeProxyInfo.TokenExpiresInSeconds
				}
			}
			return chosen.Endpoint, proxy
		}
	}
	return item.Endpoint, item.RuntimeProxyInfo
}

func (p *CLIProfile) nativeAssignSession(
	ctx context.Context,
	name string,
	accelerator string,
	highMem bool,
	dialFn DialContextFunc,
	receipt *AllocationReceipt,
) (*CLIListedSession, bool, error) {
	return p.nativeAssignSessionWithBatch(ctx, name, accelerator, highMem, dialFn, receipt, nil, nil, nil)
}

func (p *CLIProfile) nativeAssignSessionWithBatch(
	ctx context.Context,
	name string,
	accelerator string,
	highMem bool,
	dialFn DialContextFunc,
	receipt *AllocationReceipt,
	allowUniqueNew allowUniqueNewFunc,
	isKnown endpointKnownFunc,
	beforePersist sessionBeforePersistFunc,
) (*CLIListedSession, bool, error) {
	reqTimeout := time.Duration(cliRequestTimeoutSeconds()) * time.Second
	if reqTimeout <= 0 {
		reqTimeout = 120 * time.Second
	}

	token, err := p.nativeAccessToken(ctx, dialFn, false)
	if err != nil {
		return nil, false, err
	}

	if quotaProject := p.QuotaProject(); quotaProject != "" && !CLIAsyncAllocDisabled() {
		if lease, ok := defaultCLIAsyncQuotaLimiter.tryAcquireAsyncSlot(p.home, cliAsyncQuotaNow()); ok {
			sess, sentPost, fallback, nextTok, asyncErr := p.nativeAssignSessionAsync(
				ctx, name, accelerator, highMem, dialFn, receipt, quotaProject, token, reqTimeout, lease, allowUniqueNew, isKnown, beforePersist,
			)
			if nextTok != "" {
				token = nextTok
			}
			if !fallback {
				return sess, sentPost, asyncErr
			}
			// 异步通道因配额项目 403/404 失效或 HTTP 429 限流退避明确未建卡：当场无缝降级走旧同步 /tun/m/assign，本轮绝不白白失败。
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
		} else if receipt != nil {
			// 同账号已有异步创建在途或处于 62 秒节流 / 65 秒 429 退避窗：零阻塞直接双轨分流走同步通道。
			receipt.AllocChannel = AllocChannelSyncTunnel
			receipt.AsyncThrottled = true
		}
	}

	return p.nativeAssignSessionSync(ctx, name, accelerator, highMem, dialFn, receipt, token, reqTimeout, beforePersist)
}

func (p *CLIProfile) nativeAssignSessionSync(
	ctx context.Context,
	name string,
	accelerator string,
	highMem bool,
	dialFn DialContextFunc,
	receipt *AllocationReceipt,
	token string,
	reqTimeout time.Duration,
	beforePersist sessionBeforePersistFunc,
) (*CLIListedSession, bool, error) {
	if receipt != nil {
		receipt.AllocChannel = AllocChannelSyncTunnel
	}
	hc, cleanup, err := p.buildNativeHTTPClient(dialFn, reqTimeout+15*time.Second)
	if err != nil {
		if dialFn != nil {
			return nil, false, fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(err.Error()))
		}
		return nil, false, err
	}
	defer cleanup()

	accel := ToAccelerator(accelerator)
	variant := "GPU"
	if accel == "NONE" {
		variant = "DEFAULT"
	} else if accel == "V5E1" || accel == "V6E1" {
		variant = "TPU"
	}
	machineShape := "STANDARD"
	if highMem && SupportsHighMem(accel) {
		machineShape = "HIGH_RAM"
	}

	nbh := GenerateNotebookHash()
	query := url.Values{}
	query.Set("nbh", nbh)
	query.Set("variant", variant)
	if accel != "" && accel != "NONE" {
		query.Set("accelerator", accel)
	}
	if machineShape == "HIGH_RAM" {
		query.Set("shape", "hm")
	}

	client, err := NewClient(ClientOptions{
		BaseURL:      nativeColabBaseURL,
		QuotaProject: p.QuotaProject(),
		HTTPClient:   hc,
		Timeout:      reqTimeout + 15*time.Second,
	})
	if err != nil {
		return nil, false, err
	}

	// 第 1 步：GET /tun/m/assign 获取跨站防护令牌（此步不创建云端实例；若 401 自动强制刷新令牌重试一次）。
	getCtx, getCancel := context.WithTimeout(ctx, min(reqTimeout, 30*time.Second))
	getRaw, err := client.doTunnelRequest(getCtx, http.MethodGet, "/tun/m/assign", query, nil, token)
	getCancel()
	if err != nil && isNativeHTTP401(err) {
		refreshed, rErr := p.nativeAccessToken(ctx, dialFn, true)
		if rErr != nil {
			return nil, false, rErr
		}
		token = refreshed
		getCtx2, getCancel2 := context.WithTimeout(ctx, min(reqTimeout, 30*time.Second))
		getRaw, err = client.doTunnelRequest(getCtx2, http.MethodGet, "/tun/m/assign", query, nil, token)
		getCancel2()
	}
	if err != nil {
		// GET 阶段绝无云端新建风险：区分上游业务拒绝与代理拨号/断流，全部保持 sentPost=false。
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && dialFn != nil {
			return nil, false, fmt.Errorf("%w：预检请求超时", ErrCLIProxyFailed)
		}
		return nil, false, classifyNativeTransportErr(ctx, dialFn, err)
	}

	var step1 struct {
		Token            string           `json:"token"`
		Endpoint         string           `json:"endpoint"`
		Accelerator      string           `json:"accelerator"`
		RuntimeProxyInfo RuntimeProxyInfo `json:"runtimeProxyInfo"`
	}
	if err := json.Unmarshal(getRaw, &step1); err != nil {
		return nil, false, fmt.Errorf("%w：解析谷歌分配预检响应失败: %w", ErrInvalidAllocationReply, err)
	}
	if ep := strings.TrimSpace(step1.Endpoint); ep != "" && strings.TrimSpace(step1.RuntimeProxyInfo.URL) != "" {
		return p.finalizeNativeAssignedSession(name, ep, accel, step1.Accelerator, variant, machineShape, step1.RuntimeProxyInfo, AllocChannelSyncTunnel, "", beforePersist)
	}
	xsrfToken := strings.TrimSpace(step1.Token)
	if xsrfToken == "" {
		return nil, false, fmt.Errorf("%w：谷歌分配预检响应缺少跨站防护令牌（X-Goog-Colab-Token）", ErrInvalidAllocationReply)
	}

	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	// 第 2 步：POST /tun/m/assign 提交分配；使用 allocationReceiptContext 确保已发出的同步 POST 收完回执不被首胜强杀，
	// 并通过 httptrace 精确区分「0 字节建连前失败」与「已发字节后断流/超时」。
	postCtx, postCancel := allocationReceiptContext(ctx, reqTimeout)
	defer postCancel()

	var postWireSent atomic.Bool
	tracedCtx := httptrace.WithClientTrace(postCtx, &httptrace.ClientTrace{
		WroteHeaders: func() { postWireSent.Store(true) },
		WroteRequest: func(httptrace.WroteRequestInfo) { postWireSent.Store(true) },
	})

	headers := map[string]string{
		HeaderColabXSRFToken: xsrfToken,
	}
	postRaw, err := client.doTunnelRequestWithReceipt(tracedCtx, http.MethodPost, "/tun/m/assign", query, headers, token, receipt)
	postCtxErr := postCtx.Err()
	sentPost := postWireSent.Load()
	if err != nil {
		if !sentPost {
			// 确凿 0 字节发往 POST 上游（如代理拨号/TLS 握手失败），复位 Started 标记允许上层毫秒级切换备胎。
			if receipt != nil {
				receipt.Started = false
			}
			if errors.Is(err, context.DeadlineExceeded) && !errors.Is(postCtxErr, context.Canceled) && dialFn != nil {
				return nil, false, fmt.Errorf("%w：建立代理连接超时", ErrCLIProxyFailed)
			}
			return nil, false, classifyNativeTransportErrWithCtxErr(postCtxErr, dialFn, err)
		}
		// POST 字节已发往上游：按 postCtxErr（而非已被首胜取消的外层 ctx）分类真实错误，
		// 确保 502/504、单次请求超时、503/429/412/401 与代理中途断流均不会被洗白为 context.Canceled。
		if errors.Is(err, context.DeadlineExceeded) && !errors.Is(postCtxErr, context.Canceled) {
			if receipt != nil {
				receipt.TimedOut = true
			}
			return nil, true, ErrCLIAllocationTimeout
		}
		return nil, true, classifyNativeTransportErrWithCtxErr(postCtxErr, dialFn, err)
	}

	var step2 struct {
		Accelerator      string           `json:"accelerator"`
		Endpoint         string           `json:"endpoint"`
		RuntimeProxyInfo RuntimeProxyInfo `json:"runtimeProxyInfo"`
	}
	if err := json.Unmarshal(postRaw, &step2); err != nil {
		return nil, true, fmt.Errorf("解析谷歌分配提交响应失败: %w", err)
	}
	ep := strings.TrimSpace(step2.Endpoint)
	if ep == "" {
		return nil, true, errors.New("谷歌分配提交响应缺少有效 endpoint")
	}
	return p.finalizeNativeAssignedSession(name, ep, accel, step2.Accelerator, variant, machineShape, step2.RuntimeProxyInfo, AllocChannelSyncTunnel, "", beforePersist)
}

// nativeAssignSessionAsync 经由谷歌公开异步接口（POST /v1beta/runtimes + GET /v1/operations/... 长轮询）申请运行时：
// 1）复用官方命令行访问令牌与 X-Goog-User-Project 请求头，经由 dialFn 多区域代理直拨；
// 2）跳过多余 GET /v1beta/runtimespecs 预检以节省往返，异步等待预算不少于 95 秒，跨过旧同步 30 秒 503 截断线；
// 3）POST 返回明确项目级结构化 403/404 时立即失效配额项目缓存并返回 fallback=true，当场无缝回退旧同步接口；
// 4）POST 受理进入后台操作后若发生取消或中断，强制等待操作落定并在成功时 DELETE + GET 404 核验防双计费。
func (p *CLIProfile) nativeAssignSessionAsync(
	ctx context.Context,
	name string,
	accelerator string,
	highMem bool,
	dialFn DialContextFunc,
	receipt *AllocationReceipt,
	quotaProject string,
	token string,
	reqTimeout time.Duration,
	lease *cliAsyncSlotLease,
	allowUniqueNew allowUniqueNewFunc,
	isKnown endpointKnownFunc,
	beforePersist sessionBeforePersistFunc,
) (session *CLIListedSession, sentPost bool, fallback bool, outToken string, err error) {
	defer lease.release()
	var intentID string
	defer func() {
		// sentPost=false is the existing definitive no-allocation contract
		// (including successful verified cleanup); retain unknown/successful
		// intents for bridge adoption or explicit reconciliation.
		if intentID != "" && !sentPost {
			if closeErr := receipt.recordPublicCreateIntent(intentID, false); closeErr != nil {
				session = nil
				sentPost = true
				fallback = false
				err = errors.Join(err, closeErr)
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, false, false, token, err
	}
	if receipt != nil {
		receipt.AllocChannel = AllocChannelAsyncV1Beta
	}

	postTimeout := cliAsyncPostTimeout
	if postTimeout <= 0 {
		postTimeout = 45 * time.Second
	}
	pollStepTimeout := cliAsyncOpPollTimeout
	if pollStepTimeout <= 0 {
		pollStepTimeout = 15 * time.Second
	}
	clientTimeout := max(postTimeout, pollStepTimeout) + 15*time.Second
	hc, cleanup, err := p.buildNativeHTTPClient(dialFn, clientTimeout)
	if err != nil {
		if dialFn != nil {
			return nil, false, false, token, fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(err.Error()))
		}
		return nil, false, false, token, err
	}
	defer cleanup()

	pubClient, err := NewClient(ClientOptions{
		PublicV1Beta: true,
		BaseURL:      gcpColabPublicBaseURL,
		QuotaProject: quotaProject,
		HTTPClient:   hc,
		Timeout:      postTimeout,
	})
	if err != nil {
		return nil, false, false, token, err
	}

	accel := ToAccelerator(accelerator)
	spec := publicRuntimeSpecFor(accel, highMem)
	sessionVariant := "GPU"
	switch spec.Variant {
	case "VARIANT_CPU":
		sessionVariant = "DEFAULT"
	case "VARIANT_TPU":
		sessionVariant = "TPU"
	}
	machineShape := "STANDARD"
	if spec.Shape == "SHAPE_HIGHMEM" {
		machineShape = "HIGH_RAM"
	}

	runtimeID := "nexus-" + uuid.NewString()
	sendCreate := func(tok string) (publicOperation, bool, time.Time, error, error) {
		var op publicOperation
		var wireSent atomic.Bool
		var wireAtMu sync.Mutex
		var wireAt time.Time
		markWireSent := func() {
			wireSent.Store(true)
			wireAtMu.Lock()
			if wireAt.IsZero() {
				wireAt = cliAsyncQuotaNow()
			}
			wireAtMu.Unlock()
		}
		attemptStart := cliAsyncQuotaNow()
		query := url.Values{"runtimeId": {runtimeID}, "requestId": {uuid.NewString()}}
		postCtx, cancelPost := allocationReceiptContext(ctx, postTimeout)
		defer cancelPost()
		tracedCtx := httptrace.WithClientTrace(postCtx, &httptrace.ClientTrace{
			WroteHeaders: markWireSent,
			WroteRequest: func(httptrace.WroteRequestInfo) { markWireSent() },
		})
		postErr := pubClient.publicRequestWithReceipt(
			tracedCtx,
			http.MethodPost,
			"/v1beta/runtimes",
			query,
			tok,
			map[string]any{"runtimeSpec": spec},
			&op,
			receipt,
		)
		postCtxErr := postCtx.Err()
		sent := wireSent.Load()
		wireAtMu.Lock()
		sentAt := wireAt
		wireAtMu.Unlock()
		if sent && sentAt.IsZero() {
			sentAt = attemptStart
		}
		return op, sent, sentAt, postCtxErr, postErr
	}

	if err := receipt.recordPublicCreateIntent(runtimeID, true); err != nil {
		return nil, false, false, token, err
	}
	intentID = runtimeID
	if err := receipt.record(runtimeID, ""); err != nil {
		return nil, false, false, token, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, false, token, err
	}

	op, postWireSent, postSentAt, postCtxErr, postErr := sendCreate(token)
	if postErr != nil && isNativeHTTP401(postErr) {
		// 401 重试前必须先复位回执状态，防止首次 401 的 HTTPStatus/HTTPComplete 污染二次重试或降级路径。
		if receipt != nil {
			receipt.Started = false
			receipt.HTTPStatus = 0
			receipt.HTTPComplete = false
		}
		refreshed, rErr := p.nativeAccessToken(ctx, dialFn, true)
		if rErr != nil {
			return nil, false, false, token, rErr
		}
		token = refreshed
		if closeErr := receipt.recordPublicCreateIntent(intentID, false); closeErr != nil {
			return nil, true, false, token, closeErr
		}
		intentID = ""
		runtimeID = "nexus-" + uuid.NewString()
		if err := receipt.recordPublicCreateIntent(runtimeID, true); err != nil {
			return nil, false, false, token, err
		}
		intentID = runtimeID
		if err := receipt.record(runtimeID, ""); err != nil {
			return nil, false, false, token, err
		}
		if err := ctx.Err(); err != nil {
			return nil, false, false, token, err
		}
		op, postWireSent, postSentAt, postCtxErr, postErr = sendCreate(token)
	}

	if postErr != nil {
		if !postWireSent {
			// 情况 A：0 字节建连前代理拨号失败，未消耗谷歌异步配额，不推进冷却窗。
			if receipt != nil {
				receipt.Started = false
			}
			if errors.Is(postErr, context.DeadlineExceeded) && !errors.Is(postCtxErr, context.Canceled) && dialFn != nil {
				return nil, false, false, token, fmt.Errorf("%w：异步接口建立代理连接超时", ErrCLIProxyFailed)
			}
			return nil, false, false, token, classifyNativeTransportErrWithCtxErr(postCtxErr, dialFn, postErr)
		}

		var apiErr *APIError
		if errors.As(postErr, &apiErr) && !apiErr.unstructuredBody && !errors.Is(postErr, ErrInvalidAllocationReply) {
			// 情况 B：异步 POST 返回 HTTP 429 或谷歌速率限流错误（非 412 活跃实例满）：
			// 仅让该号异步通道独立退避 65 秒并当场无缝降级走同步通道，绝不锁整号冷却 90 秒。
			if isPublicAsyncRateLimitAPIError(apiErr) {
				fb, recErr := fallbackSyncOnAsyncRateLimit(receipt, lease, postSentAt)
				return nil, false, fb, token, recErr
			}
			// 情况 D：配额项目级 403（含 SERVICE_DISABLED/CONSUMER_INVALID/BILLING_DISABLED）或 404（项目被删）：
			// 立即失效配额项目缓存、清空异步线索并无缝降级回退旧同步接口，绝不白白失败本轮抢卡。
			if isPublicQuotaProjectFallbackErr(apiErr) {
				reason := fmt.Sprintf("配额项目 %s 调用异步公开接口返回 HTTP %d，已失效缓存并无缝回退同步通道", quotaProject, apiErr.StatusCode)
				p.invalidateQuotaProject(quotaProject, reason)
				if receipt != nil {
					receipt.QuotaProjectStale = true
					receipt.AsyncFallbackReason = reason
					receipt.Started = false
					receipt.HTTPStatus = 0
					receipt.HTTPComplete = false
					receipt.AllocChannel = ""
				}
				if err := receipt.record("", ""); err != nil {
					return nil, false, false, token, err
				}
				return nil, false, true, token, nil
			}
			// 情况 C（明确业务拒绝 400/401/412、结构化 503 无库存、地区受限、账号级账单风控）：推进 62 秒冷却，云端确凿未建实例。
			if (apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && apiErr.StatusCode != http.StatusRequestTimeout) ||
				(apiErr.publicUnavailable && errors.Is(postErr, ErrNoCapacity)) {
				lease.markConsumed(postSentAt)
				return nil, false, false, token, postErr
			}
		}

		// 情况 C（POST 已发出字节但回执不明：超时/中途断流/非结构化响应）：按 postCtxErr 保留真实故障根因并清理防双计费。
		lease.markConsumed(postSentAt)
		abandonCause := classifyNativeTransportErrWithCtxErr(postCtxErr, dialFn, postErr)
		cleaned, cleanupErr := p.abandonNativePublicCreate(ctx, pubClient, dialFn, token, runtimeID, op, abandonCause)
		if cleaned {
			return nil, false, false, token, wrapCleanedAsyncError(ctx, abandonCause)
		}
		return nil, true, false, token, cleanupErr
	}

	// 已收到 200 OK 操作封套：先检查是否同步返回明确错误或无效封套。
	if op.Done && op.Error != nil {
		if op.hasValidError() {
			opErr := op.operationError()
			if isPublicAsyncRateLimitOpError(opErr) {
				fb, recErr := fallbackSyncOnAsyncRateLimit(receipt, lease, postSentAt)
				return nil, false, fb, token, recErr
			}
			lease.markConsumed(postSentAt)
			return nil, false, false, token, opErr
		}
		lease.markConsumed(postSentAt)
		cleaned, cleanupErr := p.abandonNativePublicCreate(ctx, pubClient, dialFn, token, runtimeID, op, ErrInvalidAllocationReply)
		if cleaned {
			return nil, false, false, token, wrapCleanedAsyncError(ctx, ErrInvalidAllocationReply)
		}
		return nil, true, false, token, cleanupErr
	}
	// 情况 C：POST 已受理，立刻以发出时刻 postSentAt + 62s 推进冷却窗口，后续长轮询期间保持 inFlight 独占。
	lease.markConsumed(postSentAt)
	if !op.Done && !validPublicOperation(op.Name) {
		invalidErr := errors.New("Colab 异步创建返回无效的后台操作标识")
		cleaned, cleanupErr := p.abandonNativePublicCreate(ctx, pubClient, dialFn, token, runtimeID, op, invalidErr)
		if cleaned {
			return nil, false, false, token, wrapCleanedAsyncError(ctx, invalidErr)
		}
		return nil, true, false, token, cleanupErr
	}
	// 非明确失败的回执且携带后台操作名时必须落盘 (runtimeID, op.Name)，确保进程停机或复核时 reviewCLI 可追踪操作态防双扣。
	if op.Name != "" && receipt.canReview() {
		if !validPublicOperation(op.Name) {
			invalidErr := errors.New("Colab 异步创建返回无效的后台操作标识")
			cleaned, cleanupErr := p.abandonNativePublicCreate(ctx, pubClient, dialFn, token, runtimeID, op, invalidErr)
			if cleaned {
				return nil, false, false, token, wrapCleanedAsyncError(ctx, invalidErr)
			}
			return nil, true, false, token, cleanupErr
		}
		if err := receipt.record(runtimeID, op.Name); err != nil {
			cleaned, cleanupErr := p.abandonNativePublicCreate(ctx, pubClient, dialFn, token, runtimeID, op, err)
			if cleaned {
				return nil, false, false, token, wrapCleanedAsyncError(ctx, err)
			}
			return nil, true, false, token, cleanupErr
		}
	}
	if err := ctx.Err(); err != nil {
		cleaned, cleanupErr := p.abandonNativePublicCreate(ctx, pubClient, dialFn, token, runtimeID, op, err)
		if cleaned {
			return nil, false, false, token, errCLIVerifiedCancel
		}
		return nil, true, false, token, cleanupErr
	}

	// 第 2 步：异步长轮询 GET /v1/operations/...（等待预算至少 95s，单次轮询超时 15s，间隔 1s）。
	asyncBudget := max(reqTimeout, cliAsyncMinWaitBudget)
	pollCtx, pollCancel := context.WithTimeout(ctx, asyncBudget)
	var pollErr error
	op, token, pollErr = p.waitNativePublicOperation(pollCtx, pubClient, dialFn, token, op, pollStepTimeout)
	pollTimedOut := pollCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
	pollCancel()
	if pollErr != nil {
		var cause error
		switch {
		case pollTimedOut && errors.Is(pollErr, context.DeadlineExceeded):
			if receipt != nil {
				receipt.TimedOut = true
			}
			cause = ErrCLITimeoutNoAllocation
		default:
			var pollCtxErr error
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				pollCtxErr = context.DeadlineExceeded
			}
			cause = classifyNativeTransportErrWithCtxErr(pollCtxErr, dialFn, pollErr)
		}
		cleaned, cleanupErr := p.abandonNativePublicCreate(ctx, pubClient, dialFn, token, runtimeID, op, cause)
		if cleaned {
			return nil, false, false, token, wrapCleanedAsyncError(ctx, cause)
		}
		return nil, true, false, token, cleanupErr
	}

	if op.Error != nil {
		if !op.hasValidError() {
			cleaned, cleanupErr := p.abandonNativePublicCreate(ctx, pubClient, dialFn, token, runtimeID, op, ErrInvalidAllocationReply)
			if cleaned {
				return nil, false, false, token, wrapCleanedAsyncError(ctx, ErrInvalidAllocationReply)
			}
			return nil, true, false, token, cleanupErr
		}
		opErr := op.operationError()
		if isPublicAsyncRateLimitOpError(opErr) {
			fb, recErr := fallbackSyncOnAsyncRateLimit(receipt, lease, postSentAt)
			return nil, false, fb, token, recErr
		}
		return nil, false, false, token, opErr
	}

	// 若操作落定瞬间外层任务恰好被首胜取消或停止，立即执行 DELETE + GET 404 防双开。
	if err := ctx.Err(); err != nil {
		cleaned, cleanupErr := p.abandonNativePublicCreate(ctx, pubClient, dialFn, token, runtimeID, op, err)
		if cleaned {
			return nil, false, false, token, errCLIVerifiedCancel
		}
		return nil, true, false, token, cleanupErr
	}

	// 第 3 步：GET /v1beta/runtimes/{runtimeId} 获取连接信息与真实隧道端点并校验落盘。
	var runtime publicRuntime
	getRuntime := func(tok string) error {
		getCtx, cancelGet := context.WithTimeout(ctx, pollStepTimeout)
		defer cancelGet()
		return pubClient.publicRequest(getCtx, http.MethodGet, "/v1beta/runtimes/"+runtimeID, nil, tok, nil, &runtime)
	}
	var getErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			wait := time.Duration(attempt) * 250 * time.Millisecond
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				getErr = ctx.Err()
				break
			case <-timer.C:
			}
			if ctx.Err() != nil {
				break
			}
		}
		getErr = getRuntime(token)
		if getErr != nil && isNativeHTTP401(getErr) && ctx.Err() == nil {
			if refreshed, rErr := p.nativeAccessToken(ctx, dialFn, true); rErr == nil {
				token = refreshed
				getErr = getRuntime(token)
			}
		}
		if getErr == nil || !isTransientPublicPollErr(getErr) || ctx.Err() != nil {
			break
		}
	}
	if getErr != nil {
		var getCtxErr error
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			getCtxErr = context.DeadlineExceeded
		}
		cause := classifyNativeTransportErrWithCtxErr(getCtxErr, dialFn, getErr)
		cleaned, cleanupErr := p.abandonNativePublicCreate(ctx, pubClient, dialFn, token, runtimeID, op, cause)
		if cleaned {
			return nil, false, false, token, wrapCleanedAsyncError(ctx, cause)
		}
		return nil, true, false, token, cleanupErr
	}

	assignment, assignErr := runtime.assignmentWithRuntimeID()
	ep := strings.TrimSpace(assignment.Endpoint)
	invalidRuntime := assignErr != nil ||
		assignment.PublicRuntimeID != runtimeID ||
		ep == "" ||
		!cliEndpointValue.MatchString(ep) ||
		(spec.Accelerator != "" && !strings.EqualFold(assignment.Accelerator, spec.Accelerator)) ||
		strings.TrimSpace(assignment.RuntimeProxyInfo.URL) == "" ||
		strings.TrimSpace(assignment.RuntimeProxyInfo.Token) == "" ||
		assignment.RuntimeProxyInfo.TokenExpiresInSeconds <= 0
	if invalidRuntime {
		badErr := errors.New("Colab 异步新运行时的标识、加速器或连接信息无效")
		cleaned, cleanupErr := p.abandonNativePublicCreate(ctx, pubClient, dialFn, token, runtimeID, op, badErr)
		if cleaned {
			return nil, false, false, token, wrapCleanedAsyncError(ctx, badErr)
		}
		return nil, true, false, token, cleanupErr
	}

	if ep == runtimeID {
		ep, assignment.RuntimeProxyInfo = p.resolveTunnelEndpointForPublicRuntime(ctx, dialFn, token, runtimeID, assignment, allowUniqueNew, isKnown)
		assignment.Endpoint = ep
	}
	if receipt != nil {
		receipt.PublicRuntimeID = runtimeID
		receipt.AllocChannel = AllocChannelAsyncV1Beta
	}
	sess, sent, finErr := p.finalizeNativeAssignedSession(
		name, ep, accel, assignment.Accelerator, sessionVariant, machineShape, assignment.RuntimeProxyInfo,
		AllocChannelAsyncV1Beta, runtimeID, beforePersist,
	)
	return sess, sent, false, token, finErr
}

func isTransientPublicPollErr(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusBadGateway ||
			apiErr.StatusCode == http.StatusGatewayTimeout ||
			(apiErr.StatusCode == http.StatusServiceUnavailable && !apiErr.publicUnavailable)
	}
	return false
}

func wrapCleanedAsyncError(ctx context.Context, cause error) error {
	if cause == nil {
		return errCLIVerifiedCancel
	}
	if errors.Is(cause, context.Canceled) {
		return errCLIVerifiedCancel
	}
	if isVerifiedNoExtraError(cause) {
		return cause
	}
	// 外层上下文已取消但失败根因为具体可行动错误（如代理故障、鉴权、限流、超额、超时或结构化接口错）时保留根因，避免吞错。
	var apiErr *APIError
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) &&
		!errors.As(cause, &apiErr) &&
		!errors.Is(cause, ErrCLIProxyFailed) &&
		!errors.Is(cause, ErrAuth) &&
		!errors.Is(cause, ErrRateLimit) &&
		!errors.Is(cause, ErrTooManyAssignments) &&
		!errors.Is(cause, ErrBillingRestricted) &&
		!errors.Is(cause, ErrGeoRestricted) &&
		!errors.Is(cause, ErrCLITimeoutNoAllocation) &&
		!errors.Is(cause, ErrCLIAllocationTimeout) &&
		!errors.Is(cause, context.DeadlineExceeded) {
		return errCLIVerifiedCancel
	}
	return &cliVerifiedCleanupError{cause: cause}
}

// waitNativePublicOperation 按固定节拍轮询后台操作直至完成，每次请求独立限时（默认 15 秒），
// 长轮询跨过令牌过期边界遇 HTTP 401 时自动刷新令牌续轮询，遇 502/504 等瞬时网关抖动执行有界短退避重试。
func (p *CLIProfile) waitNativePublicOperation(
	ctx context.Context,
	pubClient *Client,
	dialFn DialContextFunc,
	token string,
	op publicOperation,
	stepTimeout time.Duration,
) (publicOperation, string, error) {
	if op.Done {
		return op, token, nil
	}
	if !validPublicOperation(op.Name) {
		return op, token, errors.New("Colab 返回无效的后台操作标识")
	}
	if stepTimeout <= 0 {
		stepTimeout = 15 * time.Second
	}
	path := "/v1/" + op.Name
	transientRetries := 0
	var lastTransientErr error
	for !op.Done {
		if cErr := ctx.Err(); cErr != nil {
			if lastTransientErr != nil {
				return op, token, lastTransientErr
			}
			return op, token, cErr
		}
		var next publicOperation
		stepCtx, stepCancel := context.WithTimeout(ctx, stepTimeout)
		err := pubClient.publicRequest(stepCtx, http.MethodGet, path, nil, token, nil, &next)
		stepCancel()
		if err != nil && isNativeHTTP401(err) && ctx.Err() == nil {
			refreshed, rErr := p.nativeAccessToken(ctx, dialFn, true)
			if rErr != nil {
				return op, token, rErr
			}
			token = refreshed
			stepCtx2, stepCancel2 := context.WithTimeout(ctx, stepTimeout)
			err = pubClient.publicRequest(stepCtx2, http.MethodGet, path, nil, token, nil, &next)
			stepCancel2()
		}
		if err != nil {
			if isTransientPublicPollErr(err) && transientRetries < 2 && ctx.Err() == nil {
				lastTransientErr = err
				transientRetries++
				retryWait := time.Duration(transientRetries) * 250 * time.Millisecond
				t := time.NewTimer(retryWait)
				select {
				case <-ctx.Done():
					t.Stop()
					// 退避期间若外层上下文取消，必须保留已观测到的真实上游瞬时错误，严禁被 ctx.Err() 洗白。
					return op, token, err
				case <-t.C:
				}
				continue
			}
			return op, token, err
		}
		transientRetries = 0
		lastTransientErr = nil
		if next.Name != op.Name {
			return op, token, errors.New("Colab 后台操作标识不匹配")
		}
		op = next
		if op.Done {
			break
		}
		interval := publicOpPollInterval
		if interval <= 0 {
			interval = 10 * time.Millisecond
		}
		wait := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			wait.Stop()
			return op, token, ctx.Err()
		case <-wait.C:
		}
	}
	return op, token, nil
}

// abandonNativePublicCreate 在异步开机请求中途取消、超时或异常时执行有上限的防双扣收尾：
// 1）若已有未完成后台操作，脱离单路首胜取消等待操作落定（默认上限 90 秒）；
// 2）若操作落定且带有效业务错误，确认云端未创建实例（cleaned=true）；
// 3）否则立即 DELETE /v1beta/runtimes/{runtimeID}?allowMissing=true 并 GET 确认结构化 404 不存在；
// 4）当 dialFn != nil 且轮询/删除/核验遇代理或传输故障时，立即回退构造直连或账号默认出口的临时客户端（dial=nil）完成止损删卡；
// 5）任一环节未能确凿证明无残留时返回实现 ProxyFailed()/HasUnconfirmed() 且不包装 ErrCLIProxyFailed 的待核对错误。
func (p *CLIProfile) abandonNativePublicCreate(
	ctx context.Context,
	pubClient *Client,
	dialFn DialContextFunc,
	token string,
	runtimeID string,
	op publicOperation,
	cause error,
) (bool, error) {
	waitBudget := cliAsyncAbandonWaitBudget
	if waitBudget <= 0 {
		waitBudget = 90 * time.Second
	}
	delTimeout := cliAsyncAbandonDeleteTimeout
	if delTimeout <= 0 {
		delTimeout = 15 * time.Second
	}
	stepTimeout := cliAsyncOpPollTimeout
	if stepTimeout <= 0 {
		stepTimeout = 15 * time.Second
	}

	lifeCtx := cliLifetime(ctx)
	activeClient := pubClient
	activeDial := dialFn
	var fallbackCleanup func()
	defer func() {
		if fallbackCleanup != nil {
			fallbackCleanup()
		}
	}()

	switchToDefaultRoute := func() bool {
		if activeDial == nil || lifeCtx.Err() != nil {
			return false
		}
		fbHC, fbCleanup, fbErr := p.buildNativeHTTPClient(nil, max(delTimeout, stepTimeout)+10*time.Second)
		if fbErr != nil {
			return false
		}
		fbClient, cErr := NewClient(ClientOptions{
			PublicV1Beta: true,
			BaseURL:      gcpColabPublicBaseURL,
			QuotaProject: pubClient.quotaProject,
			HTTPClient:   fbHC,
			Timeout:      max(delTimeout, stepTimeout),
		})
		if cErr != nil {
			fbCleanup()
			return false
		}
		fallbackCleanup = fbCleanup
		activeClient = fbClient
		activeDial = nil
		return true
	}

	// 若触发清理的根因本身已是区域代理故障，直接切回直连/账号默认出口止损，避免死磕已失效代理。
	if activeDial != nil && hasProxyFailedSignal(cause) {
		switchToDefaultRoute()
	}

	if op.Name != "" && !op.Done {
		cleanupCtx, cancel := context.WithTimeout(lifeCtx, waitBudget)
		settled, newTok, waitErr := p.waitNativePublicOperation(cleanupCtx, activeClient, activeDial, token, op, stepTimeout)
		op = settled
		if newTok != "" {
			token = newTok
		}
		if waitErr != nil && !op.Done && shouldFallbackAbandonToDefaultRoute(waitErr) && switchToDefaultRoute() {
			settled2, newTok2, waitErr2 := p.waitNativePublicOperation(cleanupCtx, activeClient, activeDial, token, op, stepTimeout)
			op = settled2
			if newTok2 != "" {
				token = newTok2
			}
			waitErr = waitErr2
		}
		cancel()
		if waitErr != nil {
			cause = errors.Join(cause, waitErr)
		}
		if op.Done && op.hasValidError() {
			return true, cause
		}
	}

	tryDelete := func(removeCtx context.Context) error {
		dErr := activeClient.publicDelete(removeCtx, token, runtimeID)
		if dErr != nil && isNativeHTTP401(dErr) {
			refreshed, rErr := p.nativeAccessToken(removeCtx, activeDial, true)
			if rErr != nil {
				return rErr
			}
			token = refreshed
			dErr = activeClient.publicDelete(removeCtx, token, runtimeID)
		}
		if dErr != nil {
			var apiErr *APIError
			if errors.As(dErr, &apiErr) && apiErr.publicNotFound {
				return nil
			}
		}
		return dErr
	}

	removeCtx, stop := context.WithTimeout(lifeCtx, delTimeout)
	delErr := tryDelete(removeCtx)
	stop()
	if delErr != nil && shouldFallbackAbandonToDefaultRoute(delErr) && switchToDefaultRoute() {
		fbRemoveCtx, fbStop := context.WithTimeout(lifeCtx, delTimeout)
		delErr = tryDelete(fbRemoveCtx)
		fbStop()
	}

	if delErr == nil && (op.Done || (op.Name == "" && structuredNoCapacity(cause))) {
		tryConfirmAbsent := func(checkCtx context.Context) (*ListedAssignment, error) {
			rem, gErr := activeClient.GetAssignment(checkCtx, token, runtimeID)
			if gErr != nil && isNativeHTTP401(gErr) {
				refreshed, rErr := p.nativeAccessToken(checkCtx, activeDial, true)
				if rErr != nil {
					return nil, rErr
				}
				token = refreshed
				rem, gErr = activeClient.GetAssignment(checkCtx, token, runtimeID)
			}
			return rem, gErr
		}
		verifyCtx, verifyStop := context.WithTimeout(lifeCtx, delTimeout)
		remaining, getErr := tryConfirmAbsent(verifyCtx)
		verifyStop()
		if getErr != nil && shouldFallbackAbandonToDefaultRoute(getErr) && switchToDefaultRoute() {
			fbCheckCtx, fbStop := context.WithTimeout(lifeCtx, delTimeout)
			remaining, getErr = tryConfirmAbsent(fbCheckCtx)
			fbStop()
		}
		if getErr == nil && remaining == nil {
			return true, cause
		}
		delErr = getErr
	}
	return false, buildAsyncUnconfirmedError(runtimeID, cause, delErr)
}

func (p *CLIProfile) finalizeNativeAssignedSession(
	name string,
	endpoint string,
	requestedAccel string,
	returnedAccel string,
	variant string,
	machineShape string,
	proxyInfo RuntimeProxyInfo,
	allocChannel string,
	publicRuntimeID string,
	beforePersist sessionBeforePersistFunc,
) (*CLIListedSession, bool, error) {
	if beforePersist != nil {
		if err := beforePersist(endpoint); err != nil {
			return nil, true, err
		}
	}
	gotAccel := strings.TrimSpace(returnedAccel)
	if gotAccel == "" {
		gotAccel = requestedAccel
	}
	now := time.Now().UTC()
	expiresAt := proxyInfo.ExpiresAt(now)
	if expiresAt.IsZero() {
		expiresAt = now.Add(time.Hour)
	}
	stateEntry := cliSessionStateFileEntry{
		Name:           name,
		Token:          strings.TrimSpace(proxyInfo.Token),
		URL:            strings.TrimSpace(proxyInfo.URL),
		Endpoint:       endpoint,
		TokenExpiresAt: expiresAt.UTC().Format(time.RFC3339),
		Variant:        variant,
		Accelerator:    gotAccel,
		MachineShape:   machineShape,
	}
	if err := p.persistNativeSessionState(stateEntry); err != nil {
		// 即使本地落盘失败，云端实例已真实创建；返回 sentPost=true 让上层经云端清单接管或核对，绝不漏释。
		return nil, true, fmt.Errorf("云端已分配但写入本地会话状态失败: %w", err)
	}
	return &CLIListedSession{
		Name:            name,
		Endpoint:        endpoint,
		Accelerator:     gotAccel,
		PublicRuntimeID: publicRuntimeID,
		AllocChannel:    allocChannel,
	}, true, nil
}

// nativeStopEndpoint 原生经 HTTP/2 调用 /tun/m/unassign/{endpoint} 停卡；
// 本地 sessions.json 清理推迟至后续 verifyStoppedOnRouteLocked 双查确认离线后再执行，防未停先删别名导致无名孤儿卡。
func (p *CLIProfile) nativeStopEndpoint(ctx context.Context, name, endpoint string, dialFn DialContextFunc) error {
	client, cleanup, err := p.nativeColabClient(dialFn, 30*time.Second)
	if err != nil {
		return err
	}
	defer cleanup()

	token, err := p.nativeAccessToken(ctx, dialFn, false)
	if err != nil {
		return err
	}
	err = client.Unassign(ctx, token, endpoint)
	if err != nil && isNativeHTTP401(err) {
		token, rErr := p.nativeAccessToken(ctx, dialFn, true)
		if rErr != nil {
			return rErr
		}
		err = client.Unassign(ctx, token, endpoint)
	}
	if err != nil {
		var apiErr *APIError
		// 仅结构化 404（非代理/网关非结构化 HTML 404）视作云端已释放不存在，交由后续两次强确认核验。
		if !(errors.As(err, &apiErr) && (apiErr.publicNotFound || (apiErr.StatusCode == http.StatusNotFound && !apiErr.unstructuredBody))) {
			return classifyNativeTransportErr(ctx, dialFn, err)
		}
	}
	return nil
}
