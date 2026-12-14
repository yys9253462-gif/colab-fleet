// 包 gateway 的 Anthropic /v1/messages 协议兼容与真流式双向转译实现（支持 tools/tool_use/tool_result 与实时 SSE）。
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func (s *Service) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	key, ok := s.authenticateV1(w, r, "messages", "anthropic")
	if !ok {
		return
	}
	payload, err := readJSONMap(w, r)
	if err != nil {
		writeJSONBodyReadError(w, "anthropic", err)
		return
	}
	modelName, _, modelErrMsg := validateRequestModelName(payload["model"])
	if modelErrMsg != "" {
		writeAnthropicError(w, http.StatusBadRequest, modelErrMsg)
		return
	}
	rawMsgs, okMsgs := payload["messages"].([]any)
	if !okMsgs || len(rawMsgs) == 0 {
		writeAnthropicError(w, http.StatusBadRequest, "缺少必填字段 messages 或消息列表为空")
		return
	}
	if !s.enforceKeyModelAccess(w, r, key, modelName, "anthropic", started) {
		return
	}
	isStream, _ := payload["stream"].(bool)

	cfg, _ := s.GetConfig(r.Context())
	targets, strategy, rErr := s.resolveModelTargetsWithConfig(r.Context(), cfg, modelName, "chat", key.AllowedModels)
	if rErr == ErrModelNotAllowed {
		s.rejectModelNotAllowed(w, r, key, modelName, "anthropic", started)
		return
	}
	if rErr != nil {
		code, _, _ := classifyRouteError(rErr)
		writeAnthropicError(w, code, rErr.Error())
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "anthropic", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code,
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error(),
		})
		return
	}

	if s.RuntimeMode(r.Context()) == core.ModeSimulation {
		text := fmt.Sprintf("【星穹 Anthropic 演练回显】模型 %s 已由节点 %s 完成回答。", modelName, targets[0].NodeID)
		thinking := "正在基于 Anthropic 消息协议分析上下文。"
		s.writeAnthropicUnary(w, r, key, targets[0], strategy, modelName, thinking, text, nil, "end_turn", 12, estimateTokens(text), isStream, started, nativeTimings{})
		return
	}

	oaiPayload := translateAnthropicToOpenAI(payload, isStream)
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
			sentHeader, sErr := s.forwardAnthropicStream(w, r, key, target, strategy, modelName, oaiPayload, streamHeaderTimeout, streamIdleTimeout, started)
			if sErr == nil {
				s.RecordNodeSuccess(target.NodeID)
				return
			}
			lastErr = sErr
			if sentHeader {
				// 响应头已发出，绝不重发响应；但上游流中 502 断流/坏帧或 504 空闲超时需计入熔断计数，防坏节点成为流式黑洞。
				var upErr *UpstreamStatusError
				if errors.As(sErr, &upErr) && upErr.ShouldTripCircuit {
					s.RecordNodeFailure(r.Context(), target.NodeID, upErr.Message)
				}
				return
			}
		} else {
			oaiResp, callErr := s.callOpenAIForAnthropic(r.Context(), target, oaiPayload, timeout)
			if callErr == nil {
				s.RecordNodeSuccess(target.NodeID)
				thinking, text, toolUses, stopReason := extractOpenAIAssistantParts(oaiResp)
				pTok, cTok := unaryChatUsage(oaiPayload, oaiResp)
				s.writeAnthropicUnary(w, r, key, target, strategy, modelName, thinking, text, toolUses, stopReason, pTok, cTok, false, started, engineTimings(target.DeploymentID, oaiResp))
				return
			}
			lastErr = callErr
		}

		if s.finishCanceledRequest(w, r, started, GatewayRequestLog{
			Protocol: "anthropic", Model: modelName, NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: string(core.ModeLive),
		}) {
			return
		}
		var upErr *UpstreamStatusError
		if errors.As(lastErr, &upErr) && !upErr.ShouldTripCircuit {
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: "anthropic", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: upErr.StatusCode, Mode: string(core.ModeLive),
				LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: upErr.Message,
			})
			writeAnthropicError(w, upErr.StatusCode, upErr.Message)
			return
		}
		s.RecordNodeFailure(r.Context(), target.NodeID, lastErr.Error())
	}

	errMsg := "Anthropic 转译上游全部候选节点不可用"
	if lastErr != nil {
		errMsg = lastErr.Error()
	}
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "anthropic", Model: modelName, NodeID: lastNodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusBadGateway, Mode: string(core.ModeLive),
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
	})
	writeAnthropicError(w, http.StatusBadGateway, errMsg)
}

func writeAnthropicError(w http.ResponseWriter, statusCode int, message string) {
	writeAnthropicErrorWithCode(w, statusCode, message, "")
}

