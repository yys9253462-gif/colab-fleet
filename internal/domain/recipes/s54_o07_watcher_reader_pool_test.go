package recipes

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS54O07WatcherUsesReaderPoolAndIndexAlignedOrder 验证 O-07：
//  1. ProbeStartingDeploymentsOnce 的扫描查询迁至只读连接池 s.store.Reader()，
//     当 SQLite 单写连接池被写事务占用时，扫描查询仍可毫秒级返回并进入探针检查，不阻塞写池；
//  2. watcher 与 deployment_store 列表查询的 ORDER BY 均对齐 (mode, created_at DESC, id DESC) 复合索引，
//     在具备该复合索引时 EXPLAIN QUERY PLAN 不产生 USE TEMP B-TREE FOR ORDER BY。
func TestS54O07WatcherUsesReaderPoolAndIndexAlignedOrder(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	ctx := t.Context()
	now := core.UTCNowISO()
	insertTestNode(t, store, "node-o07", "O07卡", "G4-Blackwell-96GB", 96, 195, "live", now)
	if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status, params_json,
	model_name, gateway_protocol, mode, created_at
) VALUES ('dep-o07-1', 'model-minimax-h3', 'MiniMax-H3', 'node-o07', 'O07卡', 'starting', '{"port":8200}', 'MiniMaxAI/MiniMax-H3', 'openai-video', 'live', ?)`,
		now); err != nil {
		t.Fatalf("写入启动态部署失败: %v", err)
	}

	// 1. 当无启动中部署（日常 15 秒巡检常态）且 SQLite 单写连接池被长写事务占用时，
	//    ProbeStartingDeploymentsOnce 的扫描查询必须经 s.store.Reader() 毫秒返回，绝不阻塞写池。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status='running' WHERE id='dep-o07-1'`); err != nil {
		t.Fatalf("更新状态失败: %v", err)
	}
	tx, err := store.SQL.Begin()
	if err != nil {
		t.Fatalf("开启写事务失败: %v", err)
	}
	if _, err := tx.Exec(`UPDATE pool_nodes SET updated_at = ? WHERE id = 'node-o07'`, now); err != nil {
		_ = tx.Rollback()
		t.Fatalf("写事务持锁失败: %v", err)
	}

	scanCtx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- svc.ProbeStartingDeploymentsOnce(scanCtx)
	}()

	select {
	case probed := <-done:
		_ = tx.Rollback()
		if scanCtx.Err() != nil {
			t.Fatalf("扫描查询超时退出而非通过只读池立即返回: %v", scanCtx.Err())
		}
		if probed != 0 {
			t.Fatalf("无启动中部署时应返回 0，实际 %d", probed)
		}
	case <-time.After(600 * time.Millisecond):
		_ = tx.Rollback()
		<-done
		t.Fatalf("后台启动巡检查询被 SQLite 单写连接池阻塞，未能通过 s.store.Reader() 及时返回")
	}

	// 2. 恢复启动中部署后，正常通过只读池查出并触发远端探针
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status='starting' WHERE id='dep-o07-1'`); err != nil {
		t.Fatalf("恢复启动态失败: %v", err)
	}
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1", "", 0, nil
	})
	if probed := svc.ProbeStartingDeploymentsOnce(ctx); probed != 1 {
		t.Fatalf("存在 1 条启动中部署时应探测 1 条，实际 %d", probed)
	}

	// 3. 在测试库模拟 0044 迁移复合索引 (mode, created_at DESC, id DESC)，验证两条查询均命中复合索引且无 TEMP B-TREE 排序
	if _, err := store.SQL.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_s54_test_mode_created_id ON recipe_deployments(mode, created_at DESC, id DESC)`); err != nil {
		t.Fatalf("创建模拟复合索引失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `ANALYZE recipe_deployments`); err != nil {
		t.Fatalf("刷新统计信息失败: %v", err)
	}

	explainHasTempBTree := func(query string, args ...any) (bool, string) {
		t.Helper()
		rows, qErr := store.SQL.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if qErr != nil {
			t.Fatalf("执行 EXPLAIN QUERY PLAN 失败: %v", qErr)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if sErr := rows.Scan(&id, &parent, &notused, &detail); sErr != nil {
				t.Fatalf("读取查询计划失败: %v", sErr)
			}
			lines = append(lines, detail)
		}
		plan := strings.Join(lines, " | ")
		return strings.Contains(strings.ToUpper(plan), "USE TEMP B-TREE FOR ORDER BY"), plan
	}

	hasTempList, listPlan := explainHasTempBTree(`
SELECT d.id FROM recipe_deployments d
LEFT JOIN gateway_keys k ON k.id = d.api_key_id
WHERE d.mode = ?
ORDER BY d.created_at DESC, d.id DESC LIMIT 20 OFFSET 0`, "live")
	t.Logf("分页列表查询计划: %s", listPlan)
	if hasTempList {
		t.Errorf("部署分页列表查询在复合索引下仍产生 TEMP B-TREE 排序: %s", listPlan)
	}

	// 验证 watcher.go 中的无排序巡检 SQL 不产生临时排序树且不退化为 0044 索引，且通过双库方言兼容检查
	// （大规模已停止历史行常态下精准命中 idx_recipe_deployments_mode_status 由 TestS55X202 专项验证）。
	hasTempWatch, watchPlan := explainHasTempBTree(startingDeploymentsQuerySQL, "live")
	t.Logf("后台巡检查询计划: %s", watchPlan)
	if hasTempWatch {
		t.Errorf("后台启动巡检查询在复合索引下仍产生 TEMP B-TREE 排序: %s", watchPlan)
	}
	if strings.Contains(strings.ToUpper(watchPlan), "IDX_DEPLOYMENTS_MODE_CREATED_ID") || strings.Contains(strings.ToUpper(watchPlan), "IDX_S54_TEST_MODE_CREATED_ID") {
		t.Errorf("后台启动巡检查询不应退化走 (mode, created_at DESC, id DESC) 索引，实际: %s", watchPlan)
	}
	if err := db.ValidateDialectCompatibility(db.DialectPostgres, startingDeploymentsQuerySQL); err != nil {
		t.Errorf("后台启动巡检 SQL 未通过双库方言兼容校验: %v", err)
	}
}
