package gateway

import (
	"strings"
	"unicode/utf8"
)

// reportedTokenCount 保留上游明确返回的零；缺少可用整数时返回 -1。
func reportedTokenCount(usage map[string]any, keys ...string) int {
	for _, k := range keys {
		v, ok := usage[k].(float64)
		if n := int(v); ok && n >= 0 && float64(n) == v {
			return n
		}
	}
	return -1
}

func reportedChatCounts(usage map[string]any) (int, int) {
	return reportedTokenCount(usage, "prompt_tokens", "input_tokens"),
		reportedTokenCount(usage, "completion_tokens", "output_tokens")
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
