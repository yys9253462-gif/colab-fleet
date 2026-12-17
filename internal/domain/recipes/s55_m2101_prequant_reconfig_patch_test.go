package recipes

import (
	"slices"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS55M2101PrequantizedRecipeClearsStaleQuantOptions 验证 M21-01：
//  1. 克隆带动态量化选项的内置 vLLM 配方后，局部编辑换仓为原生预量化仓库（无论新 default_quant 是否命中旧枚举，
//     或根本未改 default_quant），都必须清除 quantization 参数的陈旧 options；
//  2. 重配视图 deriveTuningParamMeta 只要实际运行模型是原生预量化仓（无论是否覆盖 model_id），
//     均无条件清空 AvailableQuantOptions 并将 QuantParamKey 置空；
//  3. 非预量化普通 vLLM 配方仍完整保留动态量化选项。
func TestS55M2101PrequantizedRecipeClearsStaleQuantOptions(t *testing.T) {
	ctx := t.Context()

	t.Run("局部编辑换仓为原生FP8且命中旧枚举fp8时清理陈旧options", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		insertTestNode(t, store, "node-m2101-a", "A100卡", "A100-80GB", 80, 200, "simulation", core.UTCNowISO())

		cloned, err := svc.CloneRecipe(ctx, "model-qwen36-27b", "admin")
		if err != nil {
			t.Fatalf("克隆内置配方失败: %v", err)
		}
		newRepo := "Qwen/Qwen3-32B-FP8"
		fp8 := "fp8"
		updated, err := svc.UpdateCustomRecipe(ctx, cloned.Recipe.ID, RecipePatchRequest{
			ModelRepo:    &newRepo,
			DefaultQuant: &fp8,
		}, "admin")
		if err != nil {
			t.Fatalf("局部编辑换仓为原生 FP8 失败: %v", err)
		}
		for _, p := range updated.ExtractedParams {
			if p["key"] == "quantization" {
				if _, hasOpts := p["options"]; hasOpts {
					t.Errorf("换仓为原生 FP8 且命中旧枚举 fp8 后仍残留陈旧 options: %v", p["options"])
				}
			}
		}

		nodeID := "node-m2101-a"
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: updated.ID,
			NodeID:   &nodeID,
		}, "https://panel.test", "admin")
		if err != nil {
			t.Fatalf("部署换仓后的原生 FP8 配方失败: %v", err)
		}
		if len(dep.AvailableQuantOptions) != 0 || dep.QuantParamKey != nil {
			t.Errorf("原生 FP8 配方部署视图不应暴露动态量化选项，实际 options=%v key=%v", dep.AvailableQuantOptions, dep.QuantParamKey)
		}
	})

	t.Run("局部编辑仅换仓为原生AWQ不改default_quant时清理陈旧options", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		insertTestNode(t, store, "node-m2101-b", "A100卡", "A100-80GB", 80, 200, "simulation", core.UTCNowISO())

		cloned, err := svc.CloneRecipe(ctx, "model-qwen36-27b", "admin")
		if err != nil {
			t.Fatalf("克隆内置配方失败: %v", err)
		}
		newRepo := "Qwen/Qwen3-32B-AWQ"
		updated, err := svc.UpdateCustomRecipe(ctx, cloned.Recipe.ID, RecipePatchRequest{
			ModelRepo: &newRepo,
		}, "admin")
		if err != nil {
			t.Fatalf("仅换仓为原生 AWQ 失败: %v", err)
		}
		for _, p := range updated.ExtractedParams {
			if p["key"] == "quantization" {
				if _, hasOpts := p["options"]; hasOpts {
					t.Errorf("仅换仓为原生 AWQ（未改 default_quant）后仍残留陈旧 options: %v", p["options"])
				}
			}
		}

		nodeID := "node-m2101-b"
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: updated.ID,
			NodeID:   &nodeID,
		}, "https://panel.test", "admin")
		if err != nil {
			t.Fatalf("部署换仓后的原生 AWQ 配方失败: %v", err)
		}
		if len(dep.AvailableQuantOptions) != 0 || dep.QuantParamKey != nil {
			t.Errorf("原生 AWQ 配方部署视图不应暴露动态量化选项，实际 options=%v key=%v", dep.AvailableQuantOptions, dep.QuantParamKey)
		}
	})

	t.Run("含历史陈旧options的原生预量化配方不覆写model_id时deriveTuningParamMeta无条件清除档位", func(t *testing.T) {
		rec := RecipeOut{
			ID:           "rec-stale-prequant",
			Category:     "llm",
			ModelRepo:    "Qwen/Qwen3-32B-FP8",
			DefaultQuant: "fp8",
			WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "Qwen/Qwen3-32B-FP8", "quantization": "fp8"},
			ExtractedParams: []map[string]any{
				{"key": "quantization", "type": "select", "default": "fp8", "options": []any{"bitsandbytes", "fp8", "bf16"}},
			},
		}
		out := RecipeDeploymentOut{
			EngineType:     string(catalog.EngineVLLM),
			TuningProtocol: string(catalog.ProtocolChat),
			ModelName:      "Qwen/Qwen3-32B-FP8",
		}
		deriveTuningParamMeta(&out, rec)
		if len(out.AvailableQuantOptions) != 0 || out.QuantParamKey != nil {
			t.Errorf("原生预量化仓在未覆盖 model_id 时也应清除陈旧动态量化档位，实际 options=%v key=%v", out.AvailableQuantOptions, out.QuantParamKey)
		}

		// 对照：普通非预量化配方仍完整保留动态量化选项
		plainRec := RecipeOut{
			ID:           "rec-plain-vllm",
			Category:     "llm",
			ModelRepo:    "Qwen/Qwen3-32B",
			DefaultQuant: "bitsandbytes",
			WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "Qwen/Qwen3-32B", "quantization": "bitsandbytes"},
			ExtractedParams: []map[string]any{
				{"key": "quantization", "type": "select", "default": "bitsandbytes", "options": []any{"bitsandbytes", "fp8", "bf16"}},
			},
		}
		plainOut := RecipeDeploymentOut{
			EngineType:     string(catalog.EngineVLLM),
			TuningProtocol: string(catalog.ProtocolChat),
			ModelName:      "Qwen/Qwen3-32B",
		}
		deriveTuningParamMeta(&plainOut, plainRec)
		want := []string{"bitsandbytes", "fp8", "bf16"}
		if !slices.Equal(plainOut.AvailableQuantOptions, want) || plainOut.QuantParamKey == nil || *plainOut.QuantParamKey != "quantization" {
			t.Errorf("普通非预量化配方应保留动态量化选项 %v，实际 options=%v key=%v", want, plainOut.AvailableQuantOptions, plainOut.QuantParamKey)
		}
	})
}
