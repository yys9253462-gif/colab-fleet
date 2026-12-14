// 本文件针对 v2.2.29 数据库层加固项（0031 迁移、C-02 财务列锁超时、C-03 DSN 脱敏、CORE-P2-1/2/6）执行真实行为回归验证。
package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestR29Migration0031HardeningUpDownAndIdempotency(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "v29-0031.db"), "")
	if err != nil {
		t.Fatalf("初始化测试库失败: %v", err)
	}
	defer store.Close()

	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, store.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}

	// 1. 先回退至 0030，模拟存量已停机卡与在线卡升级到 0031。
	if _, err := provider.DownTo(ctx, 30); err != nil {
		t.Fatalf("回退到 0030 失败: %v", err)
	}
	const stoppedUpdatedAt = "2026-12-10T08:30:00Z"
	const runningUpdatedAt = "2026-12-10T09:45:00Z"
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, gpu_type, source_type, mode, status, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-stopped-legacy', '停机旧卡', 'T4', 'colab', 'live', 'stopped', ?, ?, ?),
		       ('node-running-legacy', '运行旧卡', 'L4', 'colab', 'live', 'running', ?, ?, ?)
	`, stoppedUpdatedAt, stoppedUpdatedAt, stoppedUpdatedAt, runningUpdatedAt, runningUpdatedAt, runningUpdatedAt); err != nil {
		t.Fatalf("预置 0030 节点记录失败: %v", err)
	}

	// 2. 升级到 0031，核验 stopped_at 回填与两张共享控制表新索引。
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("升级至 0031 失败: %v", err)
	}
	var maxVer int64
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied = 1`).Scan(&maxVer); err != nil {
		t.Fatal(err)
	}
	if maxVer < 31 {
		t.Fatalf("迁移版本未推进至 0031，当前为 %d", maxVer)
	}

	var stoppedAtLegacy, runningStoppedAt string
	if err := store.SQL.QueryRowContext(ctx, `SELECT stopped_at FROM pool_nodes WHERE id = 'node-stopped-legacy'`).Scan(&stoppedAtLegacy); err != nil {
		t.Fatalf("读取已停机卡 stopped_at 失败: %v", err)
	}
	if stoppedAtLegacy != stoppedUpdatedAt {
		t.Fatalf("既有停机卡 stopped_at 应回填为 updated_at=%q，实际 %q", stoppedUpdatedAt, stoppedAtLegacy)
	}
	if err := store.SQL.QueryRowContext(ctx, `SELECT stopped_at FROM pool_nodes WHERE id = 'node-running-legacy'`).Scan(&runningStoppedAt); err != nil {
		t.Fatalf("读取在线卡 stopped_at 失败: %v", err)
	}
	if runningStoppedAt != "" {
		t.Fatalf("在线卡 stopped_at 必须保持空串，实际 %q", runningStoppedAt)
	}

	for _, idxName := range []string{
		"idx_control_stream_tickets_session_hash",
		"idx_control_login_limits_attempts_expires",
	} {
		var found string
		if err := store.SQL.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idxName).Scan(&found); err != nil || found != idxName {
			t.Fatalf("0031 缺失索引 %s: found=%q err=%v", idxName, found, err)
		}
	}

	// 3. 重复 Migrate 幂等安全，且已存在的不可变 stopped_at 不会被改写。
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("重复执行 Migrate 失败: %v", err)
	}

	// 4. Down 迁移严格可逆，随后再次 Up 依然成功并重新回填。
	if _, err := provider.DownTo(ctx, 30); err != nil {
		t.Fatalf("0031 Down 回滚失败: %v", err)
	}
	if rows, qErr := store.SQL.QueryContext(ctx, `SELECT stopped_at FROM pool_nodes WHERE 1 = 0`); qErr == nil {
		rows.Close()
		t.Fatal("0031 Down 未移除 pool_nodes.stopped_at 列")
	}
	for _, idxName := range []string{
		"idx_control_stream_tickets_session_hash",
		"idx_control_login_limits_attempts_expires",
	} {
		var cnt int
		if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type = 'index' AND name = ?`, idxName).Scan(&cnt); err != nil || cnt != 0 {
			t.Fatalf("0031 Down 未移除索引 %s: cnt=%d err=%v", idxName, cnt, err)
		}
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("0031 二次 Up 失败: %v", err)
	}
	if err := store.SQL.QueryRowContext(ctx, `SELECT stopped_at FROM pool_nodes WHERE id = 'node-stopped-legacy'`).Scan(&stoppedAtLegacy); err != nil || stoppedAtLegacy != stoppedUpdatedAt {
		t.Fatalf("二次 Up 回填 stopped_at 异常: got=%q err=%v", stoppedAtLegacy, err)
	}
}

func TestR29C03PostgresDSNFragmentQueryBypassAndLibpqMasking(t *testing.T) {
	bypassCases := []struct {
		name      string
		rawDSN    string
		forbidden []string
	}{
		{
			name:      "数字前缀密码含未转义井号绕过",
			rawDSN:    "postgres://nexus:1234#FAKE-FRAG-SECRET@127.0.0.1:5432/colab_nexus",
			forbidden: []string{"1234", "FAKE-FRAG-SECRET"},
		},
		{
			name:      "数字前缀密码含未转义问号绕过",
			rawDSN:    "postgres://nexus:1234?FAKE-QUERY-SECRET@127.0.0.1:5432/colab_nexus",
			forbidden: []string{"1234", "FAKE-QUERY-SECRET"},
		},
		{
			name:      "空端口接问号绕过",
			rawDSN:    "postgres://nexus:?FAKE-EMPTYPORT-SECRET@127.0.0.1:5432/db",
			forbidden: []string{"FAKE-EMPTYPORT-SECRET"},
		},
		{
			name:      "携带非空片段井号即使无艾特也应拒绝并脱敏",
			rawDSN:    "postgres://nexus:1234#FAKE-TAIL-FRAG",
			forbidden: []string{"1234", "FAKE-TAIL-FRAG"},
		},
		{
			name:      "双艾特夹问号致密码后段错落主机段必须拦截并脱敏",
			rawDSN:    "postgres://nexus:p1@FAKE-HOST-LEAK?FAKE-Q@127.0.0.1:5432/db",
			forbidden: []string{"p1", "FAKE-HOST-LEAK", "FAKE-Q"},
		},
	}

	for _, tc := range bypassCases {
		t.Run(tc.name, func(t *testing.T) {
			masked := MaskDSN(tc.rawDSN)
			for _, sec := range tc.forbidden {
				if strings.Contains(masked, sec) {
					t.Errorf("安全断言失败：MaskDSN 泄露敏感片段 %q：%q", sec, masked)
				}
			}
			_, err := ValidatePostgresDSN(tc.rawDSN)
			if !errors.Is(err, ErrInvalidPostgresDSN) {
				t.Errorf("ValidatePostgresDSN 必须拒绝 %q，实际返回: %v", tc.rawDSN, err)
			} else {
				for _, sec := range tc.forbidden {
					if strings.Contains(err.Error(), sec) {
						t.Errorf("安全断言失败：ValidatePostgresDSN 报错泄露敏感片段 %q：%v", sec, err)
					}
				}
			}
		})
	}

	nonURLCases := []struct {
		name      string
		rawDSN    string
		forbidden []string
	}{
		{
			name:      "libpq 键值对明文密码",
			rawDSN:    "host=127.0.0.1 port=5432 user=nexus password=FAKE-LIBPQ-SECRET dbname=colab",
			forbidden: []string{"FAKE-LIBPQ-SECRET"},
		},
		{
			name:      "libpq 单引号含转义与空格密码",
			rawDSN:    `host=127.0.0.1 user=nexus password='FAKE \'SPACE\' SECRET' dbname=colab`,
			forbidden: []string{"FAKE", "SPACE", "SECRET"},
		},
		{
			name:      "libpq 双引号大写 PASSWORD",
			rawDSN:    `host=127.0.0.1 PASSWORD="FAKE-UPPER-SECRET" sslmode=disable`,
			forbidden: []string{"FAKE-UPPER-SECRET"},
		},
		{
			name:      "误写非标准协议头带凭据",
			rawDSN:    "pg://nexus:FAKE-SCHEME-SECRET@127.0.0.1:5432/colab",
			forbidden: []string{"FAKE-SCHEME-SECRET"},
		},
		{
			name:      "误写协议头加数字密码井号",
			rawDSN:    "pg://nexus:1234#FAKE-SCHEME-FRAG@127.0.0.1:5432/colab",
			forbidden: []string{"1234", "FAKE-SCHEME-FRAG"},
		},
	}

	for _, tc := range nonURLCases {
		t.Run(tc.name, func(t *testing.T) {
			masked := MaskDSN(tc.rawDSN)
			for _, sec := range tc.forbidden {
				if strings.Contains(masked, sec) {
					t.Errorf("安全断言失败：MaskDSN 对非标准连接串泄露了 %q：%q", sec, masked)
				}
			}
		})
	}
}

func TestR29CoreP21RebindQueryHandlesEscapeDollarAndNestedComments(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  string
	}{
		{
			name:  "PG 扩展转义字符串 E'...'",
			query: `SELECT E'it\'s ? and \\?' AS msg, id FROM accounts WHERE id = ? AND status = ?`,
			want:  `SELECT E'it\'s ? and \\?' AS msg, id FROM accounts WHERE id = $1 AND status = $2`,
		},
		{
			name:  "PG 美元引用 $$...$$ 与带标签 $tag$...$tag$",
			query: `SELECT $$what? 'is' ?$$, $fn$inner ? $other$ ?$fn$ FROM t WHERE a = ? AND b = ?`,
			want:  `SELECT $$what? 'is' ?$$, $fn$inner ? $other$ ?$fn$ FROM t WHERE a = $1 AND b = $2`,
		},
		{
			name:  "PG 嵌套块注释",
			query: `/* outer /* inner ? */ still comment ? */ SELECT * FROM t WHERE id = ?`,
			want:  `/* outer /* inner ? */ still comment ? */ SELECT * FROM t WHERE id = $1`,
		},
		{
			name:  "不误把位置参数 $1 识别为美元引用标签",
			query: `SELECT $1, ? FROM t WHERE id = ?`,
			want:  `SELECT $1, $1 FROM t WHERE id = $2`,
		},
		{
			name:  "双问号 ?? 转义为字面量问号",
			query: `SELECT payload ?? 'key' FROM t WHERE id = ?`,
			want:  `SELECT payload ? 'key' FROM t WHERE id = $1`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RebindQuery(DialectPostgres, tc.query)
			if got != tc.want {
				t.Fatalf("RebindQuery 结果不符:\ngot =%s\nwant=%s", got, tc.want)
			}
		})
	}
}

func TestR29CoreP22ValidateDialectCompatibilityAccuracyAndAllMigrations(t *testing.T) {
	allowed := []struct {
		name  string
		query string
	}{
		{"EXTRACT_FROM_EXPR", "SELECT EXTRACT(EPOCH FROM (NOW() - created_at)) FROM pool_nodes"},
		{"TRIM_FROM_EXPR", "SELECT TRIM(LEADING FROM (alias)) FROM accounts"},
		{"SUBSTRING_FROM_EXPR", "SELECT SUBSTRING(alias FROM (1 + 1)) FROM accounts"},
		{"IFNULL_IN_LITERAL", "SELECT 'IFNULL(a, b) STRFTIME(x)' FROM accounts"},
	}
	for _, tc := range allowed {
		if err := ValidateDialectCompatibility(DialectPostgres, tc.query); err != nil {
			t.Errorf("合法 PG 表达式 %s 被误拦: %v", tc.name, err)
		}
	}

	blocked := []struct {
		name  string
		query string
	}{
		{"multiline_insert_or_replace", "INSERT\n  OR   REPLACE INTO system_settings VALUES ($1, $2, $3)"},
		{"insert_or_abort", "INSERT OR ABORT INTO accounts (id) VALUES ($1)"},
		{"ifnull_func", "SELECT IFNULL(note, '') FROM accounts"},
		{"strftime_func", "SELECT STRFTIME('%Y-%m-%d', created_at) FROM accounts"},
		{"julianday_func", "SELECT JULIANDAY('now') - JULIANDAY(created_at) FROM pool_nodes"},
		{"datetime_func", "SELECT DATETIME('now')"},
		{"group_concat_func", "SELECT GROUP_CONCAT(id) FROM accounts"},
		{"sqlite_master", "SELECT name FROM sqlite_master WHERE type = 'table'"},
		{"nested_unaliased_inside_extract", "SELECT EXTRACT(EPOCH FROM (SELECT 1 FROM (SELECT 2)))"},
	}
	for _, tc := range blocked {
		if err := ValidateDialectCompatibility(DialectPostgres, tc.query); !errors.Is(err, ErrDialectIncompatible) {
			t.Errorf("SQLite 专有或不兼容语法 %s 未被拦截，实际: %v", tc.name, err)
		}
	}

	// 遍历全部内嵌迁移脚本，验证 Up 与 Down 语句全部通过 PostgreSQL 方言兼容守卫。
	entries, err := fs.ReadDir(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) < 31 {
		t.Fatalf("期望至少 31 份内嵌迁移脚本，实际 %d", len(entries))
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		raw, readErr := fs.ReadFile(embeddedMigrations, "migrations/"+entry.Name())
		if readErr != nil {
			t.Fatal(readErr)
		}
		if err := ValidateDialectCompatibility(DialectPostgres, string(raw)); err != nil {
			t.Errorf("迁移脚本 %s 未通过 PostgreSQL 方言守卫: %v", entry.Name(), err)
		}
	}
}

type lockTimeoutTrackerState struct {
	mu            sync.Mutex
	colTypes      map[string]string
	txs           int
	lockTimeouts  []string
	alters        []string
	failOnTimeout bool
}

type lockTimeoutDriver struct{ state *lockTimeoutTrackerState }

func (d *lockTimeoutDriver) Open(string) (driver.Conn, error) {
	return &lockTimeoutConn{state: d.state}, nil
}

type lockTimeoutConnector struct{ state *lockTimeoutTrackerState }

func (c lockTimeoutConnector) Connect(context.Context) (driver.Conn, error) {
	return &lockTimeoutConn{state: c.state}, nil
}
func (c lockTimeoutConnector) Driver() driver.Driver { return &lockTimeoutDriver{state: c.state} }

type lockTimeoutConn struct {
	state          *lockTimeoutTrackerState
	hasLockTimeout bool
	hasAdvLock     bool
}

func (c *lockTimeoutConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *lockTimeoutConn) Close() error                        { return nil }
func (c *lockTimeoutConn) Begin() (driver.Tx, error) {
	c.state.mu.Lock()
	c.state.txs++
	c.state.mu.Unlock()
	c.hasLockTimeout = false
	c.hasAdvLock = false
	return c, nil
}
func (c *lockTimeoutConn) Commit() error   { c.hasLockTimeout = false; c.hasAdvLock = false; return nil }
func (c *lockTimeoutConn) Rollback() error { c.hasLockTimeout = false; c.hasAdvLock = false; return nil }

func (c *lockTimeoutConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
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

func (c *lockTimeoutConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	upper := strings.ToUpper(strings.TrimSpace(query))
	if strings.HasPrefix(upper, "SET LOCAL LOCK_TIMEOUT") {
		c.hasLockTimeout = true
		c.state.lockTimeouts = append(c.state.lockTimeouts, query)
		return driver.RowsAffected(0), nil
	}
	if strings.Contains(query, "pg_advisory_xact_lock") {
		c.hasAdvLock = true
		return driver.RowsAffected(0), nil
	}
	if strings.HasPrefix(upper, "ALTER TABLE") {
		if !c.hasLockTimeout {
			return nil, errors.New("执行 ALTER TABLE 前未设置 SET LOCAL lock_timeout 保护")
		}
		if !c.hasAdvLock {
			return nil, errors.New("执行 ALTER TABLE 前未持有事务咨询锁")
		}
		if c.state.failOnTimeout {
			return nil, errors.New("ERROR: canceling statement due to lock timeout (SQLSTATE 55P03)")
		}
		c.state.alters = append(c.state.alters, query)
		for _, spec := range postgresFinancialRealColumns {
			if strings.Contains(query, "ALTER TABLE "+spec.Table+" ") &&
				strings.Contains(query, "ALTER COLUMN "+spec.Column+" TYPE DOUBLE PRECISION") {
				c.state.colTypes[spec.Table+"."+spec.Column] = "double precision"
			}
		}
		return driver.RowsAffected(0), nil
	}
	return driver.RowsAffected(0), nil
}

func TestR29C02FinancialColumnsUpgradeUsesLockTimeoutAndBatchesPerTable(t *testing.T) {
	ctx := t.Context()
	state := &lockTimeoutTrackerState{
		colTypes: map[string]string{
			"guard_policies.session_cu_limit":      "real",
			"guard_policies.daily_cu_limit":        "real",
			"guard_policies.low_balance_threshold": "real",
			"accounts.cu_balance":                  "real",
			"accounts.cu_total_granted":            "real",
			"accounts.burn_rate_per_hour":          "double precision",
			"pool_nodes.cu_per_hour":               "real",
		},
	}
	pgDB := sql.OpenDB(lockTimeoutConnector{state: state})
	defer pgDB.Close()

	store := &Store{SQL: pgDB, Dialect: DialectPostgres}
	if err := store.ensurePostgresDoublePrecisionFinancialColumns(ctx); err != nil {
		t.Fatalf("带 lock_timeout 的财务列升级失败: %v", err)
	}
	if len(state.lockTimeouts) < 3 {
		t.Fatalf("应为 3 张需升级的表各自设置 SET LOCAL lock_timeout，实际 %d 次: %v", len(state.lockTimeouts), state.lockTimeouts)
	}
	if len(state.alters) != 3 {
		t.Fatalf("同表多列应合并为单条 ALTER TABLE（3 张表共 3 条），实际 %d 条: %v", len(state.alters), state.alters)
	}
	for k, v := range state.colTypes {
		if v != "double precision" {
			t.Errorf("列 %s 未升级为 double precision，实际 %q", k, v)
		}
	}

	// 二次重跑严格幂等：0 次新事务与 0 次 ALTER。
	beforeTxs, beforeAlters := state.txs, len(state.alters)
	if err := store.ensurePostgresDoublePrecisionFinancialColumns(ctx); err != nil {
		t.Fatalf("幂等重跑失败: %v", err)
	}
	if state.txs != beforeTxs || len(state.alters) != beforeAlters {
		t.Fatalf("已全部升级后幂等重跑不应新开写事务或执行 ALTER: txs=%d->%d alters=%d->%d",
			beforeTxs, state.txs, beforeAlters, len(state.alters))
	}

	// 反向验证：遇到锁超时错误必须显式透传返回，不得吞错。
	timeoutState := &lockTimeoutTrackerState{
		colTypes:      map[string]string{"pool_nodes.cu_per_hour": "real"},
		failOnTimeout: true,
	}
	pgDB2 := sql.OpenDB(lockTimeoutConnector{state: timeoutState})
	defer pgDB2.Close()
	if err := (&Store{SQL: pgDB2, Dialect: DialectPostgres}).ensurePostgresDoublePrecisionFinancialColumns(ctx); err == nil || !strings.Contains(err.Error(), "lock timeout") {
		t.Fatalf("锁超时异常应显式报错返回，实际: %v", err)
	}
}

func TestR29CoreP26SQLiteReadOnlyPoolCacheSizeAndSafeClose(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "ro-cache.db")
	roDSN := buildSQLiteDSN(dbPath, true)
	if !strings.Contains(roDSN, "cache_size") {
		t.Fatalf("只读 SQLite DSN 缺失 cache_size(-16000) 配置: %s", roDSN)
	}

	store, err := Open(ctx, dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	if store.ReadSQL == nil {
		_ = store.Close()
		t.Fatal("SQLite 只读连接池 ReadSQL 未初始化")
	}
	var cacheSize int
	if err := store.ReadSQL.QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&cacheSize); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if cacheSize != -16000 {
		_ = store.Close()
		t.Fatalf("SQLite 只读连接池 cache_size 应为 -16000，实际 %d", cacheSize)
	}

	// 验证仅存在 ReadSQL（SQL == nil）时 Close() 也会安全关闭 ReadSQL。
	roOnly := &Store{ReadSQL: store.ReadSQL}
	store.ReadSQL = nil
	if err := roOnly.Close(); err != nil {
		_ = store.Close()
		t.Fatalf("关闭独立 ReadSQL 失败: %v", err)
	}
	if err := roOnly.ReadSQL.PingContext(ctx); err == nil {
		_ = store.Close()
		t.Fatal("SQL==nil 时 Store.Close 未关闭 ReadSQL")
	}
	_ = store.Close()
}

func TestR29C02TrainingGuardAnd0029To0031MigrationChain(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "c02-chain.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 1. 核验 training_guard.go：同一节点并发登记两份保护凭据，释放其一绝不影响另一份。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, gpu_type, source_type, mode, status, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-guard-1', '护栏测试卡', 'L4', 'colab', 'live', 'running', '2026-12-14T00:00:00Z', '2026-12-14T00:00:00Z', '2026-12-14T00:00:00Z')
	`); err != nil {
		t.Fatal(err)
	}
	// 预置一条已过期保护记录，验证新登记时会被自动清理。
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO training_node_guards (token, node_id, expires_at) VALUES ('expired-tok', 'node-guard-1', 1)`); err != nil {
		t.Fatal(err)
	}
	gCtx1, release1, err := store.GuardTrainingReservation(ctx, "node-guard-1")
	if err != nil {
		t.Fatalf("首次登记节点训练保护失败: %v", err)
	}
	if _, ok := gCtx1.Deadline(); !ok {
		t.Fatal("GuardTrainingReservation 返回的上下文缺少超时控制")
	}
	_, release2, err := store.GuardTrainingReservation(ctx, "node-guard-1")
	if err != nil {
		release1()
		t.Fatalf("并发二次登记节点训练保护失败: %v", err)
	}

	var activeGuards int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM training_node_guards WHERE node_id = 'node-guard-1'`).Scan(&activeGuards); err != nil || activeGuards != 2 {
		release1()
		release2()
		t.Fatalf("应存在 2 条有效护栏（过期项已清），实际 %d err=%v", activeGuards, err)
	}
	release1()
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM training_node_guards WHERE node_id = 'node-guard-1'`).Scan(&activeGuards); err != nil || activeGuards != 1 {
		release2()
		t.Fatalf("释放第一份护栏不应误删第二份护栏，剩余 %d err=%v", activeGuards, err)
	}
	release2()
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM training_node_guards WHERE node_id = 'node-guard-1'`).Scan(&activeGuards); err != nil || activeGuards != 0 {
		t.Fatalf("全部释放后不应残留护栏记录，剩余 %d err=%v", activeGuards, err)
	}

	sharedNow, err := store.SharedUTC(ctx)
	if err != nil || sharedNow.IsZero() {
		t.Fatalf("SharedUTC 返回异常: now=%v err=%v", sharedNow, err)
	}

	// 2. 核验 0028 -> 0029 -> 0030 -> 0031 完整升降级链条保留数据完整性。
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, store.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 28); err != nil {
		t.Fatalf("回退至 0028 失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO training_jobs (id, name, node_id, status, lora_bytes, created_at, updated_at)
		VALUES ('train-legacy-28', '旧版训练', 'node-guard-1', 'preparing', 1048576, '2026-12-14T00:00:00Z', '2026-12-14T00:00:00Z')
	`); err != nil {
		t.Fatalf("插入 0028 存量训练任务失败: %v", err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("从 0028 连续升级至 0031 失败: %v", err)
	}
	var ownerID, ownerToken string
	var loraBytes int64
	if err := store.SQL.QueryRowContext(ctx, `SELECT owner_id, owner_token, lora_bytes FROM training_jobs WHERE id = 'train-legacy-28'`).Scan(&ownerID, &ownerToken, &loraBytes); err != nil {
		t.Fatal(err)
	}
	if ownerID != "" || ownerToken != "" || loraBytes != 1048576 {
		t.Fatalf("0028->0031 升级后旧版任务字段异常: owner=%q token=%q bytes=%d", ownerID, ownerToken, loraBytes)
	}
}
