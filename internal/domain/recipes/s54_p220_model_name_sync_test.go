package recipes

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P220PatchModelRepoSyncsModelNameWorkflow 验证使用 model_name 键的自定义配方
// 局部编辑 model_repo 时同步更新 workflow_json.model_name 与 extracted_params 默认值，
// 使 resolveModelName 与显存预检保持一致。
func TestS54P220PatchModelRepoSyncsModelNameWorkflow(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()

	imported, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name:            "使用model_name的自定义配方",
		Category:        "llm",
		DefaultGPU:      "L4",
		EstimatedVRAMGB: 14,
		EstimatedDiskGB: 24,
		ModelRepo:       "Org/Old-8B",
		ParamsB:         8,
		DefaultQuant:    "bf16",
		WorkflowJSON: map[string]any{
			"engine":        "vllm",
			"model_name":    "Org/Old-8B",
			"quantization":  "bf16",
			"max_model_len": 8192,
			"port":          8000,
			"service_port":  8000,
		},
	}, "admin")
	if err != nil {
		t.Fatalf("导入配方失败: %v", err)
	}

	nextRepo := "Org/New-8B"
	updated, err := svc.UpdateCustomRecipe(ctx, imported.ID, RecipePatchRequest{
		ModelRepo: &nextRepo,
	}, "admin")
	if err != nil {
		t.Fatalf("局部编辑 model_repo 失败: %v", err)
	}

	if got := toString(updated.WorkflowJSON["model_name"]); got != nextRepo {
		t.Errorf("workflow_json.model_name 期望 %s，实际 %q", nextRepo, got)
	}
	if got := resolveModelName(updated, mergeRecipeParams(updated, nil)); got != nextRepo {
		t.Errorf("resolveModelName 期望 %s，实际 %q", nextRepo, got)
	}
	var paramVal string
	for _, p := range updated.ExtractedParams {
		if p["key"] == "model_name" {
			paramVal = toString(p["default"])
		}
	}
	if paramVal != nextRepo {
		t.Errorf("extracted_params.model_name 默认值期望 %s，实际 %q", nextRepo, paramVal)
	}
}
