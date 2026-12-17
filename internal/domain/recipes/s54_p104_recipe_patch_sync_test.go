package recipes

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P104PatchRecipeQuantSyncAndCommandOrder 覆盖 P1-04 全部四个同步缺陷：
// 1) 无 options 的 GGUF 自定义配方改 default_quant 不回写 quant_tag；
// 2) 无 options 的 vLLM 自定义配方改 default_quant=fp16 被篡改为 bf16；
// 3) 克隆内置 vLLM 配方改跨旧 options 的标准量化（如 awq）失步且陈旧 options 未清理；
// 4) 同时改 start_command 与 default_quant 时执行顺序倒置导致 quantKey 判错。
func TestS54P104PatchRecipeQuantSyncAndCommandOrder(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()

	t.Run("无选项GGUF改默认精度写回quant_tag", func(t *testing.T) {
		imported, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "自定义GGUF配方",
			Category:        "llm",
			DefaultGPU:      "L4",
			EstimatedVRAMGB: 10,
			EstimatedDiskGB: 16,
			ModelRepo:       "bartowski/Qwen3-8B-GGUF",
			ParamsB:         8,
			DefaultQuant:    "Q4_K_M",
			WorkflowJSON: map[string]any{
				"engine":       "llama-server",
				"model_id":     "bartowski/Qwen3-8B-GGUF",
				"quant_tag":    "Q4_K_M",
				"ctx_size":     16384,
				"port":         8000,
				"service_port": 8000,
			},
		}, "admin")
		if err != nil {
			t.Fatalf("导入 GGUF 配方失败: %v", err)
		}
		nextQuant := "Q8_0"
		updated, err := svc.UpdateCustomRecipe(ctx, imported.ID, RecipePatchRequest{
			DefaultQuant: &nextQuant,
		}, "admin")
		if err != nil {
			t.Fatalf("更新 GGUF 默认精度失败: %v", err)
		}
		if got := toString(updated.WorkflowJSON["quant_tag"]); got != "Q8_0" {
			t.Errorf("workflow_json.quant_tag 期望 Q8_0，实际 %q", got)
		}
		if _, memQuant := recipeMemoryDefaults(updated); memQuant != "Q8_0" {
			t.Errorf("显存估算默认量化期望 Q8_0，实际 %q", memQuant)
		}
	})

	t.Run("无选项vLLM改fp16保持fp16且int4映bitsandbytes", func(t *testing.T) {
		imported, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "自定义vLLM配方",
			Category:        "llm",
			DefaultGPU:      "L4",
			EstimatedVRAMGB: 16,
			EstimatedDiskGB: 24,
			ModelRepo:       "Qwen/Qwen3-8B",
			ParamsB:         8,
			DefaultQuant:    "bf16",
			WorkflowJSON: map[string]any{
				"engine":        "vllm",
				"model_id":      "Qwen/Qwen3-8B",
				"quantization":  "bf16",
				"max_model_len": 16384,
				"port":          8000,
				"service_port":  8000,
			},
		}, "admin")
		if err != nil {
			t.Fatalf("导入 vLLM 配方失败: %v", err)
		}
		fp16 := "fp16"
		updated, err := svc.UpdateCustomRecipe(ctx, imported.ID, RecipePatchRequest{
			DefaultQuant: &fp16,
		}, "admin")
		if err != nil {
			t.Fatalf("更新 vLLM 为 fp16 失败: %v", err)
		}
		if got := toString(updated.WorkflowJSON["quantization"]); got != "fp16" {
			t.Errorf("workflow_json.quantization 期望 fp16，实际 %q", got)
		}
		if _, memQuant := recipeMemoryDefaults(updated); memQuant != "fp16" {
			t.Errorf("显存估算默认量化期望 fp16，实际 %q", memQuant)
		}
		int4 := "int4"
		updated2, err := svc.UpdateCustomRecipe(ctx, imported.ID, RecipePatchRequest{
			DefaultQuant: &int4,
		}, "admin")
		if err != nil {
			t.Fatalf("更新 vLLM 为 int4 失败: %v", err)
		}
		if got := toString(updated2.WorkflowJSON["quantization"]); got != "bitsandbytes" {
			t.Errorf("int4 应规范映射为 bitsandbytes，实际 %q", got)
		}
	})

	t.Run("克隆内置vLLM切跨选项标准量化awq并清理换仓陈旧options", func(t *testing.T) {
		cloned, err := svc.CloneRecipe(ctx, "model-qwen36-27b", "admin")
		if err != nil {
			t.Fatalf("克隆内置配方失败: %v", err)
		}
		newRepo := "Qwen/Qwen3-32B-AWQ"
		awq := "awq"
		updated, err := svc.UpdateCustomRecipe(ctx, cloned.Recipe.ID, RecipePatchRequest{
			ModelRepo:    &newRepo,
			DefaultQuant: &awq,
		}, "admin")
		if err != nil {
			t.Fatalf("克隆配方换仓并切 awq 失败: %v", err)
		}
		if got := toString(updated.WorkflowJSON["quantization"]); got != "awq" {
			t.Errorf("workflow_json.quantization 期望 awq，实际 %q", got)
		}
		if _, memQuant := recipeMemoryDefaults(updated); memQuant != "awq" {
			t.Errorf("显存估算默认量化期望 awq，实际 %q", memQuant)
		}
		for _, p := range updated.ExtractedParams {
			if p["key"] == "quantization" {
				if _, hasOldOpts := p["options"]; hasOldOpts {
					t.Errorf("换仓切换非旧列表量化后应清理陈旧 options，实际保留 %v", p["options"])
				}
			}
		}

		// 不换仓仅改标准量化同样不能静默丢失
		cloned2, err := svc.CloneRecipe(ctx, "model-qwen36-27b", "admin")
		if err != nil {
			t.Fatalf("二次克隆失败: %v", err)
		}
		gptq := "gptq"
		updated2, err := svc.UpdateCustomRecipe(ctx, cloned2.Recipe.ID, RecipePatchRequest{
			DefaultQuant: &gptq,
		}, "admin")
		if err != nil {
			t.Fatalf("克隆配方单改 gptq 失败: %v", err)
		}
		if got := toString(updated2.WorkflowJSON["quantization"]); got != "gptq" {
			t.Errorf("单改标准量化 gptq 时 workflow_json.quantization 期望 gptq，实际 %q", got)
		}
	})

	t.Run("同改start_command与default_quant按新命令决定quantKey", func(t *testing.T) {
		imported, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "同改命令与精度配方",
			Category:        "llm",
			DefaultGPU:      "L4",
			EstimatedVRAMGB: 14,
			EstimatedDiskGB: 24,
			ModelRepo:       "org/Demo-GGUF",
			ParamsB:         8,
			DefaultQuant:    "bf16",
			WorkflowJSON: map[string]any{
				"engine":       "vllm",
				"model_id":     "org/Demo-GGUF",
				"quantization": "bf16",
				"port":         8000,
				"service_port": 8000,
			},
		}, "admin")
		if err != nil {
			t.Fatalf("导入配方失败: %v", err)
		}
		customCmd := "llama-server --model {model_id} --quant {quant_tag} --port {port}"
		nextQuant := "Q6_K"
		updated, err := svc.UpdateCustomRecipe(ctx, imported.ID, RecipePatchRequest{
			StartCommand: &customCmd,
			DefaultQuant: &nextQuant,
		}, "admin")
		if err != nil {
			t.Fatalf("同改 start_command 与 default_quant 失败: %v", err)
		}
		if got := toString(updated.WorkflowJSON["quant_tag"]); got != "Q6_K" {
			t.Errorf("同改含 {quant_tag} 的自定义启动命令后 workflow_json.quant_tag 期望 Q6_K，实际 %q", got)
		}
		if _, memQuant := recipeMemoryDefaults(updated); memQuant != "Q6_K" {
			t.Errorf("同改含 {quant_tag} 的自定义启动命令后显存估算量化期望 Q6_K，实际 %q", memQuant)
		}
	})
}
