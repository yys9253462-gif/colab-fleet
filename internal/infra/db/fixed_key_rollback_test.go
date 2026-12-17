package db

import (
	"encoding/json"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestFixedModeRollbackNarrowsBeforeDroppingColumns(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "down.db"), "")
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
	const tableModel = "repo/amp&quote\"name"
	for _, tc := range []struct{ id, mode, fixed, model, status string }{
		{"pinned", "live", tableModel, tableModel, "running"},
		{"retained", "simulation", "", "org/other", "starting"},
		{"offline", "live", "retired", "retired", "stopped"},
		{"mismatch", "live", "", "org/other", "running"},
		{"ordinary", "", "", "other", "running"},
	} {
		if _, err = st.SQL.Exec("INSERT INTO gateway_keys(id,name,key_hash,key_prefix,fixed_mode,fixed_model,allowed_models_json,created_at) VALUES(?,?,?,?,?,?,'[]','2026-01-01')", tc.id, tc.id, tc.id, tc.id, tc.mode, tc.fixed); err != nil {
			t.Fatal(err)
		}
		if _, err = st.SQL.Exec("INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,model_name,api_key_id,status,mode,created_at) VALUES(?,'fixture','fixture','node',?,?,?,?,'2026-01-01')", tc.id, tc.model, tc.id, tc.status, tc.mode); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = st.SQL.Exec(`UPDATE gateway_keys SET allowed_models_json='["org/original"]' WHERE id='mismatch'`); err != nil {
		t.Fatal(err)
	}
	if _, err = provider.DownTo(ctx, 42); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"pinned": tableModel, "retained": "org/other", "offline": "retired", "mismatch": "org/original", "ordinary": ""} {
		var raw string
		var enabled int
		if err = st.Reader().QueryRow("SELECT enabled,allowed_models_json FROM gateway_keys WHERE id=?", id).Scan(&enabled, &raw); err != nil {
			t.Fatal(err)
		}
		var allowed []string
		if json.Unmarshal([]byte(raw), &allowed) != nil || (want != "" && (len(allowed) != 1 || allowed[0] != want)) || (id == "ordinary" && raw != "[]") || (enabled == 0) != (id == "offline" || id == "mismatch") {
			t.Errorf("回退时 %s 的授权或状态错误，enabled=%d，模型数=%d", id, enabled, len(allowed))
		}
	}
	var audits int
	if err = st.Reader().QueryRow("SELECT count(*) FROM audit_logs WHERE action='gateway.fixed_mode_rollback' AND detail LIKE '%人工核对%'").Scan(&audits); err != nil || audits != 1 {
		t.Errorf("回退时应发出一次人工核对提示，实际 %d，错误 %v", audits, err)
	}
	if err = st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
}
