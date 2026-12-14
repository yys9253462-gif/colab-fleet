package db

import (
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestLegacyStopMigrationUsesFirstStopInCurrentSession(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "legacy.db"), "")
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
	if _, err := provider.DownTo(ctx, 30); err != nil {
		t.Fatal(err)
	}
	const updated = "2026-12-10T03:00:00Z"
	nodes := []struct{ id, source, status, want string }{
		{"shared", "colab", "stopped", "2026-12-10T01:00:00.25Z"},
		{"ssh", "ssh", "stopped", "2026-12-10T02:00:00Z"},
		{"gone", "colab", "stopped", "2026-12-10T01:00:00Z"},
		{"scan", "colab", "stopped", "2026-12-10T01:30:00Z"},
		{"revived", "colab", "stopped", "2026-12-10T02:30:00Z"},
		{"unknown", "colab", "stopped", updated},
		{"active", "colab", "running", ""},
		{"pending", "colab", "orphan", ""},
	}
	for _, n := range nodes {
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
            (id, name, source_type, gpu_type, status, last_heartbeat_at, created_at, updated_at)
            VALUES (?, ?, ?, 'T4', ?, '2026-12-10T00:00:00Z', '2026-12-10T00:00:00.5Z', ?)`,
			n.id, n.id, n.source, n.status, updated); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO audit_logs(id,resource,action,status,created_at) VALUES
        ('a', 'shared', 'pool.node_stopped', 'ok', '2026-12-09T23:59:59Z'),
        ('prev', 'shared', 'pool.node_stopped', 'ok', '2026-12-10T00:00:00.499Z'),
        ('b', 'shared', 'pool.node_stopped', 'error', '2026-12-10T00:10:00Z'),
        ('c', 'shared', 'pool.node_updated', 'ok', '2026-12-10T00:20:00Z'),
        ('d', 'shared', 'pool.node_stopped', 'ok', '2026-12-10T00:60:00Z'),
        ('e', 'shared', 'pool.node_stopped', 'ok', '2026-12-10 01:00:00.250'),
        ('f', 'shared', 'pool.node_stopped', 'ok', '2026-12-10T02:00:00Z'),
        ('g', 'ssh', 'pool.node_stopped', 'ok', '2026-12-10T00:01:00Z'),
        ('h', 'ssh', 'pool.ssh_node_started', 'ok', '2026-12-10T01:59:00Z'),
        ('i', 'ssh', 'pool.node_stopped', 'ok', '2026-12-10T02:00:00Z'),
        ('j', 'gone', 'pool.keep_alive_session_gone', 'warning', '2026-12-09T20:00:00-05:00'),
        ('k', 'scan', 'pool.node_vanished', 'ok', '2026-12-10 01:30:00+00:00'),
        ('l', 'revived', 'pool.node_stopped', 'ok', '2026-12-10T01:00:00Z'),
        ('m', 'revived', 'pool.node_revived', 'ok', '2026-12-10T02:00:00Z'),
        ('n', 'revived', 'pool.node_reconciled', 'ok', '2026-12-10T02:30:00Z'),
        ('o', 'unknown', 'pool.node_stopped', 'ok', '2026-12-10T03:00:00.001Z'),
        ('p', 'active', 'pool.node_stopped', 'ok', '2026-12-10T01:10:00Z')`); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		for _, n := range nodes {
			var got string
			if err := store.SQL.QueryRowContext(ctx, "SELECT stopped_at FROM pool_nodes WHERE id=?", n.id).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != n.want {
				t.Errorf("节点 %s 应回填 %q，实际 %q", n.id, n.want, got)
			}
		}
	}
	for range 2 {
		if err := store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		check()
		if _, err := provider.DownTo(ctx, 30); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, "UPDATE pool_nodes SET updated_at='2026-12-11T03:00:00Z'"); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	check()
}
