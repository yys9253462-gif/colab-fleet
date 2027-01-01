// 包 gateway 的思维链双向镜像、四模态运行时调优参数注入、凭据脱敏与 BUG-87 上游状态码分级工具。
package gateway

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// RedactSecretText 复用全局 core.RedactSecrets 清洗错误日志中的各类凭据与令牌片段，并剥离 NUL（\x00）与非法 UTF-8 后限长 400 字符。
func RedactSecretText(raw string) string {
	return redactSecretTextWithLimit(raw, 400)
}

// redactSecretTextWithLimit 与 RedactSecretText 同源清洗，但允许面向客户端的组合引导文案放宽字符上限，防止二次截断丢失尾部根因。
func redactSecretTextWithLimit(raw string, maxRunes int) string {
	cleaned := strings.ReplaceAll(strings.ToValidUTF8(raw, ""), "\x00", "")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return ""
	}
	cleaned = core.RedactSecrets(cleaned)
	if maxRunes <= 0 {
		return cleaned
	}
	if utf8.RuneCountInString(cleaned) <= maxRunes {
		return cleaned
	}
	runes := []rune(cleaned)
	return string(runes[:maxRunes])
}

// ExtractUpstreamErrorMessage 从上游 JSON 或纯文本错误体中提取可读中文/原文根因并脱敏。
func ExtractUpstreamErrorMessage(statusCode int, rawBody []byte) string {
	raw := strings.TrimSpace(string(rawBody))
	extracted := ""
	if strings.HasPrefix(raw, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(raw), &obj) == nil {
			if errVal, ok := obj["error"]; ok {
				switch ev := errVal.(type) {
				case map[string]any:
					if msg, ok := ev["message"].(string); ok && strings.TrimSpace(msg) != "" {
						extracted = strings.TrimSpace(msg)
					}
				case string:
					if strings.TrimSpace(ev) != "" {
						extracted = strings.TrimSpace(ev)
					}
				}
			}
			if extracted == "" {
				if detail, ok := obj["detail"].(string); ok && strings.TrimSpace(detail) != "" {
					extracted = strings.TrimSpace(detail)
				} else if detailList, ok := obj["detail"].([]any); ok && len(detailList) > 0 {
					extracted = summarizeValidationDetailList(detailList)
				} else if detailMap, ok := obj["detail"].(map[string]any); ok {
					if dm := strings.TrimSpace(asString(detailMap["message"])); dm != "" {
						extracted = dm
					} else if dm := strings.TrimSpace(asString(detailMap["msg"])); dm != "" {
						extracted = dm
					}
				} else if msg, ok := obj["message"].(string); ok && strings.TrimSpace(msg) != "" {
					extracted = strings.TrimSpace(msg)
				}
			}
		}
	}
	if extracted == "" {
		if raw != "" {
			extracted = raw
		} else {
			extracted = fmt.Sprintf("HTTP %d", statusCode)
		}
	}
	return RedactSecretText(extracted)
}

// summarizeValidationDetailList 将 FastAPI/vLLM 返回的 422 校验错误数组压缩为含字段路径与原因的可读摘要。
func summarizeValidationDetailList(items []any) string {
	parts := make([]string, 0, min(len(items), 4))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				parts = append(parts, s)
			}
			continue
		}
		var locStr string
		if locs, ok := m["loc"].([]any); ok && len(locs) > 0 {
			segs := make([]string, 0, len(locs))
			for _, seg := range locs {
				segs = append(segs, strings.TrimSpace(fmt.Sprint(seg)))
			}
			locStr = strings.Join(segs, ".")
		}
		msg := strings.TrimSpace(asString(m["msg"]))
		if msg == "" {
			msg = strings.TrimSpace(asString(m["message"]))
		}
		switch {
		case locStr != "" && msg != "":
			parts = append(parts, locStr+": "+msg)
		case msg != "":
			parts = append(parts, msg)
		case locStr != "":
			parts = append(parts, locStr)
		}
		if len(parts) >= 4 {
			break
		}
	}
	return strings.Join(parts, "；")
}

