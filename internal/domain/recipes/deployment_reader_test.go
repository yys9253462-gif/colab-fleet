package recipes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestDeploymentReadsWhileWriterIsBusy(t *testing.T) {
	svc, store, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()
	node := "read-test-node"
	insertTestNode(t, store, node, "演练节点", "G4", 96, 236, "simulation", core.UTCNowISO())
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &node}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status='starting' WHERE id=?", dep.ID); err != nil {
		t.Fatal(err)
	}
	tx, err := store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE recipe_deployments SET status='failed' WHERE id=?", dep.ID); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/api/recipes/deployments", "/api/recipes/deployments?status=starting"} {
		t.Run(path, func(t *testing.T) {
			deadline, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(deadline, http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("后台写事务期间，列表返回 HTTP %d", w.Code)
			}
			var page DeploymentListResponse
			if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			if page.FilteredTotal != 1 || page.RunningCount != 1 || page.FailedCount != 0 || len(page.Items) != 1 ||
				page.Items[0].ID != dep.ID || page.Items[0].Status != "starting" || page.Items[0].EngineType != dep.EngineType {
				t.Fatal("模型列表、配方信息或分组数量与已提交的状态不符")
			}
		})
	}
	t.Run("内部部署列表", func(t *testing.T) {
		deadline, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		items, err := svc.ListDeployments(deadline, 20, false, "")
		if err != nil || len(items) != 1 || items[0].Status != "starting" {
			t.Fatalf("未能读取已提交的部署列表：%v", err)
		}
	})
	t.Run("部署详情", func(t *testing.T) {
		deadline, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		item, err := svc.getDeploymentOut(deadline, dep.ID, "", nil)
		if err != nil || item.Status != "starting" || item.EngineType != dep.EngineType {
			t.Fatalf("未能读取已提交的部署详情和配方：%v", err)
		}
	})
}
