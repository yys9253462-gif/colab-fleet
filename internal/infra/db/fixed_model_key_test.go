package db

import (
	"github.com/pressly/goose/v3"
	"io/fs"
	"path/filepath"
	"testing"
)

func TestFixedModelKeyMigration(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "fixed.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, st.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.DownTo(ctx, 42); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"old", "other", "third"} {
		if _, err = st.SQL.Exec("INSERT INTO gateway_keys(id,name,key_hash,key_prefix,created_at) VALUES(?,?,?,?,'2026-01-01')", id, id, id, id); err != nil {
			t.Fatal(err)
		}
	}
	if err = st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = st.Reader().QueryRow("SELECT COUNT(*) FROM gateway_keys WHERE fixed_model='' AND fixed_mode='' AND enabled=1").Scan(&n); err != nil || n != 3 {
		t.Fatal("旧密钥应默认独立", err)
	}
	if _, err = st.SQL.Exec("UPDATE gateway_keys SET fixed_model='repo/model', fixed_mode='live' WHERE id='old'"); err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec("UPDATE gateway_keys SET fixed_model='repo/model', fixed_mode='live' WHERE id='other'"); err == nil {
		t.Fatal("同模式同模型不得有两个固定密钥")
	}
	if _, err = st.SQL.Exec("UPDATE gateway_keys SET fixed_model='repo/model', fixed_mode='simulation' WHERE id='other'"); err != nil {
		t.Fatal(err)
	}
	if _, err = provider.DownTo(ctx, 42); err != nil {
		t.Fatal(err)
	}
	if err = st.Reader().QueryRow("SELECT COUNT(*) FROM gateway_keys WHERE enabled=1 AND id='third'").Scan(&n); err != nil || n != 1 {
		t.Fatal("回退影响独立密钥", err)
	}
	if err = st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
}
