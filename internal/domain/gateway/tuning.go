// 包 gateway 的思维链双向镜像、四模态运行时调优参数注入、凭据脱敏与 BUG-87 上游状态码分级工具。
package gateway

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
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

const maxParsedTokenCount = 1_000_000_000

var (
	reAnthropicInputPlusOutput = regexp.MustCompile(`(?i)input length and\s+` + "`?" + `max_tokens` + "`?" + `\s+exceed context limit:\s*(\d+)\s*\+\s*(\d+)\s*>\s*(\d+)`)
	reAnthropicPromptTooLong   = regexp.MustCompile(`(?i)prompt is too long:\s*(\d+)\s*tokens?\s*>\s*(\d+)`)
	reStrataCombinedOverflow   = regexp.MustCompile(`(?i)\b(?:prompt|input)\s*\(\s*(\d+)(?:\s*tokens?)?\s*\)\s*\+\s*max(?:[\s_]+(?:completion|new|output))?[\s_]+tokens?\s*\(\s*(\d+)(?:\s*tokens?)?\s*\)\s*(?:>|exceeds?)\s*(?:(?:the\s+)?(?:available\s+)?context(?:\s+(?:window|limit|length|size))?\s*(?:is|of)?\s*[:=(]?\s*)?(\d+)(?:\s*tokens?)?\)?`)
	reVLLMClassicBreakdown     = regexp.MustCompile(`(?i)maximum context length is\s*(\d+)\s*tokens?.*?\((\d+)\s+in the messages,\s*(\d+)\s+in the completion\)`)
	reVLLMMaxTokensTooLarge    = regexp.MustCompile(`(?i)'?(?:max_tokens|max_completion_tokens)'?(?:\s+or\s+'?(?:max_completion_tokens|max_tokens)'?)?\s+is too large:\s*(\d+)`)
	reTGICombinedOverflow      = regexp.MustCompile(`(?i)must be\s*<=\s*(\d+).*?given:\s*(\d+)\s+` + "`?" + `inputs` + "`?" + `\s+tokens?\s+and\s+(\d+)\s+` + "`?" + `max_new_tokens` + "`?")
	reSumExceedsLimit          = regexp.MustCompile(`(?i)(\d+)\s*\+\s*(\d+)\s*(?:=\s*\d+\s*)?(?:>|exceeds?)\s*(?:(?:the\s+)?(?:available\s+)?context(?:\s+(?:window|limit|length|size))?\s*(?:is|of)?\s*[:=(]?\s*)?(\d+)`)
	reParenPairExceeds         = regexp.MustCompile(`\(\s*(\d+)\s*>\s*(\d+)\s*\)`)

	reInputTokensKV      = regexp.MustCompile(`(?i)\b(?:n_prompt_tokens|prompt_tokens|input_tokens)\s*[:=]\s*(\d+)`)
	reInputTokensPhrase  = regexp.MustCompile(`(?i)\b(?:prompt|input)\s+(?:has|length(?:\s+is)?|is|of)\s*(\d+)\s*tokens?\b`)
	reInputTokensParen   = regexp.MustCompile(`(?i)\b(?:prompt|input)\s*[:=(]\s*(\d+)\s*(?:tokens?)?\)?`)
	reInputTokensLeading = regexp.MustCompile(`(?i)\b(\d+)\s*(?:input|prompt)\s*tokens?\b`)
	reLlamaRequestTokens = regexp.MustCompile(`(?i)\b(?:request|prompt)\s*\(\s*(\d+)\s*tokens?\s*\)\s*exceeds\s+(?:the\s+)?(?:available\s+)?context`)
	reDecoderPromptLen   = regexp.MustCompile(`(?i)decoder prompt\s*\(\s*length\s+(\d+)\s*\)`)
	rePromptShort        = regexp.MustCompile(`(?i)\b(?:prompt|input|request)\s+(\d+)\s*(?:\+|/|tokens?\b)`)
	reInMessagesTokens   = regexp.MustCompile(`(?i)\b(\d+)\s+in the messages\b`)

	reMaxTokensKV         = regexp.MustCompile(`(?i)\b(?:max[\s_]+tokens|max[\s_]+completion[\s_]+tokens|max[\s_]+new[\s_]+tokens|requested[\s_]+max[\s_]+tokens|n_predict)\s*[:=(]\s*(\d+)(?:\s*tokens?)?\)?`)
	reMaxTokensPhrase     = regexp.MustCompile(`(?i)\b(?:max[\s_]+tokens|max[\s_]+completion[\s_]+tokens|max[\s_]+new[\s_]+tokens)\s+(?:is\s+|of\s+)?(\d+)\b`)
	reMaxTokensLeading    = regexp.MustCompile(`(?i)\b(\d+)\s*(?:max[\s_]+tokens|max[\s_]+completion[\s_]+tokens|max[\s_]+new[\s_]+tokens)\b`)
	reInCompletionTokens  = regexp.MustCompile(`(?i)\b(\d+)\s+in the completion\b`)
	reOutputLimitKV       = regexp.MustCompile(`(?i)\b(?:max_output_tokens|output_limit|max_allowed_output_tokens)\s*[:=]\s*(\d+)`)
	reOutputLimitPhrase   = regexp.MustCompile(`(?i)\b(?:maximum|max)\s+(?:allowed\s+)?(?:number\s+of\s+)?(?:output|completion|generation)\s+(?:tokens?|length|limit)\s*(?:is|of)?\s*[:=(]?\s*(\d+)`)
	reOutputLimitCompare  = regexp.MustCompile(`(?i)(?:less than or equal to|at most|<=|>)\s*(\d+)`)
	reOutputReqCompare    = regexp.MustCompile(`(?i)\b(?:max_tokens|max_completion_tokens|max_output_tokens|max_new_tokens)\s*[:=(]?\s*(\d+)\s*(?:>|exceeds?)`)

	reContextLimitKV      = regexp.MustCompile(`(?i)\b(?:n_ctx|context_window|context_limit|context_length|max_context_length|max_model_len)\s*[:=]\s*(\d+)`)
	reContextLimitMaxWord = regexp.MustCompile(`(?i)\b(?:maximum|max)\s+(?:context|model|sequence)\s+(?:length|window|size|limit)\s*(?:is|of)?\s*[:=(]?\s*(\d+)`)
	reContextLimitNamed   = regexp.MustCompile(`(?i)\b(?:available\s+)?context\s+(?:window|limit|length|size)\s*(?:is|of)?\s*[:=(]?\s*(\d+)`)
	reContextLimitBefore  = regexp.MustCompile(`(?i)\b(\d+)\s*(?:tokens?\s+)?context\s+(?:window|limit|length|size)\b`)
	reContextLimitShort   = regexp.MustCompile(`(?i)\bcontext\s*[:=(]?\s*(\d+)\b`)
	reTrailingGtLimit     = regexp.MustCompile(`>\s*(\d+)\b`)
)

