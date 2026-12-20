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
// 1）保留上游在流尾（之后再无输出帧）明确返回的精确 0；
// 2）若上游仅在中间帧报 completion_tokens:0 占位，而后续帧又实际吐出了新文本/工具（lastOutputFrame > compObservedFrame），自动回退字符估算。
type streamUsageTracker struct {
	prompt            int
	comp              int
	hasDirectPrompt   bool
	hasDirectComp     bool
	hasResolvedPrompt bool
	hasResolvedComp   bool
	compObservedFrame int
	lastOutputFrame   int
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
		u.comp = ct
		u.hasDirectComp = true
		u.hasResolvedComp = true
		u.compObservedFrame = frameSeq
	}
	if ct < 0 && total >= 0 && u.hasResolvedPrompt && total >= u.prompt {
		derived := total - u.prompt
		if !u.hasDirectComp || derived > u.comp {
			u.comp = derived
			u.hasResolvedComp = true
			u.compObservedFrame = frameSeq
		}
	} else if pt < 0 && total >= 0 && u.hasResolvedComp && total >= u.comp {
		derived := total - u.comp
		if !u.hasDirectPrompt || derived > u.prompt {
			u.prompt = derived
			u.hasResolvedPrompt = true
		}
	}
}

func (u *streamUsageTracker) resolve(origPayload map[string]any, accRunes int) (int, int) {
	prompt := u.prompt
	if !u.hasResolvedPrompt && prompt < 0 {
		prompt = estimateChatPromptTokens(origPayload)
	}
	comp := u.comp
	staleMidStreamZero := u.hasResolvedComp && comp == 0 && accRunes > 0 && u.lastOutputFrame > u.compObservedFrame
	if !u.hasResolvedComp || comp < 0 || staleMidStreamZero {
		if accRunes > 0 {
			comp = max(1, (accRunes+2)/3)
		} else {
			comp = 0
		}
	}
	return max(0, prompt), max(0, comp)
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
