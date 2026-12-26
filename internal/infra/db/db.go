// 包 db 封装星穹算力台二代的数据库连接池、预写日志优化与内嵌顺序化版本迁移。
package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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
	// driverAutoRebind 标记底层连接池是否已在驱动边界（rebindingConn）自动执行占位符改写。
	driverAutoRebind bool
}

// Reader 返回只读查询应使用的连接池：SQLite 下走独立只读池，使网关密钥校验、路由等热路径读
// 不必排在后台写事务与统计查询之后；PostgreSQL 或未初始化时回退到主连接池。
func (s *Store) Reader() *sql.DB {
	if s == nil {
		return nil
	}
	if s.ReadSQL != nil {
		return s.ReadSQL
	}
	return s.SQL
}

// Open 根据连接串自动打开 SQLite WAL 单文件库（默认）或外部关系数据库，并执行顺序版本迁移。
func Open(ctx context.Context, dbPath, databaseURL string) (*Store, error) {
	if strings.TrimSpace(databaseURL) != "" {
		return OpenPostgres(ctx, databaseURL)
	}

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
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
	// 迁移完成后再开只读池（只读连接无法建表）。打开或探针失败时输出告警并降级回退到主连接，避免静默退化无从定位。
	if ro, roErr := sql.Open("sqlite", buildSQLiteDSN(dbPath, true)); roErr == nil {
		ro.SetMaxOpenConns(3)
		ro.SetMaxIdleConns(3)
		ro.SetConnMaxIdleTime(10 * time.Minute)
		if pingErr := ro.PingContext(ctx); pingErr == nil {
			store.ReadSQL = ro
		} else {
			slog.Warn("SQLite 只读连接池连通探针失败，已降级回退至主写连接池", "path", dbPath, "error", pingErr)
			_ = ro.Close()
		}
	} else {
		slog.Warn("SQLite 只读连接池初始化失败，已降级回退至主写连接池", "path", dbPath, "error", roErr)
	}
	tightenSQLiteFilePermissions(dbPath)
	return store, nil
}

// tightenSQLiteFilePermissions 在类 Unix 平台显式收紧 SQLite 主库及伴生 WAL/SHM 常规文件权限至 0600，
// 避免在非托管目录以默认 umask 0022 运行单二进制时向同机其他账号暴露数据库文件（SE-OPS-12）。
func tightenSQLiteFilePermissions(dbPath string) {
	if runtime.GOOS == "windows" || strings.TrimSpace(dbPath) == "" {
		return
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		target := dbPath + suffix
		info, err := os.Lstat(target)
		if err != nil {
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if info.Mode().Perm()&0o077 == 0 {
			continue
		}
		if chmodErr := os.Chmod(target, 0o600); chmodErr != nil {
			slog.Warn("收紧 SQLite 数据库文件权限至 0600 失败", "path", target, "error", chmodErr)
		}
	}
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
		// 配置 1 秒轮询、最多等待 60 秒的会话锁超时，避免异常残留会话锁导致启动长时间挂死。
		locker, err := lock.NewPostgresSessionLocker(lock.WithLockTimeout(1, 60))
		if err != nil {
			return err
		}
		opts = append(opts, goose.WithSessionLocker(locker))
	}
	provider, err := goose.NewProvider(dialect, s.SQL, files, opts...)
	if err != nil {
		return fmt.Errorf("初始化数据库迁移失败: %w", err)
	}
	results, err := provider.Up(ctx)
	if err != nil {
		return fmt.Errorf("执行数据库版本迁移失败: %w", err)
	}
	if s.Dialect == DialectSQLite {
		s.ensureSQLitePlannerStatsFresh(ctx, len(results) > 0)
	}
	if s.Dialect == DialectPostgres {
		if err := s.ensurePostgresDoublePrecisionFinancialColumns(ctx); err != nil {
			return err
		}
		if err := s.ensurePostgresUTCTimelineCollateCIndexes(ctx); err != nil {
			return err
		}
	}
	return nil
}

