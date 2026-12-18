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
	"strings"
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
	for _, m := range filterModelsForKey(models, key) {
		if strings.Contains(modelID, "/") && !strings.EqualFold(m.ID, modelID) {
			continue
		}
		lvl := modelNameMatchLevel(m.ID, modelID)
		if lvl > bestLevel {
			cp := m
			best = &cp
			bestLevel = lvl
			if lvl == 3 {
				break
			}
		}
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
	payload, err := readJSONMap(w, r)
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
	normPayload, policy, prepErrCode, prepErrMsg := prepareChatRequestPayload(payload)
	if prepErrMsg != "" {
		writeOpenAIError(w, http.StatusBadRequest, prepErrMsg, "invalid_request_error", prepErrCode)
		return
	}

	cfg, _ := s.GetConfig(r.Context())
	affinityKey := extractChatAffinityKey(r.Header, normPayload)
	targets, strategy, rErr := s.resolveModelTargetsWithAffinity(r.Context(), cfg, modelName, "chat", key.AllowedModels, affinityKey)
	if rErr == ErrModelNotAllowed {
		s.rejectModelNotAllowed(w, r, key, modelName, "openai-chat", started)
		return
	}
	if rErr != nil {
		code := writeRouteError(w, rErr)
		s.LogRequest(r.Context(), GatewayRequestLog{
			Protocol: "openai-chat", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code,
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error(),
		})
		return
	}

	if s.RuntimeMode(r.Context()) == core.ModeSimulation {
		s.serveSimulationChat(w, r, key, targets[0], strategy, normPayload, isStream, started)
		return
	}

	maxAttempts := min(len(targets), max(1, cfg.MaxRetries+1))
	timeout := EffectiveUpstreamTimeout(cfg.TimeoutSeconds, "chat")
	streamHeaderTimeout := s.effectiveStreamHeaderTimeout(cfg.TimeoutSeconds)
	streamIdleTimeout := s.effectiveStreamIdleTimeout(cfg.TimeoutSeconds)

	var lastErr error
	var lastNodeID string
	for i := 0; i < maxAttempts; i++ {
		target := targets[i]
		lastNodeID = target.NodeID
		if isStream {
			sentHeader, sErr := func() (bool, error) {
				release := s.beginNodeInFlight(target.NodeID)
				defer release()
				return s.forwardChatStreamWithPolicy(w, r, key, target, strategy, normPayload, policy, streamHeaderTimeout, streamIdleTimeout, started)
			}()
			if sErr == nil {
				s.RecordNodeSuccess(target.NodeID)
				return
			}
			lastErr = sErr
			if sentHeader {
				// 响应头已发往客户端，绝不重发响应；但上游流中 502 断流/坏帧或 504 空闲超时需计入熔断计数，防坏节点成为流式黑洞。
				var upErr *UpstreamStatusError
				if errors.As(sErr, &upErr) && upErr.ShouldTripCircuit {
					s.RecordNodeFailure(r.Context(), target.NodeID, upErr.Message)
				}
				return
			}
		} else {
			sErr := func() error {
				release := s.beginNodeInFlight(target.NodeID)
				defer release()
				return s.forwardChatUnaryWithPolicy(w, r, key, target, strategy, normPayload, policy, timeout, started)
			}()
			if sErr == nil {
				s.RecordNodeSuccess(target.NodeID)
				return
			}
			lastErr = sErr
		}

		if s.finishCanceledRequest(w, r, started, GatewayRequestLog{
			Protocol: "openai-chat", Model: modelName, NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: string(core.ModeLive),
		}) {
			return
		}
		// BUG-87 核心铁律：单模型 HTTP 4xx/500 直接透传原状态码与可读中文提示，严禁包装为 502 或熔断整张显卡节点。
		var upErr *UpstreamStatusError
		if errors.As(lastErr, &upErr) && !upErr.ShouldTripCircuit {
			s.LogRequest(r.Context(), GatewayRequestLog{
				Protocol: "openai-chat", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: upErr.StatusCode, Mode: string(core.ModeLive),
				LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: upErr.Message,
			})
			writeUpstreamStatusError(w, upErr)
			return
		}
		// 仅断连/超时/502/503/504 网关级故障计入节点熔断，并尝试切换下一健康候选节点。
		s.RecordNodeFailure(r.Context(), target.NodeID, lastErr.Error())
	}

	errMsg := "全部候选节点上游调用失败"
	if lastErr != nil {
		errMsg = lastErr.Error()
	}
	s.LogRequest(r.Context(), GatewayRequestLog{
		Protocol: "openai-chat", Model: modelName, NodeID: lastNodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusBadGateway, Mode: string(core.ModeLive),
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
	})
	writeOpenAIError(w, http.StatusBadGateway, errMsg, "upstream_error", "upstream_unavailable")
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
	// 全参数浅克隆透传：绝不擅自强塞 max_tokens 或 temperature；统一覆写 model 为已部署全名防短名 404，仅在非中性热调时注入。
	forward := cloneShallowMap(origPayload)
	if strings.TrimSpace(target.ModelName) != "" {
		forward["model"] = target.ModelName
	}
	ApplyTuningToChatPayload(forward, target.Tuning)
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
	upCtx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	req, err := s.buildChatUpstreamRequest(upCtx, target, origPayload)
	if err != nil {
		return err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("上游推理节点连接异常：%s", RedactSecretText(err.Error()))
	}
	defer resp.Body.Close()

	rawBody, err := readBodyWithLimit(resp.Body, 16*1024*1024)
	if err != nil {
		return fmt.Errorf("读取上游对话响应失败：%w", err)
	}
	if resp.StatusCode >= 400 {
		return ClassifyUpstreamHTTPStatus("对话推理引擎", resp.StatusCode, rawBody)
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

	// 先把结果返回给客户端，再写计量日志：写库需要等唯一写连接，不应计入客户端耗时。
	w.Header().Set("X-Nexus-Node-Id", target.NodeID)
	w.Header().Set("X-Nexus-Mode", string(core.ModeLive))
	writeJSON(w, http.StatusOK, respObj)
	if f, ok := w.(http.Flusher); ok {
		f.Flush() // 不刷出的话响应要等处理函数返回（即日志写完）才真正发出
	}
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "openai-chat", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeLive),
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
	return s.forwardChatStreamWithPolicy(w, r, key, target, strategy, origPayload, extractChatToolPolicy(origPayload), headerTimeout, idleTimeout, started)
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
	resp, cancelStream, err := s.openUpstreamStream(r.Context(), headerTimeout, func(upCtx context.Context) (*http.Request, error) {
		return s.buildChatUpstreamRequest(upCtx, target, origPayload)
	})
	if err != nil {
		return false, err
	}
	defer cancelStream()
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return false, readStreamUpstreamError("流式对话推理引擎", resp, cancelStream, idleTimeout)
	}
	if err := validateStreamType(resp); err != nil {
		return false, err
	}

	setSSEHeaders(w)
	refreshStreamDeadline(w)
	defer http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("X-Nexus-Node-Id", target.NodeID)
	w.Header().Set("X-Nexus-Mode", string(core.ModeLive))
	w.WriteHeader(http.StatusOK)
	flushErr := flushStream(w)

	// 进入逐帧空闲超时保护：只要上游持续吐出思考或正文帧，总对话时长不受限，绝不误杀长思考
	watchdog := newStreamIdleWatchdog(cancelStream, idleTimeout)
	defer watchdog.Stop()

	reader := bufio.NewReaderSize(resp.Body, 32*1024)
	accRunes := 0
	usagePrompt, usageComp := -1, -1
	hasDirectPrompt, hasDirectComp := false, false
	streamStatus := http.StatusOK
	streamErrMsg := ""
	streamErrType := ""
	streamErrCode := ""
	sawChoices, sawDone := false, false
	skipNextBlank := false
	toolNorm := newOpenAIStreamToolNormalizer(policy)
	var timings nativeTimings

	writeExtraChunk := func(extra map[string]any) error {
		_, chunkTxt := mirrorChatChunk(extra)
		accRunes += utf8.RuneCountInString(chunkTxt)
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

	if flushErr != nil {
		streamStatus, streamErrMsg = 499, "无法向客户端发送响应头"
		cancelStream()
	}
	for streamStatus == http.StatusOK {
		line, readErr := readStreamLine(reader)
		if errors.Is(readErr, errStreamLineTooLong) {
			streamStatus, streamErrMsg = http.StatusBadGateway, readErr.Error()
			break
		}
		if len(line) > 0 {
			watchdog.Reset()
			trimmed := strings.TrimRight(line, "\r\n")
			if skipNextBlank && trimmed == "" {
				skipNextBlank = false
				continue
			}
			skipNextBlank = false
			refreshStreamDeadline(w)
			var writeErr error
			var suppressCurrent bool
			if strings.HasPrefix(trimmed, "data:") {
				raw := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				var chunkObj map[string]any
				var normChanged bool
				if raw == "[DONE]" {
					if !sawChoices {
						streamStatus, streamErrMsg = http.StatusBadGateway, "上游在返回对话前结束了推理流"
						break
					}
					for _, extra := range toolNorm.flushBeforeDone() {
						if err := writeExtraChunk(extra); err != nil {
							writeErr = err
							break
						}
					}
					if writeErr != nil {
						streamStatus = 499
						streamErrMsg = "客户端在流式输出途中断开连接"
						cancelStream()
						break
					}
					sawDone = true
					trimmed += "\n"
				} else {
					chunk, err := decodeChatChunk(raw)
					chunkObj = chunk
					if err != nil {
						var upErr *UpstreamStatusError
						if errors.As(err, &upErr) && !upErr.ShouldTripCircuit && upErr.StatusCode >= 400 {
							streamStatus = upErr.StatusCode
							streamErrMsg = upErr.Message
							streamErrType = upErr.ErrorType
							streamErrCode = upErr.ErrorCode
						} else {
							streamStatus, streamErrMsg = http.StatusBadGateway, err.Error()
						}
						break
					}
					choices, _ := chunk["choices"].([]any)
					sawChoices = sawChoices || len(choices) > 0
					timings.observeChunk(target.DeploymentID, chunk, sawChoices)
					if usage, ok := chunk["usage"].(map[string]any); ok {
						pt, ct := reportedChatCounts(usage)
						total := reportedTokenCount(usage, "total_tokens")
						if pt >= 0 {
							usagePrompt = pt
							hasDirectPrompt = true
						}
						if ct >= 0 {
							usageComp = ct
							hasDirectComp = true
						}
						if !hasDirectComp && usagePrompt >= 0 && total >= usagePrompt {
							usageComp = total - usagePrompt
						} else if !hasDirectPrompt && usageComp >= 0 && total >= usageComp {
							usagePrompt = total - usageComp
						}
					}
					var preChunks []map[string]any
					preChunks, normChanged, suppressCurrent = toolNorm.processChunk(chunkObj)
					if normErr := toolNorm.streamError(); normErr != nil {
						// 工具参数已无法完整转发：终止本次输出并由下方统一写出明确的错误事件。
						// 这是模型输出过长，不是节点故障，用 422 避免计入节点熔断。
						streamStatus, streamErrMsg = http.StatusUnprocessableEntity, normErr.Error()
						streamErrType, streamErrCode = "invalid_request_error", "tool_arguments_too_large"
						cancelStream()
						break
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
						break
					}
				}
				if suppressCurrent {
					skipNextBlank = true
				} else {
					// 复用上面 decodeChatChunk 的解码结果做思维链镜像、工具规范化与词元计数，每个片段只解析一次 JSON。
					mirrored := trimmed
					if chunkObj != nil {
						mirrorChanged, chunkTxt := mirrorChatChunk(chunkObj)
						accRunes += utf8.RuneCountInString(chunkTxt)
						if normChanged || mirrorChanged {
							if encoded, encErr := marshalJSONNoEscape(chunkObj); encErr == nil {
								mirrored = "data: " + string(encoded)
							}
						}
					}
					_, writeErr = io.WriteString(w, mirrored+"\n")
				}
			} else {
				_, writeErr = io.WriteString(w, trimmed+"\n")
			}
			if !suppressCurrent && (writeErr != nil || flushStream(w) != nil) {
				streamStatus = 499
				streamErrMsg = "客户端在流式输出途中断开连接"
				cancelStream()
				break
			}
		}
		if sawDone {
			break
		}
		if readErr != nil {
			if watchdog.TimedOut() {
				streamStatus, streamErrMsg = http.StatusGatewayTimeout, fmt.Sprintf("上游流式输出单帧空闲超时（超过 %s 未收到新数据）", idleTimeout)
			} else {
				streamStatus, streamErrMsg = http.StatusBadGateway, "上游流式响应在结束标记之前中断"
			}
			break
		}
	}
	if !(sawDone && streamStatus == http.StatusOK) && r.Context().Err() != nil {
		streamStatus, streamErrMsg = 499, "客户端在流式输出途中断开连接"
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
		safeErrMsg := RedactSecretText(streamErrMsg)
		b, _ := json.Marshal(map[string]any{"error": map[string]string{"message": safeErrMsg, "type": errType, "code": errCode}})
		refreshStreamDeadline(w)
		if _, err := fmt.Fprintf(w, "\ndata: %s\n\n", b); err != nil || flushStream(w) != nil {
			streamStatus, streamErrMsg = 499, "客户端在流式输出途中断开连接"
			cancelStream()
		}
	}

	if usagePrompt < 0 {
		usagePrompt = estimateChatPromptTokens(origPayload)
	}
	if usageComp < 0 {
		// 与 estimateTokens 同口径（约 3 字符一个词元），但不再为估算保留整段输出。
		if accRunes > 0 {
			usageComp = max(1, (accRunes+2)/3)
		} else {
			usageComp = 0
		}
	}
	modelName, _ := origPayload["model"].(string)
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "openai-chat", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: streamStatus, Mode: string(core.ModeLive),
		PromptTokens: usagePrompt, CompletionTokens: usageComp,
		timings:   timings,
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: streamErrMsg,
	})
	if streamStatus != http.StatusOK {
		return true, &UpstreamStatusError{
			StatusCode:        streamStatus,
			Message:           RedactSecretText(streamErrMsg),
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
	isStream bool,
	started time.Time,
) {
	modelName, _ := payload["model"].(string)
	promptTok := estimateChatPromptTokens(payload)
	if promptTok == 0 {
		promptTok = 8
	}
	reasoningTxt := "正在离线演练模式下分析推理意图并构造结构化回答。"
	contentTxt := fmt.Sprintf("【星穹演练回显】模型 %s 已由节点 %s 完成响应。", modelName, target.NodeID)
	policy := extractChatToolPolicy(payload)
	simToolName := ""
	if policy.forcedAnyTool {
		simToolName = policy.forcedToolName
		if simToolName == "" {
			simToolName = firstDeclaredToolName(payload)
		}
	}
	compTok := estimateTokens(reasoningTxt + contentTxt)
	if simToolName != "" {
		compTok = estimateTokens(reasoningTxt + simToolName + "{}")
	}
	chatID := "chatcmpl-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]

	s.LogRequest(r.Context(), GatewayRequestLog{
		Protocol: "openai-chat", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeSimulation),
		PromptTokens: promptTok, CompletionTokens: compTok,
		LatencyMS: max(int64(1), time.Since(started).Milliseconds()),
	})

	if !isStream {
		msg := map[string]any{
			"role":      "assistant",
			"reasoning": reasoningTxt,
			"content":   contentTxt,
		}
		finishReason := "stop"
		if simToolName != "" {
			msg["content"] = ""
			msg["tool_calls"] = []any{
				map[string]any{
					"id":   newToolCallID(),
					"type": "function",
					"function": map[string]any{
						"name":      simToolName,
						"arguments": "{}",
					},
				},
			}
			finishReason = "tool_calls"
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
		return
	}

	setSSEHeaders(w)
	refreshStreamDeadline(w)
	defer http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("X-Nexus-Node-Id", target.NodeID)
	w.Header().Set("X-Nexus-Mode", string(core.ModeSimulation))
	w.WriteHeader(http.StatusOK)
	flusher, canFlush := w.(http.Flusher)

	var chunks []map[string]any
	if simToolName != "" {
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
					"function": map[string]any{"name": simToolName, "arguments": "{}"},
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
		b, _ := json.Marshal(ch)
		mirrored, _ := MirrorChatSSEReasoningLine("data: " + string(b))
		_, _ = io.WriteString(w, mirrored+"\n\n")
		if canFlush {
			flusher.Flush()
		}
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if canFlush {
		flusher.Flush()
	}
}
