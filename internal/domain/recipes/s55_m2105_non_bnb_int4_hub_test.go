package recipes

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS55M2105NonBNBINT4PrequantizedHubImportAndLaunch 验证 M21-05：
//  1. 社区导入非 bitsandbytes 的原生 -INT4 / -4bit 预量化仓库（如 AutoRound / compressed-tensors）时，
//     保留 default_quant="int4" 用于按 0.58 字节/参数估算显存，但绝不向 vLLM 注入冲突的
//     --quantization bitsandbytes --load-format bitsandbytes 与 REQUIRE_BNB=1；
//  2. 历史或手工含 workflow_json.quantization="int4" 的非 bnb 原生 -INT4 配方在渲染脚本时同样不强注 bitsandbytes；
//  3. 局部编辑换仓为非 bnb 原生 -INT4 并改 default_quant="int4" 时，不将 quantization 改写为 bitsandbytes；
//  4. 对照：真正的 bnb-4bit 仓库仍需注入 bitsandbytes 与 REQUIRE_BNB=1；GPTQ-Int4 仍走 gptq。
func TestS55M2105NonBNBINT4PrequantizedHubImportAndLaunch(t *testing.T) {
	ctx := t.Context()

	t.Run("社区导入非bnb原生INT4仓保留int4显存估算且vLLM脚本不注入bitsandbytes", func(t *testing.T) {
		svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"pipeline_tag":"text-generation","tags":["license:apache-2.0"]}`))
		}))
		defer srv.Close()
		svc.hubBaseURL = srv.URL
		svc.hubMirrorURL = srv.URL
		svc.hubClient = srv.Client()

		nonBNBRepos := []string{
			"Intel/Qwen3-14B-int4-AutoRound",
			"Qwen/Qwen2.5-14B-Instruct-Int4",
			"org/Demo-14B-4bit",
		}
		for _, repo := range nonBNBRepos {
			rec, err := svc.ImportHubModel(ctx, HubImportRequest{RepoID: repo}, "admin")
			if err != nil {
				t.Fatalf("导入 %s 失败: %v", repo, err)
			}
			if rec.DefaultQuant != "int4" {
				t.Errorf("非 bnb 原生 INT4 仓 %s default_quant 期望 int4（用于 0.58 显存估算），实际 %q", repo, rec.DefaultQuant)
			}
			if rec.EstimatedVRAMGB > 16.0 {
				t.Errorf("非 bnb 原生 INT4 仓 %s 显存估算过高: %.1f GB", repo, rec.EstimatedVRAMGB)
			}
			if q := toString(rec.WorkflowJSON["quantization"]); q != "" {
				t.Errorf("非 bnb 原生 INT4 仓 %s 的 workflow_json.quantization 不应写入 %q 以免触发 bitsandbytes", repo, q)
			}
			script, err := RenderDeployScript(rec, mergeRecipeParams(rec, nil), "https://huggingface.co")
			if err != nil {
				t.Fatalf("渲染 %s 启动脚本失败: %v", repo, err)
			}
			if strings.Contains(script, "--quantization bitsandbytes") || strings.Contains(script, "--load-format bitsandbytes") {
				t.Errorf("非 bnb 原生 INT4 仓 %s 启动脚本绝不得强注 bitsandbytes 参数", repo)
			}
			if strings.Contains(script, `REQUIRE_BNB="1"`) {
				t.Errorf("非 bnb 原生 INT4 仓 %s 启动脚本不得置 REQUIRE_BNB=1", repo)
			}
		}

		// 对照 1：真正的 bnb-4bit 仓库仍须注入 bitsandbytes 与 REQUIRE_BNB=1
		bnbRec, err := svc.ImportHubModel(ctx, HubImportRequest{RepoID: "unsloth/Qwen3-14B-bnb-4bit"}, "admin")
		if err != nil {
			t.Fatalf("导入 bnb-4bit 失败: %v", err)
		}
		bnbScript, err := RenderDeployScript(bnbRec, mergeRecipeParams(bnbRec, nil), "https://huggingface.co")
		if err != nil {
			t.Fatalf("渲染 bnb-4bit 脚本失败: %v", err)
		}
		if !strings.Contains(bnbScript, "--quantization bitsandbytes --load-format bitsandbytes") || !strings.Contains(bnbScript, `REQUIRE_BNB="1"`) {
			t.Errorf("真正的 bnb-4bit 仓库应继续注入 bitsandbytes 参数与 REQUIRE_BNB=1")
		}

		// 对照 2：GPTQ-Int4 仓库仍识别为 gptq
		gptqRec, err := svc.ImportHubModel(ctx, HubImportRequest{RepoID: "Qwen/Qwen2.5-14B-Instruct-GPTQ-Int4"}, "admin")
		if err != nil {
			t.Fatalf("导入 GPTQ-Int4 失败: %v", err)
		}
		if gptqRec.DefaultQuant != "gptq" {
			t.Errorf("GPTQ-Int4 仓库 default_quant 期望 gptq，实际 %q", gptqRec.DefaultQuant)
		}
		gptqScript, err := RenderDeployScript(gptqRec, mergeRecipeParams(gptqRec, nil), "https://huggingface.co")
		if err != nil {
			t.Fatalf("渲染 GPTQ-Int4 脚本失败: %v", err)
		}
		if !strings.Contains(gptqScript, "--quantization gptq") {
			t.Errorf("GPTQ-Int4 仓库应继续生成 --quantization gptq")
		}
	})

	t.Run("历史已写入quantization=int4的非bnb原生INT4仓在渲染脚本时自动豁免bitsandbytes", func(t *testing.T) {
		legacyRec := RecipeOut{
			ID:           "rec-legacy-int4",
			Category:     "llm",
			ModelRepo:    "Intel/Qwen3-14B-int4-AutoRound",
			ParamsB:      14,
			DefaultQuant: "int4",
			WorkflowJSON: map[string]any{
				"engine":       "vllm",
				"model_id":     "Intel/Qwen3-14B-int4-AutoRound",
				"quantization": "int4",
				"port":         8000,
			},
		}
		script, err := RenderDeployScript(legacyRec, mergeRecipeParams(legacyRec, nil), "https://huggingface.co")
		if err != nil {
			t.Fatalf("渲染历史非 bnb INT4 配方失败: %v", err)
		}
		if strings.Contains(script, "--quantization bitsandbytes") || strings.Contains(script, `REQUIRE_BNB="1"`) {
			t.Errorf("历史非 bnb 原生 INT4 配方渲染时不得注入 bitsandbytes 或 REQUIRE_BNB=1")
		}
	})

	t.Run("局部编辑换仓为非bnb原生INT4并改default_quant=int4时不改写为bitsandbytes", func(t *testing.T) {
		svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		cloned, err := svc.CloneRecipe(ctx, "model-qwen36-27b", "admin")
		if err != nil {
			t.Fatalf("克隆内置配方失败: %v", err)
		}
		newRepo := "Intel/Qwen3-14B-int4-AutoRound"
		int4 := "int4"
		updated, err := svc.UpdateCustomRecipe(ctx, cloned.Recipe.ID, RecipePatchRequest{
			ModelRepo:    &newRepo,
			DefaultQuant: &int4,
		}, "admin")
		if err != nil {
			t.Fatalf("局部编辑换仓为非 bnb INT4 失败: %v", err)
		}
		if q := toString(updated.WorkflowJSON["quantization"]); strings.EqualFold(q, "bitsandbytes") {
			t.Errorf("非 bnb 原生 INT4 仓不应将 workflow_json.quantization 改写为 bitsandbytes")
		}
		script, err := RenderDeployScript(updated, mergeRecipeParams(updated, nil), "https://huggingface.co")
		if err != nil {
			t.Fatalf("渲染编辑后的非 bnb INT4 配方失败: %v", err)
		}
		if strings.Contains(script, "--quantization bitsandbytes") || strings.Contains(script, `REQUIRE_BNB="1"`) {
			t.Errorf("局部编辑换仓为非 bnb 原生 INT4 后启动脚本不得注入 bitsandbytes")
		}
	})
}
