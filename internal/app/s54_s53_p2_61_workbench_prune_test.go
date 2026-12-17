package app

import (
	"context"
	"errors"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54S53P261StorageMaintenancePrunesWorkbenchOrphans 验证 S53-P2-61（X3-03 强类型直调升级）：
// 周期存储维护协程（runStorageMaintenanceOnce）在分布式锁内直接强类型调用真实 a.Workbench.PruneOrphanExecutions，
// 定期清理已物理删除算力节点的孤儿工作台执行历史，并在 Workbench 为空或上下文取消时安全返回。
func TestS54S53P261StorageMaintenancePrunesWorkbenchOrphans(t *testing.T) {
	t.Run("runStorageMaintenanceOnce直接调用真实Application.Workbench清理孤儿执行历史", func(t *testing.T) {
		ctx := t.Context()
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		now := core.UTCNowISO()
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES ('node-s54-alive', '在线节点', 'colab', 'L4-24GB', 24, 150, 0, 'running', 'simulation', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO workbench_executions (id, node_id, language, code, exit_code, stdout, stderr, duration_ms, mode, created_at)
			VALUES
				('exec-s54-orphan-1', 'node-s54-gone', 'python', 'print(1)', 0, '', '', 5, 'simulation', ?),
				('exec-s54-orphan-2', 'node-s54-gone', 'python', 'print(2)', 0, '', '', 5, 'simulation', ?),
				('exec-s54-alive-1', 'node-s54-alive', 'python', 'print(3)', 0, '', '', 5, 'simulation', ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}

		if ok := a.runStorageMaintenanceOnce(ctx); !ok {
			t.Fatal("单轮存储维护未能获取维护锁")
		}
		var orphanCnt, aliveCnt int
		if err := a.Store.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM workbench_executions WHERE node_id = 'node-s54-gone'`).Scan(&orphanCnt); err != nil {
			t.Fatal(err)
		}
		if err := a.Store.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM workbench_executions WHERE node_id = 'node-s54-alive'`).Scan(&aliveCnt); err != nil {
			t.Fatal(err)
		}
		if orphanCnt != 0 || aliveCnt != 1 {
			t.Fatalf("孤儿执行历史清理不符预期：期望 orphan=0 alive=1，实际 orphan=%d alive=%d", orphanCnt, aliveCnt)
		}
	})

	t.Run("Workbench为空或上下文已取消时安全返回", func(t *testing.T) {
		var nilApp *Application
		if err := nilApp.pruneWorkbenchOrphans(t.Context()); err != nil {
			t.Fatalf("nil Application 应安全返回 nil，实际：%v", err)
		}
		emptyApp := &Application{}
		if err := emptyApp.pruneWorkbenchOrphans(t.Context()); err != nil {
			t.Fatalf("Workbench 为 nil 时应安全返回 nil，实际：%v", err)
		}
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := emptyApp.pruneWorkbenchOrphans(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("上下文已取消时应返回 context.Canceled，实际：%v", err)
		}
	})
}
