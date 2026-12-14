package migratev1

import (
	"database/sql"
	"path/filepath"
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
	var id, status, stop,created,updated string
	if err := d.QueryRow(q).Scan(&id, &status, &stop,&created,&updated); err != nil || stop != "" {
		t.Errorf("无时钟列 %q %v", stop, err)
	}
}
