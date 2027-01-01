// 包 gateway 的数据面通用 HTTP 鉴权、JSON 响应编码、错误映射与词元提取工具。
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

const (
	maxV1JSONBodyBytes    = 4 << 20  // 4 MiB 常规单次推理请求体保护上限（守护非视频 /v1/* 接口）
	maxVideoJSONBodyBytes = 32 << 20 // 32 MiB 视频生成与异步任务请求体保护上限（容纳首尾双帧内联参考图）
)

// validateRequestModelName 统一校验全部 /v1/* 请求中的 model 字段：
// 必须为非空字符串、字节长度 <= MaxRequestModelBytes 且不含 NUL（\x00）或控制字符。
func validateRequestModelName(raw any) (string, string, string) {
	if raw == nil {
		return "", "missing_model", "缺少必填字段 model"
	}
	s, ok := raw.(string)
	if !ok {
		return "", "invalid_model", "字段 model 必须为字符串类型"
	}
	if strings.ContainsRune(s, 0) {
		return "", "invalid_model", "字段 model 不能包含空字节或非法控制字符"
	}
	clean := strings.TrimSpace(s)
	if clean == "" {
		return "", "missing_model", "缺少必填字段 model"
	}
	if len(clean) > MaxRequestModelBytes {
		return "", "invalid_model", fmt.Sprintf("字段 model 长度超出 %d 字节上限", MaxRequestModelBytes)
	}
	for _, r := range clean {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return "", "invalid_model", "字段 model 不能包含非法控制字符"
		}
	}
	return clean, "", ""
}

// setGatewayAttemptHeaders 为命中上游候选节点的响应（含成功、上游错误透传与全候选失败 502 兜底）统一补齐节点与模式追踪头。
func setGatewayAttemptHeaders(w http.ResponseWriter, nodeID, mode string) {
	if w == nil {
		return
	}
	if cleanNode := strings.TrimSpace(nodeID); cleanNode != "" {
		w.Header().Set("X-Nexus-Node-Id", cleanNode)
	}
	if cleanMode := strings.TrimSpace(mode); cleanMode != "" {
		w.Header().Set("X-Nexus-Mode", cleanMode)
	}
}

// 在响应头提交前处理调用方取消。单次上游调用自身超时仍按原策略切换节点。
func (s *Service) finishCanceledRequest(w http.ResponseWriter, r *http.Request, started time.Time, entry GatewayRequestLog) bool {
	if r.Context().Err() == nil {
		return false
	}
	entry.StatusCode = 499
	entry.ErrorMessage = "客户端已取消请求"
	entry.LatencyMS = time.Since(started).Milliseconds()
	s.LogRequest(context.WithoutCancel(r.Context()), entry)
	setGatewayAttemptHeaders(w, entry.NodeID, entry.Mode)
	w.WriteHeader(entry.StatusCode)
	return true
}

// extractGatewayAPIKeyForProtocol 按协议优先级提取网关密钥：Anthropic 优先读标准 x-api-key 并兼容 Bearer，其余优先读 Bearer 并兼容 x-api-key。
func extractGatewayAPIKeyForProtocol(r *http.Request, protocol string) string {
	readBearer := func() string {
		authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
		if len(authHeader) > 7 && strings.EqualFold(authHeader[:7], "Bearer ") {
			return strings.TrimSpace(authHeader[7:])
		}
		return ""
	}
	readXAPIKey := func() string {
		return strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	if strings.EqualFold(strings.TrimSpace(protocol), "anthropic") {
		if xKey := readXAPIKey(); xKey != "" {
			return xKey
		}
		return readBearer()
	}
	if tok := readBearer(); tok != "" {
		return tok
	}
	return readXAPIKey()
}

var allModelInferenceScopes = []string{"chat", "messages", "images", "videos", "audio", "embeddings"}

// 在同一请求内固定已验证的模式和模型，防止模式切换后路由、模拟执行和审计读取到不同模式。
type fixedBindingContextKey struct{}
type fixedBinding struct{ model, mode string }

// sampledModeContextKey 在单次数据面请求路由前锁定采样后的运行模式快照，杜绝同一次请求中途切换 live/simulation 导致路由、执行与审计分裂。
type sampledModeContextKey struct{}

type requestedDeploymentIDContextKey struct{}

// HeaderNexusDeploymentID 指定精确实例试聊锁定的请求头（HTTP 规范大小写不敏感）。
const HeaderNexusDeploymentID = "X-Nexus-Deployment-ID"

func withSampledMode(ctx context.Context, mode core.RuntimeMode) context.Context {
	if mode != core.ModeLive && mode != core.ModeSimulation {
		return ctx
	}
	return context.WithValue(ctx, sampledModeContextKey{}, mode)
}

func withRequestedDeploymentID(ctx context.Context, deploymentID string) context.Context {
	clean := strings.TrimSpace(deploymentID)
	if clean == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requestedDeploymentIDContextKey{}, clean)
}

func requestedDeploymentIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(requestedDeploymentIDContextKey{}).(string)
	return strings.TrimSpace(v)
}

// extractRequestedDeploymentID 从请求头 X-Nexus-Deployment-ID（或兼容查询参数 deployment_id）提取精确部署锁定编号并校验合法性。
func extractRequestedDeploymentID(r *http.Request) (string, error) {
	if r == nil {
		return "", nil
	}
	raw := strings.TrimSpace(r.Header.Get(HeaderNexusDeploymentID))
	if raw == "" && r.URL != nil {
		raw = strings.TrimSpace(r.URL.Query().Get("deployment_id"))
	}
	if raw == "" {
		return "", nil
	}
	if len(raw) > 128 {
		return "", errors.New("请求头 X-Nexus-Deployment-ID 长度不能超过 128 字节")
	}
	for _, ch := range raw {
		if ch <= 0x20 || ch == 0x7f {
			return "", errors.New("请求头 X-Nexus-Deployment-ID 不能包含空白或控制字符")
		}
	}
	return raw, nil
}

// isMeaningfulSSEDataLine 判定当前 SSE 行是否为承载非空载荷的有效 data: 帧（仅此类行允许重置流式空闲看门狗，纯空行与 : keepalive 注释不得续命）。
func isMeaningfulSSEDataLine(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "data:") {
		return false
	}
	return strings.TrimSpace(strings.TrimPrefix(trimmed, "data:")) != ""
}

type v1AuthOutcomeCallbackKey struct{}

// WithV1AuthOutcomeCallback 在请求上下文中注册鉴权结果回调，供外层数据面限流中间件：
// 1. 精准区分「本地网关密钥 401 拒绝」与「已通过本地鉴权后的上游 401 透传」，绝不误封合法客户端；
// 2. 在数据库鉴权完成瞬间立即释放并发查库槽位，完全不影响后续长流推理并发。
func WithV1AuthOutcomeCallback(ctx context.Context, fn func(invalidLocalKey bool)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, v1AuthOutcomeCallbackKey{}, fn)
}

