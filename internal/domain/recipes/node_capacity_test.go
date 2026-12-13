package recipes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestNodeVRAMPreviewMatchesDeploymentAndReload(t *testing.T) {
	ctx := context.Background()
	svc, store, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
	node := "capacity-test-card"
	insertTestNode(t, store, node, node, "A100-40GB", 40, 200, "simulation", core.UTCNowISO())
	rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{Name: "单模型占用测试", EstimatedVRAMGB: 16, Category: "audio", WorkflowJSON: map[string]any{"engine": "custom", "model_id": "example/audio"}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SQL.Exec("INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, mode, created_at) VALUES ('existing',?,?,?,'running','simulation',?)", rec.ID, rec.Name, node, core.UTCNowISO())
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SQL.Exec("UPDATE pool_nodes SET vram_used_gb=30 WHERE id=?", node)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("预检识别未归属占用", func(t *testing.T) {
		for _, tc := range []struct {
			exclude string
			want    float64
		}{{"", 30}, {"existing", 14}} {
			body := map[string]any{"recipe_id": rec.ID, "include_node_capacity": true, "reconfigure_deployment_id": tc.exclude}
			b, _ := json.Marshal(body)
			req := httptest.NewRequest(http.MethodPost, "/api/recipes/vram-matrix", strings.NewReader(string(b)))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)
			var result struct {
				Nodes []struct {
					ID       string  `json:"node_id"`
					Occupied float64 `json:"occupied_vram_gb"`
					Replace  float64 `json:"replace_occupied_vram_gb"`
				} `json:"node_capacities"`
			}
			if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &result) != nil || len(result.Nodes) != 1 {
				t.Fatalf("期望预检返回一张卡的可用额度，HTTP %d，卡数 %d", resp.Code, len(result.Nodes))
			}
			n := result.Nodes[0]
			if n.ID != node || n.Occupied != tc.want || n.Replace != 14 {
				t.Errorf("排除 %q，实际 %+v，期望占用 %.1f、替换后占用 14", tc.exclude, n, tc.want)
			}
		}
	})
	t.Run("替换不能抹掉未归属占用", func(t *testing.T) {
		if _, err := svc.selectTargetNode(ctx, rec, nil, &node, "simulation", false, true, 30, 8050); err == nil {
			t.Error("30 GB 的部署不能与 14 GB 其他占用共存于 40 GB 卡")
		}
	})
	t.Run("重配保留未归属显存", func(t *testing.T) {
		n, err := svc.loadNodeForReconfigureGuard(ctx, node, "simulation", "existing")
		if err != nil {
			t.Fatal(err)
		}
		if n.OccupiedVRAMGB != 14 {
			t.Errorf("实际保留 %.2f GB，期望 14 GB", n.OccupiedVRAMGB)
		}
	})
}

func TestBuiltinCatalogDefaultsMatchDeploymentMatrix(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	all, err := svc.ListRecipes(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var checked int
	for _, rec := range all {
		if !rec.Builtin {
			continue
		}
		checked++
		result, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: rec.ID, BatchSize: 1, ExtraOverheadGB: 2})
		if err != nil {
			t.Fatal(err)
		}
		expected := EstimateDynamicVRAMGB(rec, mergeRecipeParams(rec, nil))
		if expected <= 0 || rec.DefaultVRAMGB != expected || result.RequiredVRAMGB != expected || len(result.Tiers) != 6 {
			t.Errorf("%s 广场 %.2f GiB / 矩阵 %.2f GiB / 部署 %.2f GiB，显卡档 %d", rec.ID, rec.DefaultVRAMGB, result.RequiredVRAMGB, expected, len(result.Tiers))
		}
	}
	if checked != 54 {
		t.Errorf("校验了 %d 款内置模型，期望 54", checked)
	}
}
