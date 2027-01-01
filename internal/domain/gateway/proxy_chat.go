// 包 gateway 的 OpenAI 协议模型发现与 /v1/chat/completions 零缓冲转发数据面实现。
package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// keyAllowsModelModality 判断密钥授权作用域是否允许查看并枚举指定模态的模型。
func keyAllowsModelModality(scopes []string, modality string) bool {
	switch strings.ToLower(strings.TrimSpace(modality)) {
	case "chat":
		return slices.Contains(scopes, "chat") || slices.Contains(scopes, "messages") || slices.Contains(scopes, "embeddings")
	case "image":
		return slices.Contains(scopes, "images")
	case "video":
		return slices.Contains(scopes, "videos")
	case "audio", "audio-speech", "audio-transcriptions":
		return slices.Contains(scopes, "audio")
	default:
		return false
	}
}

// filterModelsForKey 按密钥作用域与模型白名单双重过滤可见模型，并隐藏内部节点编号（x_nexus_node_id）。
func filterModelsForKey(models []OpenAIModelObject, key GatewayKey) []OpenAIModelObject {
	visible := make([]OpenAIModelObject, 0, len(models))
	for _, m := range models {
		if !keyAllowsModelModality(key.Scopes, m.Modality) {
			continue
		}
		if !keyAllowsModelName(key.AllowedModels, m.ID) {
			continue
		}
		m.NodeID = ""
		visible = append(visible, m)
	}
	return visible
}

func (s *Service) handleListModels(w http.ResponseWriter, r *http.Request) {
	key, r := s.authenticateV1AnyModelScope(w, r, "openai-models")
	if r == nil {
		return
	}
	models, err := s.ListAvailableModels(r.Context())
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "查询在线模型清单失败", "server_error", "models_query_failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   filterModelsForKey(models, key),
	})
}

func (s *Service) handleRetrieveModel(w http.ResponseWriter, r *http.Request) {
	key, r := s.authenticateV1AnyModelScope(w, r, "openai-models")
	if r == nil {
		return
	}
	rawModelID := strings.TrimSpace(chi.URLParam(r, "*"))
	if rawModelID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "模型标识不能为空", "invalid_request_error", "invalid_model_id")
		return
	}
	decodedID, decErr := url.PathUnescape(rawModelID)
	if decErr != nil {
		writeOpenAIError(w, http.StatusBadRequest, "模型标识包含非法的 URL 编码字符", "invalid_request_error", "invalid_model_id")
		return
	}
	modelID, _, modelErrMsg := validateRequestModelName(decodedID)
	if modelErrMsg != "" {
		writeOpenAIError(w, http.StatusBadRequest, modelErrMsg, "invalid_request_error", "invalid_model_id")
		return
	}
	if model := key.restrictedModel(); model != "" && !matchesRestrictedModel(model, modelID) {
		writeOpenAIError(w, http.StatusNotFound, fmt.Sprintf("未找到模型：%s", modelID), "invalid_request_error", "model_not_found")
		return
	}
	models, err := s.ListAvailableModels(r.Context())
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "查询模型档案失败", "server_error", "models_query_failed")
		return
	}
	var best *OpenAIModelObject
	bestLevel := 0
	shortCandidates := make(map[string]string)
	for _, m := range filterModelsForKey(models, key) {
		if strings.Contains(modelID, "/") && !strings.EqualFold(m.ID, modelID) {
			continue
		}
		lvl := modelNameMatchLevel(m.ID, modelID)
		if lvl == 2 {
			normKey := strings.ToLower(strings.TrimSpace(m.ID))
			if _, exists := shortCandidates[normKey]; !exists {
				shortCandidates[normKey] = m.ID
			}
		}
		if lvl > bestLevel {
			cp := m
			best = &cp
			bestLevel = lvl
			if lvl == 3 {
				break
			}
		}
	}
	if bestLevel == 2 && len(shortCandidates) > 1 {
		names := make([]string, 0, len(shortCandidates))
		for _, n := range shortCandidates {
			names = append(names, n)
		}
		sort.Strings(names)
		_ = writeRouteError(w, &AmbiguousModelError{Model: modelID, Candidates: names})
		return
	}
	if best != nil {
		writeJSON(w, http.StatusOK, *best)
		return
	}
	writeOpenAIError(w, http.StatusNotFound, fmt.Sprintf("未找到模型：%s", modelID), "invalid_request_error", "model_not_found")
}