func notifyV1AuthOutcome(ctx context.Context, invalidLocalKey bool) {
	if ctx == nil {
		return
	}
	if fn, ok := ctx.Value(v1AuthOutcomeCallbackKey{}).(func(bool)); ok && fn != nil {
		fn(invalidLocalKey)
	}
}

// 解除固定后原卡的旧密钥仍保留模式范围，鉴权已确认它只授权一个模型。
func (key GatewayKey) restrictedModel() string {
	if key.FixedMode != "" && len(key.AllowedModels) == 1 {
		return key.AllowedModels[0]
	}
	return ""
}

// 模型详情和推理按相同大小写匹配，短名只允许指向已绑定的完整模型。
func matchesRestrictedModel(model, requested string) bool {
	return requested == model || !strings.Contains(requested, "/") && strings.HasSuffix(model, "/"+requested)
}

// authenticateV1 校验数据面密钥、作用域与每分钟限流，失败时写入协议错误并返回 nil 请求。
func (s *Service) authenticateV1(w http.ResponseWriter, r *http.Request, scope, protocol string) (GatewayKey, *http.Request) {
	var allowed []string
	if strings.TrimSpace(scope) != "" {
		allowed = []string{strings.TrimSpace(scope)}
	}
	return s.authenticateV1Scopes(w, r, allowed, protocol, true)
}

// authenticateV1AnyModelScope 允许任意推理模型作用域访问 /v1/models 元数据接口，且不扣减推理每分钟 RPM 配额。
func (s *Service) authenticateV1AnyModelScope(w http.ResponseWriter, r *http.Request, protocol string) (GatewayKey, *http.Request) {
	return s.authenticateV1Scopes(w, r, allModelInferenceScopes, protocol, false)
}

// MinAudioTimeoutSeconds 音频合成、语音转写与 L4 音乐生成模态强制保底超时秒数（300 秒，防长转写、长分句合成与卸载音乐 504）。
const MinAudioTimeoutSeconds = 300

func (s *Service) authenticateV1JobControl(w http.ResponseWriter, r *http.Request) (GatewayKey, *http.Request) {
	key, req := s.authenticateV1Scopes(w, r, []string{"images"}, "openai-image", false)
	if req == nil {
		return key, nil
	}
	if allowed, wait := s.allowRPM("image-job-control:"+key.ID, 120); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		writeOpenAIError(w, http.StatusTooManyRequests, "生图任务控制接口请求过于频繁，请稍后重试", "rate_limit_error", "image_job_control_rate_limited")
		return GatewayKey{}, nil
	}
	return key, req
}

// authenticateV1VideoJobControl 校验视频异步任务控制面接口（查询/SSE/取消）的密钥作用域与独立控制面限流，不消耗推理 RPM。
func (s *Service) authenticateV1VideoJobControl(w http.ResponseWriter, r *http.Request) (GatewayKey, *http.Request) {
	key, req := s.authenticateV1Scopes(w, r, []string{"videos"}, "openai-video", false)
	if req == nil {
		return key, nil
	}
	if allowed, wait := s.allowRPM("video-job-control:"+key.ID, 120); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		writeOpenAIError(w, http.StatusTooManyRequests, "视频任务控制接口请求过于频繁，请稍后重试", "rate_limit_error", "video_job_control_rate_limited")
		return GatewayKey{}, nil
	}
	return key, req
}

func (s *Service) authenticateV1Scopes(w http.ResponseWriter, r *http.Request, allowedScopes []string, protocol string, consumeRPM bool) (GatewayKey, *http.Request) {
	rawKey := extractGatewayAPIKeyForProtocol(r, protocol)
	var (
		key GatewayKey
		err error
	)
	if consumeRPM {
		key, err = s.VerifyGatewayKeyAnyScope(r.Context(), rawKey, allowedScopes)
	} else {
		key, err = s.VerifyGatewayKeyAnyScopeNoRPM(r.Context(), rawKey, allowedScopes)
	}
	// 已识别的过期、限流和作用域拒绝同样需要记录鉴权时的模式。
	if model := key.restrictedModel(); model != "" {
		binding := fixedBinding{model: model, mode: key.FixedMode}
		r = r.WithContext(context.WithValue(r.Context(), fixedBindingContextKey{}, binding))
	}
	if err == nil {
		notifyV1AuthOutcome(r.Context(), false)
		return key, r
	}
	writeError := writeOpenAIError
	if protocol == "anthropic" {
		writeError = func(w http.ResponseWriter, status int, message, _, code string) {
			writeAnthropicErrorWithCode(w, status, message, code)
		}
	}
	switch {
	case errors.Is(err, ErrKeyExpired):
		notifyV1AuthOutcome(r.Context(), true)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: protocol, Model: "-", KeyID: key.ID, RoutingStrategy: DefaultRoutingStrategy,
			StatusCode: http.StatusUnauthorized, ErrorMessage: err.Error(),
		})
		writeError(w, http.StatusUnauthorized, err.Error(), "authentication_error", "key_expired")
	case errors.Is(err, ErrRateLimited):
		notifyV1AuthOutcome(r.Context(), false)
		retryAfter := 1
		keyID := key.ID
		var rlErr *RateLimitError
		if errors.As(err, &rlErr) {
			if rlErr.RetryAfterSeconds > 0 {
				retryAfter = rlErr.RetryAfterSeconds
			}
			if keyID == "" {
				keyID = rlErr.Key.ID
			}
		}
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: protocol, Model: "-", KeyID: keyID, RoutingStrategy: DefaultRoutingStrategy,
			StatusCode: http.StatusTooManyRequests, ErrorMessage: err.Error(),
		})
		writeError(w, http.StatusTooManyRequests, err.Error(), "rate_limit_error", "rate_limit_exceeded")
	case errors.Is(err, ErrKeyScopeDenied):
		notifyV1AuthOutcome(r.Context(), false)
		if consumeRPM {
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: protocol, Model: "-", KeyID: key.ID, RoutingStrategy: DefaultRoutingStrategy,
				StatusCode: http.StatusForbidden, ErrorMessage: err.Error(),
			})
		}
		writeError(w, http.StatusForbidden, err.Error(), "permission_error", "insufficient_scope")
	case errors.Is(err, ErrKeyVerifyUnavailable):
		notifyV1AuthOutcome(r.Context(), false)
		writeError(w, http.StatusServiceUnavailable, ErrKeyVerifyUnavailable.Error(), "server_error", "auth_store_unavailable")
	default:
		notifyV1AuthOutcome(r.Context(), true)
		writeError(w, http.StatusUnauthorized, ErrKeyUnauthorized.Error(), "authentication_error", "invalid_api_key")
	}
	return GatewayKey{}, nil
}

