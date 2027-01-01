package gateway

import (
	"encoding/json"
	"math"
	"strings"
	"unicode/utf8"
)

// reportedTokenCount 保留上游明确返回的零；缺少可用非负整数时返回 -1（同时兼容 float64 与 json.Number）。
func reportedTokenCount(usage map[string]any, keys ...string) int {
	for _, k := range keys {
		raw, exists := usage[k]
		if !exists || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > float64(math.MaxInt) {
				continue
			}
			if n := int(v); float64(n) == v {
				return n
			}
		case json.Number:
			if i64, err := v.Int64(); err == nil {
				if i64 >= 0 && i64 <= math.MaxInt {
					return int(i64)
				}
				continue
			}
			if f, err := v.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 && f <= float64(math.MaxInt) {
				if n := int(f); float64(n) == f {
					return n
				}
			}
		case int:
			if v >= 0 {
				return v
			}
		case int64:
			if v >= 0 && v <= math.MaxInt {
				return int(v)
			}
		}
	}
	return -1
}

func reportedChatCounts(usage map[string]any) (int, int) {
	return reportedTokenCount(usage, "prompt_tokens", "input_tokens"),
		reportedTokenCount(usage, "completion_tokens", "output_tokens")
}

// chatCacheUsage 记录上游明确报告的提示词缓存读取与写入词元分项及对应总输入基数，
// 仅在与实报总输入一致（非负且分项之和不超总输入）时用于 Anthropic usage 细分输出。
type chatCacheUsage struct {
	ReadTokens     int
	CreationTokens int
	HasRead        bool
	HasCreation    bool
	PromptRef      int
	HasPromptRef   bool
}

func (c chatCacheUsage) hasAny() bool {
	return c.HasRead || c.HasCreation
}

func (c chatCacheUsage) validForTotalPrompt(totalPrompt int) bool {
	if !c.hasAny() || !c.HasPromptRef || totalPrompt < 0 || c.PromptRef != totalPrompt {
		return false
	}
	if c.ReadTokens < 0 || c.CreationTokens < 0 {
		return false
	}
	return c.ReadTokens+c.CreationTokens <= totalPrompt
}

// reportedChatCacheCounts 从 OpenAI 兼容 usage（prompt_tokens_details.cached_tokens 等）或原生字段提取缓存读写词元。
func reportedChatCacheCounts(usage map[string]any) (readTokens int, hasRead bool, creationTokens int, hasCreation bool) {
	if usage == nil {
		return 0, false, 0, false
	}
	details, _ := usage["prompt_tokens_details"].(map[string]any)
	if details != nil {
		if n := reportedTokenCount(details, "cached_tokens", "cache_read_input_tokens"); n >= 0 {
			readTokens = n
			hasRead = true
		}
		if n := reportedTokenCount(details, "cache_creation_tokens", "cache_creation_input_tokens"); n >= 0 {
			creationTokens = n
			hasCreation = true
		}
	}
	if !hasRead {
		if n := reportedTokenCount(usage, "cache_read_input_tokens", "cached_tokens"); n >= 0 {
			readTokens = n
			hasRead = true
		}
	}
	if !hasCreation {
		if n := reportedTokenCount(usage, "cache_creation_input_tokens", "cache_creation_tokens"); n >= 0 {
			creationTokens = n
			hasCreation = true
		}
	}
	return readTokens, hasRead, creationTokens, hasCreation
}

