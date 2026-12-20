// 本文件为 S65 数据库迁移 0047（索引修复/统计刷新/废弃键清理）、目录与库文件 0700/0600 权限收紧、
// 以及只读打开干净停服 WAL 库零 -wal/-shm 残留的先红后绿回归测试。
package db

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestS65Migration0047IndexesCleanupAndStaleStatRecovery(t *testing.T) {
	ctx := context.Background()

	// 1. 核验迁移文件总数至少 47 份，且 0047 Up/Down 均通过 PostgreSQL 方言守卫。
	entries, err := fs.ReadDir(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	var sqlFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			sqlFiles = append(sqlFiles, e.Name())
		}
	}
	if len(sqlFiles) < 47 {
		t.Fatalf("期望至少 47 份迁移（含 0047 索引与卫生修复），实际仅 %d 份", len(sqlFiles))
	}
	up47, down47 := splitGooseUpDown(t, "migrations/0047_s65_index_fixes_and_cleanup.sql")
	if err := ValidateDialectCompatibility(DialectPostgres, up47); err != nil {
		t.Fatalf("0047 Up 未通过 PostgreSQL 方言守卫: %v", err)
	}
	if err := ValidateDialectCompatibility(DialectPostgres, down47); err != nil {
		t.Fatalf("0047 Down 未通过 PostgreSQL 方言守卫: %v", err)
	}

	dbPath := filepath.Join(t.TempDir(), "s65_0047.db")
	st, err := Open(ctx, dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, st.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}

	// 2. 回退到 0046，注入瑞典生产遗留脏数据与陈旧单表 sqlite_stat1，再升至 0047 验证一次治愈。
	if _, err := p.DownTo(ctx, 46); err != nil {
		t.Fatalf("回退到 0046 失败: %v", err)
	}
	if _, err := st.SQL.ExecContext(ctx, `
		INSERT INTO system_settings(key, value_json, updated_at)
		VALUES('gateway_routing_strategy', '"health_first"', '2026-12-08T15:13:15Z')
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json;
		INSERT INTO audit_logs(id, actor, action, resource, status, detail, metadata_json, created_at)
		VALUES('aud-s65-empty-res', 'admin', 'racer.clear_history', '', 'ok', '清空历史', '{}', '2026-12-18T10:00:00Z');
	`); err != nil {
		t.Fatal(err)
	}

	// 写入偏斜部署、抢卡任务与账本样本，用于验证真实 SQL 的 EXPLAIN QUERY PLAN。
	tx, err := st.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 400; i++ {
		depStatus := "stopped"
		if i == 0 {
			depStatus = "deploying"
		} else if i == 1 {
			depStatus = "starting"
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,model_name,status,mode,created_at)
			VALUES(?, 'r1', 'r1', 'n1', 'm1', ?, 'live', ?)`,
			fmt.Sprintf("dep-s65-%04d", i), depStatus, fmt.Sprintf("2026-12-19T00:%02d:%02dZ", i/60, i%60),
		); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO racer_tasks(id, name, mode, status, created_at)
			VALUES(?, '抢卡测试', 'live', 'succeeded', ?)`,
			fmt.Sprintf("rt-s65-%04d", i), fmt.Sprintf("2026-12-19T00:%02d:%02dZ", i/60, i%60),
		); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ledger_records(id, account_id, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, created_at)
			VALUES(?, 'acc-1', 'n1', 'G4-Blackwell-96GB', 10, 2.0, 0, 'live', ?)`,
			fmt.Sprintf("led-s65-%04d", i), fmt.Sprintf("2026-12-19T%02d:%02d:%02dZ", (i/60)%24, i%60, i%60),
		); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// 模拟瑞典真库陈旧 stat1：先 ANALYZE 创建 sqlite_stat1，再删掉其余统计仅保留旧 ledger_records 统计并删除 0046 索引统计。
	if _, err := st.SQL.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.ExecContext(ctx, `DELETE FROM sqlite_stat1 WHERE tbl <> 'ledger_records' OR idx = 'idx_ledger_mode_adj_consumed'`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.ExecContext(ctx, `ANALYZE sqlite_master`); err != nil {
		t.Fatal(err)
	}

	// 升至 0047。
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("升至 0047 失败: %v", err)
	}

	// 3. 验证废弃设置键已清理、空 resource 已回填。
	var settingCnt int
	if err := st.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM system_settings WHERE key = 'gateway_routing_strategy'`).Scan(&settingCnt); err != nil {
		t.Fatal(err)
	}
	if settingCnt != 0 {
		t.Fatalf("0047 应清理废弃设置键 gateway_routing_strategy，实际残留 %d 行", settingCnt)
	}
	var gotResource string
	if err := st.SQL.QueryRowContext(ctx, `SELECT resource FROM audit_logs WHERE id = 'aud-s65-empty-res'`).Scan(&gotResource); err != nil {
		t.Fatal(err)
	}
	if gotResource != "racer_tasks" {
		t.Fatalf("0047 应回填 racer.clear_history 空 resource 为 racer_tasks，实际 %q", gotResource)
	}

	explain := func(q string) string {
		t.Helper()
		rows, qErr := st.SQL.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q)
		if qErr != nil {
			t.Fatalf("EXPLAIN 失败 (%s): %v", q, qErr)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if scanErr := rows.Scan(&id, &parent, &notused, &detail); scanErr != nil {
				t.Fatal(scanErr)
			}
			lines = append(lines, detail)
		}
		return strings.Join(lines, " | ")
	}

	// 4. DB-05：真实 listTasksForMode（ORDER BY created_at DESC, id DESC）不得再有临时排序树。
	planRacer := explain(`SELECT id FROM racer_tasks WHERE mode = 'live' ORDER BY created_at DESC, id DESC LIMIT 50`)
	if !strings.Contains(planRacer, "idx_racer_tasks_mode_created") || strings.Contains(planRacer, "TEMP B-TREE") {
		t.Fatalf("DB-05 真实抢卡列表查询应命中 idx_racer_tasks_mode_created 且零临时排序树，实际计划: %s", planRacer)
	}

	// 5. DB-03：真实 watcher.go 4 态查询（含 'deploying' 与 node_id）必须命中覆盖索引 idx_recipe_deployments_starting_cover。
	planWatcher := explain(`SELECT id, node_id, created_at FROM recipe_deployments WHERE mode = 'live' AND status IN ('deploying','starting','loading','downloading')`)
	if !strings.Contains(planWatcher, "COVERING INDEX idx_recipe_deployments_starting_cover") {
		t.Fatalf("DB-03 真实 4 态启动巡检应命中覆盖索引 idx_recipe_deployments_starting_cover，实际计划: %s", planWatcher)
	}

	// 6. DB-01：账本分页查询必须命中 0025 的 idx_ledger_mode_timeline 且无临时排序树，绝不被 0046 索引劫持。
	planLedger := explain(`SELECT id FROM ledger_records WHERE mode = 'live' ORDER BY (` + postgresUTCTimelineKeySQL + `) DESC, id DESC LIMIT 50`)
	if !strings.Contains(planLedger, "idx_ledger_mode_timeline") || strings.Contains(planLedger, "TEMP B-TREE") {
		t.Fatalf("DB-01 账本分页应命中 idx_ledger_mode_timeline 且无临时排序树，实际计划: %s", planLedger)
	}

	// 7. 即使已经位于 0047，若库内再次出现陈旧缺项 sqlite_stat1，重新 Open 启动也必须自动修复统计信息防劫持。
	if _, err := st.SQL.ExecContext(ctx, `DELETE FROM sqlite_stat1 WHERE tbl <> 'ledger_records' OR idx = 'idx_ledger_mode_adj_consumed'`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	rows, err := reopened.SQL.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT id FROM ledger_records WHERE mode = 'live' ORDER BY ("+postgresUTCTimelineKeySQL+") DESC, id DESC LIMIT 50")
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	rows.Close()
	reopenPlan := strings.Join(lines, " | ")
	if !strings.Contains(reopenPlan, "idx_ledger_mode_timeline") || strings.Contains(reopenPlan, "TEMP B-TREE") {
		t.Fatalf("重开含陈旧 stat1 库后应自动修复统计信息避免劫持，实际计划: %s", reopenPlan)
	}
}