func (s *Service) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	key, r := s.authenticateV1(w, r, "chat", "openai-chat")
	if r == nil {
		return
	}
	payload, err := readJSONMapUseNumber(w, r)
	if err != nil {
		writeJSONBodyReadError(w, "openai", err)
		return
	}
	modelName, modelErrCode, modelErrMsg := validateRequestModelName(payload["model"])
	if modelErrMsg != "" {
		writeOpenAIError(w, http.StatusBadRequest, modelErrMsg, "invalid_request_error", modelErrCode)
		return
	}
	isStream, baseErrCode, baseErrMsg := validateChatRequestBase(payload)
	if baseErrMsg != "" {
		writeOpenAIError(w, http.StatusBadRequest, baseErrMsg, "invalid_request_error", baseErrCode)
		return
	}
	// 模型权限校验前置至高开销工具模式归一化之前，阻断未授权密钥消耗模式展开算力。
	if !s.enforceKeyModelAccess(w, r, key, modelName, "openai-chat", started) {
		return
	}
	reqDepID, depErr := extractRequestedDeploymentID(r)
	if depErr != nil {
		writeOpenAIError(w, http.StatusBadRequest, depErr.Error(), "invalid_request_error", "invalid_deployment_id")
		return
	}
	normPayload, policy, prepErrCode, prepErrMsg := prepareChatRequestPayload(payload)
	if prepErrMsg != "" {
		writeOpenAIError(w, http.StatusBadRequest, prepErrMsg, "invalid_request_error", prepErrCode)
		return
	}

	sampledMode := s.RuntimeMode(r.Context())
	r = r.WithContext(withRequestedDeploymentID(withSampledMode(r.Context(), sampledMode), reqDepID))
	mode := string(sampledMode)
	cfg, _ := s.GetConfig(r.Context())
	affinityKey := extractChatAffinityKey(r.Header, normPayload)
	targets, strategy, rErr := s.resolveModelTargetsWithAffinity(r.Context(), cfg, modelName, "chat", key.AllowedModels, affinityKey)
	if rErr == ErrModelNotAllowed {
		s.rejectModelNotAllowed(w, r, key, modelName, "openai-chat", started)
		return
	}
	if rErr != nil {
		code := writeRouteError(w, rErr)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-chat", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code, Mode: mode,
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error(),
		})
		return
	}

	if mode == string(core.ModeSimulation) {
		s.serveSimulationChat(w, r, key, targets[0], strategy, normPayload, policy, isStream, started)
		return
	}

	maxAttempts := min(len(targets), max(1, cfg.MaxRetries+1))
	timeout := EffectiveUpstreamTimeout(cfg.TimeoutSeconds, "chat")
	streamHeaderTimeout := s.effectiveStreamHeaderTimeout(cfg.TimeoutSeconds)
	streamIdleTimeout := s.effectiveStreamIdleTimeout(cfg.TimeoutSeconds)
	failoverBase := timeout
	if isStream {
		failoverBase = streamHeaderTimeout
	}
	failoverDeadline := started.Add(computeFailoverBudget(failoverBase, maxAttempts))

	var imageFallbackOnce sync.Once
	var imageFallbackPayload map[string]any
	getImageFallbackPayload := func() map[string]any {
		imageFallbackOnce.Do(func() {
			if fb, stripped := stripOpenAIChatImages(normPayload); stripped > 0 {
				imageFallbackPayload = fb
			}
		})
		return imageFallbackPayload
	}

	var lastErr error
	var lastNodeID string
	lastLoggedModel := modelName
	var lastUpErr *UpstreamStatusError
	var lastUpErrOrigin error
	attempted := 0
	skippedByCircuit := 0
	for i := 0; i < len(targets) && attempted < maxAttempts; i++ {
		if attempted > 0 && time.Until(failoverDeadline) <= 0 {
			break
		}
		target := targets[i]
		depKey := deploymentCircuitKey(target)
		attemptTimeout := timeout
		attemptHeaderTimeout := streamHeaderTimeout
		if maxAttempts > 1 {
			if rem := time.Until(failoverDeadline); rem > 0 {
				if rem < attemptTimeout {
					attemptTimeout = rem
				}
				if rem < attemptHeaderTimeout {
					attemptHeaderTimeout = rem
				}
			}
		}
		probeTTL := attemptTimeout
		if isStream {
			probeTTL = max(attemptHeaderTimeout, streamIdleTimeout)
		}
		cbTok, cbOK := s.tryAcquireCircuitAttempt(target.NodeID, probeTTL)
		if !cbOK {
			skippedByCircuit++
			continue
		}
		attempted++
		lastNodeID = target.NodeID
		lastLoggedModel = canonicalLoggedModelName(target.ModelName, modelName)
		attemptStarted := time.Now()
		if isStream {
			var halfOpenConfirmed atomic.Bool
			onStreamHealthy := func() {
				if cbTok.isHalfOpenProbe && halfOpenConfirmed.CompareAndSwap(false, true) {
					s.recordNodeSuccessWithToken(cbTok)
				}
				s.recordDeploymentSuccess(depKey)
			}
			sentHeader, sErr := func() (bool, error) {
				release := s.beginNodeInFlight(target.NodeID)
				released := false
				releaseInFlight := func() {
					if !released {
						released = true
						release()
					}
				}
				defer releaseInFlight()
				sh, err := s.forwardChatStreamWithCallbacks(w, r, key, target, strategy, normPayload, policy, attemptHeaderTimeout, streamIdleTimeout, started, releaseInFlight, onStreamHealthy)
				if err != nil && !sh {
					var upErr *UpstreamStatusError
					if errors.As(err, &upErr) && isUpstreamImageUnsupportedStatusError(upErr) {
						if retryHeaderTimeout, ok := remainingImageFallbackTimeout(r.Context(), attemptStarted, attemptHeaderTimeout, failoverDeadline, maxAttempts > 1); ok {
							if fbPayload := getImageFallbackPayload(); fbPayload != nil {
								if released {
									release = s.beginNodeInFlight(target.NodeID)
									released = false
								}
								w.Header().Set("X-Nexus-Media-Fallback", "image-stripped")
								sh, err = s.forwardChatStreamWithCallbacks(w, r, key, target, strategy, fbPayload, policy, retryHeaderTimeout, streamIdleTimeout, started, releaseInFlight, onStreamHealthy)
								if err != nil && !sh {
									w.Header().Del("X-Nexus-Media-Fallback")
								}
							}
						}
					}
				}
				return sh, err
			}()
			if sErr == nil {
				if !halfOpenConfirmed.Load() {
					s.recordNodeSuccessWithToken(cbTok)
				}
				s.recordDeploymentSuccess(depKey)
				return
			}
			lastErr = sErr
			if sentHeader {
				// 响应头已发往客户端，绝不重发响应；按状态分级仅对 502/504 计入节点熔断、对引擎致命 500 仅计入部署级隔离，422/499 绝不熔断。
				// 若半开探针已凭首有效词元提前闭合恢复健康，则流中途 499/422 保持健康闭合态，流中途 502/504 计入新健康周期故障。
				var upErr *UpstreamStatusError
				if errors.As(sErr, &upErr) {
					switch {
					case upErr.ShouldTripCircuit:
						if halfOpenConfirmed.Load() {
							s.RecordNodeFailure(r.Context(), target.NodeID, upErr.Message)
						} else {
							s.recordNodeFailureWithToken(r.Context(), cbTok, upErr.Message)
						}
					case upErr.ShouldTripDeployment:
						if !halfOpenConfirmed.Load() {
							s.releaseCircuitProbe(cbTok)
						}
						s.recordDeploymentEngineFailure(r.Context(), depKey, target.NodeID, upErr.Message)
					case upErr.StatusCode == http.StatusInternalServerError:
						if !halfOpenConfirmed.Load() {
							s.releaseCircuitProbe(cbTok)
						}
						_ = s.recordDeploymentGeneric500(r.Context(), depKey, target.NodeID, upErr.Message, len(targets) > 1)
					default:
						if !halfOpenConfirmed.Load() {
							s.releaseCircuitProbe(cbTok)
						}
					}
				} else if !halfOpenConfirmed.Load() {
					s.releaseCircuitProbe(cbTok)
				}
				return
			}
		} else {
			sErr := func() error {
				release := s.beginNodeInFlight(target.NodeID)
				released := false
				releaseInFlight := func() {
					if !released {
						released = true
						release()
					}
				}
				defer releaseInFlight()
				err := s.forwardChatUnaryWithHooks(w, r, key, target, strategy, normPayload, policy, attemptTimeout, started, releaseInFlight)
				if err != nil {
					var upErr *UpstreamStatusError
					if errors.As(err, &upErr) && isUpstreamImageUnsupportedStatusError(upErr) {
						if retryTimeout, ok := remainingImageFallbackTimeout(r.Context(), attemptStarted, attemptTimeout, failoverDeadline, maxAttempts > 1); ok {
							if fbPayload := getImageFallbackPayload(); fbPayload != nil {
								if released {
									release = s.beginNodeInFlight(target.NodeID)
									released = false
								}
								w.Header().Set("X-Nexus-Media-Fallback", "image-stripped")
								err = s.forwardChatUnaryWithHooks(w, r, key, target, strategy, fbPayload, policy, retryTimeout, started, releaseInFlight)
								if err != nil {
									w.Header().Del("X-Nexus-Media-Fallback")
								}
							}
						}
					}
				}
				return err
			}()
			if sErr == nil {
				s.recordNodeSuccessWithToken(cbTok)
				s.recordDeploymentSuccess(depKey)
				return
			}
			lastErr = sErr
		}

		if s.finishCanceledRequest(w, r, started, GatewayRequestLog{
			Protocol: "openai-chat", Model: canonicalLoggedModelName(target.ModelName, modelName), NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: mode,
		}) {
			s.releaseCircuitProbe(cbTok)
			return
		}
		hasMoreTargets := i+1 < len(targets) && attempted < maxAttempts
		// BUG-87 核心铁律 + S68 部署级分级容错：
		// 1）4xx（含 422 tool_arguments_too_large）直接透传且绝不触发任何熔断；
		// 2）明确的引擎格式/运行时崩溃 500 仅触发部署级隔离与故障转移，绝不连坐整张显卡节点；
		// 3）通用未知 500 单节点原样透传不熔断，多节点池连续达阈值时触发部署级熔断并切往健康备节点。
		var upErr *UpstreamStatusError
		if errors.As(lastErr, &upErr) && !upErr.ShouldTripCircuit {
			s.releaseCircuitProbe(cbTok)
			lastUpErr = upErr
			lastUpErrOrigin = lastErr
			if upErr.ShouldTripDeployment {
				s.recordDeploymentEngineFailure(r.Context(), depKey, target.NodeID, upErr.Message)
				if upErr.ShouldFailover && hasMoreTargets {
					continue
				}
			} else if upErr.StatusCode == http.StatusInternalServerError {
				if s.recordDeploymentGeneric500(r.Context(), depKey, target.NodeID, upErr.Message, len(targets) > 1) && hasMoreTargets {
					continue
				}
			}
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: "openai-chat", Model: canonicalLoggedModelName(target.ModelName, modelName), NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: upErr.StatusCode, Mode: mode,
				LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: upErr.Message,
			})
			setGatewayAttemptHeaders(w, target.NodeID, mode)
			applyUpstreamRetryAfterHeader(w, upErr.StatusCode, lastErr)
			writeUpstreamStatusError(w, upErr)
			return
		}
		lastUpErr = nil
		lastUpErrOrigin = nil
		// 仅断连/超时/502/503/504 网关级故障计入节点熔断，并尝试切换下一健康候选节点。
		s.recordNodeFailureWithToken(r.Context(), cbTok, lastErr.Error())
	}

	if attempted == 0 && skippedByCircuit > 0 {
		code := writeRouteError(w, ErrNoHealthyNodes)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-chat", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code, Mode: mode,
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: ErrNoHealthyNodes.Error(),
		})
		return
	}

	if lastUpErr != nil && !lastUpErr.ShouldTripCircuit {
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-chat", Model: lastLoggedModel, NodeID: lastNodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: lastUpErr.StatusCode, Mode: mode,
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: lastUpErr.Message,
		})
		setGatewayAttemptHeaders(w, lastNodeID, mode)
		applyUpstreamRetryAfterHeader(w, lastUpErr.StatusCode, lastUpErrOrigin)
		writeUpstreamStatusError(w, lastUpErr)
		return
	}

	errMsg := "全部候选节点上游调用失败"
	if lastErr != nil {
		errMsg = lastErr.Error()
	}
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "openai-chat", Model: lastLoggedModel, NodeID: lastNodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusBadGateway, Mode: mode,
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
	})
	setGatewayAttemptHeaders(w, lastNodeID, mode)
	writeOpenAIError(w, http.StatusBadGateway, errMsg, "upstream_error", "upstream_unavailable")
}

