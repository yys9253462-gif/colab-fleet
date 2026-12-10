package db

import (
	"context"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestColabPresenceMigrationClosesOldKeepAlive(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "legacy.db"), "")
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
	p, err := goose.NewProvider(dialect, store.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.DownTo(ctx, 3); err != nil {
		t.Fatal(err)
	}
	_, err = store.SQL.Exec(`INSERT INTO pool_nodes(id,name,gpu_type,source_type,mode,status,keep_alive_enabled,last_heartbeat_at,created_at,updated_at) VALUES
		('old','old','G4','colab','live','stopped',1,'2000','2000','2000'),
		('on','on','T4','colab','live','running',1,'2000','2000','2000'),
		('ssh','ssh','T4','ssh','live','stopped',1,'2000','2000','2000')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var fixed, others int
	if err := store.SQL.QueryRow("SELECT count(*) FROM pool_nodes WHERE id='old' AND keep_alive_enabled=0 AND colab_presence_revision=0 AND status='stopped'").Scan(&fixed); err != nil {
		t.Fatal(err)
	}
	if err := store.SQL.QueryRow("SELECT count(*) FROM pool_nodes WHERE id IN ('on','ssh') AND keep_alive_enabled=1").Scan(&others); err != nil {
		t.Fatal(err)
	}
	if fixed != 1 || others != 2 {
		t.Fatal("migration changed the wrong set of keepalive flags")
	}
}
