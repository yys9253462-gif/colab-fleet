// 包 gateway 的数据面通用 HTTP 鉴权、JSON 响应编码、错误映射与词元提取工具。
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

const maxV1JSONBodyBytes = 4 * 1024 * 1024 // 4 MiB 单次推理请求体保护上限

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

// 在响应头提交前处理调用方取消。单次上游调用自身超时仍按原策略切换节点。
func (s *Service) finishCanceledRequest(w http.ResponseWriter, r *http.Request, started time.Time, entry GatewayRequestLog) bool {
	if r.Context().Err() == nil {
		return false
	}
	entry.StatusCode = 499
	entry.ErrorMessage = "客户端已取消请求"
	entry.LatencyMS = time.Since(started).Milliseconds()
	s.LogRequest(context.WithoutCancel(r.Context()), entry)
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
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: protocol, Model: "-", KeyID: key.ID, RoutingStrategy: DefaultRoutingStrategy,
			StatusCode: http.StatusUnauthorized, ErrorMessage: err.Error(),
		})
		writeError(w, http.StatusUnauthorized, err.Error(), "authentication_error", "key_expired")
	case errors.Is(err, ErrRateLimited):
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
		if consumeRPM {
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: protocol, Model: "-", KeyID: key.ID, RoutingStrategy: DefaultRoutingStrategy,
				StatusCode: http.StatusForbidden, ErrorMessage: err.Error(),
			})
		}
		writeError(w, http.StatusForbidden, err.Error(), "permission_error", "insufficient_scope")
	case errors.Is(err, ErrKeyVerifyUnavailable):
		writeError(w, http.StatusServiceUnavailable, ErrKeyVerifyUnavailable.Error(), "server_error", "auth_store_unavailable")
	default:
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

// EffectiveUpstreamTimeout 计算各模态实际生效的上游超时时长：视频模态强制保底 >= 600 秒。
func EffectiveUpstreamTimeout(cfgTimeoutSec int, modality string) time.Duration {
	sec := max(5, cfgTimeoutSec)
	if strings.EqualFold(strings.TrimSpace(modality), "video") && sec < MinVideoTimeoutSeconds {
		sec = MinVideoTimeoutSeconds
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

// openUpstreamStream 仅对建连与等待上游响应头阶段施加 headerTimeout；
// 拿到响应头后立刻解除首响头定时器，后续读流由逐帧空闲看门狗接管，彻底消除长思考总时长硬杀 BUG。
func (s *Service) openUpstreamStream(
	parentCtx context.Context,
	headerTimeout time.Duration,
	buildReq func(context.Context) (*http.Request, error),
) (*http.Response, context.CancelFunc, error) {
	streamCtx, cancelStream := context.WithCancel(parentCtx)
	var headerTimedOut atomic.Bool
	var headerTimer *time.Timer
	if headerTimeout > 0 {
		headerTimer = time.AfterFunc(headerTimeout, func() {
			headerTimedOut.Store(true)
			cancelStream()
		})
	}
	req, err := buildReq(streamCtx)
	if err != nil {
		if headerTimer != nil {
			headerTimer.Stop()
		}
		cancelStream()
		return nil, nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := s.httpClient.Do(req)
	if headerTimer != nil {
		headerTimer.Stop()
	}
	if err != nil {
		cancelStream()
		if headerTimedOut.Load() {
			return nil, nil, fmt.Errorf("上游流式推理首响头超时（超过 %s 未返回响应头）", headerTimeout)
		}
		return nil, nil, fmt.Errorf("上游流式推理连接异常：%s", RedactSecretText(err.Error()))
	}
	return resp, cancelStream, nil
}

func readStreamUpstreamError(label string, resp *http.Response, cancelStream context.CancelFunc, timeout time.Duration) error {
	// 上游已给出错误状态。只在限定时间内补读诊断；正文中断时仍按原状态和已读内容分类。
	watchdog := newStreamIdleWatchdog(cancelStream, timeout)
	defer watchdog.Stop()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	return ClassifyUpstreamHTTPStatus(label, resp.StatusCode, body)
}

// writeOpenAIError 输出 OpenAI 标准结构化错误 JSON，便于各类客户端清晰展示中文诊断。
func writeOpenAIError(w http.ResponseWriter, statusCode int, message, errType, code string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": RedactSecretText(message),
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
func readJSONMap(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxV1JSONBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return nil, fmt.Errorf("%w（上限 %d 字节）", ErrPayloadTooLarge, maxBytesErr.Limit)
		}
		return nil, fmt.Errorf("读取请求体失败: %w", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		return nil, fmt.Errorf("请求体不是合法的 UTF-8 JSON 对象")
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
		writeAnthropicError(w, status, err.Error())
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
	if err := json.Unmarshal(body, &completion); err != nil {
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

func validateStreamType(resp *http.Response) error {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "text/event-stream" {
		return errors.New("上游未返回 SSE 事件流")
	}
	return nil
}

func decodeChatChunk(raw string) (map[string]any, error) {
	var chunk map[string]any
	if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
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

func estimateChatPromptTokens(payload map[string]any) int {
	var sb strings.Builder
	writeField := func(v any) {
		switch s := v.(type) {
		case string:
			if strings.TrimSpace(s) != "" {
				sb.WriteString(s)
				sb.WriteByte(' ')
			}
		case map[string]any, []any:
			if b, err := marshalJSONNoEscape(s); err == nil && len(b) > 0 {
				sb.Write(b)
				sb.WriteByte(' ')
			}
		}
	}
	if msgs, ok := payload["messages"].([]any); ok {
		for _, m := range msgs {
			mm, ok := m.(map[string]any)
			if !ok {
				continue
			}
			if c, ok := mm["content"].(string); ok {
				sb.WriteString(c)
				sb.WriteByte(' ')
			} else if parts, ok := mm["content"].([]any); ok {
				for _, p := range parts {
					if pm, ok := p.(map[string]any); ok {
						if txt, ok := pm["text"].(string); ok {
							sb.WriteString(txt)
							sb.WriteByte(' ')
						}
					}
				}
			}
			if fc, ok := mm["function_call"].(map[string]any); ok {
				writeField(fc["name"])
				writeField(fc["arguments"])
			}
			if tcs, ok := mm["tool_calls"].([]any); ok {
				for _, tcItem := range tcs {
					if tc, ok := tcItem.(map[string]any); ok {
						if fn, ok := tc["function"].(map[string]any); ok {
							writeField(fn["name"])
							writeField(fn["arguments"])
						}
					}
				}
			}
		}
	}
	if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
		writeField(tools)
	}
	if fns, ok := payload["functions"].([]any); ok && len(fns) > 0 {
		writeField(fns)
	}
	return estimateTokens(sb.String())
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
		for k, elem := range v {
			lk := strings.ToLower(k)
			switch lk {
			case "tools", "functions", "response_format", "guided_json", "structured_outputs",
				"metadata", "chat_template_kwargs", "tool_choice":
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
						if objTyp != "image_url" && objTyp != "audio_url" && objTyp != "video_url" && objTyp != "image" {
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
			case "image_url", "audio_url", "video_url":
				if elem == nil {
					continue
				}
				url := elem
				if obj, ok := elem.(map[string]any); ok {
					url = obj["url"]
				}
				if s, ok := url.(string); !ok || !isInlineMediaURL(s) {
					return false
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
