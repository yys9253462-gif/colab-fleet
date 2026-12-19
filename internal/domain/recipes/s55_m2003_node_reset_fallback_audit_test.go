package recipes

import (
	"errors"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// TestS55M2003ResetNodeRollbackWritesFailedAuditAndJoinsSettleErr 验证 M20-03：
// 远端重置清杀进程完成并输出完成标记后，若单笔原子事务回滚进入兜底或冲突出口：
// 1) 兜底 settleGPUChange 成功出口必须落盘 status='failed' 的 pool.node_reset 审计并调 onNodeReset；
// 2) 兜底 settleGPUChange 也失败时必须落盘 status='failed' 审计并用 errors.Join 保留 settleErr；
// 3) ErrConflict 出口同样必须落盘 status='failed' 的 pool.node_reset 审计。
func TestS55M2003ResetNodeRollbackWritesFailedAuditAndJoinsSettleErr(t *testing.T) {
	ctx := t.Context()

	t.Run("遥测列写库失败走兜底结算成功仍须落盘失败审计", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		nodeID := "node-m2003-fallback-ok"
		insertTestNode(t, store, nodeID, "重置卡A", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())

		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &nodeID}, "", "admin")
		if err != nil {
			t.Fatalf("前置部署失败: %v", err)
		}
		if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = 74, vram_used_observed = 1 WHERE id = ?`, nodeID); err != nil {
			t.Fatalf("预置显存占用失败: %v", err)
		}
		// 仅拦截带 vram_used_observed=1 的单笔重置更新；兜底 settleGPUChange 只更新 gpu_revision，可正常提交。
		if _, err := store.SQL.ExecContext(ctx, `
CREATE TRIGGER s55_m2003_fail_telemetry_only
BEFORE UPDATE OF vram_used_gb ON pool_nodes
WHEN NEW.vram_used_observed = 1
BEGIN
	SELECT RAISE(ABORT, 'primary telemetry write failed');
END`); err != nil {
			t.Fatalf("创建遥测失败触发器失败: %v", err)
		}

		var resetHookCalls []string
		svc.SetOnNodeReset(func(id string) { resetHookCalls = append(resetHookCalls, id) })
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			return "__NEXUS_RESET_KILLED__:2\n__NEXUS_RESET_REMAINING__:0\n__NEXUS_RESET_GPU__:0, 98304\n" + runtimes.NodeResetDoneMarker + "\n", "", 0, nil
		})

		_, resetErr := svc.ResetNode(ctx, nodeID, NodeResetRequest{}, "admin")
		if resetErr == nil || !strings.Contains(resetErr.Error(), "primary telemetry write failed") {
			t.Fatalf("期望返回显存回写失败错误，实际: %v", resetErr)
		}
		if len(resetHookCalls) != 1 || resetHookCalls[0] != nodeID {
			t.Errorf("兜底停服成功后应调 onNodeReset(%q)，实际=%v", nodeID, resetHookCalls)
		}
		var depStatus string
		if err := store.Reader().QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id=?`, dep.ID).Scan(&depStatus); err != nil || depStatus != "stopped" {
			t.Fatalf("兜底停服后部署应为 stopped，实际 status=%q err=%v", depStatus, err)
		}
		var vramUsed float64
		var vramObserved bool
		if err := store.Reader().QueryRowContext(ctx, `SELECT vram_used_gb, vram_used_observed FROM pool_nodes WHERE id=?`, nodeID).Scan(&vramUsed, &vramObserved); err != nil {
			t.Fatalf("查询兜底后显存字段失败: %v", err)
		}
		if vramUsed != 0 || vramObserved {
			t.Errorf("兜底停服成功后应清零陈旧显存占用，实际 vram_used_gb=%.2f observed=%v", vramUsed, vramObserved)
		}
		var detail string
		if err := store.Reader().QueryRowContext(ctx, `SELECT detail FROM audit_logs WHERE action='pool.node_reset' AND resource=? AND status='failed' ORDER BY created_at DESC LIMIT 1`, nodeID).Scan(&detail); err != nil {
			t.Fatalf("兜底结算成功出口缺少 status='failed' 的 pool.node_reset 审计日志: %v", err)
		}
		if !strings.Contains(detail, "primary telemetry write failed") {
			t.Errorf("失败审计日志应记录失败原因，实际: %q", detail)
		}
	})

	t.Run("单笔事务与兜底结算双双失败时保留settleErr并写失败审计", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		nodeID := "node-m2003-fallback-fail"
		insertTestNode(t, store, nodeID, "重置卡B", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())

		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &nodeID}, "", "admin"); err != nil {
			t.Fatalf("前置部署失败: %v", err)
		}
		// 单笔事务更新 vram_used_observed=1 时触发主错；兜底 settleGPUChange 仅改 gpu_revision（vram_used_observed=0）时触发兜底错。
		if _, err := store.SQL.ExecContext(ctx, `
CREATE TRIGGER s55_m2003_fail_primary
BEFORE UPDATE OF gpu_revision ON pool_nodes
WHEN NEW.vram_used_observed = 1
BEGIN
	SELECT RAISE(ABORT, 'primary tx write boom');
END;
CREATE TRIGGER s55_m2003_fail_fallback
BEFORE UPDATE OF gpu_revision ON pool_nodes
WHEN NEW.vram_used_observed = 0
BEGIN
	SELECT RAISE(ABORT, 'fallback settle boom');
END;`); err != nil {
			t.Fatalf("创建双失败触发器失败: %v", err)
		}

		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			return "__NEXUS_RESET_KILLED__:3\n__NEXUS_RESET_REMAINING__:0\n__NEXUS_RESET_GPU__:0, 98304\n" + runtimes.NodeResetDoneMarker + "\n", "", 0, nil
		})

		_, resetErr := svc.ResetNode(ctx, nodeID, NodeResetRequest{}, "admin")
		if resetErr == nil {
			t.Fatalf("双失败时 ResetNode 必须返回错误")
		}
		if !strings.Contains(resetErr.Error(), "primary tx write boom") {
			t.Errorf("返回错误应包含主事务错误，实际: %v", resetErr)
		}
		if !strings.Contains(resetErr.Error(), "fallback settle boom") {
			t.Errorf("返回错误不得丢弃兜底 settleErr，实际: %v", resetErr)
		}
		var detail string
		if err := store.Reader().QueryRowContext(ctx, `SELECT detail FROM audit_logs WHERE action='pool.node_reset' AND resource=? AND status='failed' ORDER BY id DESC LIMIT 1`, nodeID).Scan(&detail); err != nil {
			t.Fatalf("兜底失败出口缺少 status='failed' 的 pool.node_reset 审计日志: %v", err)
		}
		if !strings.Contains(detail, "fallback settle boom") {
			t.Errorf("失败审计应包含兜底错误原因，实际: %q", detail)
		}
	})

	t.Run("远端已清杀后节点离线触发ErrConflict同样写入失败审计", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		nodeID := "node-m2003-conflict"
		insertTestNode(t, store, nodeID, "重置卡C", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())

		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &nodeID}, "", "admin"); err != nil {
			t.Fatalf("前置部署失败: %v", err)
		}
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			// 模拟远端清杀进程后，节点在本地回写前并发下线
			if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped' WHERE id=?`, nodeID); err != nil {
				t.Errorf("模拟节点下线失败: %v", err)
			}
			return "__NEXUS_RESET_KILLED__:1\n__NEXUS_RESET_REMAINING__:0\n__NEXUS_RESET_GPU__:0, 98304\n" + runtimes.NodeResetDoneMarker + "\n", "", 0, nil
		})

		_, resetErr := svc.ResetNode(ctx, nodeID, NodeResetRequest{}, "admin")
		if !errors.Is(resetErr, ErrConflict) {
			t.Fatalf("节点并发下线应返回 ErrConflict，实际: %v", resetErr)
		}
		var detail string
		if err := store.Reader().QueryRowContext(ctx, `SELECT detail FROM audit_logs WHERE action='pool.node_reset' AND resource=? AND status='failed' ORDER BY id DESC LIMIT 1`, nodeID).Scan(&detail); err != nil {
			t.Fatalf("ErrConflict 出口缺少 status='failed' 的 pool.node_reset 审计日志: %v", err)
		}
	})
}