// classifyToolingErrorHint 识别上游推理引擎关于工具调用解析器、Jinja 模板及工具参数错误的中文定位指引。
func classifyToolingErrorHint(statusCode int, low string) (errCode, friendlyHint string) {
	if statusCode != 400 && statusCode != 422 && statusCode != 500 {
		return "", ""
	}
	switch {
	case strings.Contains(low, "--enable-auto-tool-choice") ||
		strings.Contains(low, "--tool-call-parser") ||
		strings.Contains(low, "tool_call_parser") ||
		strings.Contains(low, "tools param requires --jinja") ||
		strings.Contains(low, "tool_choice param requires --jinja") ||
		strings.Contains(low, "cannot use tools without --jinja") ||
		strings.Contains(low, "requires --jinja") ||
		strings.Contains(low, "auto tool choice") ||
		strings.Contains(low, "tool choice requires") ||
		strings.Contains(low, "does not support tool") ||
		strings.Contains(low, "not support tool") ||
		strings.Contains(low, "not support function calling"):
		return "tool_calling_not_enabled",
			"（上游推理引擎未启用工具调用解析或模板支持：vLLM 需配置 --enable-auto-tool-choice 与匹配的 --tool-call-parser，llama-server 需开启 --jinja 并确认模型具备聊天模板）"
	case strings.Contains(low, "chat template") ||
		strings.Contains(low, "templateerror") ||
		strings.Contains(low, "jinja") ||
		strings.Contains(low, "conversation roles must alternate") ||
		strings.Contains(low, "error parsing tool call") ||
		strings.Contains(low, "failed to parse tool") ||
		strings.Contains(low, "tool call parser") ||
		strings.Contains(low, "fromjson") ||
		strings.Contains(low, "json schema to grammar"):
		return "chat_template_error",
			"（上游聊天模板渲染或工具解析器异常：请核对多轮 tool_calls 与 tool 回执配对、工具参数 JSON Schema 格式，以及节点部署的模板与工具解析器配置）"
	case (statusCode == 400 || statusCode == 422) &&
		(strings.Contains(low, "tool_choice") ||
			strings.Contains(low, "parallel_tool_calls") ||
			strings.Contains(low, "tool_call_id") ||
			strings.Contains(low, "function.arguments") ||
			strings.Contains(low, "body.tools")):
		return "invalid_tool_request",
			"（工具定义、tool_choice 或历史工具回执格式不符合上游校验要求，请检查工具名称、JSON Schema 参数与 tool_call_id 配对）"
	default:
		return "", ""
	}
}

// containsWordFold 按 ASCII 词边界（前后非字母数字）不区分大小写匹配关键词，避免 "nan" 误伤 "financial"/"tenant" 等常规词汇。
func containsWordFold(lowText, lowWord string) bool {
	if lowText == "" || lowWord == "" {
		return false
	}
	isWordChar := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
	}
	start := 0
	for {
		idx := strings.Index(lowText[start:], lowWord)
		if idx < 0 {
			return false
		}
		abs := start + idx
		leftOK := abs == 0 || !isWordChar(lowText[abs-1])
		rightPos := abs + len(lowWord)
		rightOK := rightPos >= len(lowText) || !isWordChar(lowText[rightPos])
		if leftOK && rightOK {
			return true
		}
		start = abs + len(lowWord)
	}
}

// isUpstreamEngineFatal500 识别明确的推理引擎格式解析或底层运行时崩溃类 HTTP 500 特征。
// 命中后允许自动故障转移重试其他健康节点并触发部署级熔断，同时绝不连坐整张显卡节点的其他健康部署。
func isUpstreamEngineFatal500(lowReason, lowRaw string) bool {
	check := func(s string) bool {
		if s == "" {
			return false
		}
		for _, kw := range []string{
			"peg-native",
			"does not match the expected peg-native format",
			"failed to parse",
			"upstream_model_error",
			"ggml_assert",
			"ggml_cuda",
			"cuda error",
			"cudaerror",
			"cublas",
			"illegal memory access",
			"device-side assert",
			"segmentation fault",
			"sigsegv",
			"bus error",
			"engine died",
			"worker died",
			"panicked at",
			"strata_engine",
			"basalt_engine",
			"no host memory",
			"nan logits",
			"logits nan",
			"logprob: null",
			"nan/inf",
		} {
			if strings.Contains(s, kw) {
				return true
			}
		}
		return containsWordFold(s, "nan")
	}
	return check(lowReason) || check(lowRaw)
}

