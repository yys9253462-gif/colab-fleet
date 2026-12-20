package recipes

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// S53 P1-29：只改自定义配方的模型仓库或默认精度时，工作流与可调参数默认值要同步，否则部署和显存预检仍用旧值。
func TestS53PatchRecipeRepoAndQuantSyncsWorkflowDefaults(t *testing.T) {
	s, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()
	cloned, err := s.CloneRecipe(ctx, "model-qwen36-27b", "test")
	if err != nil {
		t.Fatal(err)
	}
	id := cloned.Recipe.ID
	// 编辑表单总会带回未改动的默认精度，不能因此改坏原工作流量化。
	origQuant := toString(cloned.Recipe.WorkflowJSON["quantization"])
	sameQuant := cloned.Recipe.DefaultQuant
	rec, err := s.UpdateCustomRecipe(ctx, id, RecipePatchRequest{DefaultQuant: &sameQuant}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := mergeRecipeParams(rec, nil)["quantization"]; got != origQuant {
		t.Fatalf("未改动的默认精度不应改写工作流量化（期望 %q），实际 %v", origQuant, got)
	}

	repo, quant := "Qwen/Qwen3-8B-FAKE-TEST-ONLY", "bf16"
	rec, err = s.UpdateCustomRecipe(ctx, id, RecipePatchRequest{ModelRepo: &repo, DefaultQuant: &quant}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := resolveModelName(rec, mergeRecipeParams(rec, nil)); got != repo {
		t.Errorf("部署模型应为新仓库 %s，实际 %s", repo, got)
	}
	if got := toString(rec.WorkflowJSON["model_id"]); got != repo {
		t.Errorf("工作流 model_id 应同步为新仓库，实际 %s", got)
	}
	if _, q := recipeMemoryDefaults(rec); q != "bf16" {
		t.Errorf("显存预检默认量化应为 bf16，实际 %s", q)
	}
	if got := toString(rec.WorkflowJSON["quantization"]); got != "bf16" {
		t.Errorf("工作流 quantization 应同步为 bf16，实际 %s", got)
	}
	reread, err := s.GetRecipe(ctx, id)
	if err != nil || resolveModelName(reread, mergeRecipeParams(reread, nil)) != repo {
		t.Errorf("同步结果应落库，err=%v", err)
	}

	bad := "Qwen/\x00bad"
	if _, err := s.UpdateCustomRecipe(ctx, id, RecipePatchRequest{ModelRepo: &bad}, "test"); err == nil {
		t.Error("含控制字符的模型仓库应拒绝")
	}
}
