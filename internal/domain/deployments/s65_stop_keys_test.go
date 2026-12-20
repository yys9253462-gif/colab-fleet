package deployments

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS65P1041DisableEndedKeysEdgeCases 回归验证 P1-041（S64-A16-01）三重边界：
// 1. 空 model_name 的已结束部署不得误停已改绑他模型的活跃密钥 k_rebound；
// 2. 含换行/缩进格式化的单模型白名单停服后必须正常停用 k_multiline；
// 3. 含 &（由 Go json.Marshal 编码为 \u0026）的单模型白名单停服后必须正常停用 k_amp；
// 4. 单条停用 SQL 保持 SQLite / PostgreSQL 双库方言兼容。
func TestS65P1041DisableEndedKeysEdgeCases(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "s65_p1041.db"), "")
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

	ampAllowed, err := json.Marshal([]string{"Org/Model-A&B"})
	if err != nil {
		t.Fatal(err)
	}
	if string(ampAllowed) != `["Org/Model-A\u0026B"]` {
		t.Fatalf("预期 Go json.Marshal 将 & 编码为 \\u0026，实际 %s", string(ampAllowed))
	}

	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at) VALUES
		('k_rebound','改绑他模型','h1','p1','["chat"]','["Org/Other-Model"]',1,'2026-12-19T00:00:00Z'),
		('k_multiline','多行格式化单模型','h2','p2','["chat"]',?,1,'2026-12-19T00:00:00Z'),
		('k_amp','含&符号单模型','h3','p3','["chat"]',?,1,'2026-12-19T00:00:00Z')`,
		"[\n\t\"Org/Single-Model\"\r\n]", string(ampAllowed))

	exec(`INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,model_name,status,api_key_id,mode,created_at) VALUES
		('dep_empty_model','r','t','n','','running','k_rebound','live','2026-12-19T00:00:00Z'),
		('dep_multiline','r','t','n','Org/Single-Model','running','k_multiline','live','2026-12-19T00:00:00Z'),
		('dep_amp','r','t','n','Org/Model-A&B','running','k_amp','live','2026-12-19T00:00:00Z')`)

	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StopActiveInTx(ctx, tx, []StopTarget{
		{ID: "dep_empty_model"},
		{ID: "dep_multiline"},
		{ID: "dep_amp"},
	}); err != nil {
		_ = tx.Rollback()
		t.Fatalf("StopActiveInTx 失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	want := map[string]int{
		"k_rebound":   1, // 空 model_name 不得误停改绑他模型的活跃密钥
		"k_multiline": 0, // 多行格式化单模型专属密钥必须停用
		"k_amp":       0, // 含 &（\u0026）单模型专属密钥必须停用
	}
	for id, wantEnabled := range want {
		var got int
		if err := store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id=?`, id).Scan(&got); err != nil {
			t.Fatalf("查询密钥 %s 失败: %v", id, err)
		}
		if got != wantEnabled {
			t.Errorf("密钥 %s enabled 期望 %d，实际 %d", id, wantEnabled, got)
		}
	}

	const normAllowedSQL = "REPLACE(REPLACE(REPLACE(LOWER(REPLACE(REPLACE(REPLACE(REPLACE(TRIM(COALESCE(gateway_keys.allowed_models_json,'')),' ',''),'\t',''),'\n',''),'\r','')),'\\u0026','&'),'\\u003c','<'),'\\u003e','>')"
	const normDepModelSQL = `LOWER('["' || REPLACE(REPLACE(REPLACE(TRIM(d.model_name),' ',''),'\','\\'),'"','\"') || '"]')`
	sampleSQL := `UPDATE gateway_keys SET enabled=0 WHERE enabled=1 AND fixed_model='' AND NOT ` + UpgradedKeyConditionSQL +
		` AND EXISTS (SELECT 1 FROM recipe_deployments d WHERE d.id IN (?) AND d.api_key_id=gateway_keys.id AND d.status IN ('stopped','failed') AND TRIM(COALESCE(d.model_name,''))<>'' AND ` + normAllowedSQL + ` = ` + normDepModelSQL + `)`
	if err := db.ValidateDialectCompatibility(db.DialectPostgres, sampleSQL); err != nil {
		t.Fatalf("P1-041 单条停用 SQL 未通过 PostgreSQL 方言兼容检查: %v", err)
	}
}
