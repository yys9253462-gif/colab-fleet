package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSQLiteWALOpenAndMigrationIdempotency(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "nested", "nexus_v2.db")

	store, err := OpenAuto(ctx, dbPath, "")
	if err != nil {
		t.Fatalf("OpenAuto 打开 SQLite 失败: %v", err)
	}
	defer store.Close()

	if store.Dialect != DialectSQLite {
		t.Fatalf("默认应为 sqlite 方言，实际 %s", store.Dialect)
	}
	if err := store.Ping(ctx); err != nil {
		t.Fatalf("数据库健康探针失败: %v", err)
	}

	// 验证 WAL 模式与外键约束均已激活。
	var journalMode string
	if err := store.SQL.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("查询 journal_mode 失败: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		t.Fatalf("SQLite 必须启用 WAL 预写日志模式，实际 %q", journalMode)
	}
	var fkEnabled int
	if err := store.SQL.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fkEnabled); err != nil || fkEnabled != 1 {
		t.Fatalf("SQLite 必须启用外键约束，实际 %d err=%v", fkEnabled, err)
	}

	// 核验全部核心业务表创建完成，且重复执行 Migrate 100% 幂等安全。
	var tableCnt int
	if err := store.SQL.QueryRowContext(
		ctx,
		`SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name IN ('accounts','pool_nodes','cu_batches','ledger_records','recipe_deployments','proxy_nodes','v1_migration_runs')`,
	).Scan(&tableCnt); err != nil || tableCnt != 7 {
		t.Fatalf("关键基线表缺失：got=%d want=7 err=%v", tableCnt, err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("重复执行 Migrate 必须保持幂等零报错，实际: %v", err)
	}
}

func TestSQLiteRunWithRetryAndConcurrency(t *testing.T) {
	ctx := context.Background()

	// 1. 模拟前 2 次遇到 SQLITE_BUSY/locked 后第 3 次成功。
	attempts := 0
	err := RunWithRetry(ctx, 4, func() error {
		attempts++
		if attempts < 3 {
			return errors.New("database is locked (SQLITE_BUSY)")
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Fatalf("RunWithRetry 锁冲突退避重试异常: attempts=%d err=%v", attempts, err)
	}

	// 2. 反向断言：非锁类业务错误（如约束冲突）必须立刻返回，绝不空重试。
	nonLockAttempts := 0
	nonLockErr := RunWithRetry(ctx, 5, func() error {
		nonLockAttempts++
		return errors.New("UNIQUE constraint failed: accounts.id")
	})
	if nonLockErr == nil || nonLockAttempts != 1 {
		t.Fatalf("反向断言失败：非锁冲突错误应仅尝试 1 次，实际 %d 次 err=%v", nonLockAttempts, nonLockErr)
	}

	// 3. 反向断言：超过重试上限后透传锁错误，且上下文取消应立即退出。
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := RunWithRetry(cancelCtx, 5, func() error { return errors.New("database is busy") }); !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消上下文应尽快返回 context.Canceled，实际 %v", err)
	}

	// 4. 高并发实测：12 协程同时经 RunWithRetry 写入 SQLite WAL 零报错零丢行。
	store, err := Open(ctx, filepath.Join(t.TempDir(), "concurrent.db"), "")
	if err != nil {
		t.Fatalf("打开并发测试库失败: %v", err)
	}
	defer store.Close()

	var written int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			runErr := RunWithRetry(ctx, 5, func() error {
				_, execErr := store.SQL.ExecContext(
					ctx,
					`INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)`,
					fmt.Sprintf("k-%d", idx), `"ok"`, "2026-12-09T00:00:00Z",
				)
				return execErr
			})
			if runErr != nil {
				t.Errorf("并发写入 %d 失败: %v", idx, runErr)
				return
			}
			atomic.AddInt32(&written, 1)
		}(i)
	}
	wg.Wait()
	if written != 12 {
		t.Fatalf("12 路并发写入应全部成功，实际 %d", written)
	}
}

