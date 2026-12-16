package db

import (
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestEntitlementMigrationPreservesAccountState(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "account-upgrade.db"), "")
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
	provider, err := goose.NewProvider(dialect, store.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.DownTo(ctx, 40); err != nil {
		t.Fatal(err)
	}
	const account = "before-rights"
	const inventory = `{"unlocated":1}`
	if _, err = store.SQL.ExecContext(ctx, `INSERT INTO accounts(id,alias,email,cu_balance,tier,sync_revision,sync_applied_revision,inventory_observation,created_at,updated_at)
		VALUES(?, '历史账号','legacy@example.invalid',19.75,'pro',8,7,?,'2026-12-10','2026-12-10')`, account, inventory); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		var tier, observed, snapshot, manual string
		var balance float64
		var revision, applied int
		if err = store.Reader().QueryRowContext(ctx, `SELECT tier,cu_balance,sync_revision,sync_applied_revision,inventory_observation,colab_entitlements,google_ai_plan FROM accounts WHERE id=?`, account).Scan(&tier, &balance, &revision, &applied, &observed, &snapshot, &manual); err != nil {
			t.Fatal(err)
		}
		if tier != "pro" || balance != 19.75 || revision != 8 || applied != 7 || observed != inventory || snapshot != "{}" || manual != "" {
			t.Fatal("迁移覆盖了既有账号，或把本地档位误用为已确认的官方订阅")
		}
		if _, err = store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements='{"hardware_status":"ok"}',google_ai_plan='plus' WHERE id=?`, account); err != nil {
			t.Fatal(err)
		}
		if _, err = provider.DownTo(ctx, 40); err != nil {
			t.Fatal(err)
		}
	}
}
