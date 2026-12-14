package db

import (
	"github.com/pressly/goose/v3"
	"io/fs"
	"path/filepath"
	"testing"
)

func TestR33RecoverStopsAndGPURevisions(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "r33.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	f, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, st.SQL, f, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.DownTo(ctx, 31); err != nil {
		t.Fatal(err)
	}
	_, err = st.SQL.Exec(`INSERT INTO pool_nodes(id,name,gpu_type,status,last_heartbeat_at,created_at,updated_at,stopped_at) VALUES
 ('same','a','T4','stopped','','2026-12-10 00:00:00','2026-12-10 03:00:00','2026-12-10T03:00:00Z'),
 ('missing','b','T4','stopped','','','2026-12-10 03:00:00','2026-12-10T03:00:00Z'),
 ('reversed','c','T4','stopped','','2026-12-10 00:00:00','2026-12-09 23:00:00','2026-12-09T23:00:00Z'),
 ('known','d','T4','stopped','','2026-12-10 00:00:00','','2026-12-10T01:00:00Z');
 INSERT INTO audit_logs(id,resource,action,status,created_at) VALUES
 ('a','same','pool.node_revived','ok','2026-12-10 01:00:00'),
 ('b','same','pool.node_stopped','ok','2026-12-10 01:00:00'),
 ('c','missing','pool.node_stopped','ok','2026-12-10 01:00:00'),
 ('d','reversed','pool.node_stopped','ok','2026-12-10 01:00:00')`)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"same", "missing", "reversed", "known"} {
			var got string
			if err := st.SQL.QueryRow("SELECT stopped_at FROM pool_nodes WHERE id=?", id).Scan(&got); err != nil || got != "2026-12-10T01:00:00Z" {
				t.Errorf("%s: %s %v", id, got, err)
			}
		}
		var count int
		if err := st.SQL.QueryRow("SELECT COUNT(*) FROM pool_nodes WHERE gpu_revision=0 AND gpu_sample_revision=0").Scan(&count); err != nil || count != 4 {
			t.Errorf("版本列初始化异常 %d %v", count, err)
		}
		if _, err = p.DownTo(ctx, 31); err != nil {
			t.Fatal(err)
		}
	}
}
