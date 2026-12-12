package recipes

import (
	"context"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// 重配下发失败且旧进程已清理时部署落为 failed，失败部署无法再重配，专属密钥须同时停用；
// 旧进程是否还在不确定时退回 starting，密钥保留以便巡检恢复。
func TestFailedReloadDisablesDeploymentKeyOnlyWhenFailed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		oldKilled  bool
		wantStatus string
		wantKey    int
	}{
		{"旧进程已清理", true, "failed", 0},
		{"旧进程可能仍在", false, "starting", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
			ctx := context.Background()
			insertTestNode(t, store, "node-reload", "重配卡", "G4-Blackwell-96GB", 96, 236, "live", "2026-12-09T00:00:00Z")
			dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "https://gw.example.test", "admin")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.SQL.Exec(`UPDATE recipe_deployments SET status = 'running' WHERE id = ?`, dep.ID); err != nil {
				t.Fatal(err)
			}
			svc.markDeploymentAfterFailedReload(ctx, dep.ID, tc.oldKilled, "测试")
			var status string
			var enabled int
			if err := store.SQL.QueryRow(`SELECT d.status, k.enabled FROM recipe_deployments d JOIN gateway_keys k ON k.id = d.api_key_id WHERE d.id = ?`, dep.ID).Scan(&status, &enabled); err != nil {
				t.Fatal(err)
			}
			if status != tc.wantStatus || enabled != tc.wantKey {
				t.Fatalf("部署状态 %s、密钥 enabled=%d，预期 %s、%d", status, enabled, tc.wantStatus, tc.wantKey)
			}
		})
	}
}