// isUpstreamImageUnsupportedStatusError 优先按结构化错误码 image_not_supported 短路判定拒图，
// 避免长报错信息受脱敏截断影响，并回退文本特征匹配。
func isUpstreamImageUnsupportedStatusError(upErr *UpstreamStatusError) bool {
	if upErr == nil {
		return false
	}
	if upErr.ErrorCode == "image_not_supported" {
		return true
	}
	return isUpstreamImageUnsupportedError(upErr.StatusCode, upErr.Message)
}

// remainingImageFallbackTimeout 计算纯文本拒图二次重试的剩余超时预算：
// 1）若客户端已取消则拒绝重试；
// 2）严格扣减首轮耗时，保证同节点两轮总耗时不超过本轮单节点预算（同时不击穿半开熔断探针窗口）；
// 3）多候选节点时额外受 failoverDeadline 共享总预算约束，无剩余预算时不强行超支。
func remainingImageFallbackTimeout(
	ctx context.Context,
	attemptStarted time.Time,
	attemptBudget time.Duration,
	failoverDeadline time.Time,
	multiTarget bool,
) (time.Duration, bool) {
	if ctx != nil && ctx.Err() != nil {
		return 0, false
	}
	rem := attemptBudget - time.Since(attemptStarted)
	if multiTarget {
		if totalRem := time.Until(failoverDeadline); totalRem < rem {
			rem = totalRem
		}
	}
	if rem <= 0 {
		return 0, false
	}
	return rem, true
}

// formatStrippedImageFallbackNotice 统一开放对话与克劳德双通道的纯文本拒图多图合并计数口径。
func formatStrippedImageFallbackNotice(baseNotice string, count int) string {
	if count > 1 {
		return fmt.Sprintf("%s（共跳过 %d 张图片）", baseNotice, count)
	}
	return baseNotice
}

// isOpenAIImageContentPart 判断 OpenAI 对话消息内容块是否为图片输入项。
func isOpenAIImageContentPart(part map[string]any) bool {
	if part == nil {
		return false
	}
	typ := strings.ToLower(strings.TrimSpace(asString(part["type"])))
	return typ == "image_url" || typ == "image" || typ == "input_image" || part["image_url"] != nil
}

