package recipes

import (
	"errors"
	"testing"
)

// TestS54P246AdaptT4ForceOverrideDoesNotDowngradeNativeFP8Repo 验证在 T4 显卡上强制部署/重配
// 原生 FP8 或 NVFP4 预量化仓库时（force=true），不得穿透进入动态降级分支将 quantization 改写为 bitsandbytes；
// 未强制覆写时（force=false）仍返回 ErrBadRequest 拦截；非原生预量化仓库动态 fp8 仍正常降级为 bitsandbytes。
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

	// 1. force=false 时应返回 ErrBadRequest 拦截
	paramsBlock := map[string]any{"quantization": "fp8"}
	if _, err := adaptT4Precision("T4", recFP8, paramsBlock, false); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("未强制覆写时原生 FP8 上 T4 应返回 ErrBadRequest，实际 %v", err)
	}

	// 2. force=true 时放行且严禁把 quantization 改写成 bitsandbytes，也不得产生降级日志
	paramsForce := map[string]any{"quantization": "fp8"}
	note, err := adaptT4Precision("T4", recFP8, paramsForce, true)
	if err != nil {
		t.Fatalf("强制覆写原生 FP8 上 T4 不应报错，实际 %v", err)
	}
	if got := toString(paramsForce["quantization"]); got != "fp8" {
		t.Errorf("强制覆写原生 FP8 时 quantization 应保持 fp8，实际被改写为 %q (note=%q)", got, note)
	}
	if note != "" {
		t.Errorf("强制覆写原生 FP8 不应输出动态降级日志，实际 %q", note)
	}

	// 3. 对照：普通非原生预量化仓在 T4 上选动态 fp8 仍应自动降级为 bitsandbytes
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
	dynNote, err := adaptT4Precision("T4", recPlain, paramsDyn, false)
	if err != nil {
		t.Fatalf("普通模型动态 fp8 上 T4 自动降级不应报错: %v", err)
	}
	if got := toString(paramsDyn["quantization"]); got != "bitsandbytes" || dynNote == "" {
		t.Errorf("普通模型动态 fp8 上 T4 应自动降级为 bitsandbytes 并记录提示，实际 quant=%q note=%q", got, dynNote)
	}
}