func parsePositiveTokenInt(raw any) int {
	switch v := raw.(type) {
	case int:
		if v > 0 && v <= maxParsedTokenCount {
			return v
		}
	case int64:
		if v > 0 && v <= maxParsedTokenCount {
			return int(v)
		}
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v && v > 0 && v <= maxParsedTokenCount {
			return int(v)
		}
	case json.Number:
		if n, err := v.Int64(); err == nil && n > 0 && n <= maxParsedTokenCount {
			return int(n)
		}
	case string:
		s := strings.TrimSpace(v)
		if s == "" || len(s) > 10 {
			return 0
		}
		for i := 0; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				return 0
			}
		}
		if n, err := strconv.Atoi(s); err == nil && n > 0 && n <= maxParsedTokenCount {
			return n
		}
	}
	return 0
}

func firstRegexPositiveInt(text string, patterns ...*regexp.Regexp) int {
	for _, re := range patterns {
		if m := re.FindStringSubmatch(text); len(m) >= 2 {
			if n := parsePositiveTokenInt(m[1]); n > 0 {
				return n
			}
		}
	}
	return 0
}

type parsedUpstreamErrorFields struct {
	errType      string
	errCode      string
	errParam     string
	message      string
	inputTokens  int
	maxTokens    int
	contextLimit int
	outputLimit  int
}

