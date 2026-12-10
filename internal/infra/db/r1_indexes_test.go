// 本文件验证第 1 轮性能索引增量迁移（0007_perf_indexes_and_racer_prefs.sql）在 SQLite 下的幂等创建与完整生效。
package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestMigration0007CreatesCompositeIndexesAndRacerPrefColumns(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "idx_test.db")
	store, err := Open(ctx, dbPath, "")
	if err != nil {
		t.Fatalf("打开并迁移测试库失败: %v", err)
	}
	defer store.Close()

	// 重复执行 Migrate 必须完全幂等零报错。
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("重复执行 Migrate 失败: %v", err)
	}

	wantIndexes := []string{
		"idx_recipe_deployments_node_status",
		"idx_recipe_deployments_key_status",
		"idx_pool_nodes_mode_status",
		"idx_pool_nodes_account_endpoint",
		"idx_gateway_requests_mode_proto_time",
		"idx_gateway_requests_mode_status_time",
		"idx_admin_sessions_cleanup",
	}
	for _, idxName := range wantIndexes {
		var found string
		err := store.SQL.QueryRowContext(
			ctx,
			`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`,
			idxName,
		).Scan(&found)
		if err != nil || found != idxName {
			t.Fatalf("缺失预期复合索引 %s: found=%q err=%v", idxName, found, err)
		}
	}

	// 验证 racer_tasks 新增偏好列存在且默认值符合预期（concurrency=3, include_direct=1）。
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO racer_tasks (id, name, status, mode, created_at)
		VALUES ('race-mig-1', '迁移验证任务', 'pending', 'simulation', '2026-12-10T00:00:00Z')`)
	if err != nil {
		t.Fatalf("插入测试抢卡任务失败: %v", err)
	}
	var concurrency, incDirect int
	if err := store.SQL.QueryRowContext(
		ctx,
		`SELECT region_probe_concurrency, include_direct_region FROM racer_tasks WHERE id = 'race-mig-1'`,
	).Scan(&concurrency, &incDirect); err != nil {
		t.Fatalf("读取新增偏好列失败: %v", err)
	}
	if concurrency != 3 || incDirect != 1 {
		t.Fatalf("新增列默认值不符: concurrency=%d include_direct=%d", concurrency, incDirect)
	}
}