// stripOpenAIChatImages 在纯文本上游拒收图片时构造不修改原请求体的降级副本：
// 将所有消息中的图片块替换为清晰的中文纯文本占位说明（区分工具返回图与用户消息图），
// 若剥离后该消息不含其他非文本媒体块则自动展平为纯文本字符串，避免严苛模板报错并保住长会话上下文。
func stripOpenAIChatImages(origPayload map[string]any) (map[string]any, int) {
	rawMsgs, ok := origPayload["messages"].([]any)
	if !ok || len(rawMsgs) == 0 {
		return nil, 0
	}
	var newMsgs []any
	totalStripped := 0
	for idx, rawMsg := range rawMsgs {
		mm, ok := rawMsg.(map[string]any)
		if !ok {
			if newMsgs != nil {
				newMsgs[idx] = rawMsg
			}
			continue
		}
		role := strings.ToLower(strings.TrimSpace(asString(mm["role"])))
		notice := openaiUserImageFallbackNotice
		if role == "tool" || role == "function" {
			notice = anthropicToolImageFallbackNotice
		}
		var replacedContent any
		msgStripped := 0
		switch content := mm["content"].(type) {
		case []any:
			hasImg := false
			for _, part := range content {
				if pm, ok := part.(map[string]any); ok && isOpenAIImageContentPart(pm) {
					hasImg = true
					break
				}
			}
			if !hasImg {
				if newMsgs != nil {
					newMsgs[idx] = rawMsg
				}
				continue
			}
			textChunks := make([]string, 0, len(content))
			newParts := make([]any, 0, len(content))
			hasOtherMedia := false
			pendingImgs := 0
			flushImages := func() {
				if pendingImgs <= 0 {
					return
				}
				label := formatStrippedImageFallbackNotice(notice, pendingImgs)
				textChunks = append(textChunks, label)
				newParts = append(newParts, map[string]any{"type": "text", "text": label})
				pendingImgs = 0
			}
			for _, part := range content {
				switch p := part.(type) {
				case string:
					flushImages()
					if p != "" {
						textChunks = append(textChunks, p)
						newParts = append(newParts, map[string]any{"type": "text", "text": p})
					}
				case map[string]any:
					if isOpenAIImageContentPart(p) {
						msgStripped++
						pendingImgs++
						continue
					}
					flushImages()
					typ := strings.ToLower(strings.TrimSpace(asString(p["type"])))
					if typ == "text" || (typ == "" && p["text"] != nil && p["audio_url"] == nil && p["video_url"] == nil && p["input_audio"] == nil) {
						if t := asString(p["text"]); t != "" {
							textChunks = append(textChunks, t)
							newParts = append(newParts, map[string]any{"type": "text", "text": t})
						}
					} else {
						hasOtherMedia = true
						newParts = append(newParts, p)
					}
				default:
					flushImages()
					hasOtherMedia = true
					newParts = append(newParts, p)
				}
			}
			flushImages()
			if !hasOtherMedia {
				replacedContent = strings.Join(textChunks, "\n")
			} else {
				replacedContent = newParts
			}
		case map[string]any:
			if isOpenAIImageContentPart(content) {
				msgStripped = 1
				replacedContent = notice
			}
		}
		if msgStripped == 0 {
			if newMsgs != nil {
				newMsgs[idx] = rawMsg
			}
			continue
		}
		if newMsgs == nil {
			newMsgs = make([]any, len(rawMsgs))
			copy(newMsgs[:idx], rawMsgs[:idx])
		}
		clonedMsg := cloneShallowMap(mm)
		clonedMsg["content"] = replacedContent
		newMsgs[idx] = clonedMsg
		totalStripped += msgStripped
	}
	if totalStripped == 0 {
		return nil, 0
	}
	cloned := cloneShallowMap(origPayload)
	cloned["messages"] = newMsgs
	return cloned, totalStripped
}

