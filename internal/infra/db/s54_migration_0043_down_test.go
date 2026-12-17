package db

import (
	"encoding/json"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestS54S53P266Migration0043DownPreservesFixedModelWhitelist(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "s54_0043_down.db"), "")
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

	// 插入无活跃部署的固定模型密钥（allowed_models_json 默认空数组 '[]'）。
	if _, err := st.SQL.ExecContext(ctx, `
		INSERT INTO gateway_keys(id,name,key_hash,key_prefix,fixed_mode,fixed_model,allowed_models_json,enabled,created_at)
		VALUES('offline-fixed','离线固定密钥','hash-off','sk-off','live','org/private-model','[]',1,'2026-12-17T00:00:00Z')
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,model_name,api_key_id,status,mode,created_at)
		VALUES('dep-off','r1','r1','n1','org/private-model','offline-fixed','stopped','live','2026-12-17T00:00:00Z')
	`); err != nil {
		t.Fatal(err)
	}

	if _, err := provider.DownTo(ctx, 42); err != nil {
		t.Fatalf("执行 0043 Down 回退失败: %v", err)
	}

	var enabled int
	var allowedRaw string
	if err := st.Reader().QueryRowContext(ctx, `SELECT enabled, allowed_models_json FROM gateway_keys WHERE id='offline-fixed'`).Scan(&enabled, &allowedRaw); err != nil {
		t.Fatal(err)
	}
	if enabled != 0 {
		t.Fatalf("无活跃部署固定密钥回退后应停用，实际 enabled=%d", enabled)
	}
	var allowed []string
	if err := json.Unmarshal([]byte(allowedRaw), &allowed); err != nil {
		t.Fatalf("allowed_models_json 非合法 JSON: %q (%v)", allowedRaw, err)
	}
	if len(allowed) != 1 || allowed[0] != "org/private-model" {
		t.Fatalf("S53-P2-66 回归：无活跃部署固定密钥回退后不能保留空模型白名单导致重启用扩权，got=%q want=[\"org/private-model\"]", allowedRaw)
	}
}
