package db

import (
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestInventoryMigrationKeepsLastSuccessfulCCUCount(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "inventory.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, store.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.DownTo(ctx, 34); err != nil {
		t.Fatal(err)
	}
	if _, err = store.SQL.Exec(`INSERT INTO accounts(id,alias,email,created_at,updated_at) VALUES ('a','A1','a@example.invalid','2000','2000')`); err != nil {
		t.Fatal(err)
	}
	const current = `{"assignments_count":1,"consumption_rate_hourly":0}`
	if _, err = store.SQL.Exec(`INSERT INTO audit_logs(id,action,status,resource,created_at,metadata_json) VALUES
        ('old','account.sync_live','ok','a','2001','{}'),('latest','account.sync_live','ok','a','2002',?),
        ('other','account.sync_live','ok','b','2003','{}'),('error','account.sync_live','error','a','2004','{}')`, current); err != nil {
		t.Fatal(err)
	}
	if _, err = provider.UpTo(ctx, 35); err != nil {
		t.Fatal(err)
	}
	var got string
	if err = store.Reader().QueryRow("SELECT inventory_observation FROM accounts WHERE id='a'").Scan(&got); err != nil || got != current {
		t.Errorf("升级后漏掉零费率的官方实例数，%v", err)
	}
}