// reportedChatTotalAndCache 统一解析上游实报的总输入、总输出与缓存分项：
// 1）若存在 OpenAI 标准 prompt_tokens，则 prompt_tokens 即为全部输入总量，缓存分项为其子集；
// 2）若仅存在 Anthropic 风格 input_tokens 且伴随缓存分项，则总输入等于三项之和，避免内部账本漏算或双算。
func reportedChatTotalAndCache(usage map[string]any) (promptTokens, compTokens int, cache chatCacheUsage) {
	if usage == nil {
		return -1, -1, chatCacheUsage{}
	}
	promptKeyVal := reportedTokenCount(usage, "prompt_tokens")
	inputKeyVal := reportedTokenCount(usage, "input_tokens")
	compTokens = reportedTokenCount(usage, "completion_tokens", "output_tokens")
	readTok, hasRead, createTok, hasCreate := reportedChatCacheCounts(usage)

	if promptKeyVal >= 0 {
		promptTokens = promptKeyVal
		if hasRead || hasCreate {
			r := max(0, readTok)
			c := max(0, createTok)
			if r+c <= promptTokens {
				cache = chatCacheUsage{
					ReadTokens:     r,
					CreationTokens: c,
					HasRead:        hasRead,
					HasCreation:    hasCreate,
					PromptRef:      promptTokens,
					HasPromptRef:   true,
				}
			}
		}
		return promptTokens, compTokens, cache
	}

	if inputKeyVal >= 0 {
		if hasRead || hasCreate {
			r := max(0, readTok)
			c := max(0, createTok)
			promptTokens = inputKeyVal + r + c
			cache = chatCacheUsage{
				ReadTokens:     r,
				CreationTokens: c,
				HasRead:        hasRead,
				HasCreation:    hasCreate,
				PromptRef:      promptTokens,
				HasPromptRef:   true,
			}
			return promptTokens, compTokens, cache
		}
		return inputKeyVal, compTokens, chatCacheUsage{}
	}

	// 未携带 prompt_tokens / input_tokens，但可能只携带缓存分项与 total_tokens 等信息，交由调用方结合上下文核验。
	if hasRead || hasCreate {
		cache = chatCacheUsage{
			ReadTokens:     max(0, readTok),
			CreationTokens: max(0, createTok),
			HasRead:        hasRead,
			HasCreation:    hasCreate,
		}
	}
	return -1, compTokens, cache
}

// buildAnthropicUsageMap 依据 Anthropic 计量规范构造客户端可见的 usage 对象：
// 当上游明确报告且与总输入一致的缓存分项存在时，将总输入拆分为未缓存 input_tokens、cache_read_input_tokens 与 cache_creation_input_tokens，
// 确保三者之和严格等于总输入词元；无有效缓存分项时保持原有两字段结构。
func buildAnthropicUsageMap(totalPrompt, outputTokens int, cache chatCacheUsage) map[string]any {
	totalPrompt = max(0, totalPrompt)
	outputTokens = max(0, outputTokens)
	if cache.validForTotalPrompt(totalPrompt) {
		uncached := totalPrompt - cache.ReadTokens - cache.CreationTokens
		out := map[string]any{
			"input_tokens":  uncached,
			"output_tokens": outputTokens,
		}
		if cache.ReadTokens > 0 {
			out["cache_read_input_tokens"] = cache.ReadTokens
		}
		if cache.CreationTokens > 0 {
			out["cache_creation_input_tokens"] = cache.CreationTokens
		}
		return out
	}
	return map[string]any{
		"input_tokens":  totalPrompt,
		"output_tokens": outputTokens,
	}
}

// streamUsageTracker 统一 OpenAI 与 Anthropic 双协议流式用量合并与回退估算：
// 1）保留上游在流尾（之后再无输出帧）明确返回的精确值（含精确 0 与精确正值）；
// 2）若上游在中途帧上报了 completion_tokens（不论为 0 或正值），但后续帧仍继续吐出新文本/思考/工具增量
//    且流尾未给出更新的最终用量（lastOutputFrame > compObservedFrame），绝不把陈旧中途值当最终用量，
//    保留已观测下界并与输出字符估算取非递减最大估算值，同时记录用量来源语义；
// 3）统一追踪上游明确报告且与总输入一致的缓存读写分项，供 Anthropic 流式 usage 细分透出。
type streamUsageTracker struct {
	prompt                 int
	comp                   int
	hasDirectPrompt        bool
	hasDirectComp          bool
	hasResolvedPrompt      bool
	hasResolvedComp        bool
	compObservedFrame      int
	lastOutputFrame        int
	compSource             string // "provider_final" | "estimated_after_stale_midstream" | "estimated_missing"
	observedCompLowerBound int
	cache                  chatCacheUsage
}

func newStreamUsageTracker(initialPrompt int) streamUsageTracker {
	return streamUsageTracker{
		prompt: initialPrompt,
		comp:   -1,
	}
}

func (u *streamUsageTracker) markOutput(frameSeq int) {
	if frameSeq > u.lastOutputFrame {
		u.lastOutputFrame = frameSeq
	}
}

