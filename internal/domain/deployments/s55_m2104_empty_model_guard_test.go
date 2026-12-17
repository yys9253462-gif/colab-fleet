package deployments

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS55M2104DisableEndedKeysProtectsUpgradedKeysWithEmptyModelName 验证 M21-04：
// 当历史迁移或异常写入的部署行存在空 model_name 时，已升级为全模型、多模型、MCP 或通配权限的密钥
// 必须在外层 WHERE 条件中直接受 UpgradedKeyConditionSQL 保护，不被空 model_name 击穿而误停用；
// 对照组中带非空 model_name 且未升级的单模型专属密钥仍应正常停用。
func TestS55M2104DisableEndedKeysProtectsUpgradedKeysWithEmptyModelName(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "m2104.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.SQL.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}

	// 1. 插入 5 把已升级密钥（均关联 model_name='' 的历史部署行）
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at) VALUES
		('k-empty-all','全模型空数组','h1','p1','["chat"]','[]',1,'2026-12-17T00:00:00Z'),
		('k-empty-blank','全模型空串','h2','p2','["chat"]','',1,'2026-12-17T00:00:00Z'),
		('k-empty-multi','多模型','h3','p3','["chat"]','["ModelA","ModelB"]',1,'2026-12-17T00:00:00Z'),
		('k-empty-mcp','含MCP','h4','p4','["chat","mcp"]','["ModelA"]',1,'2026-12-17T00:00:00Z'),
		('k-empty-star','通配权限','h5','p5','["*"]','["ModelA"]',1,'2026-12-17T00:00:00Z'),
		('k-normal-single','常规单模型','h6','p6','["chat"]','["Qwen/Qwen3-8B"]',1,'2026-12-17T00:00:00Z')`)

	// 前 4 条通过 StopActiveInTx 停止，第 5 条以 failed 终态直接调 DisableEndedKeysInTx，第 6 条为对照组正常单模型
	exec(`INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,model_name,status,api_key_id,mode,created_at) VALUES
		('dep-e1','rec','测试','node-1','','running','k-empty-all','simulation','2026-12-17T00:00:00Z'),
		('dep-e2','rec','测试','node-1','   ','running','k-empty-blank','simulation','2026-12-17T00:00:00Z'),
		('dep-e3','rec','测试','node-1','','running','k-empty-multi','simulation','2026-12-17T00:00:00Z'),
		('dep-e4','rec','测试','node-1','','running','k-empty-mcp','simulation','2026-12-17T00:00:00Z'),
		('dep-e5','rec','测试','node-1','','failed','k-empty-star','simulation','2026-12-17T00:00:00Z'),
		('dep-n6','rec','测试','node-1','Qwen/Qwen3-8B','running','k-normal-single','simulation','2026-12-17T00:00:00Z')`)

	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StopActiveInTx(ctx, tx, []StopTarget{
		{ID: "dep-e1"}, {ID: "dep-e2"}, {ID: "dep-e3"}, {ID: "dep-e4"}, {ID: "dep-n6"},
	}); err != nil {
		_ = tx.Rollback()
		t.Fatalf("StopActiveInTx 失败: %v", err)
	}
	if err := DisableEndedKeysInTx(ctx, tx, "dep-e5"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("DisableEndedKeysInTx 失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	wantEnabled := map[string]int{
		"k-empty-all":     1,
		"k-empty-blank":   1,
		"k-empty-multi":   1,
		"k-empty-mcp":     1,
		"k-empty-star":    1,
		"k-normal-single": 0,
	}
	for keyID, want := range wantEnabled {
		var got int
		if err := store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id=?`, keyID).Scan(&got); err != nil {
			t.Fatalf("查询密钥 %s 失败: %v", keyID, err)
		}
		if got != want {
			t.Errorf("空 model_name 场景下密钥 %s enabled 期望 %d，实际 %d", keyID, want, got)
		}
	}

	// 验证外层 NOT UpgradedKeyConditionSQL + 内层单模型改绑比对 SQL 符合 PostgreSQL 双库方言兼容规范
	sampleSQL := `UPDATE gateway_keys SET enabled=0 WHERE enabled=1 AND fixed_model='' AND NOT ` + UpgradedKeyConditionSQL +
		` AND NOT EXISTS (SELECT 1 FROM recipe_deployments d WHERE d.api_key_id=gateway_keys.id AND TRIM(COALESCE(d.model_name,''))<>'' AND LOWER(REPLACE(TRIM(COALESCE(gateway_keys.allowed_models_json,'')),' ','')) <> LOWER('["' || REPLACE(TRIM(d.model_name),' ','') || '"]'))`
	if err := db.ValidateDialectCompatibility(db.DialectPostgres, sampleSQL); err != nil {
		t.Fatalf("升级密钥外置守卫 SQL 未通过 PostgreSQL 方言兼容检查: %v", err)
	}
}