func anthropicErrorType(statusCode int) string {
	switch statusCode {
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusRequestEntityTooLarge:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusServiceUnavailable, 529:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

func writeAnthropicErrorWithCode(w http.ResponseWriter, statusCode int, message, code string) {
	errObj := map[string]string{
		"type":    anthropicErrorType(statusCode),
		"message": RedactSecretText(message),
	}
	if strings.TrimSpace(code) != "" {
		errObj["code"] = strings.TrimSpace(code)
	}
	writeJSON(w, statusCode, map[string]any{"type": "error", "error": errObj})
}

// translateAnthropicToOpenAI 将 Anthropic 请求体（含 system、tools、tool_choice、tool_use、tool_result）转为 OpenAI 协议。
func translateAnthropicToOpenAI(in map[string]any, stream bool) map[string]any {
	msgs := make([]any, 0)
	if sysStr, ok := in["system"].(string); ok && strings.TrimSpace(sysStr) != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": sysStr})
	} else if sysBlocks, ok := in["system"].([]any); ok {
		var sb strings.Builder
		for _, b := range sysBlocks {
			if bm, ok := b.(map[string]any); ok {
				if t, ok := bm["text"].(string); ok {
					sb.WriteString(t)
				}
			}
		}
		if sb.Len() > 0 {
			msgs = append(msgs, map[string]any{"role": "system", "content": sb.String()})
		}
	}

	if rawMsgs, ok := in["messages"].([]any); ok {
		for _, item := range rawMsgs {
			mm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role, _ := mm["role"].(string)
			msgs = append(msgs, translateAnthropicMessage(role, mm["content"])...)
		}
	}

	out := map[string]any{
		"model":    in["model"],
		"messages": msgs,
		"stream":   stream,
	}
	if stream {
		out["stream_options"] = map[string]any{"include_usage": true}
	}
	for _, k := range []string{"max_tokens", "temperature", "top_p", "top_k", "stop_sequences"} {
		if v, exists := in[k]; exists && v != nil {
			if k == "stop_sequences" {
				out["stop"] = v
			} else {
				out[k] = v
			}
		}
	}
	if rawTools, ok := in["tools"].([]any); ok && len(rawTools) > 0 {
		oaiTools := make([]any, 0, len(rawTools))
		for _, item := range rawTools {
			tm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := tm["name"].(string)
			if strings.TrimSpace(name) == "" {
				continue
			}
			fn := map[string]any{"name": name}
			if desc, ok := tm["description"].(string); ok && desc != "" {
				fn["description"] = desc
			}
			if schema, ok := tm["input_schema"]; ok && schema != nil {
				fn["parameters"] = schema
			}
			oaiTools = append(oaiTools, map[string]any{"type": "function", "function": fn})
		}
		if len(oaiTools) > 0 {
			out["tools"] = oaiTools
		}
	}
	if tc, ok := in["tool_choice"].(map[string]any); ok {
		switch strings.ToLower(strings.TrimSpace(fmt.Sprint(tc["type"]))) {
		case "auto":
			out["tool_choice"] = "auto"
		case "any":
			out["tool_choice"] = "required"
		case "none":
			out["tool_choice"] = "none"
		case "tool":
			if tn, _ := tc["name"].(string); strings.TrimSpace(tn) != "" {
				out["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": tn}}
			}
		}
	}
	return out
}

// translateAnthropicImageBlock 将 Anthropic image 内容块（支持 base64 与 url 两种 source）转译为 OpenAI image_url 内容块。
func translateAnthropicImageBlock(bm map[string]any) (map[string]any, bool) {
	src, ok := bm["source"].(map[string]any)
	if !ok || src == nil {
		return nil, false
	}
	srcType := strings.ToLower(strings.TrimSpace(fmt.Sprint(src["type"])))
	switch srcType {
	case "base64":
		data, _ := src["data"].(string)
		data = strings.TrimSpace(data)
		if data == "" {
			return nil, false
		}
		mediaType, _ := src["media_type"].(string)
		mediaType = strings.TrimSpace(mediaType)
		if mediaType == "" {
			mediaType = "image/png"
		}
		return map[string]any{
			"type": "image_url",
			"image_url": map[string]any{
				"url": fmt.Sprintf("data:%s;base64,%s", mediaType, data),
			},
		}, true
	case "url":
		urlStr, _ := src["url"].(string)
		urlStr = strings.TrimSpace(urlStr)
		if urlStr == "" {
			return nil, false
		}
		return map[string]any{
			"type": "image_url",
			"image_url": map[string]any{
				"url": urlStr,
			},
		}, true
	default:
		return nil, false
	}
}