// enforceKeyModelAccess 在路由前校验当前密钥的模型白名单；未命中严返 403 + code=model_not_allowed 并落审计含真实 key_id。
func (s *Service) enforceKeyModelAccess(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	modelName, protocol string,
	started time.Time,
) bool {
	if model := key.restrictedModel(); model != "" {
		// 仍允许按短名请求有组织前缀的模型，候选部署在 loadActiveDeployments 按完整标识过滤。
		if matchesRestrictedModel(model, modelName) {
			return true
		}
		s.rejectModelNotAllowed(w, r, key, modelName, protocol, started)
		return false
	}
	if len(key.AllowedModels) == 0 || keyAllowsModelName(key.AllowedModels, modelName) {
		return true
	}
	// 请求短名可匹配授权模型，实际命中部署必须按完整白名单再次校验。
	if !strings.Contains(modelName, "/") {
		for _, allowed := range key.AllowedModels {
			if modelNameMatchLevel(allowed, modelName) > 0 {
				return true
			}
		}
	}
	s.rejectModelNotAllowed(w, r, key, modelName, protocol, started)
	return false
}

func (s *Service) rejectModelNotAllowed(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	modelName, protocol string,
	started time.Time,
) {
	msg := fmt.Sprintf("%s：「%s」（该密钥仅授权访问：%s）", ErrModelNotAllowed.Error(), modelName, strings.Join(key.AllowedModels, "、"))
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol:        protocol,
		Model:           modelName,
		KeyID:           key.ID,
		RoutingStrategy: DefaultRoutingStrategy,
		StatusCode:      http.StatusForbidden,
		LatencyMS:       time.Since(started).Milliseconds(),
		ErrorMessage:    msg,
	})
	if strings.EqualFold(strings.TrimSpace(protocol), "anthropic") {
		writeAnthropicErrorWithCode(w, http.StatusForbidden, msg, "model_not_allowed")
		return
	}
	writeOpenAIError(w, http.StatusForbidden, msg, "permission_error", "model_not_allowed")
}

// writeUpstreamStatusError 如实透传上游业务状态码（尤其是 4xx），绝不误包为 502。
func writeUpstreamStatusError(w http.ResponseWriter, upErr *UpstreamStatusError) {
	errType := strings.TrimSpace(upErr.ErrorType)
	if errType == "" {
		if upErr.StatusCode >= 400 && upErr.StatusCode < 500 {
			errType = "invalid_request_error"
		} else {
			errType = "upstream_model_error"
		}
	}
	errCode := strings.TrimSpace(upErr.ErrorCode)
	if errCode == "" {
		errCode = fmt.Sprintf("upstream_http_%d", upErr.StatusCode)
	}
	writeOpenAIError(w, upErr.StatusCode, upErr.Message, errType, errCode)
}

// EffectiveUpstreamTimeout 计算各模态实际生效的上游超时时长：
// 视频与图像模态强制保底 >= 600 秒，音频模态（含合成与转写）强制保底 >= 300 秒。
func EffectiveUpstreamTimeout(cfgTimeoutSec int, modality string) time.Duration {
	sec := max(5, cfgTimeoutSec)
	switch strings.ToLower(strings.TrimSpace(modality)) {
	case "video":
		if sec < MinVideoTimeoutSeconds {
			sec = MinVideoTimeoutSeconds
		}
	case "image":
		if sec < MinImageTimeoutSeconds {
			sec = MinImageTimeoutSeconds
		}
	case "audio", "audio-speech", "audio-transcriptions":
		if sec < MinAudioTimeoutSeconds {
			sec = MinAudioTimeoutSeconds
		}
	}
	return time.Duration(sec) * time.Second
}

func (s *Service) effectiveStreamHeaderTimeout(cfgTimeoutSec int) time.Duration {
	if s.streamHeaderTimeout > 0 {
		return s.streamHeaderTimeout
	}
	return EffectiveUpstreamTimeout(cfgTimeoutSec, "chat")
}

func (s *Service) effectiveStreamIdleTimeout(cfgTimeoutSec int) time.Duration {
	if s.streamIdleTimeout > 0 {
		return s.streamIdleTimeout
	}
	return EffectiveUpstreamTimeout(cfgTimeoutSec, "chat")
}

// streamIdleWatchdog 基于单定时器实现零 goroutine 泄漏的流式逐帧空闲超时看门狗：
// 只要上游持续吐出思考或正文词元，每次读到数据行即重置计时，绝不因总对话时长超过 timeout 误杀长思考流。
type streamIdleWatchdog struct {
	mu       sync.Mutex
	timer    *time.Timer
	duration time.Duration
	stopped  bool
	timedOut atomic.Bool
}

func newStreamIdleWatchdog(cancel context.CancelFunc, idleTimeout time.Duration) *streamIdleWatchdog {
	w := &streamIdleWatchdog{duration: idleTimeout}
	if idleTimeout <= 0 {
		return w
	}
	w.timer = time.AfterFunc(idleTimeout, func() {
		w.timedOut.Store(true)
		cancel()
	})
	return w
}

func (w *streamIdleWatchdog) Reset() {
	if w == nil || w.duration <= 0 {
		return
	}
	w.mu.Lock()
	if !w.stopped && w.timer != nil {
		w.timer.Reset(w.duration)
	}
	w.mu.Unlock()
}

func (w *streamIdleWatchdog) Stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.stopped = true
	if w.timer != nil {
		w.timer.Stop()
	}
	w.mu.Unlock()
}

func (w *streamIdleWatchdog) TimedOut() bool {
	return w != nil && w.timedOut.Load()
}