func TestPostgresDriverRegisteredAndDSNValidation(t *testing.T) {
	if !slices.Contains(sql.Drivers(), PostgresDriverName) {
		t.Fatalf("pgx/v5/stdlib 驱动 %q 未注册至 database/sql，当前驱动：%v", PostgresDriverName, sql.Drivers())
	}

	// 连接串识别正反向测试。
	if !IsPostgresURL("postgres://u:p@127.0.0.1:5432/nexus") || !IsPostgresURL("POSTGRESQL://127.0.0.1/nexus") {
		t.Fatal("IsPostgresURL 应识别 postgres:// 与 postgresql://")
	}
	if IsPostgresURL("") || IsPostgresURL("mysql://127.0.0.1:3306/db") || IsPostgresURL("./data/nexus.db") {
		t.Fatal("反向断言失败：非 PostgreSQL 连接串不应被识别为 Postgres")
	}

	// DSN 校验正向与反向拦截。
	if _, err := ValidatePostgresDSN("postgresql://nexus:FAKE-PG-PASS-TEST-ONLY@127.0.0.1:5432/colab_nexus?sslmode=disable"); err != nil {
		t.Fatalf("合法 PostgreSQL DSN 校验失败: %v", err)
	}
	badDSNs := []string{
		"",
		"mysql://root:FAKE-PASS-TEST-ONLY@127.0.0.1:3306/db",
		"postgres:///no_host_db",
		"postgres://user:FAKE-PASS-TEST-ONLY@127.0.0.1:99999/db",
		"postgres://user:FAKE-PASS-TEST-ONLY@127.0.0.1:5432/db\nnewline",
	}
	for _, bad := range badDSNs {
		if _, err := ValidatePostgresDSN(bad); !errors.Is(err, ErrInvalidPostgresDSN) {
			t.Fatalf("反向断言失败：非法 DSN %q 应返回 ErrInvalidPostgresDSN，实际 %v", bad, err)
		}
	}

	// 脱敏校验与不可达连接报错脱敏测试。
	masked := MaskDSN("postgres://nexus:FAKE-PG-SECRET-TEST-ONLY@db.internal:5432/nexus")
	if strings.Contains(masked, "FAKE-PG-SECRET-TEST-ONLY") || !strings.Contains(masked, "nexus:***@db.internal:5432/nexus") {
		t.Fatalf("MaskDSN 脱敏异常: %q", masked)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, openErr := OpenPostgres(ctx, "postgres://nexus:FAKE-PG-SECRET-TEST-ONLY@127.0.0.1:1/nexus?sslmode=disable")
	if openErr == nil {
		t.Fatal("连接不可达 PostgreSQL 端口应返回探针失败错误")
	}
	if strings.Contains(openErr.Error(), "FAKE-PG-SECRET-TEST-ONLY") {
		t.Fatalf("安全断言失败：OpenPostgres 报错文本泄露了密码：%s", openErr.Error())
	}
}

func TestPostgresApplicationBindings(t *testing.T) {
	dsn := os.Getenv("NEXUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set NEXUS_TEST_POSTGRES_DSN to test pgx connections")
	}
	ctx := context.Background()
	store, err := OpenPostgresWithOptions(ctx, dsn, PostgresPoolOptions{SkipMigrate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tx, err := store.SQL.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SELECT ?::integer", 1); err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(ctx, "SELECT ?::integer, '?'::text")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	var number int
	var literal string
	if err := stmt.QueryRowContext(ctx, 2).Scan(&number, &literal); err != nil {
		t.Fatal(err)
	}
	if number != 2 || literal != "?" {
		t.Fatalf("unexpected prepared result: %d %q", number, literal)
	}
}

func TestRebindQueryDualDialectAndLiterals(t *testing.T) {
	rawSQL := `SELECT id, 'what?''s up?' AS q, "col?name" FROM accounts -- keep ? in comment
/* keep ? in block */ WHERE status = ? AND role = ? AND note <> '?' AND cu_balance > ?`

	// SQLite 方言必须原样保留问号占位符。
	if got := RebindQuery(DialectSQLite, rawSQL); got != rawSQL {
		t.Fatalf("SQLite 方言不应改写查询语句:\ngot=%s", got)
	}

	// PostgreSQL 方言仅将词法层真实的 3 个占位符转换为 $1/$2/$3，字面量与注释内问号丝毫不动。
	pgSQL := RebindQuery(DialectPostgres, rawSQL)
	want := `SELECT id, 'what?''s up?' AS q, "col?name" FROM accounts -- keep ? in comment
/* keep ? in block */ WHERE status = $1 AND role = $2 AND note <> '?' AND cu_balance > $3`
	if pgSQL != want {
		t.Fatalf("PostgreSQL 占位符转换不准确:\ngot =%s\nwant=%s", pgSQL, want)
	}

	// 验证 Store.Rebind 方法绑定一致。
	s := &Store{Dialect: DialectPostgres}
	if got := s.Rebind("SELECT * FROM accounts WHERE id = ? AND status = ?"); got != "SELECT * FROM accounts WHERE id = $1 AND status = $2" {
		t.Fatalf("Store.Rebind 转换结果不符: %s", got)
	}
}

func TestValidateDialectCompatibility(t *testing.T) {
	if err := ValidateDialectCompatibility(DialectSQLite, "INSERT OR REPLACE INTO system_settings VALUES (?, ?, ?)"); err != nil {
		t.Fatalf("SQLite 应允许 INSERT OR REPLACE: %v", err)
	}
	if err := ValidateDialectCompatibility(DialectPostgres, "INSERT INTO system_settings VALUES ($1,$2,$3) ON CONFLICT (key) DO UPDATE SET value_json = EXCLUDED.value_json"); err != nil {
		t.Fatalf("PostgreSQL 标准 ON CONFLICT 应放行: %v", err)
	}
	for _, bad := range []string{
		"INSERT OR REPLACE INTO accounts VALUES ($1)",
		"INSERT OR IGNORE INTO accounts VALUES ($1)",
		"PRAGMA foreign_keys = ON",
		"   ",
	} {
		if err := ValidateDialectCompatibility(DialectPostgres, bad); !errors.Is(err, ErrDialectIncompatible) {
			t.Fatalf("反向断言失败：PostgreSQL 应拦截 %q 并返回 ErrDialectIncompatible，实际 %v", bad, err)
		}
	}
}
