// 本文件验证 0009 双库迁移（部署就绪时间戳 ready_at 与网关密钥静态密文列 key_encrypted）的幂等性与双库方言兼容性。
package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestMigration0009DeployTimingAndGatewayKeyReveal(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "m0009.db")

	store, err := Open(ctx, dbPath, "")
	if err != nil {
		t.Fatalf("打开测试库并执行至 0009 迁移失败: %v", err)
	}
	defer store.Close()

	// 1. 核验迁移版本已推进至 >= 9。
	var maxVer int64
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied = 1`).Scan(&maxVer); err != nil {
		t.Fatalf("查询 goose_db_version 失败: %v", err)
	}
	if maxVer < 9 {
		t.Fatalf("期望迁移版本至少推进至 9，实际 %d", maxVer)
	}

	// 2. 核验 recipe_deployments.ready_at 与 gateway_keys.key_encrypted 两列均已创建且默认空串兼容历史写入。
	checkColumn := func(table, col string) {
		t.Helper()
		rows, qErr := store.SQL.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
		if qErr != nil {
			t.Fatalf("查询表 %s 结构失败: %v", table, qErr)
		}
		defer rows.Close()
		found := false
		for rows.Next() {
			var cid, notnull, pk int
			var name, ctype string
			var dflt any
			if scanErr := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); scanErr == nil && name == col {
				found = true
			}
		}
		if !found {
			t.Fatalf("0009 迁移后表 %s 缺少列 %s", table, col)
		}
	}
	checkColumn("recipe_deployments", "ready_at")
	checkColumn("gateway_keys", "key_encrypted")

	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO gateway_keys (id, name, key_prefix, key_hash, scopes_json, rate_limit_rpm, enabled, created_at)
		VALUES ('k-m0009', '历史存量密钥', 'sk-nexus-old', 'FAKE-HASH-M0009-TEST-ONLY', '["chat"]', 60, 1, '2026-12-10T00:00:00Z')
	`); err != nil {
		t.Fatalf("兼容旧列清单写入 gateway_keys 失败: %v", err)
	}
	var keyEnc string
	if err := store.SQL.QueryRowContext(ctx, `SELECT key_encrypted FROM gateway_keys WHERE id = 'k-m0009'`).Scan(&keyEnc); err != nil || keyEnc != "" {
		t.Fatalf("历史密钥 key_encrypted 默认应为空串，实际 %q err=%v", keyEnc, err)
	}

	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, mode, created_at)
		VALUES ('dep-m0009', 'r-1', '测试模型', 'node-1', 'starting', 'live', '2026-12-10T00:00:00Z')
	`); err != nil {
		t.Fatalf("兼容旧列清单写入 recipe_deployments 失败: %v", err)
	}
	var readyAt string
	if err := store.SQL.QueryRowContext(ctx, `SELECT ready_at FROM recipe_deployments WHERE id = 'dep-m0009'`).Scan(&readyAt); err != nil || readyAt != "" {
		t.Fatalf("新建部署 ready_at 默认应为空串，实际 %q err=%v", readyAt, err)
	}

	// 3. 核验重复 Migrate 幂等安全，且 0009 DDL 通过 PostgreSQL 方言兼容守卫。
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("重复执行 Migrate 失败: %v", err)
	}
	for _, ddl := range []string{
		"ALTER TABLE recipe_deployments ADD COLUMN ready_at TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE gateway_keys ADD COLUMN key_encrypted TEXT NOT NULL DEFAULT ''",
	} {
		if err := ValidateDialectCompatibility(DialectPostgres, ddl); err != nil {
			t.Fatalf("0009 迁移语句未通过 PostgreSQL 方言守卫: %s err=%v", ddl, err)
		}
	}
	if !strings.Contains(string(DialectPostgres), "postgres") {
		t.Fatal("方言常量异常")
	}
}
