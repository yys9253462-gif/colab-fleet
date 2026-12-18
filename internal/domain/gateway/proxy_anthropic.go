// 包 gateway 的 Anthropic /v1/messages 协议兼容与真流式双向转译实现（支持 tools/tool_use/tool_result 与实时 SSE）。
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

const (
	anthropicToolChoiceNoneSystemPrompt = "当前轮次禁止调用任何工具，请仅基于已有上下文直接用自然语言回答，不要输出任何工具调用。"
	anthropicToolImageFallbackNotice    = "[工具返回了图片内容，但当前在线模型以纯文本模式运行，已自动降级为文本占位继续执行]"
)

type anthropicRequestError struct {
	code    string
	message string
}

func (e *anthropicRequestError) Error() string {
	return e.message
}

type anthropicTranslationResult struct {
	payload             map[string]any
	allowedToolNames    map[string]struct{}
	toolSchemas         map[string]map[string]any
	zeroParamTools      map[string]struct{}
	forbidAllTools      bool
	disableParallel     bool
	hasToolResultImages bool
}

func (s *Service) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	key, r := s.authenticateV1(w, r, "messages", "anthropic")
	if r == nil {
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

	isStream := false
	if rawStream, exists := payload["stream"]; exists {
		if rawStream == nil {
			delete(payload, "stream")
		} else if b, ok := rawStream.(bool); ok {
			isStream = b
		} else {
			writeAnthropicErrorWithCode(w, http.StatusBadRequest, "字段 stream 必须为布尔类型", "invalid_request")
			return
		}
	}

	translated, tErr := translateAnthropicRequest(payload, isStream, false)
	if tErr != nil {
		var reqErr *anthropicRequestError
		if errors.As(tErr, &reqErr) {
			writeAnthropicErrorWithCode(w, http.StatusBadRequest, reqErr.message, reqErr.code)
		} else {
			writeAnthropicErrorWithCode(w, http.StatusBadRequest, tErr.Error(), "invalid_request")
		}
		return
	}

	cfg, _ := s.GetConfig(r.Context())
	affinityKey := extractChatAffinityKey(r.Header, payload)
	if affinityKey == "" {
		affinityKey = extractChatAffinityKey(r.Header, translated.payload)
	}
	targets, strategy, rErr := s.resolveModelTargetsWithAffinity(r.Context(), cfg, modelName, "chat", key.AllowedModels, affinityKey)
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

	oaiPayload := translated.payload
	var fallbackTranslated *anthropicTranslationResult
	getFallbackPayload := func() map[string]any {
		if fallbackTranslated == nil {
			fb, fbErr := translateAnthropicRequest(payload, isStream, true)
			if fbErr != nil {
				return nil
			}
			fallbackTranslated = &fb
		}
		return fallbackTranslated.payload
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
				sh, err := s.forwardAnthropicStreamWithMeta(w, r, key, target, strategy, modelName, oaiPayload, translated, streamHeaderTimeout, streamIdleTimeout, started)
				if err != nil && !sh && translated.hasToolResultImages {
					var upErr *UpstreamStatusError
					if errors.As(err, &upErr) && isUpstreamImageUnsupportedError(upErr.StatusCode, upErr.Message) {
						if fbPayload := getFallbackPayload(); fbPayload != nil {
							sh, err = s.forwardAnthropicStreamWithMeta(w, r, key, target, strategy, modelName, fbPayload, *fallbackTranslated, streamHeaderTimeout, streamIdleTimeout, started)
						}
					}
				}
				return sh, err
			}()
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
			activePayload := oaiPayload
			activeMeta := translated
			oaiResp, callErr := func() (map[string]any, error) {
				release := s.beginNodeInFlight(target.NodeID)
				defer release()
				resp, err := s.callOpenAIForAnthropic(r.Context(), target, activePayload, timeout)
				if err != nil && translated.hasToolResultImages {
					var upErr *UpstreamStatusError
					if errors.As(err, &upErr) && isUpstreamImageUnsupportedError(upErr.StatusCode, upErr.Message) {
						if fbPayload := getFallbackPayload(); fbPayload != nil {
							activePayload = fbPayload
							activeMeta = *fallbackTranslated
							resp, err = s.callOpenAIForAnthropic(r.Context(), target, activePayload, timeout)
						}
					}
				}
				return resp, err
			}()
			if callErr == nil {
				s.RecordNodeSuccess(target.NodeID)
				thinking, text, toolUses, stopReason := extractOpenAIAssistantPartsWithMeta(oaiResp, activeMeta)
				pTok, cTok := unaryChatUsage(activePayload, oaiResp)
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
			writeAnthropicErrorWithCode(w, upErr.StatusCode, upErr.Message, upErr.ErrorCode)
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

// translateAnthropicToOpenAI 将克劳德协议请求体（含 system、tools、tool_choice、tool_use、tool_result、thinking）转为开放接口对话协议。
func translateAnthropicToOpenAI(in map[string]any, stream bool) map[string]any {
	res, _ := translateAnthropicRequest(in, stream, false)
	return res.payload
}

func hasOpenAIToolHistory(msgs []any) bool {
	for _, item := range msgs {
		mm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := mm["role"].(string); role == "tool" {
			return true
		}
		if tcs, ok := mm["tool_calls"].([]any); ok && len(tcs) > 0 {
			return true
		}
	}
	return false
}

func appendSystemInstructionToOpenAIMessages(msgs []any, instruction string) []any {
	if strings.TrimSpace(instruction) == "" {
		return msgs
	}
	if len(msgs) > 0 {
		if first, ok := msgs[0].(map[string]any); ok && anthropicStringField(first, "role") == "system" {
			existing := anthropicStringField(first, "content")
			if strings.Contains(existing, instruction) {
				return msgs
			}
			if strings.TrimSpace(existing) == "" {
				first["content"] = instruction
			} else {
				first["content"] = existing + "\n\n" + instruction
			}
			return msgs
		}
	}
	out := make([]any, 0, len(msgs)+1)
	out = append(out, map[string]any{"role": "system", "content": instruction})
	out = append(out, msgs...)
	return out
}

func translateAnthropicRequest(in map[string]any, stream bool, stripToolResultImages bool) (anthropicTranslationResult, error) {
	res := anthropicTranslationResult{}
	msgs := make([]any, 0)
	if sysStr, ok := in["system"].(string); ok && strings.TrimSpace(sysStr) != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": sysStr})
	} else if sysBlocks, ok := in["system"].([]any); ok {
		parts := make([]string, 0, len(sysBlocks))
		for _, b := range sysBlocks {
			if bm, ok := b.(map[string]any); ok {
				if t, ok := bm["text"].(string); ok && t != "" {
					parts = append(parts, t)
				}
			}
		}
		if len(parts) > 0 {
			msgs = append(msgs, map[string]any{"role": "system", "content": strings.Join(parts, "\n\n")})
		}
	}

	if rawMsgs, ok := in["messages"].([]any); ok {
		for _, item := range rawMsgs {
			mm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role, _ := mm["role"].(string)
			converted, hasImg := translateAnthropicMessage(role, mm["content"], stripToolResultImages)
			if hasImg {
				res.hasToolResultImages = true
			}
			msgs = append(msgs, converted...)
		}
	}
	msgs = repairAnthropicOpenAIToolMessages(msgs)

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
				if seq, ok := v.([]any); ok && len(seq) == 0 {
					continue
				}
				out["stop"] = v
			} else {
				out[k] = v
			}
		}
	}

	var oaiTools []any
	var validToolNames map[string]struct{}
	var toolSchemas map[string]map[string]any
	var zeroParamTools map[string]struct{}
	if rawTools, ok := in["tools"].([]any); ok && len(rawTools) > 0 {
		oaiTools, validToolNames, toolSchemas, zeroParamTools = translateAnthropicTools(rawTools)
		if len(oaiTools) > 0 {
			out["tools"] = oaiTools
			res.allowedToolNames = validToolNames
			res.toolSchemas = toolSchemas
			res.zeroParamTools = zeroParamTools
		}
	}

	tcVal, disableParallel, tcErr := translateAnthropicToolChoice(in["tool_choice"], validToolNames)
	if tcErr != nil {
		res.payload = out
		return res, tcErr
	}

	if len(validToolNames) > 0 {
		if tcStr, ok := tcVal.(string); ok && tcStr == "none" {
			res.forbidAllTools = true
			if !hasOpenAIToolHistory(msgs) {
				// 历史不含工具交互时直接移除 tools 与 tool_choice，消除开源模型在 tool_choice=none 下的空回复黑洞。
				delete(out, "tools")
				delete(out, "tool_choice")
				delete(out, "parallel_tool_calls")
			} else {
				out["tool_choice"] = "none"
				out["messages"] = appendSystemInstructionToOpenAIMessages(msgs, anthropicToolChoiceNoneSystemPrompt)
			}
		} else {
			if tcVal != nil {
				out["tool_choice"] = tcVal
			}
			if disableParallel {
				res.disableParallel = true
				out["parallel_tool_calls"] = false
			}
		}
	} else if tcStr, ok := tcVal.(string); ok && tcStr == "none" {
		res.forbidAllTools = true
	} else if disableParallel {
		res.disableParallel = true
	}

	// 解析克劳德顶层 thinking 思考开关并映射为 chat_template_kwargs，兼容热调 OverrideClient 优先级与强制工具调用防冲突。
	if rawThinking, ok := in["thinking"].(map[string]any); ok && rawThinking != nil {
		thinkingType := strings.ToLower(strings.TrimSpace(anthropicStringField(rawThinking, "type")))
		switch thinkingType {
		case "disabled":
			ctk, _ := out["chat_template_kwargs"].(map[string]any)
			if ctk == nil {
				ctk = map[string]any{}
			}
			ctk["enable_thinking"] = false
			ctk["reasoning_effort"] = disabledReasoningEffortForModel(asString(out["model"]))
			out["chat_template_kwargs"] = ctk
		case "enabled":
			if !hasForcedToolChoice(out) {
				ctk, _ := out["chat_template_kwargs"].(map[string]any)
				if ctk == nil {
					ctk = map[string]any{}
				}
				ctk["enable_thinking"] = true
				ctk["reasoning_effort"] = "high"
				out["chat_template_kwargs"] = ctk
			}
		}
	}

	res.payload = out
	return res, nil
}