func extractUpstreamErrorFields(rawBody []byte) parsedUpstreamErrorFields {
	var out parsedUpstreamErrorFields
	raw := strings.ReplaceAll(strings.TrimSpace(string(rawBody)), "\x00", "")
	if raw == "" {
		return out
	}

	readMapFields := func(m map[string]any) {
		if m == nil {
			return
		}
		if out.errType == "" {
			if s, ok := m["type"].(string); ok {
				out.errType = strings.ToLower(strings.TrimSpace(s))
			}
		}
		if out.errCode == "" {
			if s, ok := m["code"].(string); ok {
				out.errCode = strings.ToLower(strings.TrimSpace(s))
			}
		}
		if out.errParam == "" {
			if s, ok := m["param"].(string); ok {
				out.errParam = strings.ToLower(strings.TrimSpace(s))
			}
		}
		if out.inputTokens == 0 {
			for _, k := range []string{"n_prompt_tokens", "prompt_tokens", "input_tokens"} {
				if n := parsePositiveTokenInt(m[k]); n > 0 {
					out.inputTokens = n
					break
				}
			}
		}
		if out.maxTokens == 0 {
			for _, k := range []string{"max_tokens", "max_completion_tokens", "requested_max_tokens", "n_predict"} {
				if n := parsePositiveTokenInt(m[k]); n > 0 {
					out.maxTokens = n
					break
				}
			}
		}
		if out.contextLimit == 0 {
			for _, k := range []string{"n_ctx", "context_limit", "context_window", "context_length", "max_context_length", "max_model_len"} {
				if n := parsePositiveTokenInt(m[k]); n > 0 {
					out.contextLimit = n
					break
				}
			}
		}
		if out.outputLimit == 0 {
			for _, k := range []string{"max_output_tokens", "output_limit", "max_allowed_output_tokens"} {
				if n := parsePositiveTokenInt(m[k]); n > 0 {
					out.outputLimit = n
					break
				}
			}
		}
	}

	if strings.HasPrefix(raw, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(raw), &obj) == nil && obj != nil {
			if errVal, ok := obj["error"]; ok {
				switch ev := errVal.(type) {
				case map[string]any:
					readMapFields(ev)
					if msg, ok := ev["message"].(string); ok && strings.TrimSpace(msg) != "" {
						out.message = strings.TrimSpace(msg)
					}
				case string:
					if strings.TrimSpace(ev) != "" {
						out.message = strings.TrimSpace(ev)
					}
				}
			}
			if detailMap, ok := obj["detail"].(map[string]any); ok {
				readMapFields(detailMap)
				if out.message == "" {
					if dm := strings.TrimSpace(asString(detailMap["message"])); dm != "" {
						out.message = dm
					} else if dm := strings.TrimSpace(asString(detailMap["msg"])); dm != "" {
						out.message = dm
					}
				}
			} else if detailStr, ok := obj["detail"].(string); ok && out.message == "" && strings.TrimSpace(detailStr) != "" {
				out.message = strings.TrimSpace(detailStr)
			} else if detailList, ok := obj["detail"].([]any); ok && out.message == "" && len(detailList) > 0 {
				out.message = summarizeValidationDetailList(detailList)
			}
			readMapFields(obj)
			if out.message == "" {
				if msg, ok := obj["message"].(string); ok && strings.TrimSpace(msg) != "" {
					out.message = strings.TrimSpace(msg)
				}
			}
		}
	}
	if out.message == "" {
		out.message = raw
	}
	if len(out.message) > 8192 {
		out.message = out.message[:8192]
	}
	return out
}

