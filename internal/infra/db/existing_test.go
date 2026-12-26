package db

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOpenExistingSQLite(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	for _, mode := range []bool{true, false} {
		missing := filepath.Join(base, "missing-dir", "db.sqlite")
		if _, err := OpenExisting(ctx, missing, "", mode); err == nil {
			t.Fatal("opened missing database")
		}
		if _, err := os.Stat(filepath.Dir(missing)); !os.IsNotExist(err) {
			t.Fatal("created directory while opening missing database")
		}
	}
	foreign := filepath.Join(base, "nexus.db")
	db, err := sql.Open("sqlite", foreign)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TABLE accounts(id TEXT)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for _, mode := range []bool{true, false} {
		if _, err := OpenExisting(ctx, foreign, "", mode); err == nil {
			t.Fatal("accepted a first-generation database")
		}
	}
	db, err = sql.Open("sqlite", foreign)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err = db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table'").Scan(&count); err != nil || count != 1 {
		t.Fatal("unexpected migration")
	}
	bootstrap := filepath.Join(base, "initialized.sqlite")
	store, err := Open(ctx, bootstrap, "")
	if err != nil {
		t.Fatal(err)
	}
	store.Close()
	name := "二代 + %23 #target.sqlite"
	if runtime.GOOS != "windows" {
		name += "?literal"
	}
	target := filepath.Join(base, name)
	if err = os.Rename(bootstrap, target); err != nil {
		t.Fatal(err)
	}
	verifyExistingAccess(t, target, "")
}

func verifyExistingAccess(t *testing.T, path, dsn string) {
	t.Helper()
	for _, ro := range []bool{true, false} {
		ctx := context.Background()
		store, err := OpenExisting(ctx, path, dsn, ro)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			store.Close()
			t.Fatal("could not begin existing database transaction")
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO system_settings(key,value_json,updated_at) VALUES (?,?,?)", "qa-openexisting", "{}", "fixture")
		tx.Rollback()
		store.Close()
		if (err != nil) != ro {
			t.Fatalf("read-only=%v enforced=%v", ro, err != nil)
		}
	}
}

func TestOpenExistingPostgres(t *testing.T) {
	if _, err := OpenExisting(context.Background(), "", "postgres://user:FAKE-do-not-display@localhost:%xx/db", true); err == nil || strings.Contains(err.Error(), "FAKE-do-not-display") {
		t.Fatal("malformed DSN accepted or leaked")
	}
	dsn := os.Getenv("NEXUS_TEST_OPEN_EXISTING_PG_DSN")
	if dsn == "" {
		t.Skip("isolated initialized PostgreSQL fixture not configured")
	}
	verifyExistingAccess(t, "", dsn)
}