func isAnthropicServerManagedTool(toolType string) bool {
	for _, prefix := range []string{"web_search_", "web_fetch_", "code_execution_", "mcp_toolset"} {
		if strings.HasPrefix(toolType, prefix) {
			return true
		}
	}
	return false
}

func builtinAnthropicToolSpec(toolType string) (defaultName string, defaultSchema map[string]any, ok bool) {
	switch {
	case strings.HasPrefix(toolType, "bash_"):
		return "bash", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command": map[string]any{"type": "string", "description": "要执行的终端命令"},
				"restart": map[string]any{"type": "boolean", "description": "是否重启终端会话"},
			},
		}, true
	case strings.HasPrefix(toolType, "text_editor_"), strings.HasPrefix(toolType, "str_replace_"):
		return "str_replace_editor", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command":     map[string]any{"type": "string", "enum": []any{"view", "create", "str_replace", "insert", "undo_edit"}},
				"path":        map[string]any{"type": "string"},
				"file_text":   map[string]any{"type": "string"},
				"old_str":     map[string]any{"type": "string"},
				"new_str":     map[string]any{"type": "string"},
				"insert_line": map[string]any{"type": "integer"},
				"view_range":  map[string]any{"type": "array", "items": map[string]any{"type": "integer"}},
			},
			"required": []any{"command", "path"},
		}, true
	case strings.HasPrefix(toolType, "computer_"):
		return "computer", map[string]any{
			"type": "object",
			"properties": map[string]any{
				"action": map[string]any{"type": "string"},
			},
			"required": []any{"action"},
		}, true
	default:
		return "", nil, false
	}
}