// formatUpstreamConnError 将底层网络连接/解析/隧道错误归类为不含节点 IP、端口、临时隧道域名或本地路径的安全中文摘要，
// 同时将脱敏凭据后的完整底层错误写入服务端警告日志供排障。
func formatUpstreamConnError(label string, err error) string {
	if err == nil {
		return label + "连接异常"
	}
	if errors.Is(err, ErrUpstreamRedirectBlocked) {
		return fmt.Sprintf("%s连接异常：%s", label, ErrUpstreamRedirectBlocked.Error())
	}
	slog.Warn("网关上游连接失败", "service", label, "detail", RedactSecretText(err.Error()))
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("%s请求超时，节点未在限定时间内响应", label)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Sprintf("%s连接已取消", label)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Sprintf("%s网络通信超时", label)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return fmt.Sprintf("%s节点域名解析失败", label)
	}
	low := strings.ToLower(err.Error())
	switch {
	case strings.Contains(low, "connection refused") || strings.Contains(low, "actively refused"):
		return fmt.Sprintf("%s连接被拒绝，上游推理服务尚未就绪或已退出", label)
	case strings.Contains(low, "connection reset") || strings.Contains(low, "broken pipe") || strings.Contains(low, "unexpected eof") || strings.Contains(low, "eof"):
		return fmt.Sprintf("%s连接被对端意外中断", label)
	case strings.Contains(low, "tls") || strings.Contains(low, "x509") || strings.Contains(low, "certificate"):
		return fmt.Sprintf("%s TLS 握手或证书校验异常", label)
	case strings.Contains(low, "tunnel") || strings.Contains(low, "ssh") || strings.Contains(low, "proxy"):
		return fmt.Sprintf("%s节点隧道建连异常", label)
	}
	// 若是本域已结构化的无 URL/路径中文错误（如端点格式无效、保留地址、节点未就绪），安全保留；否则统一归类摘要。
	var urlErr *url.Error
	var opErr *net.OpError
	if !errors.As(err, &urlErr) && !errors.As(err, &opErr) {
		msg := RedactSecretText(err.Error())
		if !strings.Contains(msg, "://") && !strings.Contains(msg, "dial tcp") && !strings.Contains(msg, "/") {
			return fmt.Sprintf("%s：%s", label, msg)
		}
	}
	return fmt.Sprintf("%s连接异常，请检查节点状态或稍后重试", label)
}

// computeFailoverBudget 计算多候选节点故障转移的请求级总超时预算，
// 避免 MaxRetries=2..10 时按单节点 300s 线性乘算成 15~55 分钟长阻塞。
func computeFailoverBudget(perAttemptTimeout time.Duration, maxAttempts int) time.Duration {
	if maxAttempts <= 1 || perAttemptTimeout <= 0 {
		return perAttemptTimeout
	}
	extra := min(perAttemptTimeout, 60*time.Second)
	total := perAttemptTimeout + extra
	linear := perAttemptTimeout * time.Duration(maxAttempts)
	if linear < total {
		return linear
	}
	return total
}

// openUpstreamStream 仅对建连与等待上游响应头阶段施加 headerTimeout；
// 拿到响应头后立刻解除首响头定时器并通过原子状态机互斥裁决，杜绝贴边返回后回调异步杀流，后续读流由逐帧空闲看门狗接管。
func (s *Service) openUpstreamStream(
	parentCtx context.Context,
	headerTimeout time.Duration,
	buildReq func(context.Context) (*http.Request, error),
) (*http.Response, context.CancelFunc, error) {
	streamCtx, cancelStream := context.WithCancel(parentCtx)
	const (
		headerTimerActive int32 = 0
		headerTimerDone   int32 = 1
		headerTimerFired  int32 = 2
	)
	var timerState atomic.Int32
	var headerTimer *time.Timer
	if headerTimeout > 0 {
		headerTimer = time.AfterFunc(headerTimeout, func() {
			if timerState.CompareAndSwap(headerTimerActive, headerTimerFired) {
				cancelStream()
			}
		})
	}
	req, err := buildReq(streamCtx)
	if err != nil {
		if headerTimer != nil {
			headerTimer.Stop()
			timerState.CompareAndSwap(headerTimerActive, headerTimerDone)
		}
		cancelStream()
		return nil, nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := s.httpClient.Do(req)
	timedOut := false
	if headerTimer != nil {
		headerTimer.Stop()
		// 严格 CAS 互斥裁决：若主协程赢下 active->done，回调即使延迟调度也绝不再取消 streamCtx；
		// 若回调先赢下 active->fired，则主协程确定性感知超时并清理响应体。
		if !timerState.CompareAndSwap(headerTimerActive, headerTimerDone) {
			timedOut = timerState.Load() == headerTimerFired
		}
	}
	if timedOut {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		cancelStream()
		return nil, nil, fmt.Errorf("上游流式推理首响头超时（超过 %s 未返回响应头）", headerTimeout)
	}
	if err != nil {
		cancelStream()
		return nil, nil, errors.New(formatUpstreamConnError("上游流式推理", err))
	}
	return resp, cancelStream, nil
}

// upstreamResponseMetaError 在不改动 UpstreamStatusError 导出结构的前提下，沿错误链透传：
// 1）上游 HTTP 429 经规范校验且同源有效的 Retry-After 等待头与过期时刻；
// 2）流式首包前失败或取消时上游已明确上报的可信用量（供外层日志归因，避免 0/0 丢失）。
type upstreamResponseMetaError struct {
	err              error
	retryAfter       string
	retryAfterExpiry time.Time
	hasRetryAfter    bool
	observedPrompt   int
	observedComp     int
	hasObservedUsage bool
}

func (e *upstreamResponseMetaError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *upstreamResponseMetaError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

const maxUpstreamRetryAfterSeconds = 365 * 24 * 60 * 60

// parseUpstreamRetryAfter 依据 RFC 9110 严格校验上游 Retry-After 响应头：
// 仅接受非负纯十进制整数秒数或未过期的标准 HTTP-date；非法格式、负值、控制字符与已过期时间一律丢弃。
func parseUpstreamRetryAfter(raw string, now time.Time) (headerVal string, expiresAt time.Time, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 128 {
		return "", time.Time{}, false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] == 0x7f {
			return "", time.Time{}, false
		}
	}
	allDigits := true
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		sec, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil || sec < 0 || sec > maxUpstreamRetryAfterSeconds {
			return "", time.Time{}, false
		}
		if sec == 0 {
			return "0", time.Time{}, true
		}
		return strconv.FormatInt(sec, 10), now.Add(time.Duration(sec) * time.Second), true
	}
	parsedTime, err := http.ParseTime(trimmed)
	if err != nil {
		return "", time.Time{}, false
	}
	if !parsedTime.After(now) {
		return "", time.Time{}, false
	}
	if parsedTime.Sub(now) > time.Duration(maxUpstreamRetryAfterSeconds)*time.Second {
		return "", time.Time{}, false
	}
	return parsedTime.UTC().Format(http.TimeFormat), parsedTime.UTC(), true
}

// classifyUpstreamHTTPResponse 统一封装上游非 2xx 分类，并在上游确为 HTTP 429 时保留经规范校验的 Retry-After。
func classifyUpstreamHTTPResponse(serviceLabel string, resp *http.Response, rawBody []byte) error {
	if resp == nil {
		return ClassifyUpstreamHTTPStatus(serviceLabel, http.StatusBadGateway, rawBody)
	}
	upErr := ClassifyUpstreamHTTPStatus(serviceLabel, resp.StatusCode, rawBody)
	if resp.StatusCode == http.StatusTooManyRequests {
		if val, exp, ok := parseUpstreamRetryAfter(resp.Header.Get("Retry-After"), time.Now()); ok {
			return &upstreamResponseMetaError{
				err:              upErr,
				retryAfter:       val,
				retryAfterExpiry: exp,
				hasRetryAfter:    true,
			}
		}
	}
	return upErr
}

