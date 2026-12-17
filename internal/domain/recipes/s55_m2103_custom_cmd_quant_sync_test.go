package recipes

import (
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS55M2103PatchCustomCommandCrossEngineQuantSync 验证 M21-03：
//  1. 真实 vLLM 配方（仅含 quantization，不含 quant_tag）局部编辑同时传入含 {quant_tag} 的自定义 start_command
//     与 default_quant='Q6_K' 时，不再因原缺键静默退出，应写入 workflow_json.quant_tag、补齐 extracted_params，
//     并使显存估算与启动脚本渲染同步生效（不残余字面量 {quant_tag}）；
//  2. 反向场景：真实 GGUF 配方（仅含 quant_tag）切含 {quantization} 的自定义命令同改 default_quant='fp8' 亦正常补齐；
//  3. 仅改 start_command 引入新量化占位符且 default_quant 已有对应值未变更时，同样补齐缺失的占位符键值。
func TestS55M2103PatchCustomCommandCrossEngineQuantSync(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()

	t.Run("真实vLLM克隆配方切含quant_tag自定义命令并改default_quant", func(t *testing.T) {
		cloned, err := svc.CloneRecipe(ctx, "model-qwen36-27b", "admin")
		if err != nil {
			t.Fatalf("克隆内置 vLLM 配方失败: %v", err)
		}
		if _, exists := cloned.Recipe.WorkflowJSON["quant_tag"]; exists {
			t.Fatalf("前置断言失败：真实内置 vLLM 配方不应预埋 quant_tag")
		}

		customCmd := "llama-server --model {model_id} --quant {quant_tag} --port {port}"
		nextQuant := "Q6_K"
		updated, err := svc.UpdateCustomRecipe(ctx, cloned.Recipe.ID, RecipePatchRequest{
			StartCommand: &customCmd,
			DefaultQuant: &nextQuant,
		}, "admin")
		if err != nil {
			t.Fatalf("局部编辑同改 start_command 与 default_quant 失败: %v", err)
		}
		if got := toString(updated.WorkflowJSON["quant_tag"]); got != "Q6_K" {
			t.Errorf("workflow_json.quant_tag 期望 Q6_K，实际 %q", got)
		}
		foundParam := false
		for _, p := range updated.ExtractedParams {
			if p["key"] == "quant_tag" {
				foundParam = true
				if def := toString(p["default"]); def != "Q6_K" {
					t.Errorf("extracted_params.quant_tag default 期望 Q6_K，实际 %q", def)
				}
			}
		}
		if !foundParam {
			t.Errorf("extracted_params 应自动补齐 quant_tag 参数条目")
		}
		if _, memQuant := recipeMemoryDefaults(updated); memQuant != "Q6_K" {
			t.Errorf("显存预检默认量化期望 Q6_K，实际 %q", memQuant)
		}
		script, err := RenderDeployScript(updated, mergeRecipeParams(updated, nil), "https://huggingface.co")
		if err != nil {
			t.Fatalf("渲染自定义启动脚本失败: %v", err)
		}
		if strings.Contains(script, "{quant_tag}") || !strings.Contains(script, "--quant Q6_K") {
			t.Errorf("自定义启动脚本应将 {quant_tag} 替换为 Q6_K，不应残余字面量占位符:\n%s", script)
		}
	})

	t.Run("真实GGUF配方切含quantization自定义命令并改default_quant", func(t *testing.T) {
		imported, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "真实GGUF转自定义vLLM",
			Category:        "llm",
			DefaultGPU:      "L4",
			EstimatedVRAMGB: 14,
			EstimatedDiskGB: 20,
			ModelRepo:       "org/Demo-8B",
			ParamsB:         8,
			DefaultQuant:    "Q4_K_M",
			WorkflowJSON: map[string]any{
				"engine":       "llama-server",
				"model_id":     "org/Demo-8B",
				"quant_tag":    "Q4_K_M",
				"ctx_size":     16384,
				"port":         8000,
				"service_port": 8000,
			},
		}, "admin")
		if err != nil {
			t.Fatalf("导入真实 GGUF 配方失败: %v", err)
		}
		customCmd := "vllm serve {model_id} --quantization {quantization} --port {port}"
		nextQuant := "fp8"
		updated, err := svc.UpdateCustomRecipe(ctx, imported.ID, RecipePatchRequest{
			StartCommand: &customCmd,
			DefaultQuant: &nextQuant,
		}, "admin")
		if err != nil {
			t.Fatalf("GGUF 切自定义 vLLM 命令失败: %v", err)
		}
		if got := toString(updated.WorkflowJSON["quantization"]); got != "fp8" {
			t.Errorf("workflow_json.quantization 期望 fp8，实际 %q", got)
		}
		script, err := RenderDeployScript(updated, mergeRecipeParams(updated, nil), "https://huggingface.co")
		if err != nil {
			t.Fatalf("渲染脚本失败: %v", err)
		}
		if strings.Contains(script, "{quantization}") || !strings.Contains(script, "--quantization fp8") {
			t.Errorf("启动脚本应将 {quantization} 替换为 fp8:\n%s", script)
		}
	})

	t.Run("仅改start_command引入新占位符且default_quant未变时补齐缺失键", func(t *testing.T) {
		imported, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "仅改命令补齐quant_tag",
			Category:        "llm",
			DefaultGPU:      "L4",
			EstimatedVRAMGB: 14,
			EstimatedDiskGB: 20,
			ModelRepo:       "org/Demo-GGUF",
			ParamsB:         8,
			DefaultQuant:    "Q6_K",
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
		updated, err := svc.UpdateCustomRecipe(ctx, imported.ID, RecipePatchRequest{
			StartCommand: &customCmd,
		}, "admin")
		if err != nil {
			t.Fatalf("仅更新 start_command 失败: %v", err)
		}
		if got := toString(updated.WorkflowJSON["quant_tag"]); got != "Q6_K" {
			t.Errorf("workflow_json.quant_tag 期望 Q6_K，实际 %q", got)
		}
	})
}
