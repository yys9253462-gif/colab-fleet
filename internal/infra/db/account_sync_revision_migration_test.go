package db

import (
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestAccountSyncRevisionMigrationPreservesOldBalance(t *testing.T) {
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
	if _, err := provider.DownTo(ctx, 19); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO accounts(id,alias,email,cu_balance,created_at,updated_at)
		VALUES('legacy-balance','原账号','old@example.invalid',19.75,'2026-12-10','2026-12-10')`); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		var requested, applied int64
		var balance float64
		var unavailable bool
		if err := store.SQL.QueryRowContext(ctx, "SELECT cu_balance,sync_revision,sync_applied_revision,sync_balance_unavailable FROM accounts WHERE id='legacy-balance'").
			Scan(&balance, &requested, &applied, &unavailable); err != nil || balance != 19.75 || requested != 0 || applied != 0 || unavailable {
			t.Fatalf("旧账号升级后余额 %.2f，请求和成功序号 %d/%d，余额未公开 %t，错误 %v", balance, requested, applied, unavailable, err)
		}
		if i == 0 {
			if _, err := store.SQL.ExecContext(ctx, "UPDATE accounts SET sync_revision=8,sync_applied_revision=6,sync_balance_unavailable=TRUE WHERE id='legacy-balance'"); err != nil {
				t.Fatal(err)
			}
			if _, err := provider.DownTo(ctx, 19); err != nil {
				t.Fatal(err)
			}
		}
	}
}