func TestS65SQLiteDataDirAndFilesPermissionsTightened(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX 文件权限位仅在类 Unix 平台校验")
	}
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "nested_data_dir")
	dbPath := filepath.Join(dataDir, "nexus_v2.db")

	st, err := Open(ctx, dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 写入一行确保 WAL 与 SHM 文件已落盘。
	if _, err := st.SQL.ExecContext(ctx, `INSERT INTO system_settings(key, value_json, updated_at) VALUES('s65_perm', '{}', '2026-12-20T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}

	dirInfo, err := os.Stat(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm()&0o077 != 0 {
		t.Fatalf("SE-OPS-12 新建数据目录权限应为 0700（不含 group/other），实际 %04o", dirInfo.Mode().Perm())
	}

	for _, suffix := range []string{"", "-wal", "-shm"} {
		p := dbPath + suffix
		info, err := os.Lstat(p)
		if os.IsNotExist(err) && suffix != "" {
			continue
		}
		if err != nil {
			t.Fatalf("检查 %s 权限失败: %v", p, err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("SE-OPS-12 SQLite 文件 %s 权限应收紧至 0600（不含 group/other），实际 %04o", p, info.Mode().Perm())
		}
	}
}

func TestS65OpenExistingReadOnlyZeroWALPollution(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "stopped_wal.db")

	// 1. 初始化并干净关闭 WAL 数据库，确认关闭后无 -wal/-shm 残留。
	st, err := Open(ctx, dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.ExecContext(ctx, `INSERT INTO system_settings(key, value_json, updated_at) VALUES('s65_stopped', '"ok"', '2026-12-20T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")

	// 2. 以只读方式调用 OpenExisting，查询并关闭后绝不能在磁盘上残留新建的 -wal 或 -shm。
	ro, err := OpenExisting(ctx, dbPath, "", true)
	if err != nil {
		t.Fatalf("只读打开干净停服 WAL 库失败: %v", err)
	}
	var val string
	if err := ro.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 's65_stopped'`).Scan(&val); err != nil || val != `"ok"` {
		_ = ro.Close()
		t.Fatalf("只读读取数据失败: val=%q err=%v", val, err)
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(dbPath + suffix); !os.IsNotExist(err) {
			t.Fatalf("S64-A32-01 只读打开干净停服 WAL 库后凭空残留新建了 %s（err=%v）", dbPath+suffix, err)
		}
	}

	// 3. 阳性对照：当数据库处于活跃打开态且最新已提交事务尚未检查点合并入主库时，OpenExisting(readOnly=true) 仍须读到最新 WAL 数据。
	live, err := Open(ctx, dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if _, err := live.SQL.ExecContext(ctx, `INSERT INTO system_settings(key, value_json, updated_at) VALUES('s65_live_wal', '"fresh"', '2026-12-20T00:01:00Z')`); err != nil {
		t.Fatal(err)
	}
	liveRO, err := OpenExisting(ctx, dbPath, "", true)
	if err != nil {
		t.Fatalf("只读打开活跃 WAL 库失败: %v", err)
	}
	defer liveRO.Close()
	var fresh string
	if err := liveRO.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 's65_live_wal'`).Scan(&fresh); err != nil || fresh != `"fresh"` {
		t.Fatalf("活跃 WAL 模式下只读连接应读到未合并新提交事务，实际 fresh=%q err=%v", fresh, err)
	}
}