// applyUpstreamRetryAfterHeader 仅当最终输出给客户端的错误确系同源上游 429 且等待提示仍未过期时，回写 Retry-After。
func applyUpstreamRetryAfterHeader(w http.ResponseWriter, statusCode int, err error) {
	if w == nil || statusCode != http.StatusTooManyRequests || err == nil {
		return
	}
	var meta *upstreamResponseMetaError
	if !errors.As(err, &meta) || !meta.hasRetryAfter || strings.TrimSpace(meta.retryAfter) == "" {
		return
	}
	var upErr *UpstreamStatusError
	if !errors.As(meta.err, &upErr) || upErr.StatusCode != http.StatusTooManyRequests {
		return
	}
	if !meta.retryAfterExpiry.IsZero() && !time.Now().Before(meta.retryAfterExpiry) {
		return
	}
	w.Header().Set("Retry-After", meta.retryAfter)
}

func wrapUpstreamObservedUsage(err error, promptTokens, compTokens int) error {
	if err == nil {
		return nil
	}
	return &upstreamResponseMetaError{
		err:              err,
		observedPrompt:   max(0, promptTokens),
		observedComp:     max(0, compTokens),
		hasObservedUsage: true,
	}
}

func extractObservedUsageFromError(err error) (int, int) {
	if err == nil {
		return 0, 0
	}
	var meta *upstreamResponseMetaError
	if errors.As(err, &meta) && meta.hasObservedUsage {
		return max(0, meta.observedPrompt), max(0, meta.observedComp)
	}
	return 0, 0
}

func readStreamUpstreamError(label string, resp *http.Response, cancelStream context.CancelFunc, timeout time.Duration) error {
	// 上游已给出错误状态。只在限定时间内补读诊断；正文中断时仍按原状态和已读内容分类。
	watchdog := newStreamIdleWatchdog(cancelStream, timeout)
	defer watchdog.Stop()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	return classifyUpstreamHTTPResponse(label, resp, body)
}

// writeOpenAIError 输出 OpenAI 标准结构化错误 JSON，便于各类客户端清晰展示中文诊断。
func writeOpenAIError(w http.ResponseWriter, statusCode int, message, errType, code string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{
		"error": map[string]any{
			"message": redactSecretTextWithLimit(message, 600),
			"type":    errType,
			"code":    code,
		},
	})
}

// writeRouteError 将路由与模态隔离错误统一映射为 404 / 503 标准结构化错误。
func writeRouteError(w http.ResponseWriter, err error) int {
	status, errType, code := classifyRouteError(err)
	writeOpenAIError(w, status, err.Error(), errType, code)
	return status
}

func classifyRouteError(err error) (int, string, string) {
	var ambigErr *AmbiguousModelError
	if errors.As(err, &ambigErr) || errors.Is(err, ErrModelAmbiguous) {
		return http.StatusBadRequest, "invalid_request_error", "ambiguous_model"
	}
	var mmErr *ModalityMismatchError
	if errors.As(err, &mmErr) {
		return http.StatusNotFound, "invalid_request_error", "model_modality_mismatch"
	}
	if errors.Is(err, ErrDeploymentModelMismatch) {
		return http.StatusNotFound, "invalid_request_error", "deployment_model_mismatch"
	}
	if errors.Is(err, ErrDeploymentNotFound) {
		return http.StatusNotFound, "invalid_request_error", "deployment_not_found"
	}
	if errors.Is(err, ErrDeploymentUnavailable) {
		return http.StatusServiceUnavailable, "service_unavailable_error", "deployment_unavailable"
	}
	if errors.Is(err, ErrModelNotFound) {
		return http.StatusNotFound, "invalid_request_error", "model_not_found"
	}
	if errors.Is(err, ErrNoHealthyNodes) {
		return http.StatusServiceUnavailable, "service_unavailable_error", "no_healthy_nodes"
	}
	return http.StatusBadGateway, "upstream_error", "routing_error"
}

func writeJSON(w http.ResponseWriter, statusCode int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(payload)
}

// readJSONMap 通过标准 http.MaxBytesReader 限制单次 JSON 请求体 <= 4 MiB，超限时显式返回 ErrPayloadTooLarge 以输出 413。
// 保持 float64 默认解码行为以兼容媒体/音频参数校验调用方。
func readJSONMap(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	return readJSONMapWithLimit(w, r, maxV1JSONBodyBytes, false)
}

// readJSONMapUseNumber 在对话与 Anthropic 入口使用 json.Decoder.UseNumber() 解码，避免超过 53 位的 64 位整数（如雪花 ID）经 float64 舍入丢精度。
func readJSONMapUseNumber(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	return readJSONMapWithLimit(w, r, maxV1JSONBodyBytes, true)
}

// readVideoJSONMap 仅供视频同步生成（/v1/videos/generations）与视频异步任务（/v1/videos/jobs）使用，
// 允许携带首尾双帧内联参考图（上限 32 MiB），并启用 UseNumber 保留 64 位随机种子精度。
func readVideoJSONMap(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	return readJSONMapWithLimit(w, r, maxVideoJSONBodyBytes, true)
}

func readJSONMapWithLimit(w http.ResponseWriter, r *http.Request, maxBytes int64, useNumber bool) (map[string]any, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return nil, fmt.Errorf("%w（上限 %d 字节）", ErrPayloadTooLarge, maxBytesErr.Limit)
		}
		return nil, fmt.Errorf("读取请求体失败: %w", err)
	}
	var payload map[string]any
	if useNumber {
		if !json.Valid(raw) {
			return nil, fmt.Errorf("请求体不是合法的 UTF-8 JSON 对象")
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&payload); err != nil || payload == nil {
			return nil, fmt.Errorf("请求体不是合法的 UTF-8 JSON 对象")
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("请求体不是合法的 UTF-8 JSON 对象")
		}
	} else {
		if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
			return nil, fmt.Errorf("请求体不是合法的 UTF-8 JSON 对象")
		}
	}
	if !inlineMediaOnly(payload) {
		return nil, fmt.Errorf("多模态媒体仅支持内联 data: 数据，请勿传入远端地址")
	}
	return payload, nil
}