func containsAnySubstr(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// InspectUpstreamContextOverflow 解析上游原始错误响应体，精确区分输入超窗、输入加输出预算超窗与纯输出上限超限，
// 仅在响应体中存在可信原始数字时填充对应词元计数，未知字段恒保持 0，绝不估算或伪造。
func InspectUpstreamContextOverflow(rawBody []byte) UpstreamContextOverflowInfo {
	fields := extractUpstreamErrorFields(rawBody)
	msg := fields.message
	low := strings.ToLower(msg)

	// 1. 优先辨认结构化上下文错误类型/错误码（如 llama.cpp 的 exceed_context_size_error、OpenAI/vLLM 的 context_length_exceeded）。
	hasStructuredContextCode := false
	switch fields.errType {
	case "exceed_context_size_error", "context_length_exceeded", "context_window_exceeded", "prompt_too_long", "input_too_long":
		hasStructuredContextCode = true
	}
	switch fields.errCode {
	case "exceed_context_size_error", "context_length_exceeded", "context_window_exceeded", "prompt_too_long", "input_too_long":
		hasStructuredContextCode = true
	}

	hasContextNoun := containsAnySubstr(low,
		"context window",
		"context length",
		"context limit",
		"context size",
		"maximum model length",
		"max_model_len",
		"maximum sequence length",
		"max sequence length",
	)
	hasOverflowVerb := containsAnySubstr(low,
		"exceed",
		"too long",
		"too large",
		"larger than",
		"longer than",
		"greater than",
		"overflow",
		"no room",
		"must be <=",
		">",
	)
	hasPromptAndOutputSum := (containsAnySubstr(low, "prompt", "input") &&
		containsAnySubstr(low, "max_tokens", "max tokens", "max_completion_tokens", "max completion tokens", "max_new_tokens", "max new tokens", "in the completion") &&
		containsAnySubstr(low, "+", " and ", "combined", "total", "in the messages")) ||
		reAnthropicInputPlusOutput.MatchString(msg) ||
		reStrataCombinedOverflow.MatchString(msg) ||
		reVLLMClassicBreakdown.MatchString(msg) ||
		reTGICombinedOverflow.MatchString(msg)

	mentionsContext := hasContextNoun ||
		hasPromptAndOutputSum ||
		containsAnySubstr(low,
			"context_length_exceeded",
			"exceed_context_size",
			"exceeds context",
			"exceed context",
			"exceeds the context",
			"exceed the context",
			"exceeds the available context",
			"exceeds available context",
			"prompt is too long",
			"prompt too long",
			"input is too long",
			"input too long",
			"exceeds maximum input",
			"exceeds the maximum input",
			"exceeds maximum prompt",
			"exceeds the maximum prompt",
		)

	// 2. 识别「纯输出上限超限」（例如仅请求的 max_tokens 超过模型单次最大输出限制，绝不能误判为上下文窗口溢出）。
	isLowerBoundErr := containsAnySubstr(low,
		"must be >= 1",
		"must be >= 0",
		"greater than or equal to 1",
		"greater than or equal to 0",
		"at least 1",
		"must be positive",
		"must be > 0",
		"greater than 0",
	)
	hasStructuredOutputLimitCode := fields.errCode == "max_tokens_exceeded" ||
		fields.errCode == "output_limit_exceeded" ||
		fields.errCode == "max_output_tokens_exceeded" ||
		fields.errType == "max_tokens_exceeded" ||
		fields.errType == "output_limit_exceeded"
	hasExplicitOutputLimitPhrase := containsAnySubstr(low,
		"maximum allowed output tokens",
		"max allowed output tokens",
		"maximum output tokens",
		"max output tokens",
		"maximum output length",
		"max output length",
		"maximum completion tokens",
		"max completion tokens",
		"maximum allowed completion tokens",
		"maximum generation tokens",
		"maximum generation limit",
		"maximum allowed generation",
		"output token limit",
		"output tokens limit",
		"output limit",
	)
	hasOutputParamUpperBound := !isLowerBoundErr &&
		containsAnySubstr(low, "max_tokens", "max_completion_tokens", "max_output_tokens", "max_new_tokens", "output tokens", "completion tokens") &&
		containsAnySubstr(low, "exceed", "too large", "too high", "greater than", "less than or equal", "at most", "must be <=", "cannot be greater than", "<=", ">")

	if !hasStructuredContextCode && !mentionsContext && (hasStructuredOutputLimitCode || hasExplicitOutputLimitPhrase || hasOutputParamUpperBound) {
		info := UpstreamContextOverflowInfo{
			Kind:        ContextOverflowOutputLimitOnly,
			MaxTokens:   fields.maxTokens,
			OutputLimit: fields.outputLimit,
		}
		if info.OutputLimit == 0 {
			info.OutputLimit = firstRegexPositiveInt(msg, reOutputLimitKV, reOutputLimitPhrase, reOutputLimitCompare)
		}
		if info.MaxTokens == 0 {
			info.MaxTokens = firstRegexPositiveInt(msg, reOutputReqCompare, reVLLMMaxTokensTooLarge)
		}
		if info.MaxTokens > 0 && info.OutputLimit > 0 && info.MaxTokens == info.OutputLimit {
			// 若文本仅出现单一上限数字（如 "max_tokens exceeds the maximum allowed output tokens (32768)"），不将其重复误填为请求值。
			info.MaxTokens = 0
		}
		return info
	}

	// 3. 精准判定文本级上下文溢出信号（禁止宽泛匹配所有 "exceeds the maximum"）。
	hasTextContextOverflow := (hasContextNoun && hasOverflowVerb) ||
		containsAnySubstr(low,
			"maximum context length",
			"max context length",
			"context_length_exceeded",
			"exceed_context_size",
			"exceeds context",
			"exceed context",
			"exceeds the context",
			"exceed the context",
			"exceeds the available context",
			"exceeds available context",
			"context window exceeded",
			"context length exceeded",
			"context limit exceeded",
			"context size exceeded",
			"longer than the maximum model length",
			"exceeds maximum model length",
			"exceeds the maximum model length",
			"exceeds max_model_len",
			"longer than the model's context length",
			"longer than context length",
			"longer than the context",
			"prompt is too long",
			"prompt too long",
			"input is too long",
			"input too long",
			"too many tokens",
			"exceeds maximum input length",
			"exceeds the maximum input length",
			"exceeds maximum prompt length",
			"exceeds the maximum prompt length",
			"input tokens + max_tokens",
			"input tokens + max tokens",
			"prompt tokens + max tokens",
			"input tokens + max_completion_tokens",
		) ||
		hasPromptAndOutputSum

	if !hasStructuredContextCode && !hasTextContextOverflow {
		return UpstreamContextOverflowInfo{}
	}

	// 4. 在已确认上下文溢出的前提下提取可信原始数字（JSON 结构化字段优先，缺失处由精确正则补全，绝不伪造）。
	info := UpstreamContextOverflowInfo{
		InputTokens:  fields.inputTokens,
		MaxTokens:    fields.maxTokens,
		ContextLimit: fields.contextLimit,
	}

	if m := reAnthropicInputPlusOutput.FindStringSubmatch(msg); len(m) == 4 {
		if info.InputTokens == 0 {
			info.InputTokens = parsePositiveTokenInt(m[1])
		}
		if info.MaxTokens == 0 {
			info.MaxTokens = parsePositiveTokenInt(m[2])
		}
		if info.ContextLimit == 0 {
			info.ContextLimit = parsePositiveTokenInt(m[3])
		}
	} else if m := reAnthropicPromptTooLong.FindStringSubmatch(msg); len(m) == 3 {
		if info.InputTokens == 0 {
			info.InputTokens = parsePositiveTokenInt(m[1])
		}
		if info.ContextLimit == 0 {
			info.ContextLimit = parsePositiveTokenInt(m[2])
		}
	} else if m := reStrataCombinedOverflow.FindStringSubmatch(msg); len(m) == 4 {
		if info.InputTokens == 0 {
			info.InputTokens = parsePositiveTokenInt(m[1])
		}
		if info.MaxTokens == 0 {
			info.MaxTokens = parsePositiveTokenInt(m[2])
		}
		if info.ContextLimit == 0 {
			info.ContextLimit = parsePositiveTokenInt(m[3])
		}
	} else if m := reVLLMClassicBreakdown.FindStringSubmatch(msg); len(m) == 4 {
		if info.ContextLimit == 0 {
			info.ContextLimit = parsePositiveTokenInt(m[1])
		}
		if info.InputTokens == 0 {
			info.InputTokens = parsePositiveTokenInt(m[2])
		}
		if info.MaxTokens == 0 {
			info.MaxTokens = parsePositiveTokenInt(m[3])
		}
	} else if m := reTGICombinedOverflow.FindStringSubmatch(msg); len(m) == 4 {
		if info.ContextLimit == 0 {
			info.ContextLimit = parsePositiveTokenInt(m[1])
		}
		if info.InputTokens == 0 {
			info.InputTokens = parsePositiveTokenInt(m[2])
		}
		if info.MaxTokens == 0 {
			info.MaxTokens = parsePositiveTokenInt(m[3])
		}
	} else if m := reSumExceedsLimit.FindStringSubmatch(msg); len(m) == 4 {
		if info.InputTokens == 0 {
			info.InputTokens = parsePositiveTokenInt(m[1])
		}
		if info.MaxTokens == 0 {
			info.MaxTokens = parsePositiveTokenInt(m[2])
		}
		if info.ContextLimit == 0 {
			info.ContextLimit = parsePositiveTokenInt(m[3])
		}
	}

	if info.InputTokens == 0 {
		info.InputTokens = firstRegexPositiveInt(msg,
			reInputTokensKV,
			reInputTokensPhrase,
			reInputTokensParen,
			reInputTokensLeading,
			reLlamaRequestTokens,
			reDecoderPromptLen,
			rePromptShort,
			reInMessagesTokens,
		)
	}
	if info.MaxTokens == 0 {
		info.MaxTokens = firstRegexPositiveInt(msg,
			reVLLMMaxTokensTooLarge,
			reMaxTokensKV,
			reMaxTokensPhrase,
			reMaxTokensLeading,
			reInCompletionTokens,
		)
	}
	if info.ContextLimit == 0 {
		info.ContextLimit = firstRegexPositiveInt(msg,
			reContextLimitKV,
			reContextLimitMaxWord,
			reContextLimitNamed,
			reContextLimitBefore,
			reContextLimitShort,
		)
	}
	if info.InputTokens == 0 && info.ContextLimit == 0 {
		if m := reParenPairExceeds.FindStringSubmatch(msg); len(m) == 3 {
			info.InputTokens = parsePositiveTokenInt(m[1])
			info.ContextLimit = parsePositiveTokenInt(m[2])
		}
	}
	if info.ContextLimit == 0 && info.InputTokens > 0 {
		if m := reTrailingGtLimit.FindStringSubmatch(msg); len(m) == 2 {
			info.ContextLimit = parsePositiveTokenInt(m[1])
		}
	}

	// 5. 根据可信数值与原文语义精准划分溢出种类。
	mentionsNoOutputRoom := containsAnySubstr(low, "no room for output", "leaving 0", "0 tokens for output", "无输出空间")
	mentionsCombinedBudget := hasPromptAndOutputSum ||
		reStrataCombinedOverflow.MatchString(msg) ||
		reVLLMMaxTokensTooLarge.MatchString(msg) ||
		reSumExceedsLimit.MatchString(msg) ||
		(containsAnySubstr(low, "max_tokens", "max tokens", "max_completion_tokens", "max completion tokens", "max_new_tokens", "max new tokens", "in the completion") && !mentionsNoOutputRoom)
	mentionsInputOnly := containsAnySubstr(low,
		"prompt is too long",
		"prompt too long",
		"input is too long",
		"input too long",
		"decoder prompt",
		"exceeds maximum input",
		"exceeds the maximum input",
		"exceeds maximum prompt",
		"exceeds the maximum prompt",
	) || mentionsNoOutputRoom

	switch {
	case info.InputTokens > 0 && info.ContextLimit > 0:
		switch {
		case info.InputTokens > info.ContextLimit:
			info.Kind = ContextOverflowInput
		case info.MaxTokens > 0 && info.InputTokens+info.MaxTokens > info.ContextLimit:
			info.Kind = ContextOverflowInputPlusOutput
		case info.InputTokens == info.ContextLimit && info.MaxTokens == 0 && mentionsNoOutputRoom:
			info.Kind = ContextOverflowInput
		case mentionsCombinedBudget:
			info.Kind = ContextOverflowInputPlusOutput
		case mentionsInputOnly:
			info.Kind = ContextOverflowInput
		default:
			info.Kind = ContextOverflowGeneric
		}
	case mentionsCombinedBudget:
		info.Kind = ContextOverflowInputPlusOutput
	case mentionsInputOnly:
		info.Kind = ContextOverflowInput
	default:
		info.Kind = ContextOverflowGeneric
	}
	return info
}

func contextOverflowFriendlyHint(info UpstreamContextOverflowInfo) string {
	switch info.Kind {
	case ContextOverflowInputPlusOutput:
		return "（输入与请求输出预算之和超出模型当前上下文上限，请减小 max_tokens 或精简对话历史）"
	case ContextOverflowOutputLimitOnly:
		return "（请求的输出词元上限超出当前模型单次最大输出限制，请调小 max_tokens 后重试）"
	default:
		return "（输入超出模型当前上下文上限，请精简对话历史或在「我的在线模型」调大上下文窗口）"
	}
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
	var overflowInfo UpstreamContextOverflowInfo

	switch {
	case statusCode == 400:
		errType = "invalid_request_error"
		overflowInfo = InspectUpstreamContextOverflow(rawBody)
		if overflowInfo.IsContextOverflow() {
			errCode = "context_length_exceeded"
			friendlyHint = contextOverflowFriendlyHint(overflowInfo)
		} else if overflowInfo.Kind == ContextOverflowOutputLimitOnly {
			errCode = "invalid_request"
			friendlyHint = contextOverflowFriendlyHint(overflowInfo)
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
		overflowInfo = InspectUpstreamContextOverflow(rawBody)
		if overflowInfo.IsContextOverflow() {
			errCode = "context_length_exceeded"
			friendlyHint = contextOverflowFriendlyHint(overflowInfo)
		} else if overflowInfo.Kind == ContextOverflowOutputLimitOnly {
			friendlyHint = contextOverflowFriendlyHint(overflowInfo)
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
		ContextOverflow:      overflowInfo,
	}
}

func parseEmbeddedHTTPStatus(raw any) int {
	switch c := raw.(type) {
	case float64:
		if !math.IsNaN(c) && !math.IsInf(c, 0) && math.Trunc(c) == c && c >= 100 && c <= 999 {
			return int(c)
		}
	case int:
		return c
	case int64:
		if c >= 100 && c <= 999 {
			return int(c)
		}
	case json.Number:
		if n, err := c.Int64(); err == nil && n >= 100 && n <= 999 {
			return int(n)
		}
	case string:
		s := strings.TrimSpace(c)
		if len(s) == 3 && s[0] >= '0' && s[0] <= '9' && s[1] >= '0' && s[1] <= '9' && s[2] >= '0' && s[2] <= '9' {
			if n, err := strconv.Atoi(s); err == nil {
				return n
			}
		}
	}
	return 0
}

func isRecognizedEmbeddedHTTPStatus(code int) bool {
	return (code >= 400 && code <= 500) || code == 502 || code == 503 || code == 504
}

// classifyEmbeddedUpstreamClientError 识别上游在 HTTP 200 JSON/SSE 体内嵌返回明确 4xx/500/502/503/504 错误的场景：
// 1）优先尊重明确且属于既有分类策略的 HTTP 400..500 与 502/503/504 状态码，保留 502/503/504 即时节点熔断与故障转移语义；
// 2）不将非 HTTP 业务内部编码误判为 HTTP 状态，其余情形按结构化类型、上下文溢出诊断与错误消息精确推断。
func classifyEmbeddedUpstreamClientError(serviceLabel string, errVal any) *UpstreamStatusError {
	if errVal == nil {
		return nil
	}
	errMap, ok := errVal.(map[string]any)
	if !ok {
		return nil
	}
	codeNum := 0
	if c := parseEmbeddedHTTPStatus(errMap["code"]); isRecognizedEmbeddedHTTPStatus(c) {
		codeNum = c
	} else if s := parseEmbeddedHTTPStatus(errMap["status"]); isRecognizedEmbeddedHTTPStatus(s) {
		codeNum = s
	}

	codeStr := ""
	if cs, ok := errMap["code"].(string); ok {
		codeStr = strings.ToLower(strings.TrimSpace(cs))
	}
	typ := strings.ToLower(strings.TrimSpace(fmt.Sprint(errMap["type"])))
	msg := strings.TrimSpace(fmt.Sprint(errMap["message"]))
	lowMsg := strings.ToLower(msg)
	raw, _ := json.Marshal(map[string]any{"error": errMap})

	if !isRecognizedEmbeddedHTTPStatus(codeNum) {
		overflowInfo := InspectUpstreamContextOverflow(raw)
		switch {
		case typ == "rate_limit_error" || typ == "rate_limit_exceeded" || typ == "too_many_requests" ||
			codeStr == "rate_limit_exceeded" || codeStr == "rate_limit_error" || codeStr == "too_many_requests":
			codeNum = 429
		case overflowInfo.IsContextOverflow() || overflowInfo.Kind == ContextOverflowOutputLimitOnly:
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

func hasNonEmptyPayloadValue(v any) bool {
	if v == nil {
		return false
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s) != ""
	}
	return true
}

// ApplyTuningToVideoPayload 将视频运行期热调参数注入 /v1/videos/generations 载荷（保留客户端 num_frames/steps/size 优先权）。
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
		hasR := hasNonEmptyPayloadValue(payload["resolution"])
		hasS := hasNonEmptyPayloadValue(payload["size"])
		hasW := payload["width"] != nil
		hasH := payload["height"] != nil
		if ov || (!hasR && !hasS && !hasW && !hasH) {
			delete(payload, "size")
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
