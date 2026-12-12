package db

import (
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestRuntimeStartMigrationPreservesLegacyNodes(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "runtime-start.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	dialect := goose.DialectSQLite3
	if store.Dialect == DialectPostgres {
		dialect = goose.DialectPostgres
	}
	migrations, err := goose.NewProvider(dialect, store.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.DownTo(ctx, 23); err != nil {
		t.Fatal(err)
	}
	const created = "2026-12-01 04:00:00"
	for _, id := range []string{"node-orphan-legacy", "node-adopt-legacy", "node-race-legacy"} {
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(id,name,gpu_type,source_type,mode,status,last_heartbeat_at,created_at,updated_at)
			VALUES(?,?,'T4','colab','live','running',?,?,?)`, id, id, created, created, created); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,status,mode,created_at)
		VALUES('legacy-model','fixture','旧演练模型','node-orphan-legacy','running','live',?)`, created); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 2; round++ {
		if err := store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		var unknown int
		if err := store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM pool_nodes WHERE runtime_started_at IS NULL AND created_at=?", created).Scan(&unknown); err != nil || unknown != 3 {
			t.Fatalf("迁移应保持三份未知来源及原时间，实际 %d，错误 %v", unknown, err)
		}
		if _, err := store.SQL.ExecContext(ctx, "UPDATE pool_nodes SET runtime_started_at='2026-12-01T03:00:00Z' WHERE id='node-orphan-legacy'"); err != nil {
			t.Fatal(err)
		}
		if _, err := migrations.DownTo(ctx, 23); err != nil {
			t.Fatal(err)
		}
		if rows, err := store.Reader().QueryContext(ctx, "SELECT runtime_started_at FROM pool_nodes WHERE 1=0"); err == nil {
			rows.Close()
			t.Fatal("下行迁移没有移除新增列")
		}
		var retained int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM recipe_deployments d JOIN pool_nodes n ON n.id=d.node_id
			WHERE d.id='legacy-model' AND d.status='running' AND n.id='node-orphan-legacy' AND n.created_at=?`, created).Scan(&retained); err != nil || retained != 1 {
			t.Fatalf("回滚丢失了原模型关联或结算时间，保留数量 %d，错误 %v", retained, err)
		}
	}
}
