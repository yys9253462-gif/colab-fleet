package recipes

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P249ResetNodePartialTimeoutCallsOnNodeResetAndWritesAudit 验证实时模式节点重置在
// 杀完推理进程（__NEXUS_RESET_KILLED__ > 0）后于清缓存阶段超时失败时，在停服部署并回收密钥后
// 立即补调 onNodeReset 清缓存并记录 status="failed" 的 pool.node_reset 审计日志。
func TestS54P249ResetNodePartialTimeoutCallsOnNodeResetAndWritesAudit(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	ctx := t.Context()
	nodeID := "node-p249-timeout"
	insertTestNode(t, store, nodeID, "重置超时卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())

	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", NodeID: &nodeID}, "", "admin")
	if err != nil {
		t.Fatalf("部署前置模型失败: %v", err)
	}

	var resetHookCalls []string
	svc.SetOnNodeReset(func(id string) {
		resetHookCalls = append(resetHookCalls, id)
	})
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		// 模拟已杀掉 2 个推理进程，但在清理大权重缓存阶段超过 90 秒超时且未输出完成标记
		return "__NEXUS_RESET_KILLED__:2\n正在清理缓存...\n", "clear cache timeout", -1, context.DeadlineExceeded
	})

	_, resetErr := svc.ResetNode(ctx, nodeID, NodeResetRequest{ClearCache: true}, "admin")
	if resetErr == nil {
		t.Fatalf("远端清缓存超时时 ResetNode 应返回错误")
	}

	// 1. 部署应已停服、专属密钥已停用
	var status string
	var keyEnabled int
	if err := store.Reader().QueryRowContext(ctx, `SELECT d.status, COALESCE(k.enabled,0) FROM recipe_deployments d LEFT JOIN gateway_keys k ON k.id=d.api_key_id WHERE d.id=?`, dep.ID).Scan(&status, &keyEnabled); err != nil {
		t.Fatalf("查询部署与密钥状态失败: %v", err)
	}
	if status != "stopped" || keyEnabled != 0 {
		t.Fatalf("杀进程后超时应已停服部署并停用密钥: status=%s keyEnabled=%d", status, keyEnabled)
	}

	// 2. 必须补调 onNodeReset 清除算力池 5 分钟观测缓存与隧道缓存
	if len(resetHookCalls) != 1 || resetHookCalls[0] != nodeID {
		t.Errorf("杀进程后超时回写停服成功时应补调 onNodeReset(%q)，实际调用=%v", nodeID, resetHookCalls)
	}

	// 3. 必须落盘 status="failed" 的 pool.node_reset 审计日志，载明已杀进程数、下线部署数与原因
	var auditDetail string
	qErr := store.Reader().QueryRowContext(ctx, `SELECT detail FROM audit_logs WHERE action='pool.node_reset' AND resource=? AND status='failed' ORDER BY id DESC LIMIT 1`, nodeID).Scan(&auditDetail)
	if qErr != nil {
		t.Fatalf("缺少 status='failed' 的 pool.node_reset 审计日志: %v", qErr)
	}
	if !strings.Contains(auditDetail, "2") || !strings.Contains(auditDetail, "1") {
		t.Errorf("失败审计日志应载明已杀进程数(2)与下线部署数(1)，实际: %q", auditDetail)
	}
}