// writeJSONBodyReadError 统一把请求体超限映射为标准 HTTP 413 Payload Too Large，其余解析错误映射为 400。
func writeJSONBodyReadError(w http.ResponseWriter, protocol string, err error) {
	status := http.StatusBadRequest
	code := "invalid_json"
	if errors.Is(err, ErrPayloadTooLarge) {
		status = http.StatusRequestEntityTooLarge
		code = "payload_too_large"
	}
	if strings.EqualFold(strings.TrimSpace(protocol), "anthropic") {
		writeAnthropicErrorWithCode(w, status, err.Error(), code)
		return
	}
	writeOpenAIError(w, status, err.Error(), "invalid_request_error", code)
}

// readBodyWithLimit 采用 limit+1 策略读取响应体：一旦超出上限立即返回 ErrResponseTooLarge，绝不静默截断。
func readBodyWithLimit(r io.Reader, maxBytes int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("%w（上限 %d 字节）", ErrResponseTooLarge, maxBytes)
	}
	return raw, nil
}

// decodeChatCompletion checks the common upstream contract before either client protocol reports success.
func decodeChatCompletion(body []byte) (map[string]any, error) {
	var completion map[string]any
	if err := decodeJSONBytesUseNumber(body, &completion); err != nil || completion == nil {
		return nil, errors.New("上游返回了无效的对话 JSON")
	}
	if completion["error"] != nil {
		if clientErr := classifyEmbeddedUpstreamClientError("对话推理引擎", completion["error"]); clientErr != nil {
			return nil, clientErr
		}
		return nil, errors.New("上游对话响应缺少有效的 choices")
	}
	choices, _ := completion["choices"].([]any)
	if len(choices) == 0 {
		return nil, errors.New("上游对话响应缺少有效的 choices")
	}
	for _, item := range choices {
		choice, _ := item.(map[string]any)
		if _, ok := choice["message"].(map[string]any); !ok {
			return nil, errors.New("上游对话选项缺少 message 对象")
		}
	}
	MirrorChatReasoningResponse(completion)
	normalizeChatCompletionToolCalls(completion)
	return completion, nil
}

func decodeJSONBytesUseNumber(raw []byte, dst any) error {
	if !json.Valid(raw) {
		return errors.New("非法 JSON 文本")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("JSON 存在多余尾随内容")
	}
	return nil
}

func validateStreamType(resp *http.Response) error {
	return validateStreamTypeWithTimeout(resp, nil, 10*time.Second)
}

func validateStreamTypeWithTimeout(resp *http.Response, cancelStream context.CancelFunc, timeout time.Duration) error {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err == nil && mediaType == "text/event-stream" {
		return nil
	}
	// 某些兼容反代/引擎在流式请求遇 4xx/500 业务错时返回 HTTP 200 application/json 内嵌 {"error":...}：
	// 读取诊断正文必须受限时看门狗保护，杜绝上游发出 200 JSON 头后卡死造成协程与在途计数永久泄漏。
	if err == nil && (mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")) && resp.Body != nil {
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
		var timedOut atomic.Bool
		abortRead := func() {
			timedOut.Store(true)
			if cancelStream != nil {
				cancelStream()
			}
			_ = resp.Body.Close()
		}
		watchdog := newStreamIdleWatchdog(abortRead, timeout)
		body, rErr := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
		watchdog.Stop()
		if timedOut.Load() {
			return fmt.Errorf("上游返回非流式 JSON 响应且读取正文超时（超过 %s）", timeout)
		}
		if rErr == nil && len(body) > 0 {
			var obj map[string]any
			if decodeJSONBytesUseNumber(body, &obj) == nil && obj != nil && obj["error"] != nil {
				if clientErr := classifyEmbeddedUpstreamClientError("流式对话推理引擎", obj["error"]); clientErr != nil {
					return clientErr
				}
			}
		}
	}
	return errors.New("上游未返回 SSE 事件流")
}

// streamPreHeaderErrorReadTimeout 计算流式建连后、尚未向客户端发头前读取 4xx/5xx 或 200 JSON 诊断正文的上限时长。
func streamPreHeaderErrorReadTimeout(headerTimeout, idleTimeout time.Duration) time.Duration {
	if headerTimeout > 0 && (idleTimeout <= 0 || headerTimeout < idleTimeout) {
		return headerTimeout
	}
	if idleTimeout > 0 {
		return idleTimeout
	}
	return 10 * time.Second
}

func decodeChatChunk(raw string) (map[string]any, error) {
	var chunk map[string]any
	if err := decodeJSONBytesUseNumber([]byte(raw), &chunk); err != nil || chunk == nil {
		return nil, errors.New("上游发送了无效的 SSE 对话事件")
	}
	if chunk["error"] != nil {
		if clientErr := classifyEmbeddedUpstreamClientError("流式对话推理引擎", chunk["error"]); clientErr != nil {
			return nil, clientErr
		}
		return nil, errors.New("上游报告流式推理失败")
	}
	if _, ok := chunk["choices"].([]any); ok {
		return chunk, nil
	}
	// 放行 vLLM / llama-server stream_options.include_usage=true 返回的纯 usage 统计尾帧（choices 可能为 null 或省略）
	if _, ok := chunk["usage"].(map[string]any); ok {
		return chunk, nil
	}
	return nil, errors.New("上游 SSE 对话事件缺少 choices")
}

func cloneShallowMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	maps.Copy(out, src)
	if ctk, ok := src["chat_template_kwargs"].(map[string]any); ok {
		nested := make(map[string]any, len(ctk))
		maps.Copy(nested, ctk)
		out["chat_template_kwargs"] = nested
	}
	return out
}

func setSSEHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Connection", "keep-alive")
}

func extractUsageInts(payload map[string]any) (promptTokens, completionTokens int) {
	usage, _ := payload["usage"].(map[string]any)
	prompt, output := reportedChatCounts(usage)
	return max(0, prompt), max(0, output)
}

