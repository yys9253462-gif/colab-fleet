package db

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestTrainingSampleMigrationPreservesArchivedJob(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "sample-upgrade.db"), "")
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
	if _, err := p.DownTo(ctx, 21); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO training_jobs(id,name,node_id,status,voice_id,lora_bytes,created_at,updated_at)
		VALUES('train-000000000011','旧归档','old-node','done','voice-legacy',1024,'2026-12-10','2026-12-10')`); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		var sample sql.NullBool
		var status, voice string
		var size int64
		if err := store.Reader().QueryRow("SELECT status,voice_id,lora_bytes,sample_available FROM training_jobs WHERE id='train-000000000011'").
			Scan(&status, &voice, &size, &sample); err != nil {
			t.Fatal(err)
		}
		if sample.Valid || status != "done" || voice != "voice-legacy" || size != 1024 {
			t.Fatal("升级改变了旧任务的档案归属或武断标记了旧试听")
		}
		if i == 0 {
			if _, err := store.SQL.Exec("UPDATE training_jobs SET sample_available=FALSE WHERE id='train-000000000011'"); err != nil {
				t.Fatal(err)
			}
			if _, err := p.DownTo(ctx, 21); err != nil {
				t.Fatal(err)
			}
		}
	}
}
