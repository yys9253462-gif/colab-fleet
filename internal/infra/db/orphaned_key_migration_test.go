package db

import (
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

// 0026 只停用「仅被已结束部署引用」的专属密钥：活跃部署的密钥、被重配继承仍有活跃引用的密钥、手工通用密钥保持启用。
func TestOrphanedDeploymentKeyMigration(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "orphan-keys.db"), "")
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
	if _, err := migrations.DownTo(ctx, 25); err != nil {
		t.Fatal(err)
	}
	const now = "2026-12-12T00:00:00Z"
	keys := []string{"key-stopped", "key-failed", "key-running", "key-shared", "key-manual", "key-already-off"}
	for _, id := range keys {
		enabled := 1
		if id == "key-already-off" {
			enabled = 0
		}
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO gateway_keys(id,name,key_hash,key_prefix,enabled,created_at) VALUES(?,?,?,'nx',?,?)`,
			id, id, "hash-"+id, enabled, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range [][3]string{
		{"dep-stopped", "stopped", "key-stopped"},
		{"dep-failed", "failed", "key-failed"},
		{"dep-running", "running", "key-running"},
		{"dep-shared-old", "stopped", "key-shared"},
		{"dep-shared-new", "starting", "key-shared"},
		{"dep-off", "stopped", "key-already-off"},
	} {
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,status,mode,api_key_id,created_at)
			VALUES(?,'r','r','n',?,'live',?,?)`, d[0], d[1], d[2], now); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"key-stopped": 0, "key-failed": 0, "key-running": 1, "key-shared": 1, "key-manual": 1, "key-already-off": 0}
	for id, w := range want {
		var got int
		if err := store.Reader().QueryRowContext(ctx, "SELECT enabled FROM gateway_keys WHERE id=?", id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != w {
			t.Errorf("%s 迁移后 enabled=%d，预期 %d", id, got, w)
		}
	}
	if _, err := migrations.DownTo(ctx, 25); err != nil {
		t.Fatalf("回退 0026 失败: %v", err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("重新执行 0026 失败: %v", err)
	}
}