// estimateChatPromptTokens 零大缓冲直算提示词估算词元数（补算历史思考字段与多模态媒体块，避免整段拼接后转 []rune 放大内存）。
func estimateChatPromptTokens(payload map[string]any) int {
	if payload == nil {
		return 0
	}
	totalRunes := 0
	mediaTokens := 0
	addText := func(s string) {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			return
		}
		if totalRunes > 0 {
			totalRunes++
		}
		totalRunes += utf8.RuneCountInString(trimmed)
	}
	var addJSONValue func(v any, depth int)
	addJSONValue = func(v any, depth int) {
		if v == nil || depth > 24 {
			return
		}
		switch x := v.(type) {
		case string:
			addText(x)
		case json.Number:
			totalRunes += len(x) + 1
		case float64, int, int64, bool:
			totalRunes += 4
		case map[string]any:
			for k, val := range x {
				totalRunes += utf8.RuneCountInString(k) + 3
				addJSONValue(val, depth+1)
			}
		case []any:
			for _, elem := range x {
				addJSONValue(elem, depth+1)
			}
		}
	}
	// 兼容 Anthropic 顶层 system 文本或块数组。
	if sysStr, ok := payload["system"].(string); ok {
		addText(sysStr)
	} else if sysBlocks, ok := payload["system"].([]any); ok {
		for _, sb := range sysBlocks {
			if bm, ok := sb.(map[string]any); ok {
				if txt, ok := bm["text"].(string); ok {
					addText(txt)
				}
			}
		}
	}
	if msgs, ok := payload["messages"].([]any); ok {
		for _, m := range msgs {
			mm, ok := m.(map[string]any)
			if !ok {
				continue
			}
			// 补算历史思考内容（优先 reasoning_content，为空再回退 reasoning，避免镜像双算）。
			if rc, _ := mm["reasoning_content"].(string); strings.TrimSpace(rc) != "" {
				addText(rc)
			} else if r, _ := mm["reasoning"].(string); strings.TrimSpace(r) != "" {
				addText(r)
			}
			if c, ok := mm["content"].(string); ok {
				addText(c)
			} else if parts, ok := mm["content"].([]any); ok {
				for _, p := range parts {
					pm, ok := p.(map[string]any)
					if !ok {
						continue
					}
					if txt, ok := pm["text"].(string); ok {
						addText(txt)
					}
					typ := strings.ToLower(strings.TrimSpace(asString(pm["type"])))
					switch {
					case typ == "image_url" || typ == "image" || pm["image_url"] != nil:
						mediaTokens += 85
					case typ == "audio_url" || typ == "input_audio" || typ == "audio" || pm["audio_url"] != nil:
						mediaTokens += 64
					case typ == "video_url" || typ == "video" || pm["video_url"] != nil:
						mediaTokens += 256
					}
				}
			}
			if fc, ok := mm["function_call"].(map[string]any); ok {
				addJSONValue(fc["name"], 0)
				addJSONValue(fc["arguments"], 0)
			}
			if tcs, ok := mm["tool_calls"].([]any); ok {
				for _, tcItem := range tcs {
					if tc, ok := tcItem.(map[string]any); ok {
						if fn, ok := tc["function"].(map[string]any); ok {
							addJSONValue(fn["name"], 0)
							addJSONValue(fn["arguments"], 0)
						}
					}
				}
			}
		}
	}
	if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
		addJSONValue(tools, 0)
	}
	if fns, ok := payload["functions"].([]any); ok && len(fns) > 0 {
		addJSONValue(fns, 0)
	}
	textTokens := 0
	if totalRunes > 0 {
		textTokens = max(1, (totalRunes+2)/3)
	}
	return textTokens + mediaTokens
}

func (s *Service) upstreamTimeout(ctx context.Context) int {
	cfg, err := s.GetConfig(ctx)
	if err != nil || cfg.TimeoutSeconds <= 0 {
		return DefaultTimeoutSeconds
	}
	return cfg.TimeoutSeconds
}

// 在 JSON 转发和协议转换之前检查所有嵌套内容块，包括工具返回的媒体。
func isInlineMediaURL(s string) bool {
	s = strings.TrimSpace(s)
	return len(s) >= 5 && strings.EqualFold(s[:5], "data:")
}

type mediaCheckContext uint8

const (
	mediaCtxRoot mediaCheckContext = iota
	mediaCtxMessagesList
	mediaCtxMessageItem
	mediaCtxMessageContentList
	mediaCtxMessageContentBlock
	mediaCtxOther
)

func isMediaBlockKind(kind string) bool {
	switch kind {
	case "image", "input_image", "image_url",
		"audio", "input_audio", "audio_url",
		"video", "input_video", "video_url",
		"file", "input_file", "document":
		return true
	default:
		return false
	}
}

// looksLikeRemoteMediaRef 识别伪装在 data/file_data 字段中的远端协议头或 UNC 路径，
// 同时放行纯 base64 数据（包含 JPEG 常见的 /9j/ 开头）与合法 data: 内联数据。
func looksLikeRemoteMediaRef(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || isInlineMediaURL(trimmed) {
		return false
	}
	low := strings.ToLower(trimmed)
	for _, prefix := range []string{
		"http://", "https://", "file://", "file:", "ftp://", "ftps://",
		"ws://", "wss://", "gopher://", "dict://", "s3://", "gs://", "smb://", `\\`,
	} {
		if strings.HasPrefix(low, prefix) {
			return true
		}
	}
	if idx := strings.Index(low, "://"); idx > 0 && idx <= 24 {
		validScheme := true
		for i := 0; i < idx; i++ {
			c := low[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
				validScheme = false
				break
			}
		}
		if validScheme {
			return true
		}
	}
	return false
}

