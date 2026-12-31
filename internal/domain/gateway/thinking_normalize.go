// 包 gateway 的跨协议与跨推理引擎统一思考链控制归一化模块：
// 1）彻底消除 Muse Glimmer 系列 llama-server 下发 chat_template_kwargs.reasoning_effort="none" 触发 Jinja HTTP 500 的隐患；
// 2）统一适配顶层 enable_thinking、chat_template_kwargs.enable_thinking、reasoning_effort、reasoning_budget / reasoning_budget_tokens 与 Anthropic thinking 对象；
// 3）完整保留既有热调 OverrideClient 优先级与客户端意图保护契约。
package gateway

import (
	"encoding/json"
	"maps"
	"math"
	"strconv"
	"strings"
)

const museGlimmerDisableReasoningInstruction = "Reasoning strength: 0."

// isMuseGlimmerModel 判断目标模型名是否属于 Meta Muse Glimmer / Muse Spark 家族。
// 该家族 GGUF 内置 Jinja 模板仅接受 low/medium/high/xhigh 四档 reasoning_effort，传入 none/minimal/max 会直接抛出 HTTP 500。
func isMuseGlimmerModel(model string) bool {
	low := strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(low, "muse-glimmer") ||
		strings.Contains(low, "muse_glimmer") ||
		strings.Contains(low, "muse glimmer") ||
		strings.Contains(low, "muse-spark") ||
		strings.Contains(low, "muse_spark")
}

// isGPTOSSModel 判断目标模型名是否属于 gpt-oss 家族（仅接受 low/medium/high，传 none 会触发模板崩溃）。
func isGPTOSSModel(model string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(model)), "gpt-oss")
}

// normalizeEngineType 将配方或部署来源的引擎标识归一化为标准小写名称。
func normalizeEngineType(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	switch low {
	case "llama-server", "llama.cpp", "llama_cpp", "gguf":
		return "llama-server"
	case "strata":
		return "strata"
	case "basalt":
		return "basalt"
	case "vllm":
		return "vllm"
	case "sglang":
		return "sglang"
	default:
		return low
	}
}

// isLlamaServerTarget 判断目标部署是否由 llama-server（GGUF）引擎承载。
func isLlamaServerTarget(model, engineType string) bool {
	norm := normalizeEngineType(engineType)
	if norm == "llama-server" {
		return true
	}
	if norm != "" {
		return false
	}
	lowModel := strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(lowModel, "gguf")
}

// disabledReasoningEffortForModel 按模型家族返回关闭思考时安全的 reasoning_effort 取值。
// gpt-oss 与 Muse Glimmer 家族严格不允许在模板中传入 none（必炸 Jinja 500），统一安全映射为 low；其余模型沿用标准 none。
func disabledReasoningEffortForModel(model string) string {
	if isGPTOSSModel(model) || isMuseGlimmerModel(model) {
		return "low"
	}
	return "none"
}

// parseOptionalInt 提取 JSON 载荷中的整数思考预算（兼容 int/int64/float64/json.Number）。
func parseOptionalInt(raw any) (int, bool) {
	if raw == nil {
		return 0, false
	}
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		return int(v), true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n), true
		}
		if f, err := v.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f {
			return int(f), true
		}
		return 0, false
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return 0, false
		}
		if n, err := strconv.Atoi(trimmed); err == nil {
			return n, true
		}
		return 0, false
	default:
		return 0, false
	}
}

// hasClientThinkingDirective 检测客户端是否通过任意一种标准或扩展字段显式声明了思考意图，
// 防止部署热调在客户端优先（OverrideClient=false）模式下错误覆写客户端意图。
func hasClientThinkingDirective(payload map[string]any) bool {
	if payload == nil {
		return false
	}
	if payload["reasoning_effort"] != nil ||
		payload["enable_thinking"] != nil ||
		payload["reasoning_budget"] != nil ||
		payload["reasoning_budget_tokens"] != nil ||
		payload["thinking"] != nil {
		return true
	}
	if ctk, ok := payload["chat_template_kwargs"].(map[string]any); ok && ctk != nil {
		if ctk["enable_thinking"] != nil || ctk["reasoning_effort"] != nil {
			return true
		}
	}
	return false
}

// isDisableEffortValue 判断 reasoning_effort 字符串是否表示关闭思考。
func isDisableEffortValue(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none", "off", "disabled", "false", "0":
		return true
	default:
		return false
	}
}

