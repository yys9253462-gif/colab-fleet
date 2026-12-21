package recipes

import (
	"errors"
	"testing"
)

// TestS54P246AdaptT4ForceOverrideDoesNotDowngradeNativeFP8Repo 已随 S68 架构门禁升级同步更新：
// 1）T4/V100 等算力 < sm_80 显卡部署原生 FP8 或动态 FP8 均触发硬件架构硬拦截（ErrBadRequest），且绝不允许 force=true 绕过；
// 2）彻底删除已废弃的 bitsandbytes 自动降级分支，严禁把 quantization 改写为 bitsandbytes；
// 3）对照：L4-24GB（sm_89）对原生 FP8 与动态 FP8 正常放行。
func TestS54P246AdaptT4ForceOverrideDoesNotDowngradeNativeFP8Repo(t *testing.T) {
	recFP8 := RecipeOut{
		ID:           "rec-native-fp8",
		Name:         "原生FP8模型",
		Category:     "llm",
		ModelRepo:    "Qwen/Qwen3-32B-FP8",
		DefaultQuant: "fp8",
		WorkflowJSON: map[string]any{
			"engine":       "vllm",
			"model_id":     "Qwen/Qwen3-32B-FP8",
			"quantization": "fp8",
		},
	}

	// 1. 原生 FP8 在 T4 上无论是否强制覆写均硬拦截且不篡改参数
	for _, force := range []bool{false, true} {
		params := map[string]any{"quantization": "fp8"}
		note, err := adaptGPUArchitecture("T4-16GB", recFP8, params, force)
		if !errors.Is(err, ErrBadRequest) {
			t.Fatalf("原生 FP8 上 T4 (force=%v) 应返回 ErrBadRequest，实际 %v", force, err)
		}
		if got := toString(params["quantization"]); got != "fp8" || note != "" {
			t.Errorf("原生 FP8 拦截不得改写 quantization 或输出降级日志：quant=%q note=%q", got, note)
		}
	}

	// 2. 动态 FP8 在 T4 上不再降级 bitsandbytes，同样硬拦截
	recPlain := RecipeOut{
		ID:           "rec-plain",
		Name:         "普通模型",
		Category:     "llm",
		ModelRepo:    "Qwen/Qwen3-8B",
		DefaultQuant: "bf16",
		WorkflowJSON: map[string]any{
			"engine":       "vllm",
			"model_id":     "Qwen/Qwen3-8B",
			"quantization": "fp8",
		},
	}
	paramsDyn := map[string]any{"quantization": "fp8"}
	if _, err := adaptGPUArchitecture("T4-16GB", recPlain, paramsDyn, false); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("普通模型动态 fp8 上 T4 应硬拦截 ErrBadRequest，实际 %v", err)
	}
	if got := toString(paramsDyn["quantization"]); got == "bitsandbytes" {
		t.Errorf("已删除废弃 bitsandbytes 降级分支，不得改写为 bitsandbytes")
	}

	// 3. 对照：L4-24GB (sm_89) 正常放行
	if _, err := adaptGPUArchitecture("L4-24GB", recFP8, map[string]any{"quantization": "fp8"}, false); err != nil {
		t.Fatalf("L4-24GB 应放行原生 FP8，实际 %v", err)
	}
}