// isInlineMediaRefValue 递归校验媒体块的位置引用字段，仅允许空值或 data: 内联数据，拦截外链与本地路径。
func isInlineMediaRefValue(val any) bool {
	if val == nil {
		return true
	}
	switch ev := val.(type) {
	case string:
		return strings.TrimSpace(ev) == "" || isInlineMediaURL(ev)
	case map[string]any:
		for _, subKey := range []string{
			"url", "file_url", "media_url", "image_url", "audio_url", "video_url",
			"path", "audio_path", "file_path", "image_path", "video_path",
			"image", "audio", "video",
		} {
			if sv, exists := ev[subKey]; exists && sv != nil {
				if !isInlineMediaRefValue(sv) {
					return false
				}
			}
		}
		for _, dataKey := range []string{"data", "file_data"} {
			if dv, exists := ev[dataKey]; exists && dv != nil {
				s, ok := dv.(string)
				if !ok || looksLikeRemoteMediaRef(s) {
					return false
				}
			}
		}
		return true
	case []any:
		for _, item := range ev {
			if !isInlineMediaRefValue(item) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func inlineMediaOnly(value any) bool {
	return inlineMediaOnlyCtx(value, mediaCtxRoot)
}

func inlineMediaOnlyCtx(value any, ctx mediaCheckContext) bool {
	switch v := value.(type) {
	case []any:
		elemCtx := mediaCtxOther
		switch ctx {
		case mediaCtxMessagesList:
			elemCtx = mediaCtxMessageItem
		case mediaCtxMessageContentList:
			elemCtx = mediaCtxMessageContentBlock
		}
		for _, elem := range v {
			if !inlineMediaOnlyCtx(elem, elemCtx) {
				return false
			}
		}
	case map[string]any:
		kind := strings.ToLower(strings.TrimSpace(asString(v["type"])))
		role := strings.ToLower(strings.TrimSpace(asString(v["role"])))
		inMediaBlock := isMediaBlockKind(kind) ||
			(ctx == mediaCtxMessageContentBlock &&
				kind != "text" && kind != "tool_use" && kind != "tool_result" &&
				kind != "thinking" && kind != "redacted_thinking")
		for k, elem := range v {
			lk := strings.ToLower(k)
			switch lk {
			case "tools", "functions", "response_format", "guided_json", "structured_outputs",
				"output_config", "metadata", "chat_template_kwargs", "tool_choice":
				// 仅在请求根层级跳过工具声明、结构化输出定义与非媒体元数据，禁止在嵌套载荷内伪造同名键绕过校验。
				if ctx == mediaCtxRoot {
					continue
				}
			case "tool_calls":
				// 仅在消息对象层级跳过历史工具调用参数。
				if ctx == mediaCtxMessageItem {
					continue
				}
			case "function_call":
				// 仅在根层级（旧版工具选择）与消息对象层级（历史函数调用）跳过。
				if ctx == mediaCtxRoot || ctx == mediaCtxMessageItem {
					continue
				}
			case "content":
				// 仅在消息对象层级且 role 为 tool/function 直接回传非媒体 JSON 对象时豁免（转发前会统一序列化为纯文本）。
				if ctx == mediaCtxMessageItem && (role == "tool" || role == "function") {
					if obj, ok := elem.(map[string]any); ok {
						objTyp := strings.ToLower(strings.TrimSpace(asString(obj["type"])))
						if !isMediaBlockKind(objTyp) {
							continue
						}
					}
				}
			case "input":
				// 严格限定仅在 messages 内容块数组直接元素且 type 为 tool_use 时豁免工具入参，
				// 彻底封堵顶层以 input 为主载荷的接口（如 /v1/embeddings）伪造 type:tool_use 绕过校验。
				if ctx == mediaCtxMessageContentBlock && kind == "tool_use" {
					continue
				}
			case "image_url", "last_image_url", "audio_url", "video_url", "file_url":
				if elem == nil {
					continue
				}
				// 请求根层级允许空字符串 image_url / last_image_url 交由后续视频参数校验器按未传处理，
				// 非空字符串与对象值仍严格限定 data: 内联协议以防 SSRF/本地路径读取。
				if ctx == mediaCtxRoot && (lk == "image_url" || lk == "last_image_url") {
					if s, ok := elem.(string); ok && strings.TrimSpace(s) == "" {
						continue
					}
				}
				url := elem
				if obj, ok := elem.(map[string]any); ok {
					url = obj["url"]
				}
				if s, ok := url.(string); !ok || !isInlineMediaURL(s) {
					return false
				}
			case "image", "last_image":
				// 请求根层级（如视频首尾帧别名 image / last_image）或媒体内容块出现非空引用时，严格拦截外链与本地路径。
				if (ctx == mediaCtxRoot || inMediaBlock) && elem != nil {
					if !isInlineMediaRefValue(elem) {
						return false
					}
				}
			case "url", "media_url", "input_image", "audio", "input_audio",
				"video", "input_video", "file", "input_file", "document",
				"path", "file_path", "image_path", "video_path":
				// 媒体内容块（image/input_image/audio/video/file/document 等）或消息内容块上下文中直带外链/路径时强制仅允许 data: 内联数据。
				if inMediaBlock && elem != nil {
					if !isInlineMediaRefValue(elem) {
						return false
					}
				}
			case "data", "file_data":
				if inMediaBlock && elem != nil {
					if s, ok := elem.(string); ok {
						if looksLikeRemoteMediaRef(s) {
							return false
						}
					}
				}
			case "audio_path", "ref_audio", "spk_audio_prompt":
				// 封堵语音合成/克隆参考音频路径类字段绕过内联数据防线（拦截 http/https/file/本地绝对或相对路径及畸形非字符串值）。
				if elem == nil {
					continue
				}
				switch ev := elem.(type) {
				case string:
					if strings.TrimSpace(ev) != "" && !isInlineMediaURL(ev) {
						return false
					}
				case map[string]any:
					for _, subKey := range []string{"url", "audio_path", "path"} {
						if sv, exists := ev[subKey]; exists && sv != nil {
							s, ok := sv.(string)
							if !ok || (strings.TrimSpace(s) != "" && !isInlineMediaURL(s)) {
								return false
							}
						}
					}
				case []any:
					for _, item := range ev {
						s, ok := item.(string)
						if !ok || (strings.TrimSpace(s) != "" && !isInlineMediaURL(s)) {
							return false
						}
					}
				default:
					return false
				}
			case "references":
				// 顶层 references（如 Drama-3 / SGLang Omni 参考音色列表）必须为合法数组，且内部所有音频路径/链接均严格限定为 data: 内联数据。
				if ctx == mediaCtxRoot {
					if elem == nil {
						continue
					}
					refList, ok := elem.([]any)
					if !ok || len(refList) > 32 {
						return false
					}
					for _, item := range refList {
						refObj, ok := item.(map[string]any)
						if !ok || refObj == nil {
							return false
						}
						for _, rk := range []string{"audio_path", "audio", "audio_url", "url", "path", "ref_audio"} {
							if rv, exists := refObj[rk]; exists && rv != nil {
								s, ok := rv.(string)
								if !ok || (strings.TrimSpace(s) != "" && !isInlineMediaURL(s)) {
									return false
								}
							}
						}
					}
				}
			case "source":
				if source, ok := elem.(map[string]any); ok {
					typ := strings.ToLower(strings.TrimSpace(asString(source["type"])))
					rawURL, hasURL := source["url"]
					if typ == "url" || (kind == "image" && hasURL && rawURL != nil) {
						s, ok := rawURL.(string)
						if !ok || !isInlineMediaURL(s) {
							return false
						}
					} else if hasURL && rawURL != nil {
						// 不限外层内容块类型（如 document/audio/video），只要 source.url 存在非空外链一律阻断。
						if s, ok := rawURL.(string); ok {
							if strings.TrimSpace(s) != "" && !isInlineMediaURL(s) {
								return false
							}
						} else {
							return false
						}
					}
					if typ != "text" {
						if rawData, hasData := source["data"]; hasData && rawData != nil {
							if s, ok := rawData.(string); ok && looksLikeRemoteMediaRef(s) {
								return false
							}
						}
					}
				}
			}
			nextCtx := mediaCtxOther
			if ctx == mediaCtxRoot && lk == "messages" {
				nextCtx = mediaCtxMessagesList
			} else if ctx == mediaCtxMessageItem && lk == "content" {
				nextCtx = mediaCtxMessageContentList
			}
			if !inlineMediaOnlyCtx(elem, nextCtx) {
				return false
			}
		}
	}
	return true
}
func refreshStreamDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(30 * time.Second))
}

// 通过包装器取得真实底层 Flush 错误。没有流式能力的响应写入器仍可在返回时一次性发送。
func flushStream(w http.ResponseWriter) error {
	err := http.NewResponseController(w).Flush()
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}
