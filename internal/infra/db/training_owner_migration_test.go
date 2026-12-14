package db

import (
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestTrainingOwnershipUpgradeFrom29(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "training-29.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, store.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.DownTo(ctx, 29); err != nil {
		t.Fatal(err)
	}
	_, err = store.SQL.Exec(`INSERT INTO training_jobs(id,name,node_id,status,owner_id,owner_heartbeat_at,lora_bytes,created_at,updated_at) VALUES('train-000000000029','归档','gpu','saving','A','2026-12-11T00:00:00Z',8589934592,'2026-12-11','2026-12-11')`)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err = store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		var state, owner, beat, token string
		var size int64
		if err = store.Reader().QueryRow("SELECT status,owner_id,owner_heartbeat_at,owner_token,lora_bytes FROM training_jobs WHERE id='train-000000000029'").Scan(&state, &owner, &beat, &token, &size); err != nil {
			t.Fatal(err)
		}
		if state != "saving" || owner != "A" || beat != "2026-12-11T00:00:00Z" || token != "" || size != 8<<30 {
			t.Fatalf("升级破坏原有归档或租约 %q %q %q %q %d", state, owner, beat, token, size)
		}
		if i == 0 {
			if _, err = p.DownTo(ctx, 29); err != nil {
				t.Fatal(err)
			}
		}
	}
}
