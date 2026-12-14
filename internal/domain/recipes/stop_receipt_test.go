package recipes

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

func runningStopFixture(t *testing.T, ports ...int) (*Service, *db.Store, []RecipeDeploymentOut) {
	t.Helper()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	node := "node-stop-receipt"
	insertTestNode(t, store, node, "停服测试", "G4", 96, 236, "live", core.UTCNowISO())
	var deps []RecipeDeploymentOut
	for _, port := range ports {
		dep, err := svc.DeployRecipe(context.Background(), RecipeDeployRequest{RecipeID: "model-voxcpm2",
			NodeID: &node, Params: map[string]any{"port": port}}, "", "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status = 'running' WHERE id = ?", dep.ID); err != nil {
			t.Fatal(err)
		}
		deps = append(deps, dep)
	}
	return svc, store, deps
}

func stopAuditCount(t *testing.T, store *db.Store, id string) int {
	t.Helper()
	var count int
	if err := store.Reader().QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action='deployment.stop' AND resource=? AND status='ok'", id).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestDeploymentStopPersistsRemoteReceiptAfterDisconnect(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name := "各自的专属密钥"
		if shared {
			name = "另一活跃部署仍使用同一密钥"
		}
		t.Run(name, func(t *testing.T) {
			svc, store, deps := runningStopFixture(t, 9011, 9012)
			if shared {
				if _, err := store.SQL.Exec("UPDATE recipe_deployments SET api_key_id=(SELECT api_key_id FROM recipe_deployments WHERE id=?) WHERE id=?", deps[0].ID, deps[1].ID); err != nil {
					t.Fatal(err)
				}
			}
			ctx, disconnect := context.WithCancel(context.Background())
			defer disconnect()
			command, err := runtimes.RenderPortCleanup(9011)
			if err != nil {
				t.Fatal(err)
			}
			cleanups := 0
			svc.executor = cleanupExecutorFunc(func(got string) (string, string, int, error) {
				if got != command {
					t.Fatal("下发的清理命令使用了其他部署的端口")
				}
				cleanups++
				disconnect()
				return "", "", 0, nil
			})
			result, err := svc.StopDeployment(ctx, deps[0].ID, "test")
			if err != nil || !result.OK || result.AlreadyStopped || result.DisabledRoutesCount != 1 {
				t.Errorf("显卡已确认停服，未记录正常停止：ok=%t，已停=%t，路由=%d，错误=%v", result.OK, result.AlreadyStopped, result.DisabledRoutesCount, err)
			}
			for i, dep := range deps {
				var status string
				var enabled int
				if err := store.Reader().QueryRow(`SELECT d.status,k.enabled FROM recipe_deployments d JOIN gateway_keys k ON k.id=d.api_key_id WHERE d.id=?`, dep.ID).Scan(&status, &enabled); err != nil {
					t.Fatal(err)
				}
				wantStatus, wantEnabled := "running", 1
				if i == 0 {
					wantStatus = "stopped"
					if !shared {
						wantEnabled = 0
					}
				}
				if status != wantStatus || enabled != wantEnabled {
					t.Errorf("部署 %d 状态和密钥=%s/%d，期望 %s/%d", i+1, status, enabled, wantStatus, wantEnabled)
				}
			}
			if got := stopAuditCount(t, store, deps[0].ID); got != 1 {
				t.Errorf("回执确认后停服审计应为 1 条，实际 %d", got)
			}
			again, err := svc.StopDeployment(context.Background(), deps[0].ID, "test")
			if err != nil || !again.AlreadyStopped || cleanups != 1 || stopAuditCount(t, store, deps[0].ID) != 1 {
				t.Errorf("重试应幂等，实际已停=%t，清理=%d 次，错误=%v", again.AlreadyStopped, cleanups, err)
			}
		})
	}
}

func TestDeploymentStopLateReceiptAfterNodeSettlement(t *testing.T) {
	for _, prune := range []bool{false, true} {
		name := "节点结算已停服"
		if prune {
			name = "结算后已清理历史"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			svc, store, deps := runningStopFixture(t, 9011)
			dep := deps[0]
			if _, err := store.SQL.Exec("UPDATE recipe_deployments SET created_at=? WHERE id=?", time.Now().UTC().AddDate(0, -2, 0).Format(time.RFC3339), dep.ID); err != nil {
				t.Fatal(err)
			}
			svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
				tx, err := store.SQL.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if _, err := pool.CascadeStopNodeDeploymentsInTx(ctx, tx, dep.NodeID, "节点已结束", core.UTCNowISO()); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if prune {
					res, err := svc.PruneDeployments(ctx, 30, "test")
					if err != nil || res.DeletedCount != 1 {
						t.Fatalf("清理已停的历史部署：数量 %d，错误 %v", res.DeletedCount, err)
					}
				}
				return "", "", 0, nil
			})
			result, err := svc.StopDeployment(ctx, dep.ID, "test")
			if prune {
				if !errors.Is(err, ErrNotFound) {
					t.Errorf("历史已清理，应返回不存在，实际 %v", err)
				}
			} else if err != nil || !result.AlreadyStopped || result.DisabledRoutesCount != 0 {
				t.Errorf("结算已完成停服，实际已停=%t，路由=%d，错误=%v", result.AlreadyStopped, result.DisabledRoutesCount, err)
			}
			if count := stopAuditCount(t, store, dep.ID); count != 0 {
				t.Errorf("迟到回执为另一次操作已清理的部署新增了 %d 条停服成功审计", count)
			}
		})
	}
}

func TestR35SimulatedStopAfterNodeRemoval(t *testing.T) {
	s, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	_, err := store.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,node_name,status,mode,model_name,created_at)
 VALUES('orphan-sim','fixture','演练配方','gone','已移除节点','running','simulation','演练模型',CURRENT_TIMESTAMP)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		out, err := s.StopDeployment(t.Context(), "orphan-sim", "test")
		if err != nil || !out.OK || out.AlreadyStopped != (i == 1) {
			t.Fatalf("第%d次演练停服结果 %v %v", i+1, out, err)
		}
	}
}
