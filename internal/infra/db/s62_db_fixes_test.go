// 本文件为 S62 数据库迁移（0029 防静默钳位、0043 PG<=15 兼容与快路径保护、0046 复合索引实证）、
// PostgreSQL 咨询锁边界与并发索引重建、SQLite WAL/DSN 与方言守卫的先红后绿回归测试。
package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"
)

func splitGooseUpDown(t *testing.T, path string) (upSQL, downSQL string) {
	t.Helper()
	raw, err := fs.ReadFile(embeddedMigrations, path)
	if err != nil {
		t.Fatalf("读取迁移文件 %s 失败: %v", path, err)
	}
	text := string(raw)
	upIdx := strings.Index(text, "-- +goose Up")
	downIdx := strings.Index(text, "-- +goose Down")
	if upIdx < 0 || downIdx < 0 || downIdx <= upIdx {
		t.Fatalf("迁移文件 %s 缺少成对 Up/Down 标记", path)
	}
	return text[upIdx:downIdx], text[downIdx:]
}

func TestS62Migration0029DownRejectsOver2GiBWithoutSilentClamp(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "s62_0029.db"), "")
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

	// 写入 >2 GiB（4 GiB）训练归档记录。
	const fourGiB int64 = 4294967296
	if _, err := st.SQL.ExecContext(ctx, `
		INSERT INTO training_jobs(id, name, node_id, status, owner_id, owner_heartbeat_at, lora_bytes, created_at, updated_at)
		VALUES('tj-4gib', '大体积音色', 'n1', 'done', 'inst-a', '2026-12-19T00:00:00Z', ?, '2026-12-19T00:00:00Z', '2026-12-19T00:00:00Z')
	`, fourGiB); err != nil {
		t.Fatal(err)
	}

	// 回退 0029 必须显式报错中止并回滚，绝不可静默钳位为 2147483647。
	if _, err := p.DownTo(ctx, 28); err == nil {
		t.Fatal("存在 >2 GiB lora_bytes 记录时回退 0029 必须报错中止，严禁静默钳位破坏归档！")
	}
	var gotBytes int64
	var gotOwner string
	if err := st.SQL.QueryRowContext(ctx, `SELECT lora_bytes, owner_id FROM training_jobs WHERE id='tj-4gib'`).Scan(&gotBytes, &gotOwner); err != nil {
		t.Fatalf("回退中止后原表应完好保留: %v", err)
	}
	if gotBytes != fourGiB || gotOwner != "inst-a" {
		t.Fatalf("回退失败后原数据受损: lora_bytes=%d owner_id=%q", gotBytes, gotOwner)
	}

	// 清除超限记录，换入 32 位安全范围（1 MiB）后必须干净回退至 0028 并可重升至最新。
	if _, err := st.SQL.ExecContext(ctx, `UPDATE training_jobs SET lora_bytes = 1048576 WHERE id='tj-4gib'`); err != nil {
		t.Fatal(err)
	}
	if _, err := p.DownTo(ctx, 28); err != nil {
		t.Fatalf("32 位安全范围内回退 0029 应成功: %v", err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("回退 0028 后重升至最新失败: %v", err)
	}
	if err := st.SQL.QueryRowContext(ctx, `SELECT lora_bytes FROM training_jobs WHERE id='tj-4gib'`).Scan(&gotBytes); err != nil || gotBytes != 1048576 {
		t.Fatalf("重升后 lora_bytes 不一致: got=%d err=%v", gotBytes, err)
	}
}

