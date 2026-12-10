// 本文件验证第 7 轮启动态部署后台巡检器 ProbeStartingDeploymentsOnce 的分布式互斥锁防重轰炸保护。
package recipes

import (
	"context"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestProbeStartingDeploymentsOnceRespectsDistLock(t *testing.T) {
	svc, store, _, _, execStub, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()

	now := core.UTCNowISO()
	insertTestNode(t, store, "node-watch-1", "G4-Watch", "G4-Blackwell-96GB", 96, 195, "live", now)
	_, err := store.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status, params_json,
	model_name, gateway_protocol, mode, created_at
) VALUES ('dep-watch-1', 'vllm-minimax-h3', 'MiniMax-H3', 'node-watch-1', 'G4-Watch', 'starting', '{"port":8000}', 'MiniMaxAI/MiniMax-H3', 'openai-chat', 'live', ?)`,
		now)
	if err != nil {
		t.Fatalf("写入启动态部署记录失败: %v", err)
	}

	// 1. 模拟另一 worker 副本已持有 recipes:starting_watcher 分布式锁：本副本必须直接跳过零远端探针调用。
	release, acquired, err := svc.nodeLocks.TryLock(ctx, "recipes:starting_watcher", 30*time.Second)
	if err != nil || !acquired {
		t.Fatalf("预占巡检分布式锁失败: acquired=%v err=%v", acquired, err)
	}
	if probed := svc.ProbeStartingDeploymentsOnce(ctx); probed != 0 {
		t.Fatalf("锁被占用时本副本应跳过巡检返回 0，实际返回 %d", probed)
	}
	if len(execStub.calls) != 0 {
		t.Fatalf("锁被占用时严禁发起任何远端 SSH 探针，实际调用了 %d 次", len(execStub.calls))
	}

	// 2. 释放分布式锁后再次巡检：必须正常执行远端探针并返回 1。
	release()
	if probed := svc.ProbeStartingDeploymentsOnce(ctx); probed != 1 {
		t.Fatalf("锁释放后巡检应正常探测 1 条启动态部署，实际 %d", probed)
	}
	if len(execStub.calls) == 0 {
		t.Fatal("锁释放后应真实调用远端执行器探针")
	}
}
