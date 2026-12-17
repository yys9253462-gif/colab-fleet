package recipes

import (
	"errors"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P221ImportCustomRecipeValidatesModelRepoAndDefaultQuant 验证 ImportCustomRecipe
// 与 UpdateCustomRecipe 对 ModelRepo（200 字节、禁控制字符）和 DefaultQuant（64 字节、禁控制字符）
// 保持一致校验，含嵌套 recipe 信封拆包与 workflow_json.model_id 回填场景。
func TestS54P221ImportCustomRecipeValidatesModelRepoAndDefaultQuant(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()

	cases := []struct {
		name string
		req  RecipeImportRequest
	}{
		{
			name: "model_repo含空字节控制字符",
			req: RecipeImportRequest{
				Name:         "脏仓库配方",
				ModelRepo:    "Qwen/\x00bad",
				DefaultQuant: "bf16",
				WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "Qwen/Valid", "port": 8000},
			},
		},
		{
			name: "default_quant含换行控制字符",
			req: RecipeImportRequest{
				Name:         "脏精度配方",
				ModelRepo:    "Qwen/Valid",
				DefaultQuant: "bf16\n--evil",
				WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "Qwen/Valid", "port": 8000},
			},
		},
		{
			name: "default_quant超64字节",
			req: RecipeImportRequest{
				Name:         "超长精度配方",
				ModelRepo:    "Qwen/Valid",
				DefaultQuant: strings.Repeat("q", 80),
				WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "Qwen/Valid", "port": 8000},
			},
		},
		{
			name: "嵌套信封model_repo超200字节",
			req: RecipeImportRequest{
				Recipe: map[string]any{
					"name":       "信封超长仓库配方",
					"model_repo": "org/" + strings.Repeat("a", 210),
					"workflow_json": map[string]any{
						"engine": "vllm", "port": 8000,
					},
				},
			},
		},
		{
			name: "workflow_json.model_id回填超200字节",
			req: RecipeImportRequest{
				Name: "回填超长仓库配方",
				WorkflowJSON: map[string]any{
					"engine":   "vllm",
					"model_id": "org/" + strings.Repeat("b", 210),
					"port":     8000,
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, err := svc.ImportCustomRecipe(ctx, tc.req, "admin")
			if err == nil {
				t.Fatalf("应拦截非法导入请求，实际成功入库 id=%s repo=%q quantLen=%d", rec.ID, rec.ModelRepo, len(rec.DefaultQuant))
			}
			if !errors.Is(err, ErrBadRequest) {
				t.Fatalf("应返回 ErrBadRequest，实际 %v", err)
			}
		})
	}
}
