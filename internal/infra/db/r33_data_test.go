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

func TestR35SessionRevocationMigration(t *testing.T) {
	st, err := Open(t.Context(), filepath.Join(t.TempDir(), "r35.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, st.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.SQL.Exec("INSERT INTO admin_sessions(token_hash,created_at,expires_at,revoked) VALUES('fixture','2020','2021',1)"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err = p.DownTo(t.Context(), 32); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := st.SQL.QueryRow("SELECT COUNT(*) FROM pragma_table_info('admin_sessions') WHERE name='revoked_at'").Scan(&count); err != nil || count != 0 {
			t.Fatal("降级后残留吊销时刻", err)
		}
		if _, err := p.UpTo(t.Context(), 33); err != nil {
			t.Fatal(err)
		}
		var stamp string
		if err := st.SQL.QueryRow("SELECT revoked_at FROM admin_sessions WHERE token_hash='fixture' AND revoked=1").Scan(&stamp); err != nil || stamp != "" {
			t.Fatal("升级丢失会话或虚构吊销时间", err)
		}
	}
}
