package migratev1

import (
	"database/sql"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"path/filepath"
	"strings"
	"testing"
)

func TestR33LegacyPathsAndMissingClock(t *testing.T) {
	root := t.TempDir()
	for _, raw := range []string{"/var/lib/profile", `C:\old\profile`, `\\host\share\profile`, filepath.Join(root, "else", "profile")} {
		got, err := resolveAccountProfileDir(root, "a", raw)
		if err != nil || got != filepath.Join(root, "cli_profiles", "profile") {
			t.Errorf("%s %s %v", raw, got, err)
		}
	}
	d, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec("CREATE TABLE pool_nodes(id TEXT,status TEXT); INSERT INTO pool_nodes VALUES('a','stopped')"); err != nil {
		t.Fatal(err)
	}
	q, _, err := legacyPoolNodeSelect(t.Context(), d, []string{"id", "status"})
	if err != nil {
		t.Fatal(err)
	}
	var id, status, stop, created, updated string
	if err := d.QueryRow(q).Scan(&id, &status, &stop, &created, &updated); err != nil || stop != "" {
		t.Errorf("无时钟列 %q %v", stop, err)
	}
}

func TestR35DryRunLegacyPool(t *testing.T) {
	root := t.TempDir()
	src, err := sql.Open("sqlite", filepath.Join(root, "nexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Exec("CREATE TABLE pool_nodes(id TEXT,status TEXT); INSERT INTO pool_nodes VALUES('fixture','stopped')"); err != nil {
		t.Fatal(err)
	}
	src.Close()
	dst, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "target.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	opts := Options{SourceDataDir: root, DryRun: true}
	if report, err := Run(t.Context(), dst, nil, opts); err != nil || report.RowsMigrated != 1 {
		t.Fatalf("演练失败 %v %v", report, err)
	}
	var n int
	if err := dst.SQL.QueryRow("SELECT COUNT(*) FROM pool_nodes").Scan(&n); err != nil || n != 0 {
		t.Fatal("演练写入目标库", err)
	}
	if _, err := dst.SQL.Exec("ALTER TABLE pool_nodes DROP COLUMN stopped_at"); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(t.Context(), dst, nil, opts); err == nil || !strings.Contains(err.Error(), "stopped_at") {
		t.Fatalf("缺列目标误通过演练 %v", err)
	}
}
