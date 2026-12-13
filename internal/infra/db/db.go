// 包 db 封装星穹算力台二代的数据库连接池、预写日志优化与内嵌顺序化版本迁移。
package db

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var embeddedMigrations embed.FS

// Dialect 表示当前底层关系数据库方言。
type Dialect string

const (
	DialectSQLite   Dialect = "sqlite"
	DialectPostgres Dialect = "postgres"
)

// Store 持有数据库连接池与方言信息，为各领域仓储提供统一入口。
type Store struct {
	SQL     *sql.DB
	Dialect Dialect
	DSN     string
	// ReadSQL 为 SQLite 只读连接池（WAL 下可与唯一写连接并行读）；为空时 Reader() 回退到 SQL。
	ReadSQL *sql.DB
}

// Reader 返回只读查询应使用的连接池：SQLite 下走独立只读池，使网关密钥校验、路由等热路径读
// 不必排在后台写事务与统计查询之后；PostgreSQL 或未初始化时回退到主连接池。
func (s *Store) Reader() *sql.DB {
	if s != nil && s.ReadSQL != nil {
		return s.ReadSQL
	}
	return s.SQL
}

// Open 根据连接串自动打开 SQLite WAL 单文件库（默认）或外部关系数据库，并执行顺序版本迁移。
func Open(ctx context.Context, dbPath, databaseURL string) (*Store, error) {
	if strings.TrimSpace(databaseURL) != "" {
		return OpenPostgres(ctx, databaseURL)
	}

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("创建数据库目录失败: %w", err)
	}

	dsn := buildSQLiteDSN(dbPath, false)
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开内置数据库失败: %w", err)
	}
	// 单文件 SQLite 采用单写连接池杜绝高频并发锁竞争。
	conn.SetMaxOpenConns(1)
	conn.SetMaxIdleConns(1)
	conn.SetConnMaxLifetime(0)

	if err := conn.PingContext(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("数据库连通探针失败: %w", err)
	}

	store := &Store{
		SQL:     conn,
		Dialect: DialectSQLite,
		DSN:     dbPath,
	}
	if err := store.Migrate(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	// 迁移完成后再开只读池（只读连接无法建表）。打开失败不影响启动，读查询回退到主连接。
	if ro, roErr := sql.Open("sqlite", buildSQLiteDSN(dbPath, true)); roErr == nil {
		ro.SetMaxOpenConns(3)
		ro.SetMaxIdleConns(3)
		ro.SetConnMaxIdleTime(10 * time.Minute)
		if ro.PingContext(ctx) == nil {
			store.ReadSQL = ro
		} else {
			_ = ro.Close()
		}
	}
	return store, nil
}

// Migrate 执行内嵌的顺序化版本迁移脚本（幂等安全，可重复启动）。
func (s *Store) Migrate(ctx context.Context) error {
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		return err
	}
	dialect := goose.DialectSQLite3
	opts := []goose.ProviderOption{goose.WithDisableGlobalRegistry(true)}
	if s.Dialect == DialectPostgres {
		dialect = goose.DialectPostgres
		locker, err := lock.NewPostgresSessionLocker()
		if err != nil {
			return err
		}
		opts = append(opts, goose.WithSessionLocker(locker))
	}
	provider, err := goose.NewProvider(dialect, s.SQL, files, opts...)
	if err != nil {
		return fmt.Errorf("初始化数据库迁移失败: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("执行数据库版本迁移失败: %w", err)
	}
	if s.Dialect == DialectPostgres {
		if err := s.ensurePostgresDoublePrecisionFinancialColumns(ctx); err != nil {
			return err
		}
	}
	return nil
}

type postgresColumnSpec struct {
	Table  string
	Column string
}

// postgresFinancialRealColumns 列出基线迁移中以 REAL 声明的核心财务与计费列，
// 在 PostgreSQL 模式下需幂等升级为双精度 DOUBLE PRECISION，彻底消除 float4 舍入尾差（绝不触碰 SQLite）。
var postgresFinancialRealColumns = []postgresColumnSpec{
	{Table: "guard_policies", Column: "session_cu_limit"},
	{Table: "guard_policies", Column: "daily_cu_limit"},
	{Table: "guard_policies", Column: "low_balance_threshold"},
	{Table: "accounts", Column: "cu_balance"},
	{Table: "accounts", Column: "cu_total_granted"},
	{Table: "accounts", Column: "burn_rate_per_hour"},
	{Table: "cu_batches", Column: "granted_cu"},
	{Table: "cu_batches", Column: "remaining_cu"},
	{Table: "ledger_records", Column: "duration_minutes"},
	{Table: "ledger_records", Column: "cu_consumed"},
	{Table: "pool_nodes", Column: "cu_per_hour"},
}