func (s *Service) buildChatUpstreamRequest(
	ctx context.Context,
	target RouteTarget,
	origPayload map[string]any,
) (*http.Request, error) {
	baseURL, err := s.resolveEndpoint(ctx, target)
	if err != nil {
		return nil, err
	}
	// 全参数浅克隆透传：绝不擅自强塞 max_tokens 或 temperature；统一覆写 model 为已部署全名防短名 404，并结合引擎执行热调与思考参数归一化。
	forward := cloneShallowMap(origPayload)
	if strings.TrimSpace(target.ModelName) != "" {
		forward["model"] = target.ModelName
	}
	ApplyTuningToChatPayloadWithEngine(forward, target.Tuning, target.EngineType)
	// 模型短名经路由解析为 gpt-oss 全名后二次保护：gpt-oss 仅支持 low/medium/high，避免 xhigh/max 直接塞给模板报错。
	if isGPTOSSModel(asString(forward["model"])) {
		if eff, ok := forward["reasoning_effort"].(string); ok {
			switch strings.ToLower(strings.TrimSpace(eff)) {
			case "xhigh", "max":
				forward["reasoning_effort"] = "high"
			}
		}
		if ctk, ok := forward["chat_template_kwargs"].(map[string]any); ok && ctk != nil {
			if eff, okE := ctk["reasoning_effort"].(string); okE {
				switch strings.ToLower(strings.TrimSpace(eff)) {
				case "xhigh", "max":
					ctk["reasoning_effort"] = "high"
				}
			}
		}
	}
	bodyBytes, err := json.Marshal(forward)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

func (s *Service) forwardChatUnary(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy string,
	origPayload map[string]any,
	timeout time.Duration,
	started time.Time,
) error {
	return s.forwardChatUnaryWithPolicy(w, r, key, target, strategy, origPayload, extractChatToolPolicy(origPayload), timeout, started)
}

func (s *Service) forwardChatUnaryWithPolicy(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy string,
	origPayload map[string]any,
	policy chatToolPolicy,
	timeout time.Duration,
	started time.Time,
) error {
	return s.forwardChatUnaryWithHooks(w, r, key, target, strategy, origPayload, policy, timeout, started, nil)
}

func (s *Service) forwardChatUnaryWithHooks(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy string,
	origPayload map[string]any,
	policy chatToolPolicy,
	timeout time.Duration,
	started time.Time,
	onBeforeLog func(),
) error {
	upCtx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	req, err := s.buildChatUpstreamRequest(upCtx, target, origPayload)
	if err != nil {
		return err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return errors.New(formatUpstreamConnError("上游推理节点", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
		return classifyUpstreamHTTPResponse("对话推理引擎", resp, errBody)
	}
	rawBody, err := readBodyWithLimit(resp.Body, 16*1024*1024)
	if err != nil {
		return fmt.Errorf("读取上游对话响应失败：%w", err)
	}

	respObj, err := decodeChatCompletion(rawBody)
	if err != nil {
		return err
	}
	// 执行策略级响应规范化：<tool_call> 兜底提取、白名单过滤、零参清理、字符串化字段解包与旧版回写。
	applyPolicyToChatCompletion(respObj, policy)

	promptTok, compTok := unaryChatUsage(origPayload, respObj)
	modelName, _ := origPayload["model"].(string)
	latency := time.Since(started).Milliseconds()
	mode := string(s.RuntimeMode(r.Context()))

	// 先把结果返回给客户端并释放在途并发计数，再写计量日志：写库排队不应计入客户端耗时与节点并发压力。
	w.Header().Set("X-Nexus-Node-Id", target.NodeID)
	w.Header().Set("X-Nexus-Mode", mode)
	writeJSON(w, http.StatusOK, respObj)
	if f, ok := w.(http.Flusher); ok {
		f.Flush() // 不刷出的话响应要等处理函数返回（即日志写完）才真正发出
	}
	if onBeforeLog != nil {
		onBeforeLog()
	}
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "openai-chat", Model: canonicalLoggedModelName(target.ModelName, modelName), NodeID: target.NodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: mode,
		PromptTokens: promptTok, CompletionTokens: compTok,
		LatencyMS: latency,
		timings:   engineTimings(target.DeploymentID, respObj),
	})
	return nil
}

func (s *Service) forwardChatStream(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy string,
	origPayload map[string]any,
	headerTimeout time.Duration,
	idleTimeout time.Duration,
	started time.Time,
) (bool, error) {
	return s.forwardChatStreamWithHooks(w, r, key, target, strategy, origPayload, extractChatToolPolicy(origPayload), headerTimeout, idleTimeout, started, nil)
}

func (s *Service) forwardChatStreamWithPolicy(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy string,
	origPayload map[string]any,
	policy chatToolPolicy,
	headerTimeout time.Duration,
	idleTimeout time.Duration,
	started time.Time,
) (bool, error) {
	return s.forwardChatStreamWithHooks(w, r, key, target, strategy, origPayload, policy, headerTimeout, idleTimeout, started, nil)
}

// isSubstantiveChatStreamChunk 判断当前 OpenAI SSE 数据帧是否承载首个有效词元/工具/结束语义，
// 仅有 role:"assistant" 空内容的前导帧不视为有效首帧，从而允许在首有效帧前遇 500 错帧或断流时无缝故障转移。
func isSubstantiveChatStreamChunk(chunk map[string]any) bool {
	if chunk == nil {
		return false
	}
	choices, _ := chunk["choices"].([]any)
	for _, item := range choices {
		ch, _ := item.(map[string]any)
		if ch == nil {
			continue
		}
		if fr, _ := ch["finish_reason"].(string); strings.TrimSpace(fr) != "" {
			return true
		}
		delta, _ := ch["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		if extractAnthropicTextFromOpenAI(delta["content"]) != "" {
			return true
		}
		if r, _ := delta["reasoning"].(string); r != "" {
			return true
		}
		if rc, _ := delta["reasoning_content"].(string); rc != "" {
			return true
		}
		if ref, _ := delta["refusal"].(string); ref != "" {
			return true
		}
		if tcs, _ := delta["tool_calls"].([]any); len(tcs) > 0 {
			return true
		}
		if fc, _ := delta["function_call"].(map[string]any); len(fc) > 0 {
			return true
		}
	}
	return false
}

func (s *Service) forwardChatStreamWithHooks(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy string,
	origPayload map[string]any,
	policy chatToolPolicy,
	headerTimeout time.Duration,
	idleTimeout time.Duration,
	started time.Time,
	onBeforeLog func(),
) (bool, error) {
	return s.forwardChatStreamWithCallbacks(w, r, key, target, strategy, origPayload, policy, headerTimeout, idleTimeout, started, onBeforeLog, nil)
}

func (s *Service) forwardChatStreamWithCallbacks(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy string,
	origPayload map[string]any,
	policy chatToolPolicy,
	headerTimeout time.Duration,
	idleTimeout time.Duration,
	started time.Time,
	onBeforeLog func(),
	onStreamHealthy func(),
) (bool, error) {
	resp, cancelStream, err := s.openUpstreamStream(r.Context(), headerTimeout, func(upCtx context.Context) (*http.Request, error) {
		return s.buildChatUpstreamRequest(upCtx, target, origPayload)
	})
	if err != nil {
		return false, err
	}
	defer cancelStream()
	defer resp.Body.Close()

	errReadTimeout := streamPreHeaderErrorReadTimeout(headerTimeout, idleTimeout)
	if resp.StatusCode >= 400 {
		return false, readStreamUpstreamError("流式对话推理引擎", resp, cancelStream, errReadTimeout)
	}
	if err := validateStreamTypeWithTimeout(resp, cancelStream, errReadTimeout); err != nil {
		return false, err
	}

	mode := string(s.RuntimeMode(r.Context()))
	defer http.NewResponseController(w).SetWriteDeadline(time.Time{})

	// 进入逐帧空闲超时保护与 B05-F-07 僵尸流双防线：
	// 1. 仅收到非空有效 data: 帧才重置空闲看门狗，纯空行与 : keepalive 注释行绝不续命；
	// 2. 叠加单流总时长绝对硬顶（默认 >= 2h），避免慢速恶意上游无限挂住协程与节点在途槽位；
	// 3. 在读到首个有效数据帧/词元之前延迟提交 HTTP 200 响应头，打通首帧前 500 错帧与断流的无缝故障转移。
	watchdog := newStreamIdleWatchdog(cancelStream, idleTimeout)
	defer watchdog.Stop()
	noDataLimit := s.effectiveStreamNoDataTimeout(idleTimeout)
	maxStreamDur := s.effectiveStreamMaxDuration(idleTimeout)
	var totalTimedOut atomic.Bool
	var maxTimer *time.Timer
	if maxStreamDur > 0 {
		maxTimer = time.AfterFunc(maxStreamDur, func() {
			totalTimedOut.Store(true)
			cancelStream()
		})
		defer maxTimer.Stop()
	}
	lastDataAt := time.Now()
	onLineProgress := func() {
		if noDataLimit <= 0 || time.Since(lastDataAt) <= noDataLimit {
			watchdog.Reset()
		}
	}

	const (
		maxPreHeaderSSELines = 32
		maxPreHeaderSSEBytes = 64 * 1024
	)
	headerSent := false
	var preHeaderLines []string
	preHeaderBytes := 0
	commitHeaders := func() error {
		if headerSent {
			return nil
		}
		setSSEHeaders(w)
		setGatewayAttemptHeaders(w, target.NodeID, mode)
		refreshStreamDeadline(w)
		w.WriteHeader(http.StatusOK)
		headerSent = true
		for _, pending := range preHeaderLines {
			if _, wErr := io.WriteString(w, pending); wErr != nil {
				return wErr
			}
		}
		preHeaderLines = nil
		preHeaderBytes = 0
		if fErr := flushStream(w); fErr != nil {
			return fErr
		}
		if onStreamHealthy != nil {
			onStreamHealthy()
		}
		return nil
	}

	reader := bufio.NewReaderSize(resp.Body, 32*1024)
	accRunes := 0
	frameSeq := 0
	usageTracker := newStreamUsageTracker(-1)
	streamStatus := http.StatusOK
	streamErrMsg := ""
	streamErrType := ""
	streamErrCode := ""
	var streamUpErr *UpstreamStatusError
	sawChoices, sawSubstantive, sawDone := false, false, false
	toolNorm := newOpenAIStreamToolNormalizer(policy)
	var timings nativeTimings
	var sseAcc sseEventAccumulator

	writeExtraChunk := func(extra map[string]any) error {
		if isSubstantiveChatStreamChunk(extra) {
			sawSubstantive = true
		}
		if !headerSent {
			if cErr := commitHeaders(); cErr != nil {
				return cErr
			}
		}
		_, chunkTxt := mirrorChatChunk(extra)
		if nRunes := utf8.RuneCountInString(chunkTxt); nRunes > 0 {
			accRunes += nRunes
			usageTracker.markOutput(frameSeq)
		}
		encoded, encErr := marshalJSONNoEscape(extra)
		if encErr != nil {
			return encErr
		}
		refreshStreamDeadline(w)
		if _, wErr := io.WriteString(w, "data: "+string(encoded)+"\n\n"); wErr != nil {
			return wErr
		}
		return flushStream(w)
	}

	// dispatchSSEEvent 处理按 WHATWG SSE 规范组装完整的单个事件（含多 data: 行拼接结果与 [DONE]）。
	dispatchSSEEvent := func(ev sseEvent) {
		raw := strings.TrimSpace(ev.payload)
		var chunkObj map[string]any
		var normChanged bool
		var suppressCurrent bool
		var writeErr error

		if raw == "[DONE]" {
			if !sawChoices {
				streamStatus, streamErrMsg = http.StatusBadGateway, "上游在返回对话前结束了推理流"
				return
			}
			frameSeq++
			flushed := toolNorm.flushBeforeDone()
			if normErr := toolNorm.streamError(); normErr != nil {
				streamStatus, streamErrMsg = http.StatusUnprocessableEntity, normErr.Error()
				streamErrType, streamErrCode = "invalid_request_error", "tool_arguments_too_large"
				streamUpErr = &UpstreamStatusError{
					StatusCode: http.StatusUnprocessableEntity,
					Message:    normErr.Error(),
					ErrorType:  "invalid_request_error",
					ErrorCode:  "tool_arguments_too_large",
				}
				cancelStream()
				return
			}
			for _, extra := range flushed {
				if err := writeExtraChunk(extra); err != nil {
					writeErr = err
					break
				}
			}
			if writeErr != nil {
				streamStatus = 499
				streamErrMsg = "客户端在流式输出途中断开连接"
				cancelStream()
				return
			}
			if !sawSubstantive {
				streamStatus, streamErrMsg = http.StatusBadGateway, "上游在返回有效内容前结束了推理流"
				return
			}
			if !headerSent {
				if cErr := commitHeaders(); cErr != nil {
					streamStatus = 499
					streamErrMsg = "无法向客户端发送响应头"
					cancelStream()
					return
				}
			}
			sawDone = true
			refreshStreamDeadline(w)
			_, writeErr = io.WriteString(w, "data: [DONE]\n\n")
			if writeErr != nil || flushStream(w) != nil {
				streamStatus = 499
				streamErrMsg = "客户端在流式输出途中断开连接"
				cancelStream()
			}
			return
		}

		frameSeq++
		chunk, err := decodeChatChunk(raw)
		chunkObj = chunk
		if err != nil {
			var upErr *UpstreamStatusError
			if errors.As(err, &upErr) && !upErr.ShouldTripCircuit && upErr.StatusCode >= 400 {
				streamStatus = upErr.StatusCode
				streamErrMsg = upErr.Message
				streamErrType = upErr.ErrorType
				streamErrCode = upErr.ErrorCode
				streamUpErr = upErr
			} else {
				streamStatus, streamErrMsg = http.StatusBadGateway, err.Error()
			}
			return
		}
		choices, _ := chunk["choices"].([]any)
		sawChoices = sawChoices || len(choices) > 0
		timings.observeChunk(target.DeploymentID, chunk, sawChoices)
		if usage, ok := chunk["usage"].(map[string]any); ok {
			usageTracker.observe(usage, frameSeq)
		}
		var preChunks []map[string]any
		preChunks, normChanged, suppressCurrent = toolNorm.processChunk(chunkObj)
		if normErr := toolNorm.streamError(); normErr != nil {
			// 工具参数已无法完整转发：终止本次输出并由下方统一写出明确的错误事件。
			// 这是模型输出过长，不是节点故障，用 422 避免计入节点熔断。
			streamStatus, streamErrMsg = http.StatusUnprocessableEntity, normErr.Error()
			streamErrType, streamErrCode = "invalid_request_error", "tool_arguments_too_large"
			streamUpErr = &UpstreamStatusError{
				StatusCode: http.StatusUnprocessableEntity,
				Message:    normErr.Error(),
				ErrorType:  "invalid_request_error",
				ErrorCode:  "tool_arguments_too_large",
			}
			cancelStream()
			return
		}
		for _, pre := range preChunks {
			if err := writeExtraChunk(pre); err != nil {
				writeErr = err
				break
			}
		}
		if writeErr != nil {
			streamStatus = 499
			streamErrMsg = "客户端在流式输出途中断开连接"
			cancelStream()
			return
		}
		if suppressCurrent {
			return
		}
		// 复用上面 decodeChatChunk 的解码结果做思维链镜像、工具规范化与词元计数，每个片段只解析一次 JSON。
		mirrorChanged, chunkTxt := mirrorChatChunk(chunkObj)
		if nRunes := utf8.RuneCountInString(chunkTxt); nRunes > 0 {
			accRunes += nRunes
			usageTracker.markOutput(frameSeq)
		}
		mirrored := ev.singleLine
		if ev.multiLine || mirrored == "" || normChanged || mirrorChanged {
			if encoded, encErr := marshalJSONNoEscape(chunkObj); encErr == nil {
				mirrored = "data: " + string(encoded)
			} else if mirrored == "" {
				mirrored = "data: " + raw
			}
		}
		lineOut := mirrored + "\n\n"
		isSub := isSubstantiveChatStreamChunk(chunkObj)
		if isSub {
			sawSubstantive = true
		}
		shouldCommit := headerSent || isSub ||
			len(preHeaderLines) >= maxPreHeaderSSELines || preHeaderBytes+len(lineOut) > maxPreHeaderSSEBytes
		if shouldCommit {
			if !headerSent {
				if cErr := commitHeaders(); cErr != nil {
					streamStatus = 499
					streamErrMsg = "无法向客户端发送响应头"
					cancelStream()
					return
				}
			}
			refreshStreamDeadline(w)
			_, writeErr = io.WriteString(w, lineOut)
			if writeErr != nil || flushStream(w) != nil {
				streamStatus = 499
				streamErrMsg = "客户端在流式输出途中断开连接"
				cancelStream()
			}
		} else {
			preHeaderLines = append(preHeaderLines, lineOut)
			preHeaderBytes += len(lineOut)
		}
	}

	for streamStatus == http.StatusOK {
		line, readErr := readStreamLineWithProgress(reader, onLineProgress)
		if errors.Is(readErr, errStreamLineTooLong) {
			streamStatus, streamErrMsg = http.StatusBadGateway, readErr.Error()
			break
		}
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			events, isDataLine, meaningful, accErr := sseAcc.feedLine(trimmed)
			if accErr != nil {
				streamStatus, streamErrMsg = http.StatusBadGateway, accErr.Error()
				break
			}
			if meaningful {
				lastDataAt = time.Now()
				watchdog.Reset()
			} else if noDataLimit > 0 && time.Since(lastDataAt) > noDataLimit {
				streamStatus, streamErrMsg = http.StatusGatewayTimeout, fmt.Sprintf("上游流式输出连续超过 %s 未收到有效数据帧", noDataLimit)
				cancelStream()
				break
			}
			if len(events) > 0 {
				for _, ev := range events {
					dispatchSSEEvent(ev)
					if streamStatus != http.StatusOK || sawDone {
						break
					}
				}
			} else if !isDataLine && trimmed != "" && !sseAcc.hasData {
				// 透传独立于事件之外的 SSE 注释或控制字段行（如 : keepalive、event:），不打断多行 data 组装。
				lineOut := trimmed + "\n"
				var writeErr error
				if headerSent {
					refreshStreamDeadline(w)
					_, writeErr = io.WriteString(w, lineOut)
					if writeErr != nil || flushStream(w) != nil {
						streamStatus = 499
						streamErrMsg = "客户端在流式输出途中断开连接"
						cancelStream()
						break
					}
				} else if len(preHeaderLines) > 0 && len(preHeaderLines) < maxPreHeaderSSELines && preHeaderBytes+len(lineOut) <= maxPreHeaderSSEBytes {
					preHeaderLines = append(preHeaderLines, lineOut)
					preHeaderBytes += len(lineOut)
				}
			}
		}
		if streamStatus != http.StatusOK || sawDone {
			break
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if ev, ok := sseAcc.flushEOF(); ok {
					dispatchSSEEvent(ev)
					if streamStatus != http.StatusOK || sawDone {
						break
					}
				}
			}
			if totalTimedOut.Load() {
				streamStatus, streamErrMsg = http.StatusGatewayTimeout, fmt.Sprintf("上游流式输出超过单流最大时长上限（%s）", maxStreamDur)
			} else if watchdog.TimedOut() {
				streamStatus, streamErrMsg = http.StatusGatewayTimeout, fmt.Sprintf("上游流式输出单帧空闲超时（超过 %s 未收到新数据）", idleTimeout)
			} else {
				streamStatus, streamErrMsg = http.StatusBadGateway, "上游流式响应在结束标记之前中断"
			}
			break
		}
	}

	// 尚未向客户端写出 HTTP 200 头（首有效帧前报错/断流/取消）：绝不写假 200，立即释放连接交由外层无缝故障转移或输出真实错误状态码。
	if !headerSent {
		if onBeforeLog != nil {
			onBeforeLog()
		}
		if r.Context().Err() != nil {
			return false, r.Context().Err()
		}
		if streamUpErr != nil {
			return false, streamUpErr
		}
		if streamStatus == http.StatusOK {
			streamStatus, streamErrMsg = http.StatusBadGateway, "上游在返回有效内容前结束了推理流"
		}
		shouldTrip := streamStatus == http.StatusBadGateway || streamStatus == http.StatusGatewayTimeout
		errCode := strings.TrimSpace(streamErrCode)
		if errCode == "" {
			if streamStatus == http.StatusGatewayTimeout {
				errCode = "stream_idle_timeout"
			} else {
				errCode = "stream_interrupted"
			}
		}
		return false, &UpstreamStatusError{
			StatusCode:        streamStatus,
			Message:           redactSecretTextWithLimit(streamErrMsg, 600),
			ErrorType:         strings.TrimSpace(streamErrType),
			ErrorCode:         errCode,
			ShouldTripCircuit: shouldTrip,
			ShouldFailover:    shouldTrip,
		}
	}

	if !(sawDone && streamStatus == http.StatusOK) && r.Context().Err() != nil {
		streamStatus, streamErrMsg = 499, "客户端在流式输出途中断开连接"
		streamUpErr = nil
	} else if streamStatus >= 400 && streamStatus != 499 {
		errType := strings.TrimSpace(streamErrType)
		errCode := strings.TrimSpace(streamErrCode)
		if errType == "" || errCode == "" {
			fallbackType := "upstream_error"
			fallbackCode := "stream_interrupted"
			switch {
			case streamStatus == http.StatusTooManyRequests:
				fallbackType = "rate_limit_error"
				fallbackCode = "upstream_rate_limited"
			case streamStatus >= 400 && streamStatus < 500:
				fallbackType = "invalid_request_error"
				fallbackCode = fmt.Sprintf("upstream_http_%d", streamStatus)
			case streamStatus == http.StatusInternalServerError:
				fallbackType = "upstream_model_error"
				fallbackCode = "upstream_http_500"
			case streamStatus == http.StatusGatewayTimeout:
				fallbackCode = "stream_idle_timeout"
			}
			if errType == "" {
				errType = fallbackType
			}
			if errCode == "" {
				errCode = fallbackCode
			}
		}
		safeErrMsg := redactSecretTextWithLimit(streamErrMsg, 600)
		b, _ := marshalJSONNoEscape(map[string]any{"error": map[string]string{"message": safeErrMsg, "type": errType, "code": errCode}})
		refreshStreamDeadline(w)
		if _, err := fmt.Fprintf(w, "\ndata: %s\n\n", b); err != nil || flushStream(w) != nil {
			streamStatus, streamErrMsg = 499, "客户端在流式输出途中断开连接"
			streamUpErr = nil
			cancelStream()
		}
	}

	usagePrompt, usageComp := usageTracker.resolve(origPayload, accRunes)
	if onBeforeLog != nil {
		onBeforeLog()
	}
	modelName, _ := origPayload["model"].(string)
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "openai-chat", Model: canonicalLoggedModelName(target.ModelName, modelName), NodeID: target.NodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: streamStatus, Mode: mode,
		PromptTokens: usagePrompt, CompletionTokens: usageComp,
		timings:   timings,
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: streamErrMsg,
	})
	if streamStatus != http.StatusOK {
		if streamUpErr != nil && streamStatus == streamUpErr.StatusCode {
			return true, streamUpErr
		}
		return true, &UpstreamStatusError{
			StatusCode:        streamStatus,
			Message:           redactSecretTextWithLimit(streamErrMsg, 600),
			ErrorType:         strings.TrimSpace(streamErrType),
			ErrorCode:         strings.TrimSpace(streamErrCode),
			ShouldTripCircuit: streamStatus == http.StatusBadGateway || streamStatus == http.StatusGatewayTimeout,
		}
	}
	return true, nil
}