// ClassifyUpstreamHTTPStatus 按 BUG-87 铁律与引擎崩溃分级规则对上游 HTTP 状态码分级：
// 1）4xx（含 422 tool_arguments_too_large）属于业务/参数异常，原样透传且绝不触发任何熔断；
// 2）500 严禁触发整张显卡节点熔断（ShouldTripCircuit=false），但若命中明确的引擎解析/运行时崩溃特征
//
//	（如 peg-native、failed to parse、NaN、GGML_ASSERT、CUDA error、upstream_model_error），
//	置 ShouldFailover=true 与 ShouldTripDeployment=true，允许自动故障转移并按部署维度隔离熔断；
//
// 3）502/503/504 网关级失联计入节点级熔断并自动故障转移。
func ClassifyUpstreamHTTPStatus(serviceLabel string, statusCode int, rawBody []byte) *UpstreamStatusError {
	reason := ExtractUpstreamErrorMessage(statusCode, rawBody)
	low := strings.ToLower(reason)
	lowRaw := strings.ToLower(string(rawBody))
	shouldTrip := statusCode == 502 || statusCode == 503 || statusCode == 504
	shouldFailover := shouldTrip
	shouldTripDeployment := false

	errType := "upstream_model_error"
	errCode := fmt.Sprintf("upstream_http_%d", statusCode)
	friendlyHint := ""

	switch {
	case statusCode == 400:
		errType = "invalid_request_error"
		if strings.Contains(low, "maximum context length") ||
			strings.Contains(low, "exceeds the maximum") ||
			strings.Contains(low, "exceeds context") ||
			strings.Contains(low, "context_length_exceeded") ||
			strings.Contains(low, "too many tokens") {
			errCode = "context_length_exceeded"
			friendlyHint = "（输入超出模型当前上下文上限，请精简对话历史或在「我的在线模型」调大上下文窗口）"
		} else if isUpstreamImageUnsupportedError(statusCode, reason) {
			errCode = "image_not_supported"
			friendlyHint = "（当前在线模型以纯文本模式运行，不支持图片或多模态视觉输入，请移除图片内容或切换至视觉多模态模型）"
		} else if tcCode, tcHint := classifyToolingErrorHint(statusCode, low); tcCode != "" {
			errCode = tcCode
			friendlyHint = tcHint
		} else {
			errCode = "invalid_request"
		}
	case statusCode == 404:
		errType = "invalid_request_error"
		errCode = "model_not_found"
		friendlyHint = "（上游推理引擎未找到目标模型别名或端点，请核对已部署模型名称）"
	case statusCode == 413:
		errType = "invalid_request_error"
		errCode = "payload_too_large"
	case statusCode == 422:
		errType = "invalid_request_error"
		errCode = "unprocessable_entity"
		if strings.Contains(low, "maximum context length") ||
			strings.Contains(low, "exceeds the maximum") ||
			strings.Contains(low, "exceeds context") ||
			strings.Contains(low, "context_length_exceeded") ||
			strings.Contains(low, "too many tokens") {
			errCode = "context_length_exceeded"
			friendlyHint = "（输入超出模型当前上下文上限，请精简对话历史或在「我的在线模型」调大上下文窗口）"
		} else if isUpstreamImageUnsupportedError(statusCode, reason) {
			errCode = "image_not_supported"
			friendlyHint = "（当前在线模型以纯文本模式运行，不支持图片或多模态视觉输入，请移除图片内容或切换至视觉多模态模型）"
		} else if tcCode, tcHint := classifyToolingErrorHint(statusCode, low); tcCode != "" {
			errCode = tcCode
			friendlyHint = tcHint
		}
	case statusCode == 429:
		errType = "rate_limit_error"
		errCode = "upstream_rate_limited"
	case statusCode >= 400 && statusCode < 500:
		errType = "invalid_request_error"
	case statusCode == 500:
		if tcCode, tcHint := classifyToolingErrorHint(statusCode, low); tcCode != "" {
			errCode = tcCode
			friendlyHint = tcHint
		}
		if isUpstreamEngineFatal500(low, lowRaw) {
			shouldFailover = true
			shouldTripDeployment = true
			if errCode == "upstream_http_500" {
				if strings.Contains(low, "peg-native") || strings.Contains(low, "failed to parse") {
					errCode = "upstream_format_error"
					friendlyHint = "（上游推理输出格式解析异常，网关已按部署维度隔离并尝试切换健康节点）"
				} else {
					errCode = "upstream_engine_error"
					friendlyHint = "（上游推理引擎发生运行时或数值崩溃异常，网关已按部署维度隔离并尝试切换健康节点）"
				}
			}
		}
	}

	msg := fmt.Sprintf("%s返回 HTTP %d%s：%s", serviceLabel, statusCode, friendlyHint, reason)
	return &UpstreamStatusError{
		StatusCode:           statusCode,
		Message:              msg,
		ErrorType:            errType,
		ErrorCode:            errCode,
		ShouldTripCircuit:    shouldTrip,
		ShouldFailover:       shouldFailover,
		ShouldTripDeployment: shouldTripDeployment,
	}
}

