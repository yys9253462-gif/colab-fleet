package recipes

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// TestS54S53P246ResetNodeAtomicTxNoSplitConflictWithKeepalive 验证节点一键重置将停服部署、回收密钥、
// 推进显卡代际与回写显存合并为单笔原子事务，并发保活心跳更新 gpu_sample_revision 时不再误报 409，
// 且必定调用 onNodeReset 并落盘 pool.node_reset 成功审计。
func TestS54S53P246ResetNodeAtomicTxNoSplitConflictWithKeepalive(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	ctx := t.Context()
	nodeID := "node-s53p246-atomic"
	insertTestNode(t, store, nodeID, "原子重置卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())

	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &nodeID}, "", "admin")
	if err != nil {
		t.Fatalf("前置部署失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = 18.5, vram_used_observed = 1 WHERE id = ?`, nodeID); err != nil {
		t.Fatalf("设置重置前已用显存失败: %v", err)
	}

	// 模拟旧代码两笔事务分裂窗口内的并发保活心跳：若仅更新 gpu_revision 而不一并更新 vram_used_gb，
	// 则立刻将 gpu_sample_revision 推前 1，验证旧代码第二笔事务会误报 409 并漏掉 onNodeReset 与审计。
	if _, err := store.SQL.ExecContext(ctx, `
CREATE TRIGGER s54_sim_keepalive_between_reset_tx
AFTER UPDATE OF gpu_revision ON pool_nodes
WHEN OLD.vram_used_gb = NEW.vram_used_gb
BEGIN
	UPDATE pool_nodes SET gpu_sample_revision = NEW.gpu_sample_revision + 1 WHERE id = NEW.id;
END`); err != nil {
		t.Fatalf("创建并发心跳模拟触发器失败: %v", err)
	}

	var resetHookCalls []string
	svc.SetOnNodeReset(func(id string) {
		resetHookCalls = append(resetHookCalls, id)
	})
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		// 顺便在远端执行期间再模拟一次并发心跳推进 gpu_sample_revision
		if _, uErr := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET gpu_sample_revision = gpu_sample_revision + 3 WHERE id = ?`, nodeID); uErr != nil {
			t.Errorf("模拟执行期并发心跳失败: %v", uErr)
		}
		return "__NEXUS_RESET_KILLED__:2\n__NEXUS_RESET_REMAINING__:0\n__NEXUS_RESET_GPU__:0, 98304\n" + runtimes.NodeResetDoneMarker + "\n", "", 0, nil
	})

	res, err := svc.ResetNode(ctx, nodeID, NodeResetRequest{}, "admin")
	if err != nil {
		t.Fatalf("单笔原子事务重置不应因并发心跳误报 409，实际报错: %v", err)
	}
	if !res.OK || res.StoppedDeployments != 1 {
		t.Fatalf("重置结果异常: %+v", res)
	}
	if len(resetHookCalls) != 1 || resetHookCalls[0] != nodeID {
		t.Errorf("重置成功后应调用 onNodeReset(%q)，实际=%v", nodeID, resetHookCalls)
	}

	var depStatus string
	var keyEnabled int
	var vramUsed float64
	var gpuRev, sampleRev int64
	if err := store.Reader().QueryRowContext(ctx, `
SELECT d.status, COALESCE(k.enabled,0), n.vram_used_gb, n.gpu_revision, n.gpu_sample_revision
FROM recipe_deployments d
LEFT JOIN gateway_keys k ON k.id = d.api_key_id
JOIN pool_nodes n ON n.id = d.node_id
WHERE d.id = ?`, dep.ID).Scan(&depStatus, &keyEnabled, &vramUsed, &gpuRev, &sampleRev); err != nil {
		t.Fatalf("查询重置后状态失败: %v", err)
	}
	if depStatus != "stopped" || keyEnabled != 0 || vramUsed != 0 || sampleRev != gpuRev {
		t.Errorf("原子重置后状态不一致: depStatus=%s keyEnabled=%d vramUsed=%.1f gpuRev=%d sampleRev=%d",
			depStatus, keyEnabled, vramUsed, gpuRev, sampleRev)
	}

	var okAudits int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='pool.node_reset' AND resource=? AND status='ok'`, nodeID).Scan(&okAudits); err != nil {
		t.Fatalf("查询成功审计失败: %v", err)
	}
	if okAudits != 1 {
		t.Errorf("应写入 1 条 status='ok' 的 pool.node_reset 审计日志，实际 %d", okAudits)
	}
}