func (s *Store) ensurePostgresDoublePrecisionFinancialColumns(ctx context.Context) error {
	if s == nil || s.SQL == nil || s.Dialect != DialectPostgres {
		return nil
	}
	tx, err := s.SQL.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("启动财务列升级事务失败: %w", err)
	}
	defer tx.Rollback()
	// Goose 在 Up 返回后已释放迁移锁。后置精度校准必须跨副本串行执行。
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(1852143733, 24)"); err != nil {
		return fmt.Errorf("获取财务列升级锁失败: %w", err)
	}
	const typeQuery = `SELECT data_type FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2`
	for _, col := range postgresFinancialRealColumns {
		var dataType string
		err := tx.QueryRowContext(ctx, typeQuery, col.Table, col.Column).Scan(&dataType)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return fmt.Errorf("查询 PostgreSQL 财务列 %s.%s 类型失败: %w", col.Table, col.Column, err)
		}
		if !strings.EqualFold(strings.TrimSpace(dataType), "real") {
			continue
		}
		alterSQL := fmt.Sprintf(
			"ALTER TABLE %s ALTER COLUMN %s TYPE DOUBLE PRECISION USING %s::double precision",
			col.Table, col.Column, col.Column,
		)
		if _, err := tx.ExecContext(ctx, alterSQL); err != nil {
			return fmt.Errorf("升级 PostgreSQL 财务列 %s.%s 为 DOUBLE PRECISION 失败: %w", col.Table, col.Column, err)
		}
	}
	return tx.Commit()
}

// Ping 检测数据库健康状态。
func (s *Store) Ping(ctx context.Context) error {
	return s.SQL.PingContext(ctx)
}

// Close 优雅关闭数据库连接。
func (s *Store) Close() error {
	if s == nil || s.SQL == nil {
		return nil
	}
	if s.ReadSQL != nil {
		_ = s.ReadSQL.Close()
	}
	return s.SQL.Close()
}

// CheckpointWALPassive 对 SQLite 执行非阻塞 WAL 被动检查点，控制 WAL 文件体积膨胀且绝不阻塞并发读写。
func (s *Store) CheckpointWALPassive(ctx context.Context) error {
	if s == nil || s.SQL == nil || s.Dialect != DialectSQLite {
		return nil
	}
	_, err := s.SQL.ExecContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`)
	return err
}

// buildSQLiteDSN 使用 url.URL 安全编码路径，启用 _txlock=immediate 与 WAL/页缓存调优，防范特殊路径字符及跨进程升级事务锁冲突。
func buildSQLiteDSN(dbPath string, readOnly bool) string {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		abs = dbPath
	}
	slashPath := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	q := url.Values{}
	if readOnly {
		q.Set("mode", "ro")
		q.Add("_pragma", "busy_timeout(15000)")
		q.Add("_pragma", "foreign_keys(ON)")
		q.Add("_pragma", "temp_store(MEMORY)")
	} else {
		q.Set("_txlock", "immediate")
		q.Add("_pragma", "busy_timeout(15000)")
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "foreign_keys(ON)")
		q.Add("_pragma", "synchronous(NORMAL)")
		q.Add("_pragma", "cache_size(-16000)")
		q.Add("_pragma", "temp_store(MEMORY)")
	}
	u := url.URL{Scheme: "file", Path: slashPath, RawQuery: q.Encode()}
	return u.String()
}

// RunWithRetry 针对 SQLite 写锁繁忙及 PostgreSQL 死锁/序列化冲突（40P01/40001）执行指数抖动退避重试。
func RunWithRetry(ctx context.Context, maxRetries int, fn func() error) error {
	if maxRetries <= 0 {
		maxRetries = 5
	}
	base := 40 * time.Millisecond
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}
		if attempt >= maxRetries || !isRetryableDBError(err) {
			return err
		}
		delay := base*(1<<attempt) + time.Duration(rand.IntN(30))*time.Millisecond
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func isRetryableDBError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "locked") ||
		strings.Contains(lower, "busy") ||
		strings.Contains(lower, "40p01") ||
		strings.Contains(lower, "40001") ||
		strings.Contains(lower, "deadlock detected") ||
		strings.Contains(lower, "could not serialize access")
}