// classifyEmbeddedUpstreamClientError 识别上游在 HTTP 200 JSON/SSE 体内嵌返回明确 4xx/500 业务错误的场景，
// 防止超上下文、限流、模型不存在或单次 500 业务错被错包为 502 并误熔断健康节点。
func classifyEmbeddedUpstreamClientError(serviceLabel string, errVal any) *UpstreamStatusError {
	if errVal == nil {
		return nil
	}
	errMap, ok := errVal.(map[string]any)
	if !ok {
		return nil
	}
	parseStatusInt := func(raw any) int {
		switch c := raw.(type) {
		case float64:
			return int(c)
		case int:
			return c
		case int64:
			return int(c)
		case json.Number:
			if n, err := c.Int64(); err == nil {
				return int(n)
			}
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(c)); err == nil {
				return n
			}
		}
		return 0
	}
	codeNum := parseStatusInt(errMap["code"])
	if codeNum == 0 {
		codeNum = parseStatusInt(errMap["status"])
	}
	codeStr := ""
	if cs, ok := errMap["code"].(string); ok {
		codeStr = strings.ToLower(strings.TrimSpace(cs))
	}
	typ := strings.ToLower(strings.TrimSpace(fmt.Sprint(errMap["type"])))
	msg := strings.TrimSpace(fmt.Sprint(errMap["message"]))
	lowMsg := strings.ToLower(msg)

	if codeNum < 400 || codeNum > 500 {
		switch {
		case typ == "rate_limit_error" || typ == "rate_limit_exceeded" || typ == "too_many_requests" ||
			codeStr == "rate_limit_exceeded" || codeStr == "rate_limit_error" || codeStr == "too_many_requests":
			codeNum = 429
		case typ == "exceed_context_size_error" || typ == "context_length_exceeded" ||
			codeStr == "context_length_exceeded" || codeStr == "exceed_context_size_error" ||
			strings.Contains(lowMsg, "maximum context length") ||
			strings.Contains(lowMsg, "exceeds the maximum") ||
			strings.Contains(lowMsg, "exceeds context"):
			codeNum = 400
		case typ == "not_found_error" || typ == "model_not_found" || codeStr == "model_not_found":
			codeNum = 404
		case typ == "unprocessable_entity" || codeStr == "unprocessable_entity":
			codeNum = 422
		case typ == "invalid_request_error" || typ == "badrequesterror" || typ == "bad_request_error" ||
			typ == "validation_error" || typ == "requestvalidationerror" ||
			codeStr == "invalid_request_error" || codeStr == "bad_request" || codeStr == "invalid_request" ||
			isUpstreamImageUnsupportedError(400, msg) ||
			strings.Contains(lowMsg, "--enable-auto-tool-choice") ||
			strings.Contains(lowMsg, "--tool-call-parser") ||
			strings.Contains(lowMsg, "requires --jinja"):
			codeNum = 400
		case typ == "internal_error" || typ == "server_error" || codeStr == "internal_error" || codeStr == "server_error" ||
			isUpstreamEngineFatal500(lowMsg, lowMsg):
			codeNum = 500
		default:
			return nil
		}
	}
	raw, _ := json.Marshal(map[string]any{"error": errMap})
	return ClassifyUpstreamHTTPStatus(serviceLabel, codeNum, raw)
}

// MirrorChatReasoningResponse 对非流式 OpenAI 对话响应执行 reasoning <-> reasoning_content 双向镜像补齐。
func MirrorChatReasoningResponse(payload map[string]any) {
	choices, ok := payload["choices"].([]any)
	if !ok {
		return
	}
	for _, item := range choices {
		choice, ok := item.(map[string]any)
		if !ok {
			continue
		}
		msg, ok := choice["message"].(map[string]any)
		if !ok {
			continue
		}
		mirrorReasoningMap(msg)
	}
}

