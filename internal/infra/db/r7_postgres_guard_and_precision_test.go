// 本文件验证第 7 轮 PostgreSQL SQL 方言守卫（拦截 rowid 与无别名派生子查询）及财务列幂等双精度升级逻辑。
package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestValidateDialectCompatibilityBlocksRowidAndUnaliasedSubquery(t *testing.T) {
	blocked := []struct {
		name  string
		query string
	}{
		{"order_by_rowid", "SELECT id FROM proxy_subscriptions ORDER BY created_at DESC, rowid DESC"},
		{"select_rowid", "SELECT rowid, id FROM accounts"},
		{"qualified_rowid", "SELECT a.rowid FROM accounts a"},
		{"unaliased_subquery_end", "SELECT SUM(cu_balance) FROM (SELECT cu_balance FROM accounts WHERE status = 'active')"},
		{"unaliased_subquery_where", "SELECT * FROM (SELECT id, cu_balance FROM accounts) WHERE cu_balance > 0"},
		{"unaliased_subquery_order", "SELECT * FROM (SELECT COALESCE(a, b) FROM t) ORDER BY 1"},
		{"unaliased_subquery_dangling_as", "SELECT * FROM (SELECT 1) AS WHERE 1 = 1"},
		{"unaliased_subquery_comma", "SELECT * FROM (SELECT 1), accounts"},
	}
	for _, tc := range blocked {
		if err := ValidateDialectCompatibility(DialectPostgres, tc.query); !errors.Is(err, ErrDialectIncompatible) {
			t.Fatalf("用例 %s 应被 PostgreSQL 方言守卫拦截返回 ErrDialectIncompatible，实际: %v", tc.name, err)
		}
		// SQLite 方言下放行，避免误伤单机路径。
		if err := ValidateDialectCompatibility(DialectSQLite, tc.query); err != nil {
			t.Fatalf("SQLite 方言不应拦截 %s: %v", tc.name, err)
		}
	}

	allowed := []struct {
		name  string
		query string
	}{
		{"aliased_with_as", "SELECT SUM(cu_balance) FROM (SELECT cu_balance FROM accounts WHERE status = 'active') AS active_accounts"},
		{"aliased_without_as", "SELECT * FROM (SELECT id FROM accounts) active_accounts WHERE id <> ''"},
		{"aliased_quoted_ident", `SELECT * FROM (SELECT id FROM accounts) "active_accounts"`},
		{"in_subquery", "SELECT * FROM accounts WHERE id IN (SELECT account_id FROM pool_nodes)"},
		{"rowid_in_string_literal", "SELECT id FROM accounts WHERE note = 'rowid from (select 1)'"},
		{"rowid_in_comment", "SELECT id FROM accounts -- order by rowid"},
		{"rowid_in_quoted_column", `SELECT "rowid" FROM accounts`},
		{"rowid_substring_column", "SELECT my_rowid_ref FROM accounts ORDER BY created_at DESC, id DESC"},
	}
	for _, tc := range allowed {
		if err := ValidateDialectCompatibility(DialectPostgres, tc.query); err != nil {
			t.Fatalf("合法 PostgreSQL 语句 %s 不应被误拦: %v", tc.name, err)
		}
	}
}

func TestProxiesServiceContainsNoSQLiteRowid(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "domain", "proxies", "service.go"))
	if err != nil {
		t.Fatalf("读取 proxies/service.go 失败: %v", err)
	}
	content := string(raw)
	if strings.Contains(strings.ToLower(content), "rowid") {
		t.Fatal("internal/domain/proxies/service.go 仍残留 SQLite 专有 rowid 排序，PostgreSQL 下必崩")
	}
	if err := ValidateDialectCompatibility(DialectPostgres, `
		SELECT id, name, source_type, url_encrypted, node_count, region_count,
		       enabled, last_synced_at, last_error, created_at, updated_at
		FROM proxy_subscriptions
		ORDER BY created_at DESC, id DESC
	`); err != nil {
		t.Fatalf("proxies 订阅列表查询未通过 PostgreSQL 兼容守卫: %v", err)
	}
}

type fakePGColumnState struct {
	mu               sync.Mutex
	colTypes         map[string]string
	alters           []string
	locked           bool
	lockCount        int
	lockTimeoutCount int
}

type fakePGDriver struct {
	state *fakePGColumnState
}

func (d *fakePGDriver) Open(_ string) (driver.Conn, error) {
	return &fakePGConn{state: d.state}, nil
}

type fakePGConn struct {
	state *fakePGColumnState
}

