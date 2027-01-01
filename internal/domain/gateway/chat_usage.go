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

// streamUsageTracker 统一 OpenAI 与 Anthropic 双协议流式用量合并与回退估算：
// 1）保留上游在流尾（之后再无输出帧）明确返回的精确值（含精确 0 与精确正值）；
// 2）若上游在中途帧上报了 completion_tokens（不论为 0 或正值），但后续帧仍继续吐出新文本/思考/工具增量
//    且流尾未给出更新的最终用量（lastOutputFrame > compObservedFrame），绝不把陈旧中途值当最终用量，
//    保留已观测下界并与输出字符估算取非递减最大估算值，同时记录用量来源语义。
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
	pt, ct := reportedChatCounts(usage)
	total := reportedTokenCount(usage, "total_tokens")
	if pt >= 0 {
		u.prompt = pt
		u.hasDirectPrompt = true
		u.hasResolvedPrompt = true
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
		}
	}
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

func (u *streamUsageTracker) resolve(origPayload map[string]any, accRunes int) (int, int) {
	prompt, comp, _, _ := u.resolveDetailed(origPayload, accRunes)
	return prompt, comp
}

func unaryChatUsage(request, response map[string]any) (int, int) {
	usage, _ := response["usage"].(map[string]any)
	prompt, output := reportedChatCounts(usage)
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
	if prompt < 0 {
		prompt = estimateChatPromptTokens(request)
	}
	if output < 0 {
		output = estimateChatOutputTokens(response)
	}
	return prompt, output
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
