package recipes

import (
	"slices"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
)

// TestS54P208DeriveTuningParamMetaUsesActualModelName 验证 deriveTuningParamMeta
// 判断原生预量化仓时优先以实际运行模型名 out.ModelName 为准（而非原配方 rec.ModelRepo），
// 且实际模型异于原配方仓库时不沿用旧 rec.DefaultQuant。
func TestS54P208DeriveTuningParamMetaUsesActualModelName(t *testing.T) {
	t.Run("普通vLLM配方覆盖model_id为原生NVFP4仓时禁止暴露动态量化档位", func(t *testing.T) {
		rec := RecipeOut{
			ID:           "rec-plain-vllm",
			Category:     "llm",
			ModelRepo:    "Qwen/Qwen3-8B",
			DefaultQuant: "bf16",
			WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "Qwen/Qwen3-8B"},
		}
		out := RecipeDeploymentOut{
			EngineType:     string(catalog.EngineVLLM),
			TuningProtocol: string(catalog.ProtocolChat),
			ModelName:      "nvidia/Qwen3-32B-NVFP4",
		}
		deriveTuningParamMeta(&out, rec)
		if len(out.AvailableQuantOptions) != 0 {
			t.Errorf("实际运行原生 NVFP4 仓时不应暴露动态量化选项，实际 %v", out.AvailableQuantOptions)
		}
	})

	t.Run("原生FP8配方覆盖model_id为普通模型时应正常暴露动态量化档位", func(t *testing.T) {
		rec := RecipeOut{
			ID:           "rec-fp8-vllm",
			Category:     "llm",
			ModelRepo:    "Qwen/Qwen3-32B-FP8",
			DefaultQuant: "fp8",
			WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "Qwen/Qwen3-32B-FP8"},
		}
		out := RecipeDeploymentOut{
			EngineType:     string(catalog.EngineVLLM),
			TuningProtocol: string(catalog.ProtocolChat),
			ModelName:      "Qwen/Qwen3-8B",
		}
		deriveTuningParamMeta(&out, rec)
		want := []string{"bf16", "fp8", "bitsandbytes"}
		if !slices.Equal(out.AvailableQuantOptions, want) {
			t.Errorf("覆盖为普通模型后动态量化选项期望 %v，实际 %v", want, out.AvailableQuantOptions)
		}
	})
}