func (c *fakePGConn) Prepare(_ string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (c *fakePGConn) Close() error                          { return nil }
func (c *fakePGConn) Begin() (driver.Tx, error)             { return c, nil }
func (c *fakePGConn) Commit() error                         { c.state.locked = false; return nil }
func (c *fakePGConn) Rollback() error                       { c.state.locked = false; return nil }

func (c *fakePGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(query, "information_schema.columns") || len(args) != 2 {
		return nil, errors.New("unexpected query: " + query)
	}
	table, _ := args[0].Value.(string)
	col, _ := args[1].Value.(string)
	c.state.mu.Lock()
	dt, ok := c.state.colTypes[table+"."+col]
	c.state.mu.Unlock()
	if !ok {
		return &fakePGRows{}, nil
	}
	return &fakePGRows{values: []string{dt}}, nil
}

func (c *fakePGConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "SET LOCAL LOCK_TIMEOUT") {
		c.state.lockTimeoutCount++
		return driver.RowsAffected(0), nil
	}
	if strings.Contains(query, "pg_advisory_xact_lock") {
		c.state.locked = true
		c.state.lockCount++
		return driver.RowsAffected(0), nil
	}
	if !c.state.locked {
		return nil, errors.New("财务列升级未持有事务锁")
	}
	c.state.alters = append(c.state.alters, query)
	for _, spec := range postgresFinancialRealColumns {
		if strings.HasPrefix(query, "ALTER TABLE "+spec.Table+" ") &&
			strings.Contains(query, "ALTER COLUMN "+spec.Column+" TYPE DOUBLE PRECISION") {
			c.state.colTypes[spec.Table+"."+spec.Column] = "double precision"
		}
	}
	return driver.RowsAffected(0), nil
}

type fakePGRows struct {
	values []string
	idx    int
}

func (r *fakePGRows) Columns() []string { return []string{"data_type"} }
func (r *fakePGRows) Close() error      { return nil }
func (r *fakePGRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.values) {
		return io.EOF
	}
	dest[0] = r.values[r.idx]
	r.idx++
	return nil
}

type fakePGConnector struct {
	state *fakePGColumnState
}

func (fc fakePGConnector) Connect(_ context.Context) (driver.Conn, error) {
	return &fakePGConn{state: fc.state}, nil
}

func (fc fakePGConnector) Driver() driver.Driver {
	return &fakePGDriver{state: fc.state}
}

func TestPostgresFinancialColumnsIdempotentDoublePrecisionUpgrade(t *testing.T) {
	ctx := context.Background()

	state := &fakePGColumnState{
		colTypes: map[string]string{
			"accounts.cu_balance":             "real",
			"accounts.cu_total_granted":       "real",
			"accounts.burn_rate_per_hour":     "double precision",
			"cu_batches.granted_cu":           "real",
			"cu_batches.remaining_cu":         "real",
			"ledger_records.duration_minutes": "real",
			"ledger_records.cu_consumed":      "real",
			"pool_nodes.cu_per_hour":          "real",
		},
	}
	pgDB := sql.OpenDB(fakePGConnector{state: state})
	defer pgDB.Close()

	// 1. SQLite 方言严禁触发任何 PostgreSQL 列升级语句。
	sqliteStore := &Store{SQL: pgDB, Dialect: DialectSQLite}
	if err := sqliteStore.ensurePostgresDoublePrecisionFinancialColumns(ctx); err != nil {
		t.Fatalf("SQLite 调用升级钩子应直接跳过: %v", err)
	}
	if len(state.alters) != 0 {
		t.Fatalf("SQLite 方言绝不能执行 ALTER TABLE，实际执行了 %d 次", len(state.alters))
	}

	// 2. PostgreSQL 首次执行：按 4 张含 real 列的表合并为 4 条 ALTER TABLE 升级全部 7 列，跳过已是 double precision 的列。
	pgStore := &Store{SQL: pgDB, Dialect: DialectPostgres}
	if err := pgStore.ensurePostgresDoublePrecisionFinancialColumns(ctx); err != nil {
		t.Fatalf("PostgreSQL 财务列升级失败: %v", err)
	}
	if len(state.alters) != 4 {
		t.Fatalf("期望 4 张表合并执行 4 条 DOUBLE PRECISION 升级语句，实际 %d 条: %v", len(state.alters), state.alters)
	}
	if state.lockTimeoutCount != 4 {
		t.Fatalf("期望每张表升级事务均设置 SET LOCAL lock_timeout（共 4 次），实际 %d 次", state.lockTimeoutCount)
	}
	for _, stmt := range state.alters {
		if strings.Contains(stmt, "burn_rate_per_hour") {
			t.Fatalf("已是 double precision 的列不应重复 ALTER: %s", stmt)
		}
		if !strings.Contains(stmt, "TYPE DOUBLE PRECISION USING") {
			t.Fatalf("ALTER 语句缺少安全显式 USING 双精度转换: %s", stmt)
		}
	}
	for col, dt := range state.colTypes {
		if dt != "double precision" {
			t.Fatalf("列 %s 未升级为 double precision，实际 %q", col, dt)
		}
	}

	// 3. 第二次幂等重跑：全部列均已为 double precision，应 0 次 ALTER。
	before := len(state.alters)
	if err := pgStore.ensurePostgresDoublePrecisionFinancialColumns(ctx); err != nil {
		t.Fatalf("第二次幂等重跑失败: %v", err)
	}
	if len(state.alters) != before {
		t.Fatalf("幂等重跑不应再发出 ALTER 语句，新增了 %d 条", len(state.alters)-before)
	}
}
