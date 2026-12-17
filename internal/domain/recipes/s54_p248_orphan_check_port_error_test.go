package recipes

import (
	"fmt"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P248OrphanCleanupCheckNodePortErrorNotSwallowed 验证实时模式远端已启动但写库事务失败后，
// 孤儿回收前 checkNodePort 返回非空错误时不得静默吞掉，必须拼入返回错误（含「未回收端口」）
// 并落盘 status="failed" 的孤儿清理审计日志。
func TestS54P248OrphanCleanupCheckNodePortErrorNotSwallowed(t *testing.T) {
	t.Run("替换部署写库失败且端口核对失败时返回提示并记failed审计", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		ctx := t.Context()
		nodeID := "node-p248-deploy"
		insertTestNode(t, store, nodeID, "回滚测试卡", "L4", 24, 195, "live", core.UTCNowISO())

		rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "P248回滚配方",
			Category:        "llm",
			DefaultGPU:      "L4",
			EstimatedVRAMGB: 10,
			EstimatedDiskGB: 20,
			ModelRepo:       "Qwen/Qwen3-8B",
			WorkflowJSON:    map[string]any{"engine": "vllm", "model_id": "Qwen/Qwen3-8B", "port": 8000},
		}, "admin")
		if err != nil {
			t.Fatalf("导入配方失败: %v", err)
		}

		// 先在 8000 端口部署一条活跃部署
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: rec.ID, NodeID: &nodeID}, "https://panel.test", "admin"); err != nil {
			t.Fatalf("首次部署失败: %v", err)
		}

		// 替换部署：在远端启动脚本返回 0 前触发库写异常，并阻止旧部署回写 stopped 使 checkNodePort 报端口冲突
		injected := false
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			if !injected && (strings.Contains(cmd, "vllm") || strings.Contains(cmd, "MODEL_ID")) {
				injected = true
				if _, tErr := store.SQL.Exec(`CREATE TRIGGER p248_block_dep_insert BEFORE INSERT ON recipe_deployments BEGIN SELECT RAISE(ABORT, 'simulated insert failure'); END`); tErr != nil {
					t.Errorf("创建插入触发器失败: %v", tErr)
				}
				if _, tErr := store.SQL.Exec(`CREATE TRIGGER p248_block_dep_stop BEFORE UPDATE OF status ON recipe_deployments BEGIN SELECT RAISE(ABORT, 'simulated stop failure'); END`); tErr != nil {
					t.Errorf("创建停服触发器失败: %v", tErr)
				}
			}
			return "ok", "", 0, nil
		})

		_, err = svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID:        rec.ID,
			NodeID:          &nodeID,
			ReplaceExisting: true,
		}, "https://panel.test", "admin")
		if err == nil {
			t.Fatalf("写库失败后应返回错误")
		}
		if !strings.Contains(err.Error(), "未回收端口") {
			t.Errorf("DeployRecipe 写库失败且 checkNodePort 报错时应包含「未回收端口」提示，实际: %v", err)
		}
		var failedAudits int
		if qErr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='recipe.deploy_orphan_cleanup' AND status='failed'`).Scan(&failedAudits); qErr != nil {
			t.Fatalf("查询审计日志失败: %v", qErr)
		}
		if failedAudits == 0 {
			t.Errorf("DeployRecipe 写库失败且 checkNodePort 报错时应写入 status='failed' 的 recipe.deploy_orphan_cleanup 审计日志")
		}
	})

	t.Run("原地重配写库失败且端口核对失败时返回提示并记failed审计", func(t *testing.T) {
		svc, store, _, _, _, dep := tuningFixture(t)
		ctx := t.Context()
		depPort := resolveDeploymentPort(dep.Params, nil, derefString(dep.AccessURL), dep.TuningProtocol)

		injectedReload := false
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			if !injectedReload {
				injectedReload = true
				// 在远端重载脚本返回 0 前，先在同端口插入另一活跃部署使 checkNodePort(dep.ID, port) 返回冲突，再制造写库失败
				if _, tErr := store.SQL.Exec(`
INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, params_json, access_url, logs_json, model_name, gateway_protocol, mode, created_at)
VALUES ('dep-p248-peer', ?, '并发占位', ?, '演练卡', 'running', ?, ?, '[]', ?, ?, 'live', ?)`,
					dep.RecipeID, dep.NodeID, fmt.Sprintf(`{"port":%d}`, depPort), fmt.Sprintf("http://127.0.0.1:%d", depPort), dep.ModelName, dep.TuningProtocol, core.UTCNowISO()); tErr != nil {
					t.Errorf("插入同端口并发占位部署失败: %v", tErr)
				}
				if _, tErr := store.SQL.Exec(`CREATE TRIGGER p248_block_reload_insert BEFORE INSERT ON recipe_deployments BEGIN SELECT RAISE(ABORT, 'simulated reload insert failure'); END`); tErr != nil {
					t.Errorf("创建重载插入触发器失败: %v", tErr)
				}
			}
			return "ok", "", 0, nil
		})

		_, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
			Params:        map[string]any{"steps": 32},
			ForceOverride: true,
		}, "https://panel.test", "admin")
		if err == nil {
			t.Fatalf("重载写库失败应返回错误")
		}
		if !strings.Contains(err.Error(), "未回收端口") {
			t.Errorf("ReconfigureDeployment 写库失败且 checkNodePort 报错时应包含「未回收端口」提示，实际: %v", err)
		}
		var failedAudits int
		if qErr := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='deployment.reconfigure_orphan_cleanup' AND status='failed'`).Scan(&failedAudits); qErr != nil {
			t.Fatalf("查询审计日志失败: %v", qErr)
		}
		if failedAudits == 0 {
			t.Errorf("ReconfigureDeployment 写库失败且 checkNodePort 报错时应写入 status='failed' 的 deployment.reconfigure_orphan_cleanup 审计日志")
		}
	})
}