func normalizeAnthropicToolParametersSchema(raw any) map[string]any {
	src, ok := raw.(map[string]any)
	if !ok || src == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	cloned := make(map[string]any, len(src)+2)
	maps.Copy(cloned, src)
	if inlined := inlineLocalSchemaRefs(cloned); inlined != nil {
		cloned = inlined
	}
	typ, _ := cloned["type"].(string)
	typ = strings.TrimSpace(typ)
	if typ == "" {
		typ = "object"
		cloned["type"] = typ
	}
	if strings.EqualFold(typ, "object") {
		if props, ok := cloned["properties"].(map[string]any); !ok || props == nil {
			cloned["properties"] = map[string]any{}
		}
	}
	return cloned
}

func translateAnthropicTools(rawTools []any) ([]any, map[string]struct{}, map[string]map[string]any, map[string]struct{}) {
	oaiTools := make([]any, 0, len(rawTools))
	validNames := make(map[string]struct{}, len(rawTools))
	toolSchemas := make(map[string]map[string]any, len(rawTools))
	zeroParamTools := make(map[string]struct{})
	nameToPos := make(map[string]int, len(rawTools))

	for _, item := range rawTools {
		tm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		toolType := strings.ToLower(strings.TrimSpace(anthropicStringField(tm, "type")))
		name := strings.TrimSpace(anthropicStringField(tm, "name"))
		schema, hasSchema := tm["input_schema"]
		if isAnthropicServerManagedTool(toolType) && (!hasSchema || schema == nil) {
			// 纯服务端托管工具（如网页检索）无本地执行器且无参数模式，跳过以免误导开源模型空调。
			continue
		}
		if defName, defSchema, isBuiltin := builtinAnthropicToolSpec(toolType); isBuiltin {
			if name == "" {
				name = defName
			}
			if !hasSchema || schema == nil {
				schema = defSchema
			}
		}
		if name == "" {
			continue
		}
		desc, _ := tm["description"].(string)
		normSchema := normalizeAnthropicToolParametersSchema(schema)
		fn := map[string]any{
			"name":        name,
			"description": desc,
			"parameters":  normSchema,
		}
		entry := map[string]any{"type": "function", "function": fn}
		if pos, dup := nameToPos[name]; dup {
			// 同名工具定义按裁剪名确定性去重（后者覆盖前者且保留原顺序）。
			oaiTools[pos] = entry
		} else {
			nameToPos[name] = len(oaiTools)
			oaiTools = append(oaiTools, entry)
		}
		validNames[name] = struct{}{}
		toolSchemas[name] = normSchema
		if isZeroParamToolSchema(normSchema) {
			zeroParamTools[name] = struct{}{}
		} else {
			delete(zeroParamTools, name)
		}
	}
	return oaiTools, validNames, toolSchemas, zeroParamTools
}