func (s *Service) serveSimulationChat(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy string,
	payload map[string]any,
	policy chatToolPolicy,
	isStream bool,
	started time.Time,
) {
	modelName, _ := payload["model"].(string)
	promptTok := estimateChatPromptTokens(payload)
	if promptTok == 0 {
		promptTok = 8
	}
	reasoningTxt := "正在离线演练模式下分析推理意图并构造结构化回答（不调用上游模型，不执行真实工具）。"
	contentTxt := fmt.Sprintf("【星穹演练回显】模型 %s 已由节点 %s 完成响应。", modelName, target.NodeID)
	simToolName := ""
	simArgsJSON := "{}"
	if policy.toolChoiceMode != "none" && policy.forcedAnyTool {
		cand := strings.TrimSpace(policy.forcedToolName)
		if cand == "" {
			cand = firstDeclaredToolName(payload)
		}
		if cand != "" && policy.isAllowedName(cand) {
			simToolName = cand
			var schema map[string]any
			if policy.toolSchemas != nil {
				schema = policy.toolSchemas[cand]
			}
			inputObj := buildSimulationToolInput(schema)
			if rawArgs, err := marshalJSONNoEscape(inputObj); err == nil && len(rawArgs) > 0 {
				simArgsJSON = string(rawArgs)
			}
		}
	}
	compTok := estimateTokens(reasoningTxt + contentTxt)
	if simToolName != "" {
		compTok = estimateTokens(reasoningTxt + simToolName + simArgsJSON)
	}
	chatID := "chatcmpl-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]

	statusCode := http.StatusOK
	errMsg := ""
	if !isStream {
		msg := map[string]any{
			"role":      "assistant",
			"reasoning": reasoningTxt,
			"content":   contentTxt,
		}
		finishReason := "stop"
		if simToolName != "" {
			msg["content"] = ""
			if policy.legacyFunctionMode {
				// 旧版 functions/function_call 协议在演练模式下严格回写 message.function_call 与 finish_reason="function_call"。
				msg["function_call"] = map[string]any{
					"name":      simToolName,
					"arguments": simArgsJSON,
				}
				finishReason = "function_call"
			} else {
				msg["tool_calls"] = []any{
					map[string]any{
						"id":   newToolCallID(),
						"type": "function",
						"function": map[string]any{
							"name":      simToolName,
							"arguments": simArgsJSON,
						},
					},
				}
				finishReason = "tool_calls"
			}
		}
		resp := map[string]any{
			"id":      chatID,
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   modelName,
			"choices": []any{
				map[string]any{
					"index":         0,
					"message":       msg,
					"finish_reason": finishReason,
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     promptTok,
				"completion_tokens": compTok,
				"total_tokens":      promptTok + compTok,
			},
		}
		MirrorChatReasoningResponse(resp)
		w.Header().Set("X-Nexus-Node-Id", target.NodeID)
		w.Header().Set("X-Nexus-Mode", string(core.ModeSimulation))
		writeJSON(w, http.StatusOK, resp)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-chat", Model: canonicalLoggedModelName(target.ModelName, modelName), NodeID: target.NodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: statusCode, Mode: string(core.ModeSimulation),
			PromptTokens: promptTok, CompletionTokens: compTok,
			LatencyMS: max(int64(1), time.Since(started).Milliseconds()),
		})
		return
	}

	setSSEHeaders(w)
	refreshStreamDeadline(w)
	defer http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("X-Nexus-Node-Id", target.NodeID)
	w.Header().Set("X-Nexus-Mode", string(core.ModeSimulation))
	w.WriteHeader(http.StatusOK)

	var chunks []map[string]any
	if simToolName != "" && policy.legacyFunctionMode {
		chunks = []map[string]any{
			{
				"id": chatID, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": modelName,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "reasoning": reasoningTxt}, "finish_reason": nil}},
			},
			{
				"id": chatID, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": modelName,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"function_call": map[string]any{
					"name": simToolName, "arguments": simArgsJSON,
				}}, "finish_reason": nil}},
			},
			{
				"id": chatID, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": modelName,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "function_call"}},
				"usage":   map[string]any{"prompt_tokens": promptTok, "completion_tokens": compTok, "total_tokens": promptTok + compTok},
			},
		}
	} else if simToolName != "" {
		tcID := newToolCallID()
		chunks = []map[string]any{
			{
				"id": chatID, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": modelName,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "reasoning": reasoningTxt}, "finish_reason": nil}},
			},
			{
				"id": chatID, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": modelName,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{
					"index": 0, "id": tcID, "type": "function",
					"function": map[string]any{"name": simToolName, "arguments": simArgsJSON},
				}}}, "finish_reason": nil}},
			},
			{
				"id": chatID, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": modelName,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}},
				"usage":   map[string]any{"prompt_tokens": promptTok, "completion_tokens": compTok, "total_tokens": promptTok + compTok},
			},
		}
	} else {
		chunks = []map[string]any{
			{
				"id": chatID, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": modelName,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "reasoning": reasoningTxt}, "finish_reason": nil}},
			},
			{
				"id": chatID, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": modelName,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": contentTxt}, "finish_reason": nil}},
			},
			{
				"id": chatID, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": modelName,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": promptTok, "completion_tokens": compTok, "total_tokens": promptTok + compTok},
			},
		}
	}
	for _, ch := range chunks {
		b, _ := marshalJSONNoEscape(ch)
		mirrored, _ := MirrorChatSSEReasoningLine("data: " + string(b))
		refreshStreamDeadline(w)
		if _, wErr := io.WriteString(w, mirrored+"\n\n"); wErr != nil || flushStream(w) != nil {
			statusCode, errMsg = 499, "客户端在演练流式输出途中断开连接"
			break
		}
	}
	if statusCode == http.StatusOK {
		refreshStreamDeadline(w)
		if _, wErr := io.WriteString(w, "data: [DONE]\n\n"); wErr != nil || flushStream(w) != nil {
			statusCode, errMsg = 499, "客户端在演练流式输出途中断开连接"
		}
	}
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "openai-chat", Model: canonicalLoggedModelName(target.ModelName, modelName), NodeID: target.NodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: statusCode, Mode: string(core.ModeSimulation),
		PromptTokens: promptTok, CompletionTokens: compTok,
		LatencyMS: max(int64(1), time.Since(started).Milliseconds()), ErrorMessage: errMsg,
	})
}