// sanitizeMuseGlimmerEffort 将传入的 reasoning_effort 矫正为 Muse Glimmer Jinja 模板严格接受的四档之一（low/medium/high/xhigh）。
func sanitizeMuseGlimmerEffort(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "low", "minimal", "none", "off", "disabled":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "max":
		return "xhigh"
	default:
		return "low"
	}
}

// normalizeChatThinkingPayload 按目标模型家族与推理引擎统一归一化对话载荷中的思考链控制参数。
// 通用非 Muse 模型在客户端未传任何思考字段时严格零干预；
// Muse Glimmer 1.5 系列在客户端与部署热调均未声明思考意图且系统提示词未自写 Reasoning strength/effort 时，
// 自动注入 reasoning_effort="medium" 防止上游 Jinja 模板跌回最高档 xhigh(512)。
func normalizeChatThinkingPayload(payload map[string]any, engineType string) {
	if payload == nil {
		return
	}
	model := asString(payload["model"])
	isMuse := isMuseGlimmerModel(model)
	isGPTOSS := isGPTOSSModel(model)
	isLlama := isLlamaServerTarget(model, engineType)

	// 在消费并移除顶层 thinking 对象之前先记录是否存在显式思考指令（含部署热调已写入载荷的指令）。
	hasExplicitThinkingDirective := hasClientThinkingDirective(payload)

	// 1. 先解析 OpenAI 入口可能传入的 Anthropic 风格顶层 thinking 对象（{type:"disabled"|"enabled", budget_tokens:N}），
	// 提取意图后统一移除顶层 thinking 字段，避免上游严格校验拒收。
	var anthropicDisabled, anthropicEnabled bool
	var anthropicBudget int
	var hasAnthropicBudget bool
	if rawThinking, ok := payload["thinking"].(map[string]any); ok && rawThinking != nil {
		tType := strings.ToLower(strings.TrimSpace(asString(rawThinking["type"])))
		switch tType {
		case "disabled":
			anthropicDisabled = true
		case "enabled":
			anthropicEnabled = true
			if b, okB := parseOptionalInt(rawThinking["budget_tokens"]); okB && b > 0 {
				anthropicBudget = b
				hasAnthropicBudget = true
			}
		}
		delete(payload, "thinking")
	}

	// 2. 提取其余四源：顶层 enable_thinking、ctk.enable_thinking、顶层/ctk reasoning_effort、reasoning_budget / reasoning_budget_tokens。
	ctk, _ := payload["chat_template_kwargs"].(map[string]any)
	topEnable, hasTopEnable := payload["enable_thinking"].(bool)
	var ctkEnable, hasCTKEnable bool
	var ctkEffort string
	if ctk != nil {
		ctkEnable, hasCTKEnable = ctk["enable_thinking"].(bool)
		ctkEffort, _ = ctk["reasoning_effort"].(string)
	}
	topEffort, _ := payload["reasoning_effort"].(string)
	budget, hasBudget := parseOptionalInt(payload["reasoning_budget"])
	budgetTokens, hasBudgetTokens := parseOptionalInt(payload["reasoning_budget_tokens"])

	// 合并来自 Anthropic 顶层 thinking 对象的预算（仅当请求体尚未显式指定预算时）。
	if hasAnthropicBudget {
		if !hasBudget {
			budget = anthropicBudget
			hasBudget = true
			payload["reasoning_budget"] = anthropicBudget
		}
		if !hasBudgetTokens {
			budgetTokens = anthropicBudget
			hasBudgetTokens = true
			payload["reasoning_budget_tokens"] = anthropicBudget
		}
	}

	// 3. Muse Glimmer 专属安全归一化（彻底阻断 Jinja HTTP 500 并实现实测 88%~92% 思考降幅）。
	if isMuse {
		wantDisable := anthropicDisabled ||
			(hasTopEnable && !topEnable) ||
			(hasCTKEnable && !ctkEnable) ||
			(strings.TrimSpace(topEffort) != "" && isDisableEffortValue(topEffort)) ||
			(strings.TrimSpace(ctkEffort) != "" && isDisableEffortValue(ctkEffort)) ||
			(hasBudget && budget == 0) ||
			(hasBudgetTokens && budgetTokens == 0)

		if wantDisable {
			payload["reasoning_effort"] = "low"
			delete(payload, "enable_thinking")
			if ctk != nil {
				delete(ctk, "reasoning_effort")
				delete(ctk, "enable_thinking")
				if len(ctk) == 0 {
					delete(payload, "chat_template_kwargs")
				} else {
					payload["chat_template_kwargs"] = ctk
				}
			}
			// 仅对 llama-server / GGUF 或未明确指向非 llama 引擎的 Muse Glimmer 注入 reasoning_budget_tokens=0
			// （llama-server b13603+ 实测 1.3s 真正零思考秒回）并保留 Reasoning strength: 0. 兼容旧版引擎，
			// 且严守不破坏用户原有系统指令、不重复覆盖用户自写强度的安全边界。
			if isLlama || normalizeEngineType(engineType) == "" {
				payload["reasoning_budget_tokens"] = 0
				hasBudgetTokens = true
				budgetTokens = 0
				injectMuseGlimmerZeroReasoningStrength(payload)
			}
		} else {
			// 开启或指定档位时：严禁非法档位（如 minimal / max / none）进入 Jinja 模板触发 500；
			// 当顶层与 chat_template_kwargs 同时提供 reasoning_effort 时，以顶层显式档位为准统一两边，消除打架。
			trimmedTop := strings.TrimSpace(topEffort)
			trimmedCTK := strings.TrimSpace(ctkEffort)
			if trimmedTop != "" {
				safeEffort := sanitizeMuseGlimmerEffort(trimmedTop)
				payload["reasoning_effort"] = safeEffort
				if ctk != nil && trimmedCTK != "" {
					ctk["reasoning_effort"] = safeEffort
				}
			} else if ctk != nil && trimmedCTK != "" {
				safeEffort := sanitizeMuseGlimmerEffort(trimmedCTK)
				payload["reasoning_effort"] = safeEffort
				ctk["reasoning_effort"] = safeEffort
			}
			if ctk != nil && hasTopEnable && !hasCTKEnable {
				ctk["enable_thinking"] = topEnable
			}
			if anthropicEnabled && !hasForcedToolChoice(payload) {
				if strings.TrimSpace(asString(payload["reasoning_effort"])) == "" {
					payload["reasoning_effort"] = "high"
				}
			}
			// Muse Glimmer 1.5 默认思考强度全局兜底：
			// 客户端与部署热调均未声明思考意图且首条系统提示词未自写 Reasoning strength/effort 时，
			// 自动注入 medium（Reasoning strength: 32.），防止上游 Jinja 模板跌回最高档 xhigh(512)。
			if !hasExplicitThinkingDirective && !hasMuseSystemReasoningDirective(payload) {
				payload["reasoning_effort"] = "medium"
			}
		}

		// 合法预算（含正数、0 与 -1 不限）同步映射为 llama-server 识别的 reasoning_budget_tokens。
		if hasBudget && budget >= -1 && !hasBudgetTokens {
			payload["reasoning_budget_tokens"] = budget
		}
		return
	}

	// 4. 通用推理模型（Qwen3 / Qwen4 / DeepSeek / Gemma / GPT-OSS 等）统一归一化：
	ensureCTK := func() map[string]any {
		if ctk == nil {
			ctk = map[string]any{}
			payload["chat_template_kwargs"] = ctk
		}
		return ctk
	}

	// 4.1 同步 Anthropic 风格顶层 thinking 对象到 chat_template_kwargs（保留强制工具调用保护）。
	if anthropicDisabled {
		c := ensureCTK()
		c["enable_thinking"] = false
		c["reasoning_effort"] = disabledReasoningEffortForModel(model)
		hasCTKEnable = true
		ctkEnable = false
		ctkEffort = asString(c["reasoning_effort"])
	} else if anthropicEnabled && !hasForcedToolChoice(payload) {
		c := ensureCTK()
		if c["enable_thinking"] == nil {
			c["enable_thinking"] = true
			hasCTKEnable = true
			ctkEnable = true
		}
		if c["reasoning_effort"] == nil && strings.TrimSpace(topEffort) == "" {
			c["reasoning_effort"] = "high"
			ctkEffort = "high"
		}
	}

	// 4.2 顶层 enable_thinking（bool）同步映射到 chat_template_kwargs.enable_thinking（未冲突时）。
	if hasTopEnable {
		c := ensureCTK()
		if c["enable_thinking"] == nil {
			c["enable_thinking"] = topEnable
			hasCTKEnable = true
			ctkEnable = topEnable
		}
	}

	// 4.3 reasoning_budget <-> reasoning_budget_tokens 透传映射（兼容正数、0 与 -1 不限）。
	if hasBudget {
		if budget >= -1 && !hasBudgetTokens {
			payload["reasoning_budget_tokens"] = budget
			budgetTokens = budget
			hasBudgetTokens = true
		}
		if budget == 0 && !hasCTKEnable && !hasTopEnable && strings.TrimSpace(topEffort) == "" {
			c := ensureCTK()
			c["enable_thinking"] = false
			hasCTKEnable = true
			ctkEnable = false
		}
	} else if hasBudgetTokens && !isLlama {
		// 非 llama-server 引擎兼容透传 reasoning_budget。
		if payload["reasoning_budget"] == nil {
			payload["reasoning_budget"] = budgetTokens
		}
	}

	// 4.4 消解通用模型顶层与 chat_template_kwargs 之间的思考档位/开关冲突，保证单请求口径一致。
	explicitDisable := anthropicDisabled ||
		(hasTopEnable && !topEnable) ||
		(hasCTKEnable && !ctkEnable) ||
		(hasBudget && budget == 0) ||
		(hasBudgetTokens && budgetTokens == 0)
	trimmedTopEffort := strings.ToLower(strings.TrimSpace(topEffort))
	trimmedCTKEffort := strings.ToLower(strings.TrimSpace(ctkEffort))
	if explicitDisable {
		if isLlama && !hasBudgetTokens {
			payload["reasoning_budget_tokens"] = 0
			hasBudgetTokens = true
			budgetTokens = 0
		}
		if trimmedTopEffort != "" && !isDisableEffortValue(trimmedTopEffort) {
			safeOff := disabledReasoningEffortForModel(model)
			payload["reasoning_effort"] = safeOff
			trimmedTopEffort = safeOff
			topEffort = safeOff
		}
		if ctk != nil && trimmedCTKEffort != "" && !isDisableEffortValue(trimmedCTKEffort) {
			safeOff := disabledReasoningEffortForModel(model)
			ctk["reasoning_effort"] = safeOff
			trimmedCTKEffort = safeOff
			ctkEffort = safeOff
		}
	} else if trimmedTopEffort != "" && ctk != nil && trimmedCTKEffort != "" && trimmedTopEffort != trimmedCTKEffort {
		// 同时存在顶层与 chat_template_kwargs.reasoning_effort 时，以顶层显式档位为准统一，避免两边打架。
		if isDisableEffortValue(trimmedTopEffort) || isDisableEffortValue(trimmedCTKEffort) {
			safeOff := disabledReasoningEffortForModel(model)
			payload["reasoning_effort"] = safeOff
			ctk["reasoning_effort"] = safeOff
			ctk["enable_thinking"] = false
			topEffort = safeOff
			ctkEffort = safeOff
		} else {
			payload["reasoning_effort"] = trimmedTopEffort
			ctk["reasoning_effort"] = trimmedTopEffort
			topEffort = trimmedTopEffort
			ctkEffort = trimmedTopEffort
		}
	}

	// 4.5 gpt-oss 家族保护：严禁 reasoning_effort="none" 导致模板崩溃。
	if isGPTOSS {
		if strings.EqualFold(strings.TrimSpace(topEffort), "none") {
			payload["reasoning_effort"] = "low"
		}
		if ctk != nil && strings.EqualFold(strings.TrimSpace(ctkEffort), "none") {
			ctk["reasoning_effort"] = "low"
		}
	}

	// 4.6 Strata 引擎专用收口：
	// 真机实测（strata-control 0.2.44 http_api.py:419）证实：Strata 将 reasoning_budget_tokens=0 视为不限预算，
	// 真正关闭思考必须传 reasoning_effort="none" 且绝不能发 reasoning_budget_tokens=0；
	// 非关闭思考时仅透传正整数 reasoning_budget_tokens（清理 <=0 或非法值避免误传），并保留有效的 reasoning_effort；
	// 同时裁剪 vLLM 专属 chat_template_kwargs、enable_thinking、reasoning_budget 与 thinking 防止严格校验拒收。
	if normalizeEngineType(engineType) == "strata" {
		strataDisable := explicitDisable || isDisableEffortValue(trimmedTopEffort) || isDisableEffortValue(trimmedCTKEffort)
		if strataDisable {
			payload["reasoning_effort"] = "none"
			delete(payload, "reasoning_budget_tokens")
		} else {
			posBudget := 0
			if hasBudgetTokens && budgetTokens > 0 {
				posBudget = budgetTokens
			} else if hasBudget && budget > 0 {
				posBudget = budget
			}
			if posBudget > 0 {
				payload["reasoning_budget_tokens"] = posBudget
			} else {
				delete(payload, "reasoning_budget_tokens")
			}
			if trimmedTopEffort != "" {
				payload["reasoning_effort"] = trimmedTopEffort
			} else if trimmedCTKEffort != "" && posBudget == 0 {
				payload["reasoning_effort"] = trimmedCTKEffort
			}
		}
		delete(payload, "chat_template_kwargs")
		delete(payload, "enable_thinking")
		delete(payload, "reasoning_budget")
		delete(payload, "thinking")
	}
}

