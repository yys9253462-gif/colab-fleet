package db

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// OpenExisting opens an initialized V2 database without creating directories,
// creating a SQLite database, or applying migrations.
func OpenExisting(ctx context.Context, dbPath, databaseURL string, readOnly bool) (*Store, error) {
	var store *Store
	if strings.TrimSpace(databaseURL) != "" {
		var err error
		store, err = OpenPostgresWithOptions(ctx, databaseURL, PostgresPoolOptions{
			SkipMigrate: true, ReadOnly: readOnly, MaxOpenConns: 1, MaxIdleConns: 1,
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("无法连接指定的现有 PostgreSQL 数据库，请核对连接配置和权限")
		}
	} else {
		abs, err := filepath.Abs(dbPath)
		if err != nil {
			return nil, errors.New("SQLite 数据库路径无效")
		}
		info, err := os.Stat(abs)
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("指定的现有 SQLite 数据库文件不存在或不是常规文件")
		}
		path := filepath.ToSlash(abs)
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		mode := "rw"
		if readOnly {
			mode = "ro"
		}
		u := url.URL{Scheme: "file", Path: path}
		q := url.Values{
			"mode":    {mode},
			"_pragma": {"busy_timeout(15000)", "foreign_keys(ON)", "cache_size(-16000)", "temp_store(MEMORY)"},
		}
		if readOnly {
			q.Add("_pragma", "query_only(ON)")
			// 对干净停服态（不存在 -shm 且不存在非空 -wal）的 WAL 库以 immutable=1 只读打开，
			// 杜绝 SQLite 凭空新建 -shm/-wal 造成零写盘违约或 root 属主污染（S64-A32-01）。
			if CanOpenSQLiteReadOnlyImmutable(abs) {
				q.Set("immutable", "1")
			}
		} else {
			q.Set("_txlock", "immediate")
		}
		u.RawQuery = q.Encode()
		conn, err := sql.Open("sqlite", u.String())
		if err != nil {
			return nil, errors.New("无法打开指定的现有 SQLite 数据库")
		}
		conn.SetMaxOpenConns(1)
		conn.SetMaxIdleConns(1)
		store = &Store{SQL: conn, Dialect: DialectSQLite, DSN: abs}
	}
	// Distinguish this application's baseline from other databases using Goose.
	// The empty join checks the expected tables and columns without reading hashes.
	var baseline bool
	err := store.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id=1 AND is_applied=TRUE),
		(SELECT count(*) FROM admin_auth a JOIN v1_migration_runs m ON 1=0 WHERE a.id=1)`).Scan(&baseline, new(int))
	if err != nil || !baseline {
		_ = store.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("找不到星穹算力台二代的已应用基线或管理表，请核对数据库位置和读取权限")
	}
	return store, nil
}

// CanOpenSQLiteReadOnlyImmutable 判断目标 SQLite 库是否处于干净已检查点停服态（无 -shm 且无非空 -wal），
// 在此状态下可安全开启 immutable=1 实现严格零落盘只读访问（支持 0555 只读目录与只读挂载卷）。
func CanOpenSQLiteReadOnlyImmutable(dbPath string) bool {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return false
	}
	_, shmErr := os.Lstat(abs + "-shm")
	if !errors.Is(shmErr, os.ErrNotExist) {
		return false
	}
	walInfo, walErr := os.Lstat(abs + "-wal")
	if errors.Is(walErr, os.ErrNotExist) {
		return true
	}
	return walErr == nil && walInfo.Mode().IsRegular() && walInfo.Size() == 0
}

func canOpenSQLiteReadOnlyImmutable(absPath string) bool {
	return CanOpenSQLiteReadOnlyImmutable(absPath)
}

// SQLiteHasUnmergedWALWithoutSHM 检测 SQLite 库是否存在非空 -wal 但缺少 -shm（异常断电残留），
// 供命令行只读运维工具在以 root 面对非 root 库时拦截潜在的跨用户 -shm 新建污染。
func SQLiteHasUnmergedWALWithoutSHM(dbPath string) bool {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return false
	}
	if _, shmErr := os.Lstat(abs + "-shm"); !errors.Is(shmErr, os.ErrNotExist) {
		return false
	}
	walInfo, walErr := os.Lstat(abs + "-wal")
	return walErr == nil && walInfo.Mode().IsRegular() && walInfo.Size() > 0
}