func translateAnthropicToolChoice(rawChoice any, validNames map[string]struct{}) (choice any, disableParallel bool, err error) {
	if rawChoice == nil {
		return nil, false, nil
	}
	if s, ok := rawChoice.(string); ok {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "auto":
			return "auto", false, nil
		case "any":
			if len(validNames) == 0 {
				return nil, false, &anthropicRequestError{code: "invalid_tool_choice", message: "tool_choice 为 any 时必须至少声明一个有效工具"}
			}
			return "required", false, nil
		case "none":
			return "none", false, nil
		default:
			return nil, false, &anthropicRequestError{code: "invalid_tool_choice", message: "字段 tool_choice 仅支持 auto、any、none 或 tool"}
		}
	}
	tc, ok := rawChoice.(map[string]any)
	if !ok {
		return nil, false, &anthropicRequestError{code: "invalid_tool_choice", message: "字段 tool_choice 格式非法，必须为对象"}
	}
	choiceType := strings.ToLower(strings.TrimSpace(anthropicStringField(tc, "type")))
	disable, _ := tc["disable_parallel_tool_use"].(bool)
	switch choiceType {
	case "auto":
		return "auto", disable, nil
	case "any":
		if len(validNames) == 0 {
			return nil, false, &anthropicRequestError{code: "invalid_tool_choice", message: "tool_choice 为 any 时必须至少声明一个有效工具"}
		}
		return "required", disable, nil
	case "none":
		return "none", false, nil
	case "tool":
		tn := strings.TrimSpace(anthropicStringField(tc, "name"))
		if tn == "" {
			return nil, false, &anthropicRequestError{code: "invalid_tool_choice", message: "tool_choice 为 tool 时必须提供非空的工具名称 name"}
		}
		if len(validNames) == 0 {
			return nil, false, &anthropicRequestError{code: "invalid_tool_choice", message: "tool_choice 指定调用工具时必须先在 tools 中声明有效工具"}
		}
		if _, exists := validNames[tn]; !exists {
			return nil, false, &anthropicRequestError{code: "invalid_tool_choice", message: fmt.Sprintf("tool_choice 指定的工具「%s」未在 tools 中声明", tn)}
		}
		return map[string]any{"type": "function", "function": map[string]any{"name": tn}}, disable, nil
	default:
		return nil, false, &anthropicRequestError{code: "invalid_tool_choice", message: "字段 tool_choice.type 仅支持 auto、any、none 或 tool"}
	}
}

func anthropicStringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

func hasDSMLTagText(s string) bool {
	if s == "" {
		return false
	}
	return strings.Contains(s, "<｜DSML｜") ||
		strings.Contains(s, "｜DSML｜") ||
		strings.Contains(s, "<|DSML|") ||
		strings.Contains(s, "|DSML|")
}

func containsDSMLArtifact(v any) bool {
	switch x := v.(type) {
	case string:
		return hasDSMLTagText(x)
	case map[string]any:
		for k, val := range x {
			if hasDSMLTagText(k) || containsDSMLArtifact(val) {
				return true
			}
		}
	case []any:
		for _, elem := range x {
			if containsDSMLArtifact(elem) {
				return true
			}
		}
	}
	return false
}

// sanitizeZeroParamToolInput 针对零参数工具清理模型误吐的同名垃圾键、DSML 内部标签或 additionalProperties=false 多余键。
func sanitizeZeroParamToolInput(toolName string, inputObj map[string]any, schema map[string]any) map[string]any {
	if len(inputObj) == 0 {
		return map[string]any{}
	}
	if containsDSMLArtifact(inputObj) {
		return map[string]any{}
	}
	if schema != nil {
		if addProps, ok := schema["additionalProperties"].(bool); ok && !addProps {
			return map[string]any{}
		}
	}
	trimmedTool := strings.TrimSpace(toolName)
	for k := range inputObj {
		if trimmedTool != "" && strings.EqualFold(strings.TrimSpace(k), trimmedTool) {
			return map[string]any{}
		}
	}
	return inputObj
}