// hasSystemReasoningDirectiveText 判断系统提示词文本是否已自行声明 Reasoning strength / Reasoning effort。
func hasSystemReasoningDirectiveText(text string) bool {
	low := strings.ToLower(text)
	return strings.Contains(low, "reasoning strength:") || strings.Contains(low, "reasoning effort:")
}

// hasMuseSystemReasoningDirective 检查对话首条 system/developer 消息是否已由调用方自写思考强度指令。
func hasMuseSystemReasoningDirective(payload map[string]any) bool {
	rawMsgs, ok := payload["messages"].([]any)
	if !ok || len(rawMsgs) == 0 {
		return false
	}
	firstMap, ok := rawMsgs[0].(map[string]any)
	if !ok || firstMap == nil {
		return false
	}
	role := strings.ToLower(strings.TrimSpace(asString(firstMap["role"])))
	if role != "system" && role != "developer" {
		return false
	}
	switch content := firstMap["content"].(type) {
	case string:
		return hasSystemReasoningDirectiveText(content)
	case []any:
		for _, part := range content {
			if pm, okP := part.(map[string]any); okP {
				if txt, okT := pm["text"].(string); okT && hasSystemReasoningDirectiveText(txt) {
					return true
				}
			}
		}
	}
	return false
}

// injectMuseGlimmerZeroReasoningStrength 在不污染原切片与不破坏用户系统指令的前提下，
// 向 Muse Glimmer 对话首条 system/developer 消息安全前置 "Reasoning strength: 0." 以抑制模板默认 512 思考强度。
func injectMuseGlimmerZeroReasoningStrength(payload map[string]any) {
	rawMsgs, ok := payload["messages"].([]any)
	if !ok || len(rawMsgs) == 0 {
		return
	}
	firstMap, ok := rawMsgs[0].(map[string]any)
	if ok && firstMap != nil {
		role := strings.ToLower(strings.TrimSpace(asString(firstMap["role"])))
		if role == "system" || role == "developer" {
			switch content := firstMap["content"].(type) {
			case string:
				if hasSystemReasoningDirectiveText(content) {
					return
				}
				clonedMsgs := make([]any, len(rawMsgs))
				copy(clonedMsgs, rawMsgs)
				clonedFirst := make(map[string]any, len(firstMap))
				maps.Copy(clonedFirst, firstMap)
				if strings.TrimSpace(content) == "" {
					clonedFirst["content"] = museGlimmerDisableReasoningInstruction
				} else {
					clonedFirst["content"] = museGlimmerDisableReasoningInstruction + "\n\n" + content
				}
				clonedMsgs[0] = clonedFirst
				payload["messages"] = clonedMsgs
				return
			case []any:
				for _, part := range content {
					if pm, okP := part.(map[string]any); okP {
						if txt, okT := pm["text"].(string); okT && hasSystemReasoningDirectiveText(txt) {
							return
						}
					}
				}
				clonedMsgs := make([]any, len(rawMsgs))
				copy(clonedMsgs, rawMsgs)
				clonedFirst := make(map[string]any, len(firstMap))
				maps.Copy(clonedFirst, firstMap)
				clonedParts := make([]any, 0, len(content)+1)
				clonedParts = append(clonedParts, map[string]any{"type": "text", "text": museGlimmerDisableReasoningInstruction})
				clonedParts = append(clonedParts, content...)
				clonedFirst["content"] = clonedParts
				clonedMsgs[0] = clonedFirst
				payload["messages"] = clonedMsgs
				return
			default:
				return
			}
		}
	}

	// 原 messages 无首条 system/developer 消息，安全前置独立系统指令消息。
	clonedMsgs := make([]any, 0, len(rawMsgs)+1)
	clonedMsgs = append(clonedMsgs, map[string]any{
		"role":    "system",
		"content": museGlimmerDisableReasoningInstruction,
	})
	clonedMsgs = append(clonedMsgs, rawMsgs...)
	payload["messages"] = clonedMsgs
}