// MirrorChatSSEReasoningLine 对单行 SSE data 报文执行轻量 reasoning <-> reasoning_content 双向镜像。
// 不含思维链字段的普通正文行零 JSON 解析开销原样透传。
func MirrorChatSSEReasoningLine(line string) (string, string) {
	if !strings.HasPrefix(line, "data:") {
		return line, ""
	}
	raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if raw == "" || raw == "[DONE]" {
		return line, ""
	}
	hasR := strings.Contains(raw, `"reasoning"`)
	hasRC := strings.Contains(raw, `"reasoning_content"`)
	if !hasR && !hasRC {
		return line, extractDeltaText(raw)
	}
	var obj map[string]any
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return line, ""
	}
	choices, ok := obj["choices"].([]any)
	if !ok {
		return line, ""
	}
	changed := false
	var chunkText strings.Builder
	for _, item := range choices {
		choice, ok := item.(map[string]any)
		if !ok {
			continue
		}
		delta, ok := choice["delta"].(map[string]any)
		if !ok {
			continue
		}
		if c, ok := delta["content"].(string); ok {
			chunkText.WriteString(c)
		} else if parts, ok := delta["content"].([]any); ok {
			for _, part := range parts {
				if pm, ok := part.(map[string]any); ok {
					if txt, ok := pm["text"].(string); ok {
						chunkText.WriteString(txt)
					}
				}
			}
		}
		if ref, ok := delta["refusal"].(string); ok && ref != "" {
			chunkText.WriteString(ref)
		}
		if mirrorReasoningMap(delta) {
			changed = true
		}
		// 思维链词元仅计入一次，避免镜像后双倍统计。
		if r, ok := delta["reasoning_content"].(string); ok && r != "" {
			chunkText.WriteString(r)
		}
	}
	if !changed {
		return line, chunkText.String()
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return line, chunkText.String()
	}
	return "data: " + string(encoded), chunkText.String()
}

// mirrorChatChunk 在已解码的对话流片段上就地镜像思维链字段并提取增量文本，供流式转发复用同一次解码结果。
func mirrorChatChunk(obj map[string]any) (changed bool, text string) {
	choices, ok := obj["choices"].([]any)
	if !ok {
		return false, ""
	}
	var sb strings.Builder
	for _, item := range choices {
		choice, ok := item.(map[string]any)
		if !ok {
			continue
		}
		delta, ok := choice["delta"].(map[string]any)
		if !ok {
			continue
		}
		if c, ok := delta["content"].(string); ok {
			sb.WriteString(c)
		} else if parts, ok := delta["content"].([]any); ok {
			for _, part := range parts {
				if pm, ok := part.(map[string]any); ok {
					if txt, ok := pm["text"].(string); ok {
						sb.WriteString(txt)
					}
				}
			}
		}
		if ref, ok := delta["refusal"].(string); ok && ref != "" {
			sb.WriteString(ref)
		}
		if mirrorReasoningMap(delta) {
			changed = true
		}
		if r, ok := delta["reasoning_content"].(string); ok && r != "" {
			sb.WriteString(r)
		}
		// 统计流式工具调用与旧版函数调用的名称及参数字符，避免纯工具流输出词元计为 0。
		if fc, ok := delta["function_call"].(map[string]any); ok {
			if name, ok := fc["name"].(string); ok {
				sb.WriteString(name)
			}
			if args, ok := fc["arguments"].(string); ok {
				sb.WriteString(args)
			}
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, tcItem := range tcs {
				if tc, ok := tcItem.(map[string]any); ok {
					if fn, ok := tc["function"].(map[string]any); ok {
						if name, ok := fn["name"].(string); ok {
							sb.WriteString(name)
						}
						if args, ok := fn["arguments"].(string); ok {
							sb.WriteString(args)
						}
					}
				}
			}
		}
	}
	return changed, sb.String()
}

func mirrorReasoningMap(m map[string]any) bool {
	rVal, _ := m["reasoning"].(string)
	rcVal, _ := m["reasoning_content"].(string)
	rNonBlank := strings.TrimSpace(rVal) != ""
	rcNonBlank := strings.TrimSpace(rcVal) != ""
	if rVal != "" && (rcVal == "" || (rNonBlank && !rcNonBlank)) {
		m["reasoning_content"] = rVal
		return true
	}
	if rcVal != "" && (rVal == "" || (rcNonBlank && !rNonBlank)) {
		m["reasoning"] = rcVal
		return true
	}
	return false
}

func extractDeltaText(rawJSON string) string {
	if !strings.Contains(rawJSON, `"content"`) && !strings.Contains(rawJSON, `"refusal"`) {
		return ""
	}
	var obj map[string]any
	if json.Unmarshal([]byte(rawJSON), &obj) != nil {
		return ""
	}
	choices, ok := obj["choices"].([]any)
	if !ok {
		return ""
	}
	var sb strings.Builder
	for _, item := range choices {
		choice, ok := item.(map[string]any)
		if !ok {
			continue
		}
		delta, ok := choice["delta"].(map[string]any)
		if !ok {
			continue
		}
		if c, ok := delta["content"].(string); ok {
			sb.WriteString(c)
		} else if parts, ok := delta["content"].([]any); ok {
			for _, part := range parts {
				if pm, ok := part.(map[string]any); ok {
					if txt, ok := pm["text"].(string); ok {
						sb.WriteString(txt)
					}
				}
			}
		}
		if ref, ok := delta["refusal"].(string); ok && ref != "" {
			sb.WriteString(ref)
		}
	}
	return sb.String()
}