func (u *streamUsageTracker) observe(usage map[string]any, frameSeq int) {
	if usage == nil {
		return
	}
	pt, ct, cache := reportedChatTotalAndCache(usage)
	total := reportedTokenCount(usage, "total_tokens")
	if pt >= 0 {
		u.prompt = pt
		u.hasDirectPrompt = true
		u.hasResolvedPrompt = true
		if cache.hasAny() && cache.validForTotalPrompt(pt) {
			u.cache = cache
		} else if cache.hasAny() {
			// 本帧携带了与本帧总输入矛盾的脏缓存分项，丢弃旧缓存分项避免错误拆分。
			u.cache = chatCacheUsage{}
		} else if u.cache.HasPromptRef && u.cache.PromptRef != pt {
			// 新帧更新了总输入但未提供新缓存分项，清空不再匹配的旧分项。
			u.cache = chatCacheUsage{}
		}
	}
	if ct >= 0 {
		// 对累计输出词元保持非递减，防止上游乱序/尾帧陈旧低值覆写先前已观测的更高下界。
		if !u.hasDirectComp || ct >= u.comp {
			u.comp = ct
			u.hasDirectComp = true
			u.hasResolvedComp = true
			u.compObservedFrame = frameSeq
		}
	}
	if ct < 0 && total >= 0 && u.hasResolvedPrompt && total >= u.prompt {
		derived := total - u.prompt
		// 累计推导值同样保持非递减：只要此前已解析出更高输出词元（无论直接实报还是推导），绝不允许后续较低推导覆写下界。
		if !u.hasResolvedComp || derived >= u.comp {
			u.comp = derived
			u.hasResolvedComp = true
			u.compObservedFrame = frameSeq
		}
	} else if pt < 0 && total >= 0 && u.hasResolvedComp && total >= u.comp {
		derived := total - u.comp
		if !u.hasResolvedPrompt || derived > u.prompt {
			u.prompt = derived
			u.hasResolvedPrompt = true
			if u.cache.HasPromptRef && u.cache.PromptRef != derived {
				u.cache = chatCacheUsage{}
			}
		}
	}
	// 若本帧未重复传 prompt_tokens 但提供了缓存分项，且此前已解析出可信总输入，按已知总输入校核后保存。
	if pt < 0 && cache.hasAny() && u.hasResolvedPrompt && u.prompt >= 0 {
		if cache.ReadTokens >= 0 && cache.CreationTokens >= 0 && cache.ReadTokens+cache.CreationTokens <= u.prompt {
			cache.PromptRef = u.prompt
			cache.HasPromptRef = true
			u.cache = cache
		} else {
			u.cache = chatCacheUsage{}
		}
	}
}

// observedReportedCounts 仅返回上游明确上报过的可信用量（绝不混入本地估算），用于首包前 502/取消日志归因。
func (u *streamUsageTracker) observedReportedCounts() (prompt int, comp int, ok bool) {
	if !u.hasResolvedPrompt && !u.hasResolvedComp {
		return 0, 0, false
	}
	if u.hasResolvedPrompt && u.prompt > 0 {
		prompt = u.prompt
	}
	if u.hasResolvedComp && u.comp > 0 {
		comp = u.comp
	}
	return prompt, comp, true
}

// resolveDetailed 返回汇总后的输入/输出词元、输出用量来源标记及已观测下界。
func (u *streamUsageTracker) resolveDetailed(origPayload map[string]any, accRunes int) (prompt int, comp int, source string, lowerBound int) {
	prompt = u.prompt
	if !u.hasResolvedPrompt && prompt < 0 {
		prompt = estimateChatPromptTokens(origPayload)
	}
	comp = u.comp
	staleMidStream := u.hasResolvedComp && accRunes > 0 && u.lastOutputFrame > u.compObservedFrame
	switch {
	case !u.hasResolvedComp || comp < 0:
		source = "estimated_missing"
		if accRunes > 0 {
			comp = max(1, (accRunes+2)/3)
		} else {
			comp = 0
		}
	case staleMidStream:
		// 中途出现 completion_tokens（包括 0 与正值）后仍有后续输出且未收到新终态 usage：
		// 保留已观测值作为可信下界，并与当前累计输出字符估算取较大值。
		source = "estimated_after_stale_midstream"
		lowerBound = max(0, comp)
		est := max(1, (accRunes+2)/3)
		comp = max(lowerBound, est)
	default:
		source = "provider_final"
		lowerBound = max(0, comp)
	}
	u.compSource = source
	u.observedCompLowerBound = lowerBound
	return max(0, prompt), max(0, comp), source, lowerBound
}

// resolveWithCache 返回总输入、总输出与经总量一致性校验后的可信缓存分项。
func (u *streamUsageTracker) resolveWithCache(origPayload map[string]any, accRunes int) (prompt int, comp int, cache chatCacheUsage) {
	prompt, comp, _, _ = u.resolveDetailed(origPayload, accRunes)
	if u.hasResolvedPrompt && u.cache.validForTotalPrompt(prompt) {
		cache = u.cache
	}
	return prompt, comp, cache
}