// sanitizeAnthropicToolID 将工具调用编号清洗为符合克劳德协议 `^[a-zA-Z0-9_-]+$` 且单响应内唯一的合法标识。
func sanitizeAnthropicToolID(raw string, used map[string]struct{}) string {
	trimmed := strings.TrimSpace(raw)
	var sb strings.Builder
	sb.Grow(len(trimmed))
	hasAlphaNum := false
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		isValid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if isValid {
			sb.WriteByte(c)
			if c != '_' && c != '-' {
				hasAlphaNum = true
			}
		} else {
			sb.WriteByte('_')
		}
	}
	base := sb.String()
	if base == "" || !hasAlphaNum {
		base = "toolu_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	}
	if used == nil {
		return base
	}
	candidate := base
	for suffix := 2; ; suffix++ {
		if _, exists := used[candidate]; !exists {
			used[candidate] = struct{}{}
			return candidate
		}
		candidate = fmt.Sprintf("%s_%d", base, suffix)
	}
}

// parseStrictAnthropicToolInputObject 在非流式 length 截断场景下严格校验原始参数能否解析为完整 JSON 对象，
// 拒绝空串、null、残缺截断串与非对象类型，防止伪造空对象 {} 并误标 tool_use。
func parseStrictAnthropicToolInputObject(raw any) (map[string]any, bool) {
	if raw == nil {
		return nil, false
	}
	switch v := raw.(type) {
	case map[string]any:
		if v == nil {
			return nil, false
		}
		return v, true
	case string:
		cur := strings.TrimSpace(v)
		if cur == "" || cur == "null" {
			return nil, false
		}
		// 最多解包两层以兼容双编码 JSON 对象字符串，但要求最终必须严格解析为完整对象并保留大整数精度。
		for range 2 {
			var decoded any
			if err := decodeJSONUseNumber(cur, &decoded); err != nil {
				return nil, false
			}
			switch val := decoded.(type) {
			case map[string]any:
				if val == nil {
					return nil, false
				}
				return val, true
			case string:
				next := strings.TrimSpace(val)
				if next == "" || next == cur {
					return nil, false
				}
				cur = next
			default:
				return nil, false
			}
		}
		return nil, false
	default:
		return nil, false
	}
}

// normalizeAnthropicToolInputObject 保证工具入参始终是合法的非空 JSON 对象，兼容对象直出、双编码 JSON 字符串与 null/非法值兜底。
func normalizeAnthropicToolInputObject(raw any) map[string]any {
	if raw == nil {
		return map[string]any{}
	}
	switch v := raw.(type) {
	case map[string]any:
		if v == nil {
			return map[string]any{}
		}
		return v
	case string:
		cur := strings.TrimSpace(v)
		if cur == "" || cur == "null" {
			return map[string]any{}
		}
		// 最多解包两层以兼容开源模型常见的双编码 JSON 对象字符串（如 "\"{\\\"a\\\":1}\""），同时保留大整数精度。
		for range 2 {
			var decoded any
			if err := decodeJSONUseNumber(cur, &decoded); err != nil {
				break
			}
			switch val := decoded.(type) {
			case map[string]any:
				if val == nil {
					return map[string]any{}
				}
				return val
			case string:
				next := strings.TrimSpace(val)
				if next == "" || next == cur {
					return map[string]any{}
				}
				cur = next
			default:
				return map[string]any{}
			}
		}
		return map[string]any{}
	default:
		return map[string]any{}
	}
}

