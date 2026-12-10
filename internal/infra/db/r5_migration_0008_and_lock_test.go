// 本文件验证第 5 轮 0008 双库迁移字段/覆盖索引、SQLite 跨进程防锁连接串、WAL 非阻塞检查点与 PostgreSQL 死锁重试。
package db

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestR5Migration0008ColumnsIndexesAndSQLiteLockHardening(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "r5 lock#test.db")

	// 1. 验证 SQLite DSN 在写库模式下安全编码特殊字符并启用 _txlock=immediate 与内存缓存参数。
	rwDSN := buildSQLiteDSN(dbPath, false)
	rwParsed, err := url.Parse(rwDSN)
	if err != nil {
		t.Fatalf("解析写库 SQLite DSN 失败: %v (%s)", err, rwDSN)
	}
	rwQuery := rwParsed.Query()
	if rwQuery.Get("_txlock") != "immediate" {
		t.Fatalf("写库 SQLite DSN 缺少 _txlock=immediate: %s", rwDSN)
	}
	pragmas := rwQuery["_pragma"]
	for _, want := range []string{"busy_timeout(15000)", "cache_size(-16000)", "temp_store(MEMORY)", "journal_mode(WAL)"} {
		if !slices.Contains(pragmas, want) {
			t.Fatalf("写库 SQLite DSN 缺少 _pragma=%s，实际 pragmas=%v", want, pragmas)
		}
	}
	roDSN := buildSQLiteDSN(dbPath, true)
	roParsed, err := url.Parse(roDSN)
	if err != nil {
		t.Fatalf("解析只读 SQLite DSN 失败: %v", err)
	}
	if roParsed.Query().Get("_txlock") != "" {
		t.Fatalf("只读模式 DSN 不应附带 _txlock: %s", roDSN)
	}
	if roParsed.Query().Get("mode") != "ro" {
		t.Fatalf("只读模式 DSN 缺少 mode=ro: %s", roDSN)
	}

	// 2. 打开新库并验证 0008 迁移已落地 gateway_keys 新列（allowed_models_json / expires_at）与 3 条覆盖索引。
	store, err := Open(ctx, dbPath, "")
	if err != nil {
		t.Fatalf("打开 SQLite 测试库失败: %v", err)
	}
	defer store.Close()

	var cols []string
	rows, err := store.SQL.QueryContext(ctx, `PRAGMA table_info(gateway_keys)`)
	if err != nil {
		t.Fatalf("读取 gateway_keys 表结构失败: %v", err)
	}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt any
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil {
			cols = append(cols, name)
		}
	}
	_ = rows.Close()
	joinedCols := "," + strings.Join(cols, ",") + ","
	for _, wantCol := range []string{"allowed_models_json", "expires_at"} {
		if !strings.Contains(joinedCols, ","+wantCol+",") {
			t.Fatalf("0008 迁移后 gateway_keys 缺少字段 %s，当前字段: %v", wantCol, cols)
		}
	}

	// 验证默认值插入兼容性（未显式传新列时 allowed_models_json 默认 '[]'，expires_at 为 NULL）。
	if _, err := store.SQL.ExecContext(
		ctx,
		`INSERT INTO gateway_keys (id, name, key_prefix, key_hash, scopes_json, rate_limit_rpm, enabled, created_at)
		 VALUES ('k-r5-1', '测试密钥', 'sk-nexus-r5', 'FAKE-HASH-R5-TEST-ONLY', '["mcp_read"]', 60, 1, '2026-12-10T00:00:00Z')`,
	); err != nil {
		t.Fatalf("按旧列清单写入 gateway_keys 失败: %v", err)
	}
	var allowedModels string
	var expiresAt *string
	if err := store.SQL.QueryRowContext(
		ctx,
		`SELECT allowed_models_json, expires_at FROM gateway_keys WHERE id = 'k-r5-1'`,
	).Scan(&allowedModels, &expiresAt); err != nil {
		t.Fatalf("回读 gateway_keys 0008 新字段失败: %v", err)
	}
	if allowedModels != "[]" || expiresAt != nil {
		t.Fatalf("0008 新列默认值异常: allowed_models_json=%q expires_at=%v", allowedModels, expiresAt)
	}

	for _, idxName := range []string{
		"idx_racer_tasks_mode_status_created",
		"idx_playground_tasks_mode_created",
		"idx_gateway_requests_mode_key_created",
	} {
		var count int
		if err := store.SQL.QueryRowContext(
			ctx,
			`SELECT COUNT(1) FROM sqlite_master WHERE type = 'index' AND name = ?`,
			idxName,
		).Scan(&count); err != nil || count != 1 {
			t.Fatalf("0008 迁移缺少覆盖索引 %s（count=%d err=%v）", idxName, count, err)
		}
	}

	// 3. 验证非阻塞 WAL 检查点可安全执行且不破坏库状态。
	if err := store.CheckpointWALPassive(ctx); err != nil {
		t.Fatalf("CheckpointWALPassive 执行失败: %v", err)
	}

	// 4. 验证 RunWithRetry 识别并重试 PostgreSQL 40P01/40001 瞬时冲突错误，而普通错误绝不误重试。
	for _, transientMsg := range []string{
		"ERROR: deadlock detected (SQLSTATE 40P01)",
		"ERROR: could not serialize access due to concurrent update (SQLSTATE 40001)",
		"database is locked (5)",
	} {
		attempts := 0
		err := RunWithRetry(ctx, 4, func() error {
			attempts++
			if attempts < 3 {
				return errors.New(transientMsg)
			}
			return nil
		})
		if err != nil || attempts != 3 {
			t.Fatalf("瞬时锁冲突 %q 应退避重试并在第 3 次成功，实际 attempts=%d err=%v", transientMsg, attempts, err)
		}
	}
	nonRetryAttempts := 0
	bizErr := errors.New("UNIQUE constraint failed: gateway_keys.id")
	if err := RunWithRetry(ctx, 4, func() error {
		nonRetryAttempts++
		return bizErr
	}); !errors.Is(err, bizErr) || nonRetryAttempts != 1 {
		t.Fatalf("非锁冲突业务错误应立即返回不重试，实际 attempts=%d err=%v", nonRetryAttempts, err)
	}
}