func translateAnthropicMessage(role string, rawContent any) []any {
	if s, ok := rawContent.(string); ok {
		return []any{map[string]any{"role": role, "content": s}}
	}
	blocks, ok := rawContent.([]any)
	if !ok {
		return []any{map[string]any{"role": role, "content": ""}}
	}

	var textParts strings.Builder
	multimodalParts := make([]any, 0, len(blocks))
	hasImage := false
	toolCalls := make([]any, 0)
	toolResults := make([]any, 0)
	for _, b := range blocks {
		bm, ok := b.(map[string]any)
		if !ok {
			continue
		}
		bt, _ := bm["type"].(string)
		switch bt {
		case "text":
			if t, ok := bm["text"].(string); ok {
				textParts.WriteString(t)
				if t != "" {
					multimodalParts = append(multimodalParts, map[string]any{"type": "text", "text": t})
				}
			}
		case "image":
			if imgPart, ok := translateAnthropicImageBlock(bm); ok {
				hasImage = true
				multimodalParts = append(multimodalParts, imgPart)
			}
		case "tool_use":
			id, _ := bm["id"].(string)
			name, _ := bm["name"].(string)
			argBytes, _ := json.Marshal(bm["input"])
			if len(argBytes) == 0 || string(argBytes) == "null" {
				argBytes = []byte("{}")
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":   id,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": string(argBytes),
				},
			})
		case "tool_result":
			tid, _ := bm["tool_use_id"].(string)
			toolResults = append(toolResults, map[string]any{
				"role":         "tool",
				"tool_call_id": tid,
				"content":      flattenAnthropicContent(bm["content"]),
			})
		}
	}

	out := make([]any, 0, len(toolResults)+1)
	if len(toolResults) > 0 {
		out = append(out, toolResults...)
	}
	if hasImage || textParts.Len() > 0 || len(toolCalls) > 0 || len(toolResults) == 0 {
		var contentVal any = textParts.String()
		if hasImage {
			contentVal = multimodalParts
		}
		msg := map[string]any{"role": role, "content": contentVal}
		if len(toolCalls) > 0 {
			msg["tool_calls"] = toolCalls
		}
		out = append(out, msg)
	}
	return out
}

func flattenAnthropicContent(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		var sb strings.Builder
		for _, b := range v {
			if bm, ok := b.(map[string]any); ok {
				if t, ok := bm["text"].(string); ok {
					sb.WriteString(t)
				}
			}
		}
		return sb.String()
	default:
		if raw == nil {
			return ""
		}
		b, _ := json.Marshal(raw)
		return string(b)
	}
}

func (s *Service) callOpenAIForAnthropic(
	ctx context.Context,
	target RouteTarget,
	oaiPayload map[string]any,
	timeout time.Duration,
) (map[string]any, error) {
	upCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := s.buildChatUpstreamRequest(upCtx, target, oaiPayload)
	if err != nil {
		return nil, err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("上游推理节点连接异常：%s", RedactSecretText(err.Error()))
	}
	defer resp.Body.Close()

	rawBody, err := readBodyWithLimit(resp.Body, 16*1024*1024)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, ClassifyUpstreamHTTPStatus("Anthropic 转译上游", resp.StatusCode, rawBody)
	}
	return decodeChatCompletion(rawBody)
}

func extractOpenAIAssistantParts(resp map[string]any) (thinking, text string, toolUses []map[string]any, stopReason string) {
	stopReason = "end_turn"
	choices, ok := resp["choices"].([]any)
	if !ok || len(choices) == 0 {
		return "", "", nil, stopReason
	}
	ch, _ := choices[0].(map[string]any)
	if fr, _ := ch["finish_reason"].(string); fr == "tool_calls" {
		stopReason = "tool_use"
	} else if fr == "length" {
		stopReason = "max_tokens"
	}
	msg, _ := ch["message"].(map[string]any)
	if msg == nil {
		return "", "", nil, stopReason
	}
	text, _ = msg["content"].(string)
	thinking, _ = msg["reasoning_content"].(string)
	if thinking == "" {
		thinking, _ = msg["reasoning"].(string)
	}
	if rawTCs, ok := msg["tool_calls"].([]any); ok && len(rawTCs) > 0 {
		stopReason = "tool_use"
		for _, tc := range rawTCs {
			tcm, ok := tc.(map[string]any)
			if !ok {
				continue
			}
			fn, _ := tcm["function"].(map[string]any)
			id, _ := tcm["id"].(string)
			name, _ := fn["name"].(string)
			argsStr, _ := fn["arguments"].(string)
			inputObj := map[string]any{}
			if strings.TrimSpace(argsStr) != "" {
				_ = json.Unmarshal([]byte(argsStr), &inputObj)
			}
			toolUses = append(toolUses, map[string]any{
				"type":  "tool_use",
				"id":    id,
				"name":  name,
				"input": inputObj,
			})
		}
	}
	return thinking, text, toolUses, stopReason
}