func marshalAnthropicToolInputJSON(raw any) string {
	obj := normalizeAnthropicToolInputObject(raw)
	b, err := json.Marshal(obj)
	if err != nil || len(b) == 0 || string(b) == "null" {
		return "{}"
	}
	return string(b)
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
		if !isInlineMediaURL(urlStr) {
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

func translateAnthropicMessage(role string, rawContent any, stripToolResultImages bool) ([]any, bool) {
	if s, ok := rawContent.(string); ok {
		return []any{map[string]any{"role": role, "content": s}}, false
	}
	blocks, ok := rawContent.([]any)
	if !ok {
		return []any{map[string]any{"role": role, "content": ""}}, false
	}

	textChunks := make([]string, 0, len(blocks))
	thinkingChunks := make([]string, 0)
	multimodalParts := make([]any, 0, len(blocks))
	hasImage := false
	hasToolResultImages := false
	toolCalls := make([]any, 0)
	toolResults := make([]any, 0)
	for _, b := range blocks {
		bm, ok := b.(map[string]any)
		if !ok {
			continue
		}
		bt, _ := bm["type"].(string)
		switch bt {
		case "thinking":
			if t, ok := bm["thinking"].(string); ok && t != "" {
				thinkingChunks = append(thinkingChunks, t)
			}
		case "text":
			if t, ok := bm["text"].(string); ok {
				if t != "" {
					textChunks = append(textChunks, t)
					multimodalParts = append(multimodalParts, map[string]any{"type": "text", "text": t})
				}
			}
		case "image":
			if imgPart, ok := translateAnthropicImageBlock(bm); ok {
				hasImage = true
				multimodalParts = append(multimodalParts, imgPart)
			}
		case "tool_use":
			name := strings.TrimSpace(anthropicStringField(bm, "name"))
			if name == "" {
				continue
			}
			id := strings.TrimSpace(anthropicStringField(bm, "id"))
			if id == "" {
				id = "toolu_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":   id,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": marshalAnthropicToolInputJSON(bm["input"]),
				},
			})
		case "tool_result":
			tid := strings.TrimSpace(anthropicStringField(bm, "tool_use_id"))
			contentText, images := extractAnthropicToolResultContent(bm["content"])
			if isErr, _ := bm["is_error"].(bool); isErr {
				if strings.TrimSpace(contentText) == "" {
					contentText = "工具执行失败（is_error=true）"
				} else {
					contentText = "[工具执行错误]\n" + contentText
				}
			}
			if len(images) > 0 {
				hasToolResultImages = true
				if stripToolResultImages {
					if strings.TrimSpace(contentText) == "" {
						contentText = anthropicToolImageFallbackNotice
					} else {
						contentText += "\n" + anthropicToolImageFallbackNotice
					}
				} else {
					if strings.TrimSpace(contentText) == "" {
						contentText = "[工具返回了图片，详见紧随其后的用户消息]"
					} else {
						contentText += "\n[工具附带图片详见紧随其后的用户消息]"
					}
					hasImage = true
					for _, img := range images {
						multimodalParts = append(multimodalParts, img)
					}
				}
			}
			toolResults = append(toolResults, map[string]any{
				"role":         "tool",
				"tool_call_id": tid,
				"content":      contentText,
			})
		}
	}

	out := make([]any, 0, len(toolResults)+1)
	if len(toolResults) > 0 {
		out = append(out, toolResults...)
	}
	hasThinking := len(thinkingChunks) > 0
	if hasImage || len(textChunks) > 0 || len(toolCalls) > 0 || hasThinking || len(toolResults) == 0 {
		var contentVal any = strings.Join(textChunks, "\n")
		if hasImage {
			contentVal = multimodalParts
		}
		msg := map[string]any{"role": role, "content": contentVal}
		if len(toolCalls) > 0 {
			msg["tool_calls"] = toolCalls
		}
		if role == "assistant" && hasThinking {
			msg["reasoning_content"] = strings.Join(thinkingChunks, "\n")
		}
		out = append(out, msg)
	}
	return out, hasToolResultImages
}