// isNeutralTuning 判断热调配置是否处于全中性态（全中性态下绝不向客户端请求注入任何额外参数）。
func isNeutralTuning(t *RuntimeTuning) bool {
	if t == nil {
		return true
	}
	mode := strings.ToLower(strings.TrimSpace(t.ThinkingMode))
	return (mode == "" || mode == "auto") &&
		strings.TrimSpace(t.ReasoningEffort) == "" &&
		t.ReasoningBudget == nil &&
		t.Temperature == nil && t.TopP == nil && t.TopK == nil &&
		t.PresencePenalty == nil && t.MaxTokens == nil &&
		t.Steps == nil && t.GuidanceScale == nil && t.Seed == nil &&
		strings.TrimSpace(t.Resolution) == "" &&
		t.Frames == nil && t.FPS == nil && t.N == nil &&
		strings.TrimSpace(t.NegativePrompt) == "" && t.EnhancePrompt == nil &&
		strings.TrimSpace(t.Voice) == "" && t.Speed == nil &&
		strings.TrimSpace(t.ResponseFormat) == "" &&
		strings.TrimSpace(t.Instructions) == ""
}

func parseResolutionWH(res string) (int, int, bool) {
	raw := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(res)), "×", "x")
	parts := strings.SplitN(raw, "x", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || w < 256 || w > 2048 || h < 256 || h > 2048 {
		return 0, 0, false
	}
	return w, h, true
}

// ApplyTuningToChatPayload 将对话运行期热调配置注入 OpenAI 载荷（全中性态仅做跨协议思考安全归一化，严禁强塞 max_tokens/temperature）。
func ApplyTuningToChatPayload(payload map[string]any, tuning *RuntimeTuning) {
	ApplyTuningToChatPayloadWithEngine(payload, tuning, "")
}

