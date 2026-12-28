// 本文件验证 0053 节点系统内存（RAM）遥测双库可逆迁移、默认值、PG 方言守卫与占位符转译。
package db

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func hasPoolNodesColumn(t *testing.T, conn *sql.DB, colName string) bool {
	t.Helper()
	rows, err := conn.QueryContext(t.Context(), `PRAGMA table_info(pool_nodes)`)
	if err != nil {
		t.Fatalf("查询 pool_nodes 表结构失败: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, colType string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("扫描 PRAGMA table_info 失败: %v", err)
		}
		if name == colName {
			return true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 pool_nodes 表结构失败: %v", err)
	}
	return false
}

// TestS85Migration0053RAMTelemetryRoundTripAndDialect 验证 0052 -> 0053 -> 0052 -> 0053 双向迁移、默认值、
// 纯 LF 无 BOM 格式及 PostgreSQL 方言守卫与占位符转译。
func TestS85Migration0053RAMTelemetryRoundTripAndDialect(t *testing.T) {
	ctx := context.Background()

	// 1. 格式与 PostgreSQL 静态方言守卫检查
	rawBytes, err := fs.ReadFile(embeddedMigrations, "migrations/0053_node_ram_telemetry.sql")
	if err != nil {
		t.Fatalf("读取 0053 迁移脚本失败: %v", err)
	}
	if bytes.HasPrefix(rawBytes, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatal("0053_node_ram_telemetry.sql 不允许包含 UTF-8 BOM")
	}
	if bytes.Contains(rawBytes, []byte("\r\n")) {
		t.Fatal("0053_node_ram_telemetry.sql 必须使用纯 LF 换行符")
	}

	up53, down53 := splitGooseUpDown(t, "migrations/0053_node_ram_telemetry.sql")
	if err := ValidateDialectCompatibility(DialectPostgres, up53); err != nil {
		t.Fatalf("0053 升级语句未通过 PostgreSQL 方言守卫: %v", err)
	}
	if err := ValidateDialectCompatibility(DialectPostgres, down53); err != nil {
		t.Fatalf("0053 回滚语句未通过 PostgreSQL 方言守卫: %v", err)
	}

	// 2. 验证方言守卫对 ram_observed 布尔列的整型混用拦截与标准写法放行
	for _, badSQL := range []string{
		"SELECT id FROM pool_nodes WHERE ram_observed = 1",
		"SELECT id FROM pool_nodes WHERE COALESCE(pool_nodes.ram_observed, 0) = 0",
		"UPDATE pool_nodes SET ram_observed = 0 WHERE id = ?",
	} {
		if err := ValidateDialectCompatibility(DialectPostgres, badSQL); !errors.Is(err, ErrDialectIncompatible) {
			t.Fatalf("PostgreSQL 方言守卫应拦截 ram_observed 混用整型字面量：%s，实际 err=%v", badSQL, err)
		}
	}
	for _, okSQL := range []string{
		"SELECT id FROM pool_nodes WHERE ram_observed = TRUE",
		"UPDATE pool_nodes SET ram_total_gb = COALESCE(?, ram_total_gb), ram_avail_gb = COALESCE(?, ram_avail_gb), ram_observed = ram_observed OR ? WHERE id = ?",
	} {
		if err := ValidateDialectCompatibility(DialectPostgres, okSQL); err != nil {
			t.Fatalf("合法 PostgreSQL ram_observed 语句被误拦截：%s，err=%v", okSQL, err)
		}
	}

	// 验证 PostgreSQL 占位符转译精确无误
	updateSQL := "UPDATE pool_nodes SET ram_total_gb=COALESCE(?,ram_total_gb), ram_avail_gb=COALESCE(?,ram_avail_gb), ram_observed=ram_observed OR ? WHERE id=?"
	wantPG := "UPDATE pool_nodes SET ram_total_gb=COALESCE($1,ram_total_gb), ram_avail_gb=COALESCE($2,ram_avail_gb), ram_observed=ram_observed OR $3 WHERE id=$4"
	if gotPG := RebindQuery(DialectPostgres, updateSQL); gotPG != wantPG {
		t.Fatalf("PostgreSQL 占位符转译不匹配:\ngot =%s\nwant=%s", gotPG, wantPG)
	}

	// 3. 在真实 SQLite 数据库上验证 0052 -> 0053 -> 0052 -> 0053 双向迁移与数据无损
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatalf("加载内嵌迁移目录失败: %v", err)
	}
	conn, err := sql.Open("sqlite", buildSQLiteDSN(filepath.Join(t.TempDir(), "s85_ram_0053.db"), false))
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	conn.SetMaxOpenConns(1)
	defer conn.Close()

	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatalf("创建迁移执行器失败: %v", err)
	}

	// 先升至 0052，核验三列尚不存在并种入一条存量节点
	if _, err := provider.UpTo(ctx, 52); err != nil {
		t.Fatalf("升至 0052 失败: %v", err)
	}
	ramCols := []string{"ram_total_gb", "ram_avail_gb", "ram_observed"}
	for _, col := range ramCols {
		if hasPoolNodesColumn(t, conn, col) {
			t.Fatalf("0052 版本不应提前存在列 %s", col)
		}
	}

	const stamp = "2026-12-28T00:00:00Z"
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-legacy-52', '历史L4节点', 'colab', 'L4-24GB', 24.0, 'running', 'live', ?, ?, ?)`,
		stamp, stamp, stamp,
	); err != nil {
		t.Fatalf("0052 写入存量节点失败: %v", err)
	}

	// 升至 0053：核验三列就绪且存量行填充默认值 0.0 / 0.0 / false
	if res, err := provider.UpTo(ctx, 53); err != nil || len(res) != 1 {
		t.Fatalf("0052 -> 0053 升级失败: res=%v err=%v", res, err)
	}
	for _, col := range ramCols {
		if !hasPoolNodesColumn(t, conn, col) {
			t.Fatalf("0053 升级后缺少列 %s", col)
		}
	}
	var legacyTotal, legacyAvail float64
	var legacyObserved bool
	if err := conn.QueryRowContext(ctx, `SELECT ram_total_gb, ram_avail_gb, ram_observed FROM pool_nodes WHERE id = 'node-legacy-52'`).Scan(&legacyTotal, &legacyAvail, &legacyObserved); err != nil {
		t.Fatalf("0053 回读存量节点默认值失败: %v", err)
	}
	if legacyTotal != 0.0 || legacyAvail != 0.0 || legacyObserved {
		t.Fatalf("0053 存量节点默认值异常: total=%v avail=%v observed=%v, 期望 0/0/false", legacyTotal, legacyAvail, legacyObserved)
	}

	// 写入带实测内存的新节点并验证读取精确
	if _, err := conn.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, ram_total_gb, ram_avail_gb, ram_observed, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-ram-53', '实测内存节点', 'colab', 'L4-24GB', 24.0, 52.0, 51.0, TRUE, 'running', 'live', ?, ?, ?)`,
		stamp, stamp, stamp,
	); err != nil {
		t.Fatalf("0053 写入实测内存节点失败: %v", err)
	}
	var obsTotal, obsAvail float64
	var obsFlag bool
	if err := conn.QueryRowContext(ctx, `SELECT ram_total_gb, ram_avail_gb, ram_observed FROM pool_nodes WHERE id = 'node-ram-53'`).Scan(&obsTotal, &obsAvail, &obsFlag); err != nil {
		t.Fatalf("0053 读取新写入节点失败: %v", err)
	}
	if obsTotal != 52.0 || obsAvail != 51.0 || !obsFlag {
		t.Fatalf("0053 写入节点读回不符: total=%v avail=%v observed=%v", obsTotal, obsAvail, obsFlag)
	}

	// 回退 0053 -> 0052：三列彻底移除，已有节点主数据无损，完整性与外键零违例
	if _, err := provider.DownTo(ctx, 52); err != nil {
		t.Fatalf("0053 -> 0052 回滚失败: %v", err)
	}
	for _, col := range ramCols {
		if hasPoolNodesColumn(t, conn, col) {
			t.Fatalf("0053 回滚后列 %s 未被删除", col)
		}
	}
	assertIntegratedMigrationState(t, conn, 52)
	var remaining int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(1) FROM pool_nodes WHERE id IN ('node-legacy-52', 'node-ram-53')`).Scan(&remaining); err != nil || remaining != 2 {
		t.Fatalf("0053 回滚后存量节点记录受损: remaining=%d err=%v", remaining, err)
	}

	// 重升 0052 -> 0053：幂等恢复三列及默认值，二次 Up 零操作
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("0052 -> 0053 重升失败: %v", err)
	}
	for _, col := range ramCols {
		if !hasPoolNodesColumn(t, conn, col) {
			t.Fatalf("0053 重升后缺少列 %s", col)
		}
	}
	assertIntegratedMigrationState(t, conn, 53)
	if err := conn.QueryRowContext(ctx, `SELECT ram_total_gb, ram_avail_gb, ram_observed FROM pool_nodes WHERE id = 'node-legacy-52'`).Scan(&legacyTotal, &legacyAvail, &legacyObserved); err != nil {
		t.Fatalf("重升后读取存量节点失败: %v", err)
	}
	if legacyTotal != 0.0 || legacyAvail != 0.0 || legacyObserved {
		t.Fatalf("重升后默认值异常: total=%v avail=%v observed=%v", legacyTotal, legacyAvail, legacyObserved)
	}
	if extra, err := provider.Up(ctx); err != nil || len(extra) != 0 {
		t.Fatalf("重复执行 Up 应幂等零操作: len=%d err=%v", len(extra), err)
	}
}