// repairAnthropicOpenAIToolMessages 校验并兜底修复跨消息的 tool_calls 与 role:"tool" 配对，
// 防止缺失工具结果或孤儿工具结果触发上游推理引擎 HTTP 400。
func repairAnthropicOpenAIToolMessages(msgs []any) []any {
	out := make([]any, 0, len(msgs))
	var pendingOrder []string
	pendingSet := make(map[string]struct{})
	var deferredOrphanTexts []string

	flushMissingTools := func() {
		for _, id := range pendingOrder {
			if _, stillPending := pendingSet[id]; stillPending {
				out = append(out, map[string]any{
					"role":         "tool",
					"tool_call_id": id,
					"content":      "[工具调用未返回结果或已取消]",
				})
				delete(pendingSet, id)
			}
		}
		pendingOrder = pendingOrder[:0]
	}

	prependOrphansToUser := func(userMsg map[string]any) {
		if len(deferredOrphanTexts) == 0 {
			return
		}
		prefix := strings.Join(deferredOrphanTexts, "\n")
		deferredOrphanTexts = deferredOrphanTexts[:0]
		switch c := userMsg["content"].(type) {
		case string:
			if strings.TrimSpace(c) == "" {
				userMsg["content"] = prefix
			} else {
				userMsg["content"] = prefix + "\n" + c
			}
		case []any:
			combined := make([]any, 0, len(c)+1)
			combined = append(combined, map[string]any{"type": "text", "text": prefix})
			combined = append(combined, c...)
			userMsg["content"] = combined
		default:
			userMsg["content"] = prefix
		}
	}

	flushOrphansAsUser := func() {
		if len(deferredOrphanTexts) == 0 {
			return
		}
		out = append(out, map[string]any{
			"role":    "user",
			"content": strings.Join(deferredOrphanTexts, "\n"),
		})
		deferredOrphanTexts = deferredOrphanTexts[:0]
	}

	nextUnmatchedID := func() string {
		for _, id := range pendingOrder {
			if _, ok := pendingSet[id]; ok {
				return id
			}
		}
		return ""
	}

	for _, item := range msgs {
		mm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := mm["role"].(string)
		if role == "tool" {
			tid := strings.TrimSpace(anthropicStringField(mm, "tool_call_id"))
			if tid == "" {
				if fallbackID := nextUnmatchedID(); fallbackID != "" {
					tid = fallbackID
					mm["tool_call_id"] = tid
				}
			}
			if tid != "" {
				if _, expected := pendingSet[tid]; expected {
					delete(pendingSet, tid)
					out = append(out, mm)
					continue
				}
			}
			// 孤儿或重复的 tool_result 降级为上下文说明，避免上游模板因未匹配 tool_call_id 直接拒收。
			bodyText := anthropicStringField(mm, "content")
			label := "[历史工具结果]"
			if tid != "" {
				label = fmt.Sprintf("[历史工具结果 %s]", tid)
			}
			if strings.TrimSpace(bodyText) == "" {
				deferredOrphanTexts = append(deferredOrphanTexts, label)
			} else {
				deferredOrphanTexts = append(deferredOrphanTexts, label+" "+bodyText)
			}
			continue
		}

		// 遇到新的非 tool 消息前，先补齐前一条助手消息遗漏的 tool_result。
		if len(pendingSet) > 0 {
			flushMissingTools()
		}
		if role == "user" {
			prependOrphansToUser(mm)
		} else {
			flushOrphansAsUser()
		}

		out = append(out, mm)
		if role == "assistant" {
			pendingOrder = pendingOrder[:0]
			clear(pendingSet)
			if tcs, ok := mm["tool_calls"].([]any); ok {
				for _, tc := range tcs {
					if tcm, ok := tc.(map[string]any); ok {
						if id := strings.TrimSpace(anthropicStringField(tcm, "id")); id != "" {
							if _, dup := pendingSet[id]; !dup {
								pendingSet[id] = struct{}{}
								pendingOrder = append(pendingOrder, id)
							}
						}
					}
				}
			}
		}
	}

	if len(pendingSet) > 0 {
		flushMissingTools()
	}
	if len(deferredOrphanTexts) > 0 {
		flushOrphansAsUser()
	}
	return out
}

func extractAnthropicToolResultContent(raw any) (string, []map[string]any) {
	switch v := raw.(type) {
	case string:
		return v, nil
	case []any:
		textParts := make([]string, 0, len(v))
		var images []map[string]any
		for _, b := range v {
			bm, ok := b.(map[string]any)
			if !ok {
				if b != nil {
					if serialized, err := json.Marshal(b); err == nil && len(serialized) > 0 {
						textParts = append(textParts, string(serialized))
					}
				}
				continue
			}
			bt := strings.ToLower(strings.TrimSpace(anthropicStringField(bm, "type")))
			if bt == "image" {
				if imgPart, ok := translateAnthropicImageBlock(bm); ok {
					images = append(images, imgPart)
					continue
				}
			}
			if t, ok := bm["text"].(string); ok {
				if t != "" {
					textParts = append(textParts, t)
				}
				continue
			}
			if serialized, err := json.Marshal(bm); err == nil && len(serialized) > 0 {
				textParts = append(textParts, string(serialized))
			}
		}
		return strings.Join(textParts, "\n"), images
	default:
		if raw == nil {
			return "", nil
		}
		b, _ := json.Marshal(raw)
		return string(b), nil
	}
}

