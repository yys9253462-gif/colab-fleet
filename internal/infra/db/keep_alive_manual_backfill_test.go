package db

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

// 0038 按当前保活值回填，用户开过保活、之后停机的节点会被误记成手动关闭。
// 0039 必须按最新一条手动开关审计重新回填。
func TestKeepAliveManualBackfillUsesLatestAudit(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "ka.db"), "")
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
	if _, err = p.DownTo(ctx, 37); err != nil {
		t.Fatal(err)
	}
	// on_then_stopped：手动开启后停机，当前保活为 0。
	// turned_off：最后一次手动关闭。on_then_off：先开后关。untouched：从未手动设置。
	_, err = st.SQL.Exec(`INSERT INTO pool_nodes(id,name,gpu_type,status,keep_alive_enabled,last_heartbeat_at,created_at,updated_at) VALUES
 ('on_then_stopped','a','T4','stopped',0,'','2026-12-10 00:00:00','2026-12-10 03:00:00'),
 ('turned_off','b','T4','running',0,'','2026-12-10 00:00:00','2026-12-10 03:00:00'),
 ('on_then_off','c','T4','running',0,'','2026-12-10 00:00:00','2026-12-10 03:00:00'),
 ('untouched','d','T4','running',1,'','2026-12-10 00:00:00','2026-12-10 03:00:00');
 INSERT INTO audit_logs(id,resource,action,status,metadata_json,created_at) VALUES
 ('a1','on_then_stopped','pool.keep_alive_updated','ok','{"enabled":true,"interval_seconds":300}','2026-12-10 01:00:00'),
 ('b1','turned_off','pool.keep_alive_updated','ok','{"enabled":false,"interval_seconds":300}','2026-12-10 01:00:00'),
 ('c1','on_then_off','pool.keep_alive_updated','ok','{"enabled":true,"interval_seconds":300}','2026-12-10 01:00:00'),
 ('c2','on_then_off','pool.keep_alive_updated','ok','{"enabled":false,"interval_seconds":300}','2026-12-10 02:00:00')`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.Up(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]sql.NullInt64{
		"on_then_stopped": {Int64: 1, Valid: true},
		"turned_off":      {Int64: 0, Valid: true},
		"on_then_off":     {Int64: 0, Valid: true},
		"untouched":       {},
	}
	for id, w := range want {
		var got sql.NullInt64
		if err := st.SQL.QueryRow(`SELECT keep_alive_manual FROM pool_nodes WHERE id=?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != w {
			t.Errorf("%s: keep_alive_manual=%v，期望 %v", id, got, w)
		}
	}
}
