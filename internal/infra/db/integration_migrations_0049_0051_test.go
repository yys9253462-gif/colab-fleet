package db

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
)

// The integration candidate is not published or applied. Keep migration numbers
// contiguous before release, since Goose rejects late lower-numbered migrations.
func integratedMigrationSources(t *testing.T) (fs.FS, int) {
	t.Helper()
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		t.Fatal(err)
	}
	version := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		version++
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		got, parseErr := strconv.Atoi(prefix)
		if !ok || parseErr != nil || got != version {
			t.Fatalf("migration gap or duplicate: expected %04d, got %s", version, entry.Name())
		}
	}
	if version < 53 {
		t.Fatalf("missing integrated migrations: %d", version)
	}
	for _, name := range []string{
		"0049_cu_batch_expiry_confirmed_backfill.sql",
		"0050_colab_public_runtime_identity.sql",
		"0051_gateway_image_job_receipts.sql",
		"0052_s84_receipt_and_index_optimization.sql",
		"0053_node_ram_telemetry.sql",
	} {
		if _, err := fs.Stat(files, name); err != nil {
			t.Fatal(err)
		}
	}
	return files, version
}

func assertIntegratedMigrationState(t *testing.T, conn *sql.DB, latest int) {
	t.Helper()
	rows, err := conn.QueryContext(t.Context(), "SELECT version_id FROM goose_db_version WHERE is_applied=1 AND version_id>0 ORDER BY version_id")
	if err != nil {
		t.Fatal(err)
	}
	version := 0
	for rows.Next() {
		version++
		var got int
		if err = rows.Scan(&got); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if got != version {
			rows.Close()
			t.Fatalf("applied migration gap: want %d, got %d", version, got)
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	if version != latest {
		t.Fatalf("applied %d migrations, want %d", version, latest)
	}
	var check string
	if err = conn.QueryRowContext(t.Context(), "PRAGMA integrity_check").Scan(&check); err != nil || check != "ok" {
		t.Fatalf("integrity_check=%q, err=%v", check, err)
	}
	rows, err = conn.QueryContext(t.Context(), "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("foreign_key_check returned a violation")
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func integratedTableExists(t *testing.T, conn *sql.DB, name string) bool {
	t.Helper()
	var count int
	if err := conn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count == 1
}

func TestIntegratedMigrationsFreshSQLite(t *testing.T) {
	_, latest := integratedMigrationSources(t)
	conn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	defer conn.Close()
	if _, err = conn.ExecContext(t.Context(), "PRAGMA foreign_keys=ON"); err != nil {
		t.Fatal(err)
	}
	st := &Store{SQL: conn, Dialect: DialectSQLite}
	if err = st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertIntegratedMigrationState(t, conn, latest)
	for _, name := range []string{"colab_public_runtime_links", "gateway_image_job_receipts"} {
		if !integratedTableExists(t, conn, name) {
			t.Fatalf("missing table %s", name)
		}
	}
	if err = st.Migrate(t.Context()); err != nil {
		t.Fatalf("repeat migration: %v", err)
	}
	assertIntegratedMigrationState(t, conn, latest)
}

func TestIntegratedMigrationsUpgradeFrom48SQLite(t *testing.T) {
	files, latest := integratedMigrationSources(t)
	ctx := t.Context()
	conn, err := sql.Open("sqlite", buildSQLiteDSN(filepath.Join(t.TempDir(), "baseline48.db"), false))
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	defer conn.Close()
	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.UpTo(ctx, 48); err != nil {
		t.Fatal(err)
	}
	assertIntegratedMigrationState(t, conn, 48)
	if integratedTableExists(t, conn, "colab_public_runtime_links") || integratedTableExists(t, conn, "gateway_image_job_receipts") {
		t.Fatal("future tables already exist at schema 48")
	}
	const stamp = "2026-12-24T00:00:00Z"
	if _, err = conn.ExecContext(ctx, "INSERT INTO accounts(id,alias,email,created_at,updated_at) VALUES(?,?,?,?,?)", "fixture-account", "fixture", "fixture@example.invalid", stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(ctx, "INSERT INTO system_settings(key,value_json,updated_at) VALUES(?,?,?)", "fixture-preserved", "true", stamp); err != nil {
		t.Fatal(err)
	}
	if result, e := provider.UpTo(ctx, 49); e != nil || len(result) != 1 {
		t.Fatalf("apply 0049: %v, %v", result, e)
	}
	assertIntegratedMigrationState(t, conn, 49)
	if integratedTableExists(t, conn, "colab_public_runtime_links") || integratedTableExists(t, conn, "gateway_image_job_receipts") {
		t.Fatal("0049 backfill must not create 0050/0051 tables")
	}
	if result, e := provider.UpTo(ctx, 50); e != nil || len(result) != 1 {
		t.Fatalf("apply 0050: %v, %v", result, e)
	}
	assertIntegratedMigrationState(t, conn, 50)
	if !integratedTableExists(t, conn, "colab_public_runtime_links") || integratedTableExists(t, conn, "gateway_image_job_receipts") {
		t.Fatal("0050 DDL was not isolated to runtime identity")
	}
	if result, e := provider.UpTo(ctx, 51); e != nil || len(result) != 1 {
		t.Fatalf("apply 0051: %v, %v", result, e)
	}
	assertIntegratedMigrationState(t, conn, 51)
	if !integratedTableExists(t, conn, "gateway_image_job_receipts") {
		t.Fatal("0051 receipt table missing")
	}
	if _, err = conn.ExecContext(ctx, "INSERT INTO colab_public_runtime_links(account_id,endpoint,runtime_id,owner_hash,updated_at) VALUES(?,?,?,?,?)", "fixture-account", "fixture-endpoint", "fixture-runtime", "fixture-owner", stamp); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(ctx, "INSERT INTO gateway_image_job_receipts(id,key_id,model,mode,status,created_at,updated_at) VALUES(?,?,?,?,?,?,?)", "fixture-job", "fixture-key", "fixture-model", "simulation", "queued", stamp, stamp); err != nil {
		t.Fatal(err)
	}
	var released, pending, cached int
	if err = conn.QueryRowContext(ctx, "SELECT released,pending_create FROM colab_public_runtime_links WHERE account_id='fixture-account'").Scan(&released, &pending); err != nil || released != 0 || pending != 0 {
		t.Fatalf("runtime defaults mismatch: %d %d %v", released, pending, err)
	}
	if err = conn.QueryRowContext(ctx, "SELECT cached FROM gateway_image_job_receipts WHERE id='fixture-job'").Scan(&cached); err != nil || cached != 0 {
		t.Fatalf("receipt defaults mismatch: %d %v", cached, err)
	}
	if _, err = provider.DownTo(ctx, 48); err != nil {
		t.Fatal(err)
	}
	assertIntegratedMigrationState(t, conn, 48)
	if integratedTableExists(t, conn, "colab_public_runtime_links") || integratedTableExists(t, conn, "gateway_image_job_receipts") {
		t.Fatal("new tables not reverted")
	}
	var preserved string
	if err = conn.QueryRowContext(ctx, "SELECT value_json FROM system_settings WHERE key='fixture-preserved'").Scan(&preserved); err != nil || preserved != "true" {
		t.Fatalf("baseline data changed: %q %v", preserved, err)
	}
	var count int
	if err = conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM accounts WHERE id='fixture-account'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("baseline account changed: %d %v", count, err)
	}
	st := &Store{SQL: conn, Dialect: DialectSQLite}
	if err = st.Migrate(ctx); err != nil {
		t.Fatalf("re-upgrade from 48: %v", err)
	}
	assertIntegratedMigrationState(t, conn, latest)
}

func TestIntegratedMigrationDDLPostgresDialectSource(t *testing.T) {
	files, _ := integratedMigrationSources(t)
	for _, name := range []string{
		"0049_cu_batch_expiry_confirmed_backfill.sql",
		"0050_colab_public_runtime_identity.sql",
		"0051_gateway_image_job_receipts.sql",
		"0052_s84_receipt_and_index_optimization.sql",
		"0053_node_ram_telemetry.sql",
	} {
		data, err := fs.ReadFile(files, name)
		if err != nil {
			t.Fatal(err)
		}
		for _, statement := range strings.Split(string(data), ";") {
			if strings.TrimSpace(statement) == "" {
				continue
			}
			// Static dialect guard, not a connected PostgreSQL execution.
			if err = ValidateDialectCompatibility(DialectPostgres, statement); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
}

// TestIntegratedMigrationRejectsOutOfOrderGap 验证 Goose 默认严格顺序模式下，
// 若历史库已跳号写入 50/51 绝不允许偷偷补插低编号 49（防止静默乱序破坏）。
func TestIntegratedMigrationRejectsOutOfOrderGap(t *testing.T) {
	files, _ := integratedMigrationSources(t)
	ctx := t.Context()
	conn, err := sql.Open("sqlite", buildSQLiteDSN(filepath.Join(t.TempDir(), "gap.db"), false))
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	defer conn.Close()
	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.UpTo(ctx, 48); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(ctx, `INSERT INTO goose_db_version(version_id, is_applied) VALUES (50, 1)`); err != nil {
		t.Fatal(err)
	}
	st := &Store{SQL: conn, Dialect: DialectSQLite}
	if err = st.Migrate(ctx); err == nil {
		t.Fatal("已存在 50 号跳过 49 号时，Migrate 必须拒绝补插低编号迁移")
	}
}