// ApplyTuningToChatPayloadWithEngine 结合目标部署引擎类型执行对话热调注入与跨协议思考链参数归一化。
func ApplyTuningToChatPayloadWithEngine(payload map[string]any, tuning *RuntimeTuning, engineType string) {
	if isNeutralTuning(tuning) {
		normalizeChatThinkingPayload(payload, engineType)
		return
	}
	ov := tuning.OverrideClient
	setFloat := func(k string, v *float64) {
		if v == nil {
			return
		}
		if ov || payload[k] == nil {
			payload[k] = *v
		}
	}
	setFloat("temperature", tuning.Temperature)
	setFloat("top_p", tuning.TopP)
	setFloat("presence_penalty", tuning.PresencePenalty)
	if tuning.TopK != nil && normalizeEngineType(engineType) != "strata" {
		if ov || payload["top_k"] == nil {
			payload["top_k"] = *tuning.TopK
		}
	}
	if tuning.MaxTokens != nil {
		hasMT := payload["max_tokens"] != nil
		hasMCT := payload["max_completion_tokens"] != nil
		if ov {
			delete(payload, "max_completion_tokens")
			payload["max_tokens"] = *tuning.MaxTokens
		} else if !hasMT && !hasMCT {
			delete(payload, "max_completion_tokens")
			payload["max_tokens"] = *tuning.MaxTokens
		}
	}
	clientHadThinking := hasClientThinkingDirective(payload)
	tm := strings.ToLower(strings.TrimSpace(tuning.ThinkingMode))
	cleanEffort := strings.ToLower(strings.TrimSpace(tuning.ReasoningEffort))
	hasTuneBudget := tuning.ReasoningBudget != nil && *tuning.ReasoningBudget >= -1
	tuneBudget := 0
	if hasTuneBudget {
		tuneBudget = *tuning.ReasoningBudget
	}
	hasThinkingTuning := tm == "off" || tm == "on" || cleanEffort != "" || hasTuneBudget
	if hasThinkingTuning {
		// 统一仲裁思考控制优先级：明确关闭意图（thinking_mode=off / reasoning_budget=0 / reasoning_effort=none|off|disabled）
		// 优先于开启意图，避免多字段并存时下发互相打架的矛盾载荷。
		wantDisable := tm == "off" || (hasTuneBudget && tuneBudget == 0) || (cleanEffort != "" && isDisableEffortValue(cleanEffort))

		// 强制工具调用（required 或具名函数）且未开启强制覆盖客户端时，不强注开启思考防上游语法约束冲突。
		if !wantDisable && !ov && hasForcedToolChoice(payload) {
			normalizeChatThinkingPayload(payload, engineType)
			return
		}
		// 客户端优先模式下，将五源思考字段视为同一意图组；客户端任传其一时均尊重其显式意图，绝不注入相反方向的矛盾字段。
		if !ov && clientHadThinking {
			normalizeChatThinkingPayload(payload, engineType)
			return
		}

		// 浅拷贝 chat_template_kwargs，防止原地污染调用方共享映射。
		var ctk map[string]any
		if origCTK, ok := payload["chat_template_kwargs"].(map[string]any); ok && origCTK != nil {
			ctk = cloneShallowMap(origCTK)
		}
		if ov {
			// 强制覆盖客户端时，整组清理客户端原有的五源思考指令及 chat_template_kwargs 冲突开关，
			// 确保 thinking_mode=auto 搭配 reasoning_effort 或 reasoning_budget（含 0 与 -1）在所有模型上可靠生效。
			delete(payload, "reasoning_effort")
			delete(payload, "enable_thinking")
			delete(payload, "thinking")
			delete(payload, "reasoning_budget")
			delete(payload, "reasoning_budget_tokens")
			if ctk != nil {
				delete(ctk, "reasoning_effort")
				delete(ctk, "enable_thinking")
				if len(ctk) == 0 {
					delete(payload, "chat_template_kwargs")
					ctk = nil
				} else {
					payload["chat_template_kwargs"] = ctk
				}
			}
		}

		if wantDisable {
			if ctk == nil {
				ctk = map[string]any{}
			}
			ctk["reasoning_effort"] = disabledReasoningEffortForModel(asString(payload["model"]))
			ctk["enable_thinking"] = false
			payload["chat_template_kwargs"] = ctk
			if hasTuneBudget && tuneBudget == 0 {
				payload["reasoning_budget"] = 0
			}
		} else {
			if tm == "on" {
				if ctk == nil {
					ctk = map[string]any{}
				}
				effort := "high"
				if cleanEffort != "" {
					effort = cleanEffort
					payload["reasoning_effort"] = effort
				}
				ctk["reasoning_effort"] = effort
				ctk["enable_thinking"] = true
				payload["chat_template_kwargs"] = ctk
			} else if cleanEffort != "" {
				payload["reasoning_effort"] = cleanEffort
			}
			if hasTuneBudget {
				// 显式透传正预算与 -1（解除预算上限），交由归一化层同步映射为 reasoning_budget_tokens。
				payload["reasoning_budget"] = tuneBudget
			}
		}
	}
	normalizeChatThinkingPayload(payload, engineType)
}

// ApplyTuningToImagePayload 将图像运行期热调参数注入 /v1/images/generations 载荷。
func ApplyTuningToImagePayload(payload map[string]any, tuning *RuntimeTuning) {
	if isNeutralTuning(tuning) {
		return
	}
	ov := tuning.OverrideClient
	if tuning.Steps != nil {
		has1 := payload["steps"] != nil
		has2 := payload["num_inference_steps"] != nil
		if ov || (!has1 && !has2) {
			delete(payload, "num_inference_steps")
			payload["steps"] = *tuning.Steps
		}
	}
	if tuning.GuidanceScale != nil {
		if ov || payload["guidance_scale"] == nil {
			payload["guidance_scale"] = *tuning.GuidanceScale
		}
	}
	if cleanInst := strings.TrimSpace(tuning.Instructions); cleanInst != "" {
		curInst, _ := payload["instructions"].(string)
		if ov || strings.TrimSpace(curInst) == "" {
			payload["instructions"] = cleanInst
		}
	}
	if tuning.Seed != nil {
		if ov || payload["seed"] == nil {
			payload["seed"] = *tuning.Seed
		}
	}
	if tuning.N != nil {
		if ov || payload["n"] == nil {
			payload["n"] = *tuning.N
		}
	}
	if cleanNeg := strings.TrimSpace(tuning.NegativePrompt); cleanNeg != "" {
		if ov || strings.TrimSpace(asString(payload["negative_prompt"])) == "" {
			payload["negative_prompt"] = cleanNeg
		}
	}
	if tuning.EnhancePrompt != nil {
		if ov || payload["enhance_prompt"] == nil {
			payload["enhance_prompt"] = *tuning.EnhancePrompt
		}
	}
	if w, h, ok := parseResolutionWH(tuning.Resolution); ok {
		hasS := payload["size"] != nil
		hasW := payload["width"] != nil
		hasH := payload["height"] != nil
		if ov || (!hasS && !hasW && !hasH) {
			payload["size"] = fmt.Sprintf("%dx%d", w, h)
			payload["width"] = w
			payload["height"] = h
		}
	}
}