func flattenAnthropicContent(raw any) string {
	text, _ := extractAnthropicToolResultContent(raw)
	return text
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

func extractAnthropicTextFromOpenAI(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			bm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := bm["text"].(string); ok && t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func mapAnthropicStopReason(rawFinishReason string, hasToolUses bool) string {
	if hasToolUses {
		return "tool_use"
	}
	switch strings.ToLower(strings.TrimSpace(rawFinishReason)) {
	case "length":
		return "max_tokens"
	case "stop_sequence":
		return "stop_sequence"
	default:
		return "end_turn"
	}
}

func extractOpenAIAssistantParts(resp map[string]any) (thinking, text string, toolUses []map[string]any, stopReason string) {
	return extractOpenAIAssistantPartsWithMeta(resp, anthropicTranslationResult{})
}

func extractOpenAIAssistantPartsWithMeta(resp map[string]any, meta anthropicTranslationResult) (thinking, text string, toolUses []map[string]any, stopReason string) {
	choices, ok := resp["choices"].([]any)
	if !ok || len(choices) == 0 {
		return "", "", nil, "end_turn"
	}
	ch, _ := choices[0].(map[string]any)
	rawFinishReason, _ := ch["finish_reason"].(string)
	msg, _ := ch["message"].(map[string]any)
	if msg == nil {
		return "", "", nil, mapAnthropicStopReason(rawFinishReason, false)
	}
	text = extractAnthropicTextFromOpenAI(msg["content"])
	thinking, _ = msg["reasoning_content"].(string)
	if thinking == "" {
		thinking, _ = msg["reasoning"].(string)
	}

	isLengthTruncated := strings.EqualFold(strings.TrimSpace(rawFinishReason), "length")
	hasTruncatedTool := false
	usedIDs := make(map[string]struct{})
	appendToolCall := func(rawID string, fn map[string]any) {
		if fn == nil || meta.forbidAllTools || (meta.disableParallel && len(toolUses) > 0) {
			return
		}
		name := strings.TrimSpace(anthropicStringField(fn, "name"))
		if name == "" {
			if isLengthTruncated {
				hasTruncatedTool = true
			}
			return
		}
		// 若本次请求声明了工具白名单，过滤掉上游幻觉或截断产生的未声明幽灵工具；
		// 若处于 length 长度截断且参数为空/未闭合（典型如后续工具在函数名阶段截断为半截前缀），同步置截断标记保留 max_tokens。
		if len(meta.allowedToolNames) > 0 {
			if _, allowed := meta.allowedToolNames[name]; !allowed {
				if isLengthTruncated {
					if _, validObj := parseStrictAnthropicToolInputObject(fn["arguments"]); !validObj {
						hasTruncatedTool = true
					}
				}
				return
			}
		}
		var inputObj map[string]any
		if isLengthTruncated {
			parsed, validObj := parseStrictAnthropicToolInputObject(fn["arguments"])
			if !validObj {
				// length 截断下的残缺或空参数绝不伪造 {}，亦不抢占禁用并行唯一名额。
				hasTruncatedTool = true
				return
			}
			inputObj = parsed
		} else {
			inputObj = normalizeAnthropicToolInputObject(fn["arguments"])
		}
		var schema map[string]any
		if meta.toolSchemas != nil {
			schema = meta.toolSchemas[name]
		}
		if schema != nil {
			if unwrapped := unwrapStringifiedSchemaFields(inputObj, schema); unwrapped != nil {
				inputObj = unwrapped
			}
		}
		if _, isZero := meta.zeroParamTools[name]; isZero {
			inputObj = sanitizeZeroParamToolInput(name, inputObj, schema)
		}
		toolUses = append(toolUses, map[string]any{
			"type":  "tool_use",
			"id":    sanitizeAnthropicToolID(rawID, usedIDs),
			"name":  name,
			"input": inputObj,
		})
	}

	if rawTCs, ok := msg["tool_calls"].([]any); ok && len(rawTCs) > 0 {
		for _, tc := range rawTCs {
			tcm, ok := tc.(map[string]any)
			if !ok {
				continue
			}
			fn, _ := tcm["function"].(map[string]any)
			appendToolCall(anthropicStringField(tcm, "id"), fn)
		}
	} else if legacyFn, ok := msg["function_call"].(map[string]any); ok {
		appendToolCall("", legacyFn)
	} else if !meta.forbidAllTools && len(meta.allowedToolNames) > 0 {
		// 上游未返回结构化工具调用时，复用同源 <tool_call> 标签兜底提取器扫描正文及空正文时的思考尾部。
		remText, calls := extractToolCallTagsFromText(text, meta.allowedToolNames, meta.toolSchemas)
		if len(calls) > 0 {
			text = remText
			for _, c := range calls {
				appendToolCall("", map[string]any{"name": c.name, "arguments": c.args})
			}
		} else if strings.TrimSpace(text) == "" && thinking != "" {
			remThinking, rCalls := extractToolCallTagsFromText(thinking, meta.allowedToolNames, meta.toolSchemas)
			if len(rCalls) > 0 {
				thinking = remThinking
				for _, c := range rCalls {
					appendToolCall("", map[string]any{"name": c.name, "arguments": c.args})
				}
			}
		}
	}

	hasExecutableToolUse := len(toolUses) > 0 && !(isLengthTruncated && hasTruncatedTool)
	stopReason = mapAnthropicStopReason(rawFinishReason, hasExecutableToolUse)
	return thinking, text, toolUses, stopReason
}