// ensureSQLitePlannerStatsFresh 防止陈旧单表 sqlite_stat1 导致新建索引反向劫持已有时间线索引（SE-OPS-05 / DB-01）。
func (s *Store) ensureSQLitePlannerStatsFresh(ctx context.Context, migrated bool) {
	if s == nil || s.SQL == nil || s.Dialect != DialectSQLite {
		return
	}
	needFullAnalyze := migrated
	if !needFullAnalyze {
		var hasStat1 bool
		if err := s.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='sqlite_stat1')`).Scan(&hasStat1); err == nil && hasStat1 {
			var missingCount int
			err = s.SQL.QueryRowContext(ctx, `
				SELECT COUNT(1)
				FROM sqlite_master m
				WHERE m.type = 'index'
				  AND m.name NOT LIKE 'sqlite_%'
				  AND NOT EXISTS (
				      SELECT 1 FROM sqlite_stat1 st
				      WHERE st.tbl = m.tbl_name AND st.idx = m.name
				  )
				  AND EXISTS (
				      SELECT 1 FROM sqlite_stat1 st2
				      WHERE st2.tbl = m.tbl_name
				  )`).Scan(&missingCount)
			if err == nil && missingCount > 0 {
				needFullAnalyze = true
			}
		}
	}
	if needFullAnalyze {
		if _, err := s.SQL.ExecContext(ctx, `ANALYZE`); err != nil {
			slog.Warn("SQLite 刷新查询优化器统计信息（ANALYZE）失败", "error", err)
		}
	}
	if _, err := s.SQL.ExecContext(ctx, `PRAGMA optimize`); err != nil {
		slog.Warn("SQLite 执行 PRAGMA optimize 失败", "error", err)
	}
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

const (
	postgresFinancialAlterLockTimeoutSQL = "SET LOCAL lock_timeout = '5s'"
	postgresAdvisoryLockWaitTimeout      = 60 * time.Second
	postgresAdvisoryUnlockTimeout        = 5 * time.Second
	maxRetryBackoffDelay                 = 5 * time.Second
)

type postgresTableColumns struct {
	Table   string
	Columns []string
}

func groupedPostgresFinancialColumns() []postgresTableColumns {
	groups := make([]postgresTableColumns, 0, 5)
	indexByTable := make(map[string]int, 5)
	for _, spec := range postgresFinancialRealColumns {
		idx, ok := indexByTable[spec.Table]
		if !ok {
			idx = len(groups)
			indexByTable[spec.Table] = idx
			groups = append(groups, postgresTableColumns{Table: spec.Table})
		}
		groups[idx].Columns = append(groups[idx].Columns, spec.Column)
	}
	return groups
}

type columnTypeQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func findPostgresRealColumns(ctx context.Context, q columnTypeQuerier, table string, cols []string) ([]string, error) {
	const typeQuery = `SELECT data_type FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2`
	pending := make([]string, 0, len(cols))
	for _, col := range cols {
		var dataType string
		err := q.QueryRowContext(ctx, typeQuery, table, col).Scan(&dataType)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("查询 PostgreSQL 财务列 %s.%s 类型失败: %w", table, col, err)
		}
		if strings.EqualFold(strings.TrimSpace(dataType), "real") {
			pending = append(pending, col)
		}
	}
	return pending, nil
}

// ensurePostgresDoublePrecisionFinancialColumns 按单表拆分事务、先设 SET LOCAL lock_timeout 再持咨询锁，
// 并将同表多列合并为单条 ALTER TABLE 升级为 DOUBLE PRECISION，消除多次全表重写与跨表锁队列雪崩。
func (s *Store) ensurePostgresDoublePrecisionFinancialColumns(ctx context.Context) error {
	if s == nil || s.SQL == nil || s.Dialect != DialectPostgres {
		return nil
	}
	for _, group := range groupedPostgresFinancialColumns() {
		// 快速无锁预检：已全部升级为双精度的表直接跳过，不申请写事务或咨询锁。
		pending, err := findPostgresRealColumns(ctx, s.SQL, group.Table, group.Columns)
		if err != nil {
			return err
		}
		if len(pending) == 0 {
			continue
		}

		if err := s.upgradePostgresTableFinancialColumns(ctx, group.Table, pending); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) upgradePostgresTableFinancialColumns(ctx context.Context, table string, cols []string) error {
	tx, err := s.SQL.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("启动表 %s 财务列升级事务失败: %w", table, err)
	}
	defer tx.Rollback()

	// 先在独立 60 秒上下文下获取跨副本串行咨询锁（与 Goose 会话锁超时对齐），避免被后续 5 秒表级 DDL lock_timeout 误杀副副本启动。
	lockCtx, lockCancel := context.WithTimeout(ctx, postgresAdvisoryLockWaitTimeout)
	_, lockErr := tx.ExecContext(lockCtx, "SELECT pg_advisory_xact_lock(1852143733, 24)")
	lockCancel()
	if lockErr != nil {
		return fmt.Errorf("获取表 %s 财务列升级锁失败: %w", table, lockErr)
	}
	// 持锁后二次复核列类型，保证并发滚动升级严格幂等。
	pending, err := findPostgresRealColumns(ctx, tx, table, cols)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		return tx.Commit()
	}

	// 仅在真正执行表级 ALTER TABLE 前收紧事务级锁等待超时至 5 秒，避免 DDL 排队阻塞线上查询形成连接池雪崩。
	if _, err := tx.ExecContext(ctx, postgresFinancialAlterLockTimeoutSQL); err != nil {
		return fmt.Errorf("设置表 %s 财务列升级 lock_timeout 失败: %w", table, err)
	}
	clauses := make([]string, 0, len(pending))
	for _, col := range pending {
		clauses = append(clauses, fmt.Sprintf("ALTER COLUMN %s TYPE DOUBLE PRECISION USING %s::double precision", col, col))
	}
	alterSQL := fmt.Sprintf("ALTER TABLE %s %s", table, strings.Join(clauses, ", "))
	if _, err := tx.ExecContext(ctx, alterSQL); err != nil {
		return fmt.Errorf("升级 PostgreSQL 财务表 %s（%s）为 DOUBLE PRECISION 失败: %w", table, strings.Join(pending, ","), err)
	}
	return tx.Commit()
}

// postgresUTCTimelineKeySQL 与迁移 0025 及 ledger/timeline_order.go 中的时间线排序表达式严格等价。
const postgresUTCTimelineKeySQL = `CASE WHEN length(created_at) >= 19
 AND substr(created_at,5,1)='-' AND substr(created_at,8,1)='-'
 AND substr(created_at,11,1) IN ('T',' ') AND substr(created_at,14,1)=':' AND substr(created_at,17,1)=':'
 AND ltrim(substr(created_at,1,4)||substr(created_at,6,2)||substr(created_at,9,2)||
           substr(created_at,12,2)||substr(created_at,15,2)||substr(created_at,18,2), '0123456789')=''
 AND substr(created_at,6,2) BETWEEN '01' AND '12' AND substr(created_at,9,2) BETWEEN '01' AND '31'
 AND substr(created_at,12,2)<='23' AND substr(created_at,15,2)<='59' AND substr(created_at,18,2)<='59'
 AND (substr(created_at,20) IN ('','Z','+00:00','-00:00') OR
      (substr(created_at,20,1) IN ('.',',') AND substr(created_at,21,1) BETWEEN '0' AND '9'
       AND ltrim(substr(created_at,21),'0123456789') IN ('','Z','+00:00','-00:00')))
 THEN CASE
      WHEN substr(created_at,6,2) IN ('04','06','09','11') AND substr(created_at,9,2)='31' THEN created_at
      WHEN substr(created_at,6,2)='02' AND (substr(created_at,9,2)>'29' OR
          (substr(created_at,9,2)='29' AND (CAST(substr(created_at,1,4) AS INTEGER)%4<>0 OR
              (substr(created_at,3,2)='00' AND CAST(substr(created_at,1,4) AS INTEGER)%400<>0)))) THEN created_at
      ELSE replace(substr(created_at,1,19),' ','T') ||
           rtrim(replace(replace(replace(replace(substr(created_at,20),'Z',''),'+00:00',''),'-00:00',''),',','.'),'.0') END
 ELSE created_at END`

type postgresTimelineIndexSpec struct {
	Name            string
	TempName        string
	SkipLeadingCols int
	CreateConcSQL   string
}

var postgresTimelineCollateCSpecs = []postgresTimelineIndexSpec{
	{
		Name:            "idx_ledger_mode_timeline",
		TempName:        "idx_ledger_mode_timeline_s62_c",
		SkipLeadingCols: 1,
		CreateConcSQL:   `CREATE INDEX CONCURRENTLY idx_ledger_mode_timeline_s62_c ON ledger_records(mode, (` + postgresUTCTimelineKeySQL + `) COLLATE "C" DESC, id COLLATE "C" DESC)`,
	},
	{
		Name:            "idx_audit_timeline",
		TempName:        "idx_audit_timeline_s62_c",
		SkipLeadingCols: 0,
		CreateConcSQL:   `CREATE INDEX CONCURRENTLY idx_audit_timeline_s62_c ON audit_logs((` + postgresUTCTimelineKeySQL + `) COLLATE "C" DESC, id COLLATE "C" DESC)`,
	},
}

func isPostgresTimelineIndexCollateC(ctx context.Context, q columnTypeQuerier, spec postgresTimelineIndexSpec) (bool, error) {
	const checkQuery = `SELECT COALESCE((
		SELECT bool_and(coll.collname = 'C')
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_index ix ON ix.indexrelid = c.oid
		JOIN unnest(ix.indcollation) WITH ORDINALITY AS ic(colloid, ord) ON ic.ord > $2
		JOIN pg_collation coll ON coll.oid = ic.colloid
		WHERE n.nspname = current_schema() AND c.relname = $1 AND ix.indisvalid AND ix.indisready
	), FALSE)`
	var aligned bool
	err := q.QueryRowContext(ctx, checkQuery, spec.Name, spec.SkipLeadingCols).Scan(&aligned)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("查询 PostgreSQL 时间线索引 %s 排序规则失败: %w", spec.Name, err)
	}
	return aligned, nil
}

// ensurePostgresUTCTimelineCollateCIndexes 在 PostgreSQL 模式下将 0025 时间线表达式索引幂等对齐为 COLLATE "C"，
// 避免非 "C" 默认排序规则库上 ORDER BY (...) COLLATE "C" DESC, id COLLATE "C" DESC 退化为全表扫描。
func (s *Store) ensurePostgresUTCTimelineCollateCIndexes(ctx context.Context) error {
	if s == nil || s.SQL == nil || s.Dialect != DialectPostgres {
		return nil
	}
	for _, spec := range postgresTimelineCollateCSpecs {
		aligned, err := isPostgresTimelineIndexCollateC(ctx, s.SQL, spec)
		if err != nil {
			return err
		}
		if aligned {
			continue
		}
		if err := s.rebuildPostgresTimelineIndexCollateC(ctx, spec); err != nil {
			return err
		}
	}
	return nil
}

// rebuildPostgresTimelineIndexCollateC 采用零阻塞在线协议重建 COLLATE "C" 时间线索引：
// 1. 在独立物理连接上以 60 秒超时获取会话级咨询锁（不受 5 秒表锁超时误杀）；
// 2. 事务外执行 DROP/CREATE INDEX CONCURRENTLY 构建临时新索引，再非阻塞移除旧索引（全程零 ACCESS EXCLUSIVE 长锁与零无索引空窗）；
// 3. 仅用短事务（SET LOCAL lock_timeout = '5s'）执行毫秒级 ALTER INDEX RENAME 完成原子切换。
func (s *Store) rebuildPostgresTimelineIndexCollateC(ctx context.Context, spec postgresTimelineIndexSpec) error {
	conn, err := s.SQL.Conn(ctx)
	if err != nil {
		return fmt.Errorf("获取时间线索引 %s 对齐专用连接失败: %w", spec.Name, err)
	}
	defer conn.Close()

	lockCtx, lockCancel := context.WithTimeout(ctx, postgresAdvisoryLockWaitTimeout)
	_, lockErr := conn.ExecContext(lockCtx, "SELECT pg_advisory_lock(1852143733, 25)")
	lockCancel()
	if lockErr != nil {
		return fmt.Errorf("获取时间线索引 %s 对齐会话咨询锁失败: %w", spec.Name, lockErr)
	}
	defer func() {
		unlockCtx, unlockCancel := context.WithTimeout(context.Background(), postgresAdvisoryUnlockTimeout)
		defer unlockCancel()
		if _, unlockErr := conn.ExecContext(unlockCtx, "SELECT pg_advisory_unlock(1852143733, 25)"); unlockErr != nil {
			slog.Warn("释放时间线索引对齐会话咨询锁失败", "index", spec.Name, "error", unlockErr)
		}
	}()

	aligned, err := isPostgresTimelineIndexCollateC(ctx, conn, spec)
	if err != nil {
		return err
	}
	if aligned {
		return nil
	}

	// 探测上次若在 ALTER INDEX RENAME 撞 5 秒锁超时中断，临时索引是否已有效构建且按 COLLATE "C" 对齐；
	// 若已就绪则直接复用跳过重建，避免反复删建大表索引拉长无索引空窗。
	tempSpec := spec
	tempSpec.Name = spec.TempName
	tempReady, err := isPostgresTimelineIndexCollateC(ctx, conn, tempSpec)
	if err != nil {
		return err
	}
	if !tempReady {
		// 先在事务外清理上次中断可能残留的无效临时索引，再非阻塞并发构建新的 COLLATE "C" 索引。
		if _, err := conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+spec.TempName); err != nil {
			return fmt.Errorf("清理旧临时时间线索引 %s 失败: %w", spec.TempName, err)
		}
		if _, err := conn.ExecContext(ctx, spec.CreateConcSQL); err != nil {
			return fmt.Errorf("并发构建 COLLATE \"C\" 时间线索引 %s 失败: %w", spec.TempName, err)
		}
	}
	// 新索引已在线可用，此时再非阻塞移除旧非 C 索引，避免无索引空窗。
	if _, err := conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+spec.Name); err != nil {
		return fmt.Errorf("并发移除旧版时间线索引 %s 失败: %w", spec.Name, err)
	}

	// 短事务仅执行毫秒级目录重命名，以 5 秒 lock_timeout 保护线上查询。
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("启动时间线索引 %s 重命名短事务失败: %w", spec.Name, err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, postgresFinancialAlterLockTimeoutSQL); err != nil {
		return fmt.Errorf("设置时间线索引 %s 重命名 lock_timeout 失败: %w", spec.Name, err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("ALTER INDEX %s RENAME TO %s", spec.TempName, spec.Name)); err != nil {
		return fmt.Errorf("重命名时间线索引 %s -> %s 失败: %w", spec.TempName, spec.Name, err)
	}
	return tx.Commit()
}

// Ping 检测数据库健康状态。
func (s *Store) Ping(ctx context.Context) error {
	return s.SQL.PingContext(ctx)
}

// Close 优雅关闭读写数据库连接池，合并返回关闭错误。
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	if s.Dialect == DialectSQLite && s.SQL != nil && s.ReadSQL != nil {
		optCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = s.SQL.ExecContext(optCtx, `PRAGMA optimize`)
		cancel()
	}
	var readErr, writeErr error
	if s.ReadSQL != nil {
		readErr = s.ReadSQL.Close()
	}
	if s.SQL != nil {
		writeErr = s.SQL.Close()
	}
	return errors.Join(readErr, writeErr)
}

// CheckpointWALPassive 对 SQLite 执行非阻塞 WAL 被动检查点，控制 WAL 文件体积膨胀且绝不阻塞并发读写；
// 当检查点受忙锁阻塞或仍有未回收帧时输出结构化告警，避免 WAL 持续膨胀无从观测。
func (s *Store) CheckpointWALPassive(ctx context.Context) error {
	if s == nil || s.SQL == nil || s.Dialect != DialectSQLite {
		return nil
	}
	var busy, logFrames, checkpointed int
	if err := s.SQL.QueryRowContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return err
	}
	if busy != 0 || checkpointed < logFrames {
		slog.Warn("SQLite 被动 WAL 检查点未能回收全部帧，可能存在长耗时只读查询或未关闭游标",
			"busy", busy, "log_frames", logFrames, "checkpointed_frames", checkpointed, "unreclaimed_frames", max(0, logFrames-checkpointed))
	}
	if _, err := s.SQL.ExecContext(ctx, `PRAGMA optimize`); err != nil {
		slog.Warn("SQLite 周期执行 PRAGMA optimize 失败", "error", err)
	}
	tightenSQLiteFilePermissions(s.DSN)
	return nil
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
		q.Add("_pragma", "cache_size(-16000)")
		q.Add("_pragma", "temp_store(MEMORY)")
	} else {
		q.Set("_txlock", "immediate")
		q.Add("_pragma", "busy_timeout(15000)")
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "journal_size_limit(67108864)")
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
		if attempt >= maxRetries || !IsRetryableDBError(err) {
			return err
		}
		shift := attempt
		if shift > 6 {
			shift = 6
		}
		delay := base*(1<<shift) + time.Duration(rand.IntN(30))*time.Millisecond
		if delay > maxRetryBackoffDelay {
			delay = maxRetryBackoffDelay
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// IsRetryableDBError 判断数据库临时锁冲突、死锁及事务序列化冲突，避免将暂时写入失败误判为业务失败。
// 优先按 PostgreSQL 标准 SQLSTATE（40P01/40001）精确判定，不受服务端 lc_messages 语言设置影响。
func IsRetryableDBError(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "40001") {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, msg := range []string{"database is locked", "database table is locked", "database schema is locked", "database is busy", "sqlite_busy", "sqlite_locked", "sqlstate 40p01", "sqlstate 40001", "deadlock detected", "could not serialize access"} {
		if strings.Contains(lower, msg) {
			return true
		}
	}
	return false
}