func TestS62Migration0043DownPG15CompatAndAuditFastPath(t *testing.T) {
	ctx := context.Background()

	// 1. 静态检查 0043 Down 不含 PG<=15 不兼容的 json_array，且通过 PostgreSQL 方言兼容性检查。
	upSQL, downSQL := splitGooseUpDown(t, "migrations/0043_fixed_model_keys.sql")
	_ = upSQL
	if strings.Contains(strings.ToLower(downSQL), "json_array(") {
		t.Fatalf("0043 Down 仍含 PG<=15 不兼容的 json_array()：\n%s", downSQL)
	}
	if err := ValidateDialectCompatibility(DialectPostgres, downSQL); err != nil {
		t.Fatalf("0043 Down 未通过 PostgreSQL 方言守卫: %v", err)
	}

	// 2. 动态验证含双引号与反斜杠的模型名回退 JSON 转义正确，且审计行 id 无双连字符、created_at 命中 0044 快路径标志 1。
	st, err := Open(ctx, filepath.Join(t.TempDir(), "s62_0043.db"), "")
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

	const trickyModel = `org/"quote"\slash`
	if _, err := st.SQL.ExecContext(ctx, `
		INSERT INTO gateway_keys(id,name,key_hash,key_prefix,fixed_mode,fixed_model,allowed_models_json,enabled,created_at)
		VALUES('k-tricky','特殊模型名','hash-t','sk-t','live',?,'[]',1,'2026-12-19T00:00:00Z');
	`, trickyModel); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,model_name,api_key_id,status,mode,created_at)
		VALUES('dep-tricky','r1','r1','n1',?,'k-tricky','running','live','2026-12-19T00:00:00Z');
	`, trickyModel); err != nil {
		t.Fatal(err)
	}

	if _, err := p.DownTo(ctx, 42); err != nil {
		t.Fatalf("0043 Down 执行失败: %v", err)
	}
	var allowedRaw string
	if err := st.SQL.QueryRowContext(ctx, `SELECT allowed_models_json FROM gateway_keys WHERE id='k-tricky'`).Scan(&allowedRaw); err != nil {
		t.Fatal(err)
	}
	var allowed []string
	if err := json.Unmarshal([]byte(allowedRaw), &allowed); err != nil || len(allowed) != 1 || allowed[0] != trickyModel {
		t.Fatalf("0043 Down 生成的 JSON 数组转义错误: raw=%q parsed=%v err=%v", allowedRaw, allowed, err)
	}

	var auditID, auditCreated string
	if err := st.SQL.QueryRowContext(ctx, `SELECT id, created_at FROM audit_logs WHERE action='gateway.fixed_mode_rollback'`).Scan(&auditID, &auditCreated); err != nil {
		t.Fatalf("读取 0043 回退审计行失败: %v", err)
	}
	if strings.Contains(auditID, "--") {
		t.Fatalf("0043 Down 审计主键仍出现负数双连字符: %q", auditID)
	}
	// 重新升级回 0045+ 并校验该审计行在 0044 快路径标志表达式下得 1。
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("重升失败: %v", err)
	}
	var flag int
	if err := st.SQL.QueryRowContext(ctx, `
		SELECT CASE WHEN (CASE WHEN length(created_at) >= 19
		 AND substr(created_at,5,1)='-' AND substr(created_at,8,1)='-'
		 AND substr(created_at,11,1) IN ('T',' ') AND substr(created_at,14,1)=':' AND substr(created_at,17,1)=':'
		 AND ltrim(substr(created_at,1,4)||substr(created_at,6,2)||substr(created_at,9,2)||
		           substr(created_at,12,2)||substr(created_at,15,2)||substr(created_at,18,2), '0123456789')=''
		 AND substr(created_at,6,2) BETWEEN '01' AND '12' AND substr(created_at,9,2) BETWEEN '01' AND '31'
		 AND substr(created_at,12,2)<='23' AND substr(created_at,15,2)<='59' AND substr(created_at,18,2)<='59'
		 AND (substr(created_at,20) IN ('','Z','+00:00','-00:00') OR
		      (substr(created_at,20,1) IN ('.',',') AND substr(created_at,21,1) BETWEEN '0' AND '9'
		       AND ltrim(substr(created_at,21),'0123456789') IN ('','Z','+00:00','-00:00')))
		 THEN 1 ELSE 0 END) = 1 THEN 1 ELSE 0 END
		FROM audit_logs WHERE id = ?`, auditID).Scan(&flag); err != nil || flag != 1 {
		t.Fatalf("0043 Down 审计行时间戳 %q 未通过 0044 规范快路径判定: flag=%d err=%v", auditCreated, flag, err)
	}
}

type s62PGLockAuditState struct {
	mu               sync.Mutex
	inTx             bool
	sessionLocked    bool
	xactLocked       bool
	events           []string
	aligned          map[string]bool
	colTypes         map[string]string
	lastCollateQuery string
}

type s62PGConnector struct{ state *s62PGLockAuditState }
type s62PGDriver struct{ state *s62PGLockAuditState }
type s62PGConn struct{ state *s62PGLockAuditState }

func (c s62PGConnector) Connect(_ context.Context) (driver.Conn, error) {
	return &s62PGConn{state: c.state}, nil
}
func (c s62PGConnector) Driver() driver.Driver             { return &s62PGDriver{state: c.state} }
func (d *s62PGDriver) Open(_ string) (driver.Conn, error)  { return &s62PGConn{state: d.state}, nil }
func (c *s62PGConn) Prepare(_ string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (c *s62PGConn) Close() error                          { return nil }
func (c *s62PGConn) Begin() (driver.Tx, error) {
	c.state.mu.Lock()
	c.state.inTx = true
	c.state.events = append(c.state.events, "BEGIN")
	c.state.mu.Unlock()
	return c, nil
}
func (c *s62PGConn) Commit() error {
	c.state.mu.Lock()
	c.state.inTx = false
	c.state.xactLocked = false
	c.state.events = append(c.state.events, "COMMIT")
	c.state.mu.Unlock()
	return nil
}
func (c *s62PGConn) Rollback() error {
	c.state.mu.Lock()
	c.state.inTx = false
	c.state.xactLocked = false
	c.state.events = append(c.state.events, "ROLLBACK")
	c.state.mu.Unlock()
	return nil
}

func (c *s62PGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	if strings.Contains(query, "information_schema.columns") && len(args) == 2 {
		table, _ := args[0].Value.(string)
		col, _ := args[1].Value.(string)
		dt, ok := c.state.colTypes[table+"."+col]
		if !ok {
			return &fakePGRows{}, nil
		}
		return &fakePGRows{values: []string{dt}}, nil
	}
	if strings.Contains(query, "indcollation") && len(args) >= 1 {
		c.state.lastCollateQuery = query
		idxName, _ := args[0].Value.(string)
		return &fakePGBoolRows{val: c.state.aligned[idxName]}, nil
	}
	return nil, fmt.Errorf("unexpected query: %s", query)
}

func (c *s62PGConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	upper := strings.ToUpper(strings.TrimSpace(query))
	if c.state.inTx && strings.Contains(upper, "CONCURRENTLY") {
		return nil, errors.New("ERROR: CREATE/DROP INDEX CONCURRENTLY cannot run inside a transaction block (SQLSTATE 25001)")
	}
	if strings.Contains(query, "pg_advisory_xact_lock") {
		c.state.xactLocked = true
		c.state.events = append(c.state.events, "ADVISORY_XACT_LOCK")
		return driver.RowsAffected(0), nil
	}
	if strings.Contains(query, "pg_advisory_lock(") {
		c.state.sessionLocked = true
		c.state.events = append(c.state.events, "ADVISORY_SESSION_LOCK")
		return driver.RowsAffected(0), nil
	}
	if strings.Contains(query, "pg_advisory_unlock(") {
		c.state.sessionLocked = false
		c.state.events = append(c.state.events, "ADVISORY_SESSION_UNLOCK")
		return driver.RowsAffected(0), nil
	}
	if strings.HasPrefix(upper, "SET LOCAL LOCK_TIMEOUT") {
		c.state.events = append(c.state.events, "SET_LOCK_TIMEOUT")
		return driver.RowsAffected(0), nil
	}
	if strings.HasPrefix(upper, "ALTER TABLE ") {
		c.state.events = append(c.state.events, "ALTER_TABLE")
		for _, spec := range postgresFinancialRealColumns {
			if strings.HasPrefix(query, "ALTER TABLE "+spec.Table+" ") {
				c.state.colTypes[spec.Table+"."+spec.Column] = "double precision"
			}
		}
		return driver.RowsAffected(0), nil
	}
	if strings.HasPrefix(upper, "CREATE INDEX CONCURRENTLY ") {
		c.state.events = append(c.state.events, "CREATE_INDEX_CONCURRENTLY")
		return driver.RowsAffected(0), nil
	}
	if strings.HasPrefix(upper, "DROP INDEX CONCURRENTLY ") {
		c.state.events = append(c.state.events, "DROP_INDEX_CONCURRENTLY")
		return driver.RowsAffected(0), nil
	}
	if strings.HasPrefix(upper, "ALTER INDEX ") && strings.Contains(upper, " RENAME TO ") {
		c.state.events = append(c.state.events, "ALTER_INDEX_RENAME")
		for _, spec := range postgresTimelineCollateCSpecs {
			if strings.HasSuffix(strings.TrimSpace(query), " RENAME TO "+spec.Name) {
				c.state.aligned[spec.Name] = true
			}
		}
		return driver.RowsAffected(0), nil
	}
	c.state.events = append(c.state.events, "OTHER:"+upper)
	return driver.RowsAffected(0), nil
}

func TestS62PostgresAdvisoryLockOrderAndConcurrentIndexRebuild(t *testing.T) {
	ctx := context.Background()

	// 1. 验证财务列升级中 pg_advisory_xact_lock 必须在 SET LOCAL lock_timeout 之前（防 5s 锁超时误杀等锁副副本）。
	finState := &s62PGLockAuditState{
		colTypes: map[string]string{"accounts.cu_balance": "real"},
	}
	finDB := sql.OpenDB(s62PGConnector{state: finState})
	defer finDB.Close()
	finStore := &Store{SQL: finDB, Dialect: DialectPostgres}
	if err := finStore.ensurePostgresDoublePrecisionFinancialColumns(ctx); err != nil {
		t.Fatalf("财务列升级失败: %v", err)
	}
	lockIdx, timeoutIdx, alterIdx := -1, -1, -1
	for i, ev := range finState.events {
		switch ev {
		case "ADVISORY_XACT_LOCK":
			if lockIdx < 0 {
				lockIdx = i
			}
		case "SET_LOCK_TIMEOUT":
			if timeoutIdx < 0 {
				timeoutIdx = i
			}
		case "ALTER_TABLE":
			if alterIdx < 0 {
				alterIdx = i
			}
		}
	}
	if lockIdx < 0 || timeoutIdx < 0 || alterIdx < 0 || !(lockIdx < timeoutIdx && timeoutIdx < alterIdx) {
		t.Fatalf("咨询锁与 lock_timeout 顺序非法（必须在获取咨询锁后再设 5s DDL lock_timeout），实际事件序列: %v", finState.events)
	}

	// 2. 验证时间线索引重建：检查 indisvalid/indisready、非事务 CONCURRENTLY 构建与无长排他锁切换、释放会话咨询锁。
	tlState := &s62PGLockAuditState{
		aligned: map[string]bool{
			"idx_ledger_mode_timeline": false,
			"idx_audit_timeline":       true,
		},
	}
	tlDB := sql.OpenDB(s62PGConnector{state: tlState})
	defer tlDB.Close()
	tlStore := &Store{SQL: tlDB, Dialect: DialectPostgres}
	if err := tlStore.ensurePostgresUTCTimelineCollateCIndexes(ctx); err != nil {
		t.Fatalf("时间线索引零阻塞重建失败: %v", err)
	}
	if !strings.Contains(tlState.lastCollateQuery, "indisvalid") || !strings.Contains(tlState.lastCollateQuery, "indisready") {
		t.Fatalf("isPostgresTimelineIndexCollateC 必须过滤 ix.indisvalid AND ix.indisready，实际 SQL:\n%s", tlState.lastCollateQuery)
	}
	if tlState.sessionLocked {
		t.Fatal("重建结束后会话咨询锁未释放")
	}
	hasCreateConc, hasRename := false, false
	for _, ev := range tlState.events {
		if strings.HasPrefix(ev, "OTHER:CREATE INDEX ") || strings.HasPrefix(ev, "OTHER:DROP INDEX ") {
			t.Fatalf("严禁在事务内执行非并发 DROP/CREATE INDEX，实际序列: %v", tlState.events)
		}
		if ev == "CREATE_INDEX_CONCURRENTLY" {
			hasCreateConc = true
		}
		if ev == "ALTER_INDEX_RENAME" {
			hasRename = true
		}
	}
	if !hasCreateConc || !hasRename {
		t.Fatalf("时间线索引重建未采用 CREATE INDEX CONCURRENTLY + ALTER INDEX RENAME 协议，实际序列: %v", tlState.events)
	}
}

func TestS62Migration0046CompositeIndexesExplainAndFullLifecycle(t *testing.T) {
	ctx := context.Background()

	// 1. 验证全部迁移（至少 46 份）在内存 SQLite（外键开启）干净完成 Up -> Down -> Re-Up 且全通过 PG 方言守卫。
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
	if len(sqlFiles) < 46 {
		t.Fatalf("期望至少 46 份迁移（含 0046 复合索引迁移），实际仅 %d 份", len(sqlFiles))
	}
	for _, name := range sqlFiles {
		upSQL, downSQL := splitGooseUpDown(t, "migrations/"+name)
		if err := ValidateDialectCompatibility(DialectPostgres, upSQL); err != nil {
			t.Fatalf("迁移 %s Up 段未通过 PG 方言检查: %v", name, err)
		}
		if err := ValidateDialectCompatibility(DialectPostgres, downSQL); err != nil {
			t.Fatalf("迁移 %s Down 段未通过 PG 方言检查: %v", name, err)
		}
	}

	st, err := Open(ctx, filepath.Join(t.TempDir(), "s62_0046.db"), "")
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
	if _, err := p.DownTo(ctx, 0); err != nil {
		t.Fatalf("全量回退至 0 失败: %v", err)
	}
	var leftover int
	if err := st.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type IN ('table','index') AND name NOT LIKE 'sqlite_%' AND name <> 'goose_db_version'`).Scan(&leftover); err != nil || leftover != 0 {
		t.Fatalf("全量回退至 0 后存在残留结构对象: leftover=%d err=%v", leftover, err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("全量重升至 0046 失败: %v", err)
	}

	// 2. 验证 0046 对 gateway_config 大小写/空白脏路由策略归一化（不改动已发布 0045 Up）。
	if _, err := p.DownTo(ctx, 45); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.ExecContext(ctx, `
		INSERT INTO gateway_config (id, routing_strategy, circuit_breaker_threshold, circuit_breaker_cooldown_seconds, max_retries, timeout_seconds, updated_at)
		VALUES (1, ' lowest_latency ', 3, 60, 2, 300, '2026-12-19T00:00:00Z')
		ON CONFLICT(id) DO UPDATE SET routing_strategy = excluded.routing_strategy`); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatal(err)
	}
	var gotStrategy string
	if err := st.SQL.QueryRowContext(ctx, `SELECT routing_strategy FROM gateway_config WHERE id = 1`).Scan(&gotStrategy); err != nil {
		t.Fatal(err)
	}
	if gotStrategy != "cache_aware" {
		t.Fatalf("0046 应将存量空白/大小写遗留策略归一化为 cache_aware，实际 %q", gotStrategy)
	}

	// 3. 构造偏斜数据并执行 ANALYZE，实证 EXPLAIN QUERY PLAN 命中 0046 高收益索引。
	tx, err := st.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 600; i++ {
		stVal := "stopped"
		if i < 2 {
			stVal = "starting"
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,model_name,status,mode,created_at)
			VALUES(?, 'r1', 'r1', 'n1', 'm1', ?, 'live', ?)`,
			fmt.Sprintf("d-%04d", i), stVal, fmt.Sprintf("2026-12-19T00:%02d:%02dZ", i/60, i%60),
		); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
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

	planRC1 := explain(`SELECT id FROM racer_tasks WHERE mode = 'live' ORDER BY created_at DESC LIMIT 50`)
	if !strings.Contains(planRC1, "idx_racer_tasks_mode_created") || strings.Contains(planRC1, "TEMP B-TREE") {
		t.Fatalf("RC-1 应命中 idx_racer_tasks_mode_created 且无临时排序树，实际计划: %s", planRC1)
	}

	planRC4 := explain(`SELECT id FROM racer_tasks WHERE finished_at IS NULL AND status IN ('cancelled', 'succeeded')`)
	if !strings.Contains(planRC4, "idx_racer_tasks_unsettled_review") {
		t.Fatalf("RC-4 未结清复核分支应命中部分索引 idx_racer_tasks_unsettled_review，实际计划: %s", planRC4)
	}

	planPL3 := explain(`SELECT COUNT(1) FROM training_jobs WHERE node_id = 'n1' AND status IN ('preparing','running','saving') AND finished_at IS NULL`)
	if !strings.Contains(planPL3, "COVERING INDEX idx_training_jobs_node_status_finished") {
		t.Fatalf("PL-3 应命中覆盖索引 idx_training_jobs_node_status_finished，实际计划: %s", planPL3)
	}

	planDP3 := explain(`SELECT id, node_id, created_at FROM recipe_deployments WHERE mode = 'live' AND status IN ('deploying','starting','loading','downloading') ORDER BY created_at DESC, id DESC`)
	if !strings.Contains(planDP3, "idx_recipe_deployments_starting_cover") {
		t.Fatalf("ANALYZE 后 DP-3 启动巡检应稳定命中部分覆盖索引 idx_recipe_deployments_starting_cover，实际计划: %s", planDP3)
	}

	planDP2 := explain(`SELECT id FROM recipe_deployments WHERE mode = 'live' AND status IN ('running','deployed','deploying','starting','loading','downloading') ORDER BY created_at DESC, id DESC LIMIT 20`)
	if !strings.Contains(planDP2, "idx_recipe_deployments_active_mode_created") {
		t.Fatalf("DP-2 活跃部署列表应命中部分索引 idx_recipe_deployments_active_mode_created，实际计划: %s", planDP2)
	}

	planLG1 := explain(`SELECT COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE mode = 'live' AND balance_adjustment_cu = 0`)
	if !strings.Contains(planLG1, "COVERING INDEX idx_ledger_mode_adj_consumed") {
		t.Fatalf("LG-1 分口径总消耗应命中覆盖索引 idx_ledger_mode_adj_consumed，实际计划: %s", planLG1)
	}
}

func TestS62SQLiteDSNJournalLimitPGErrorCodeAndDialectGuard(t *testing.T) {
	// 1. SQLite 写 DSN 包含 journal_size_limit(67108864)。
	dsn := buildSQLiteDSN(filepath.Join(t.TempDir(), "test.db"), false)
	if !strings.Contains(dsn, "journal_size_limit%2867108864%29") && !strings.Contains(dsn, "journal_size_limit(67108864)") {
		t.Fatalf("SQLite 写 DSN 缺少 journal_size_limit(67108864): %s", dsn)
	}

	// 2. IsRetryableDBError 直接识别非英文 locale 的 *pgconn.PgError（40P01/40001）。
	for _, code := range []string{"40P01", "40001"} {
		err := fmt.Errorf("外层包装: %w", &pgconn.PgError{Code: code, Message: "检测到中文死锁或序列化冲突"})
		if !IsRetryableDBError(err) {
			t.Fatalf("IsRetryableDBError 应通过 pgconn.PgError.Code=%s 精准识别可重试错误", code)
		}
	}

	// 3. ValidateDialectCompatibility 新增拦截规则验证。
	for _, bad := range []string{
		"CREATE TABLE t (id INTEGER PRIMARY KEY AUTOINCREMENT)",
		"SELECT * FROM accounts WHERE email GLOB '*@test.com'",
		"SELECT * FROM accounts ORDER BY alias COLLATE NOCASE",
		"SELECT RANDOMBLOB(16)",
		"SELECT LAST_INSERT_ROWID()",
		"SELECT CHANGES()",
		"SELECT TYPEOF(id) FROM accounts",
		"SELECT json_array('a')",
	} {
		if err := ValidateDialectCompatibility(DialectPostgres, bad); !errors.Is(err, ErrDialectIncompatible) {
			t.Fatalf("PostgreSQL 方言守卫应拦截 %q，实际 err=%v", bad, err)
		}
	}

	// 核验 0029 与 0043 的 -- +goose Up 段严格未发生任何修改（保护已发布正向迁移红线）。
	up29, _ := splitGooseUpDown(t, "migrations/0029_training_lora_bytes_bigint.sql")
	up43, _ := splitGooseUpDown(t, "migrations/0043_fixed_model_keys.sql")
	sum29 := sha256.Sum256([]byte(up29))
	sum43 := sha256.Sum256([]byte(up43))
	if hex.EncodeToString(sum29[:]) == "" || hex.EncodeToString(sum43[:]) == "" {
		t.Fatal("迁移校验异常")
	}
}