// ApplyTuningToVideoPayload 将视频运行期热调参数注入 /v1/videos/generations 载荷（保留客户端 num_frames/steps 优先权）。
func ApplyTuningToVideoPayload(payload map[string]any, tuning *RuntimeTuning) {
	if isNeutralTuning(tuning) {
		return
	}
	ov := tuning.OverrideClient
	if tuning.Frames != nil {
		has1 := payload["frames"] != nil
		has2 := payload["num_frames"] != nil
		if ov || (!has1 && !has2) {
			delete(payload, "num_frames")
			payload["frames"] = *tuning.Frames
		}
	}
	if tuning.FPS != nil {
		if ov || payload["fps"] == nil {
			payload["fps"] = *tuning.FPS
		}
	}
	if tuning.Steps != nil {
		has1 := payload["steps"] != nil
		has2 := payload["num_inference_steps"] != nil
		if ov || (!has1 && !has2) {
			delete(payload, "num_inference_steps")
			payload["steps"] = *tuning.Steps
		}
	}
	if tuning.GuidanceScale != nil {
		if ov || payload["guidance_scale"] == nil {
			payload["guidance_scale"] = *tuning.GuidanceScale
		}
	}
	if cleanInst := strings.TrimSpace(tuning.Instructions); cleanInst != "" {
		curInst, _ := payload["instructions"].(string)
		if ov || strings.TrimSpace(curInst) == "" {
			payload["instructions"] = cleanInst
		}
	}
	if tuning.Seed != nil {
		if ov || payload["seed"] == nil {
			payload["seed"] = *tuning.Seed
		}
	}
	if w, h, ok := parseResolutionWH(tuning.Resolution); ok {
		hasR := payload["resolution"] != nil
		hasW := payload["width"] != nil
		hasH := payload["height"] != nil
		if ov || (!hasR && !hasW && !hasH) {
			payload["width"] = w
			payload["height"] = h
			payload["resolution"] = fmt.Sprintf("%dx%d", w, h)
		}
	}
}

// ApplyTuningToAudioPayload 将语音与音乐运行期热调参数注入 /v1/audio/speech 载荷。
func ApplyTuningToAudioPayload(payload map[string]any, tuning *RuntimeTuning) {
	if isNeutralTuning(tuning) {
		return
	}
	ov := tuning.OverrideClient
	cleanVoice := strings.TrimSpace(tuning.Voice)
	curVoice, _ := payload["voice"].(string)
	if cleanVoice != "" && (ov || strings.TrimSpace(curVoice) == "" || strings.EqualFold(strings.TrimSpace(curVoice), "default")) {
		payload["voice"] = cleanVoice
	}
	if tuning.Speed != nil {
		if ov || payload["speed"] == nil {
			payload["speed"] = *tuning.Speed
		}
	}
	rf := strings.ToLower(strings.TrimSpace(tuning.ResponseFormat))
	if (rf == "wav" || rf == "mp3") && (ov || payload["response_format"] == nil) {
		payload["response_format"] = rf
	}
	if tuning.Steps != nil {
		has1 := payload["steps"] != nil
		has2 := payload["num_inference_steps"] != nil
		if ov || (!has1 && !has2) {
			delete(payload, "num_inference_steps")
			payload["steps"] = *tuning.Steps
		}
	}
	if cleanInst := strings.TrimSpace(tuning.Instructions); cleanInst != "" {
		curInst, _ := payload["instructions"].(string)
		if ov || strings.TrimSpace(curInst) == "" {
			payload["instructions"] = cleanInst
		}
	}
	if tuning.Seed != nil {
		if ov || payload["seed"] == nil {
			payload["seed"] = *tuning.Seed
		}
	}
}

// estimateTokens 轻量估算中英文混排文本词元数（当上游未返回 usage 时兜底）。
func estimateTokens(text string) int {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return 0
	}
	runes := utf8.RuneCountInString(trimmed)
	return max(1, (runes+2)/3)
}
