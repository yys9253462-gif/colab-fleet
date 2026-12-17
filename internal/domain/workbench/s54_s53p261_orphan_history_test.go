package workbench

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS54S53P261PruneOrphanExecutions 验证 S53-P2-61：
// 一次性云端节点从 pool_nodes 物理删除后，workbench.Service 提供分批小事务、双库兼容的
// PruneOrphanExecutions(context.Context) (int64, error) 回收孤儿 workbench_executions，且不伤及存活节点历史。
func TestS54S53P261PruneOrphanExecutions(t *testing.T) {
	store, _, svc, _, _ := newR45TestEnv(t, core.ModeSimulation, nil)
	ctx := t.Context()

	// 1. 两个节点各自写入执行历史（node-r45-a 保留，node-r45-b 模拟停机满 72h 后物理删除）。
	for i := 0; i < 3; i++ {
		if _, err := svc.ExecCode(ctx, "node-r45-a", ExecRequest{Language: "bash", Code: fmt.Sprintf("echo alive-%d", i)}); err != nil {
			t.Fatalf("存活节点写入历史失败: %v", err)
		}
		if _, err := svc.ExecCode(ctx, "node-r45-b", ExecRequest{Language: "bash", Code: fmt.Sprintf("echo gone-%d", i)}); err != nil {
			t.Fatalf("待删节点写入历史失败: %v", err)
		}
	}

	// 模拟物理清理删除 node-r45-b。
	if _, err := store.SQL.ExecContext(ctx, `DELETE FROM pool_nodes WHERE id = ?`, "node-r45-b"); err != nil {
		t.Fatalf("模拟物理删节点失败: %v", err)
	}
	if _, err := svc.ListExecHistory(ctx, "node-r45-b", 30); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("已删节点历史应不可通过业务接口查询，实际 err=%v", err)
	}

	// 2. 通过与 app/workers.go 约定的鸭子类型接口调用 PruneOrphanExecutions。
	pruner, ok := any(svc).(interface {
		PruneOrphanExecutions(context.Context) (int64, error)
	})
	if !ok {
		t.Fatal("workbench.Service 未实现 PruneOrphanExecutions(context.Context) (int64, error) 孤儿历史回收方法")
	}

	removed, err := pruner.PruneOrphanExecutions(ctx)
	if err != nil {
		t.Fatalf("PruneOrphanExecutions 执行失败: %v", err)
	}
	if removed != 3 {
		t.Fatalf("期望回收 3 条孤儿执行历史，实际 %d", removed)
	}

	// 3. 核验孤儿行已清零，存活节点历史完整保留。
	var orphanLeft, aliveLeft int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM workbench_executions WHERE node_id = ?`, "node-r45-b").Scan(&orphanLeft); err != nil {
		t.Fatal(err)
	}
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM workbench_executions WHERE node_id = ?`, "node-r45-a").Scan(&aliveLeft); err != nil {
		t.Fatal(err)
	}
	if orphanLeft != 0 || aliveLeft != 3 {
		t.Fatalf("回收后计数异常：orphanLeft=%d(期望0) aliveLeft=%d(期望3)", orphanLeft, aliveLeft)
	}

	// 4. 重复调用幂等返回 0。
	again, err := pruner.PruneOrphanExecutions(ctx)
	if err != nil || again != 0 {
		t.Fatalf("再次调用 PruneOrphanExecutions 应幂等返回 0，实际 removed=%d err=%v", again, err)
	}

	// 5. 验证跨多批分批删除（超过单批上限 500 条时在多批小事务内全部清完）。
	now := core.UTCNowISO()
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 620; i++ {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO workbench_executions (id, node_id, language, code, exit_code, stdout, stderr, duration_ms, mode, created_at)
			 VALUES (?, 'node-deleted-batch', 'bash', 'pwd', 0, '/content', '', 1, 'live', ?)`,
			fmt.Sprintf("wbe-orphan-%04d", i), now,
		); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	batchRemoved, err := pruner.PruneOrphanExecutions(ctx)
	if err != nil || batchRemoved != 620 {
		t.Fatalf("跨多批回收期望删除 620 条孤儿历史，实际 removed=%d err=%v", batchRemoved, err)
	}

	// 6. 双库方言兼容核查（SQLite + PostgreSQL）。
	if err := db.ValidateDialectCompatibility(db.DialectPostgres, pruneOrphanExecutionsBatchSQL); err != nil {
		t.Fatalf("孤儿执行历史回收 SQL 未通过 PostgreSQL 方言守卫: %v", err)
	}
}
