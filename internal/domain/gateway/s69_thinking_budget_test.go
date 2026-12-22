package gateway

import (
	"strings"
	"testing"
)

func TestS69ZeroThinkingBudgetTokensInjectionAndDefaultQualityGuard(t *testing.T) {
	const museModel = "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF"
	const qwenGGUF = "Qwen/Qwen3-32B-GGUF"

	t.Run("Muse默认无参数保持medium零降质且不注入reasoning_budget_tokens=0", func(t *testing.T) {
		p := map[string]any{
			"model":    museModel,
			"messages": []any{map[string]any{"role": "user", "content": "写一个快速排序"}},
		}
		ApplyTuningToChatPayloadWithEngine(p, &RuntimeTuning{ThinkingMode: "auto"}, "llama-server")
		if p["reasoning_effort"] != "medium" {
			t.Fatalf("默认未关思考时应保持 reasoning_effort=medium 零降质，实际 %+v", p)
		}
		if _, hasBudget := p["reasoning_budget_tokens"]; hasBudget {
			t.Fatalf("默认未关思考时绝不能误注 reasoning_budget_tokens：%+v", p)
		}
	})

	t.Run("Muse显式关闭思考统一注入reasoning_budget_tokens=0实现1.3秒真正零思考秒回", func(t *testing.T) {
		cases := []struct {
			name    string
			payload map[string]any
			tuning  *RuntimeTuning
		}{
			{
				name:    "热调thinking_mode=off",
				payload: map[string]any{"model": museModel, "messages": []any{map[string]any{"role": "user", "content": "你好"}}},
				tuning:  &RuntimeTuning{ThinkingMode: "off"},
			},
			{
				name:    "顶层enable_thinking=false",
				payload: map[string]any{"model": museModel, "enable_thinking": false, "messages": []any{map[string]any{"role": "user", "content": "你好"}}},
				tuning:  &RuntimeTuning{ThinkingMode: "auto"},
			},
			{
				name:    "ctk.enable_thinking=false",
				payload: map[string]any{"model": museModel, "chat_template_kwargs": map[string]any{"enable_thinking": false}, "messages": []any{map[string]any{"role": "user", "content": "你好"}}},
				tuning:  &RuntimeTuning{ThinkingMode: "auto"},
			},
			{
				name:    "顶层reasoning_effort=none",
				payload: map[string]any{"model": museModel, "reasoning_effort": "none", "messages": []any{map[string]any{"role": "user", "content": "你好"}}},
				tuning:  &RuntimeTuning{ThinkingMode: "auto"},
			},
			{
				name:    "Anthropic风格thinking.disabled",
				payload: map[string]any{"model": museModel, "thinking": map[string]any{"type": "disabled"}, "messages": []any{map[string]any{"role": "user", "content": "你好"}}},
				tuning:  &RuntimeTuning{ThinkingMode: "auto"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ApplyTuningToChatPayloadWithEngine(tc.payload, tc.tuning, "llama-server")
				if tc.payload["reasoning_budget_tokens"] != 0 {
					t.Fatalf("%s 应注入 reasoning_budget_tokens=0 实现零思考秒回，实际 %+v", tc.name, tc.payload)
				}
				if tc.payload["reasoning_effort"] != "low" {
					t.Fatalf("%s 应保持安全档位 reasoning_effort=low，实际 %+v", tc.name, tc.payload)
				}
				if ctk, ok := tc.payload["chat_template_kwargs"].(map[string]any); ok {
					if re, _ := ctk["reasoning_effort"].(string); strings.EqualFold(re, "none") {
						t.Fatalf("%s 严禁残留 chat_template_kwargs.reasoning_effort=none", tc.name)
					}
				}
			})
		}
	})

	t.Run("通用llama-server模型关闭思考同步注入reasoning_budget_tokens=0而vLLM不乱注", func(t *testing.T) {
		pLlama := map[string]any{
			"model":           qwenGGUF,
			"enable_thinking": false,
			"messages":        []any{map[string]any{"role": "user", "content": "1+1=?"}},
		}
		ApplyTuningToChatPayloadWithEngine(pLlama, &RuntimeTuning{ThinkingMode: "auto"}, "llama-server")
		if pLlama["reasoning_budget_tokens"] != 0 {
			t.Fatalf("llama-server 通用推理模型关思考应注入 reasoning_budget_tokens=0，实际 %+v", pLlama)
		}

		pVLLM := map[string]any{
			"model":           "Qwen/Qwen3-32B",
			"enable_thinking": false,
			"messages":        []any{map[string]any{"role": "user", "content": "1+1=?"}},
		}
		ApplyTuningToChatPayloadWithEngine(pVLLM, &RuntimeTuning{ThinkingMode: "auto"}, "vllm")
		if _, exists := pVLLM["reasoning_budget_tokens"]; exists {
			t.Fatalf("vLLM 引擎在未传预算时不应凭空注入 reasoning_budget_tokens：%+v", pVLLM)
		}
	})
}
