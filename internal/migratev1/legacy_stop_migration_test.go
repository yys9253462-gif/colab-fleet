package migratev1

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestLegacyStopMigrationV1ReimportUsesOnlySourceSession(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src, err := sql.Open("sqlite", filepath.Join(dir, "nexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.ExecContext(ctx, `CREATE TABLE pool_nodes (
        id TEXT PRIMARY KEY, name TEXT, gpu_type TEXT, status TEXT, created_at TEXT, updated_at TEXT, last_heartbeat_at TEXT);
        INSERT INTO pool_nodes VALUES
        ('a','带审计','T4','stopped','2026-12-10T00:00:00Z','2026-12-10T03:00:00Z','2026-12-10T00:00:00Z'),
        ('b','无审计','T4','stopped','2026-12-10T00:00:00Z','2026-12-10 03:00:00','2026-12-10T00:00:00Z');
        CREATE TABLE audit_logs(id TEXT PRIMARY KEY, resource TEXT, action TEXT, status TEXT, created_at TEXT);
        INSERT INTO audit_logs VALUES
        ('old','a','pool.node_stopped','ok','2026-12-09T23:00:00Z'),
        ('valid','a','pool.node_stopped','ok','2026-12-10T09:00:00+08:00'),
        ('bad','a','pool.node_stopped','error','2026-12-10T00:30:00Z')`); err != nil {
		t.Fatal(err)
	}
	dstDir := t.TempDir()
	dst, err := db.Open(ctx, filepath.Join(dstDir, "dst.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	vault := core.NewVaultWithSecret(filepath.Join(dstDir, "vault"), "FAKE-V1-TEST-ONLY")
	if _, err := dst.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(id,name,gpu_type,status,created_at,updated_at,last_heartbeat_at,stopped_at)
        VALUES ('other','保留','T4','stopped','2026-12-01T00:00:00Z','2026-12-01T06:00:00Z','2026-12-01T00:00:00Z','2026-12-01T01:00:00Z');
        INSERT INTO audit_logs(id,resource,action,status,created_at)
        VALUES ('foreign','b','pool.node_stopped','ok','2026-12-10T01:10:00Z')`); err != nil {
		t.Fatal(err)
	}
	run := func() {
		t.Helper()
		report, err := Run(ctx, dst, vault, Options{SourceDataDir: dir})
		if err != nil || !report.IntegrityOK {
			t.Fatalf("导入失败，错误 %v，报告 %+v", err, report)
		}
	}
	check := func(id, want string) {
		t.Helper()
		var got string
		if err := dst.SQL.QueryRowContext(ctx, "SELECT stopped_at FROM pool_nodes WHERE id=?", id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("节点 %s 的停机时间应为 %q，实际 %q", id, want, got)
		}
	}
	run()
	if _, err := dst.SQL.ExecContext(ctx, `UPDATE pool_nodes SET updated_at='2026-12-11T00:00:00Z' WHERE id IN ('a','b')`); err != nil {
		t.Fatal(err)
	}
	check("a", "2026-12-10T01:00:00Z")
	check("b", "2026-12-10T03:00:00Z")

	// 模拟旧编号重新分配给另一轮在用卡，目标端残存的停机时间必须清除。
	if _, err := dst.SQL.ExecContext(ctx, `UPDATE pool_nodes SET stopped_at='2026-12-10T01:00:00Z' WHERE id='a'`); err != nil {
		t.Fatal(err)
	}
	if _, err := src.ExecContext(ctx, `DROP TABLE audit_logs;
        UPDATE pool_nodes SET status='running', created_at='2026-12-11T04:00:00Z', updated_at='2026-12-11T04:00:00Z' WHERE id='a'`); err != nil {
		t.Fatal(err)
	}
	run()
	check("a", "")
	check("b", "2026-12-10T03:00:00Z")
	check("other", "2026-12-01T01:00:00Z")

	// 带新列的来源保留有效停机时间，同时剔除活动卡上残留的旧值。
	if _, err := src.ExecContext(ctx, `ALTER TABLE pool_nodes ADD COLUMN stopped_at TEXT;
        UPDATE pool_nodes SET stopped_at='2026-12-10T02:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	run()
	check("a", "")
	check("b", "2026-12-10T02:00:00Z")
}

func TestR35LegacyStopKeepsKnownAfterClockRollback(t *testing.T) {
	src, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.Exec(`CREATE TABLE pool_nodes(id TEXT PRIMARY KEY,status TEXT,created_at TEXT,updated_at TEXT,stopped_at TEXT);
 INSERT INTO pool_nodes VALUES
 ('known','stopped','2026-12-10 00:00:00','2026-12-10 01:00:00','2026-12-10 02:30:00,000001'),
 ('audit','stopped','2026-12-10 01:00:00.500','2026-12-10 02:00:00','');
 CREATE TABLE audit_logs(resource TEXT,status TEXT,action TEXT,created_at TEXT);
 INSERT INTO audit_logs VALUES ('audit','ok','pool.node_stopped','2026-12-10 01:00:00,900');`); err != nil {
		t.Fatal(err)
	}
	query, _, err := legacyPoolNodeSelect(t.Context(), src, []string{"id", "status", "created_at", "updated_at", "stopped_at"})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"known": "2026-12-10T02:30:00.000001Z", "audit": "2026-12-10T01:00:00.9Z"} {
		var got string
		if err := src.QueryRow("SELECT * FROM ("+query+") WHERE id=?", id).Scan(new(string), new(string), new(string), new(string), &got); err != nil || got != want {
			t.Errorf("%s 得到 %q，预期 %q，%v", id, got, want, err)
		}
	}
}
