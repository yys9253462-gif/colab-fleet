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
			"mode":   {mode},
			"_pragma": {"busy_timeout(15000)", "foreign_keys(ON)", "cache_size(-16000)", "temp_store(MEMORY)"},
		}
		if !readOnly {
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