func (u *streamUsageTracker) resolve(origPayload map[string]any, accRunes int) (int, int) {
	prompt, comp, _, _ := u.resolveDetailed(origPayload, accRunes)
	return prompt, comp
}

// unaryChatUsageDetail 保存非流式对话响应的总输入、总输出以及经一致性校验的缓存读写分项。
type unaryChatUsageDetail struct {
	PromptTokens     int
	CompletionTokens int
	Cache            chatCacheUsage
}

// reportedUnaryChatUsage 仅提取非流式响应中上游明确报告的可信用量，不执行回退估算（供 502 拒绝前保留已知统计）。
func reportedUnaryChatUsage(response map[string]any) (int, int) {
	if response == nil {
		return 0, 0
	}
	usage, _ := response["usage"].(map[string]any)
	if usage == nil {
		return 0, 0
	}
	prompt, output, _ := reportedChatTotalAndCache(usage)
	if prompt >= 0 && output >= 0 {
		return prompt, output
	}
	total := reportedTokenCount(usage, "total_tokens")
	switch {
	case prompt >= 0 && total >= prompt:
		return prompt, total - prompt
	case output >= 0 && total >= output:
		return total - output, output
	}
	return max(0, prompt), max(0, output)
}

func unaryChatUsageDetailed(request, response map[string]any) unaryChatUsageDetail {
	usage, _ := response["usage"].(map[string]any)
	prompt, output, cache := reportedChatTotalAndCache(usage)
	if prompt >= 0 && output >= 0 {
		if !cache.validForTotalPrompt(prompt) {
			cache = chatCacheUsage{}
		}
		return unaryChatUsageDetail{PromptTokens: prompt, CompletionTokens: output, Cache: cache}
	}
	total := reportedTokenCount(usage, "total_tokens")
	switch {
	case prompt >= 0 && total >= prompt:
		if !cache.validForTotalPrompt(prompt) {
			cache = chatCacheUsage{}
		}
		return unaryChatUsageDetail{PromptTokens: prompt, CompletionTokens: total - prompt, Cache: cache}
	case output >= 0 && total >= output:
		derivedPrompt := total - output
		if cache.hasAny() && cache.ReadTokens >= 0 && cache.CreationTokens >= 0 && cache.ReadTokens+cache.CreationTokens <= derivedPrompt {
			cache.PromptRef = derivedPrompt
			cache.HasPromptRef = true
		} else {
			cache = chatCacheUsage{}
		}
		return unaryChatUsageDetail{PromptTokens: derivedPrompt, CompletionTokens: output, Cache: cache}
	}
	hasReportedPrompt := prompt >= 0
	if prompt < 0 {
		prompt = estimateChatPromptTokens(request)
		cache = chatCacheUsage{}
	} else if !cache.validForTotalPrompt(prompt) {
		cache = chatCacheUsage{}
	}
	if !hasReportedPrompt {
		cache = chatCacheUsage{}
	}
	if output < 0 {
		output = estimateChatOutputTokens(response)
	}
	return unaryChatUsageDetail{PromptTokens: prompt, CompletionTokens: output, Cache: cache}
}

func unaryChatUsage(request, response map[string]any) (int, int) {
	detail := unaryChatUsageDetailed(request, response)
	return detail.PromptTokens, detail.CompletionTokens
}

func estimateChatOutputTokens(response map[string]any) int {
	runes := 0
	countText := func(value any) {
		s, _ := value.(string)
		runes += utf8.RuneCountInString(strings.TrimSpace(s))
	}
	countFunction := func(value any) {
		f, _ := value.(map[string]any)
		countText(f["name"])
		countText(f["arguments"])
	}
	choices, _ := response["choices"].([]any)
	for _, item := range choices {
		choice, _ := item.(map[string]any)
		msg, _ := choice["message"].(map[string]any)
		// 解码时已将 reasoning 与 reasoning_content 镜像，只计算一次。
		countText(msg["reasoning_content"])
		countText(msg["refusal"])
		if parts, ok := msg["content"].([]any); ok {
			for _, part := range parts {
				p, _ := part.(map[string]any)
				countText(p["text"])
			}
		} else {
			countText(msg["content"])
		}
		countFunction(msg["function_call"])
		tools, _ := msg["tool_calls"].([]any)
		for _, tool := range tools {
			t, _ := tool.(map[string]any)
			countFunction(t["function"])
		}
	}
	return (runes + 2) / 3
}
