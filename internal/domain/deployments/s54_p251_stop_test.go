package deployments

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS54P251DisableEndedKeysPreservesUpgradedKeys 验证部署专属密钥在网关中被放宽为全模型
// （allowed_models_json 为空或 []）或追加 mcp/mcp_read 作用域后，原部署停服或失败不会将其静默停用，
// 而未升级的常规单模型部署专属密钥仍正常自动停用。
func TestS54P251DisableEndedKeysPreservesUpgradedKeys(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "p251.db"), "")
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

	// 1. 常规未升级的单模型专属密钥（停服后应停用）
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at)
		VALUES ('k-dedicated','专属','h1','p1','["chat","messages"]','["Qwen/Qwen3-8B"]',1,'2026-12-17T00:00:00Z')`)
	// 2. 已放宽为全模型 [] 的原部署密钥（停服后必须保留启用）
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at)
		VALUES ('k-all-models','全模型','h2','p2','["chat","messages"]','[]',1,'2026-12-17T00:00:00Z')`)
	// 3. 已放宽为空串 '' 的原部署密钥（停服后必须保留启用）
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at)
		VALUES ('k-empty-models','空全模型','h3','p3','["chat"]','',1,'2026-12-17T00:00:00Z')`)
	// 4. 仍限单模型但已追加 mcp 作用域的原部署密钥（停服后必须保留启用）
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at)
		VALUES ('k-with-mcp','含MCP','h4','p4','["chat","mcp"]','["Qwen/Qwen3-8B"]',1,'2026-12-17T00:00:00Z')`)
	// 5. 仍限单模型但已追加 mcp_read 作用域的原部署密钥（停服后必须保留启用）
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at)
		VALUES ('k-with-mcp-read','含MCP只读','h5','p5','["chat","mcp_read"]','["Qwen/Qwen3-8B"]',1,'2026-12-17T00:00:00Z')`)
	// 6. 仍限单模型但已放宽为通配 * 作用域的原部署密钥（停服后必须保留启用）
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at)
		VALUES ('k-with-star','通配权限','h6','p6','["*"]','["Qwen/Qwen3-8B"]',1,'2026-12-17T00:00:00Z')`)

	for i, keyID := range []string{"k-dedicated", "k-all-models", "k-empty-models", "k-with-mcp", "k-with-mcp-read", "k-with-star"} {
		depID := "dep-" + string(rune('a'+i))
		exec(`INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,model_name,status,api_key_id,mode,created_at)
			VALUES (?,'rec-1','测试模型','node-1','Qwen/Qwen3-8B','running',?,'simulation','2026-12-17T00:00:00Z')`, depID, keyID)
	}

	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	targets := []StopTarget{
		{ID: "dep-a"}, {ID: "dep-b"}, {ID: "dep-c"}, {ID: "dep-d"}, {ID: "dep-e"}, {ID: "dep-f"},
	}
	count, err := StopActiveInTx(ctx, tx, targets)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("StopActiveInTx 失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if count != len(targets) {
		t.Fatalf("停服数量期望 %d，实际 %d", len(targets), count)
	}

	wantEnabled := map[string]int{
		"k-dedicated":     0,
		"k-all-models":    1,
		"k-empty-models":  1,
		"k-with-mcp":      1,
		"k-with-mcp-read": 1,
		"k-with-star":     1,
	}
	for keyID, want := range wantEnabled {
		var got int
		if err := store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id=?`, keyID).Scan(&got); err != nil {
			t.Fatalf("查询密钥 %s 失败: %v", keyID, err)
		}
		if got != want {
			t.Errorf("密钥 %s enabled 期望 %d，实际 %d", keyID, want, got)
		}
	}

	// 7. 验证失败终态直接调用 DisableEndedKeysInTx 同样保护已升级密钥
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at)
		VALUES ('k-fail-upgraded','失败保留','h7','p7','["chat","mcp"]','["Qwen/Qwen3-8B"]',1,'2026-12-17T00:00:00Z'),
		       ('k-fail-dedicated','失败停用','h8','p8','["chat"]','["Qwen/Qwen3-8B"]',1,'2026-12-17T00:00:00Z')`)
	exec(`INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,model_name,status,api_key_id,mode,created_at)
		VALUES ('dep-fail-1','rec-1','测试模型','node-1','Qwen/Qwen3-8B','failed','k-fail-upgraded','simulation','2026-12-17T00:00:00Z'),
		       ('dep-fail-2','rec-1','测试模型','node-1','Qwen/Qwen3-8B','failed','k-fail-dedicated','simulation','2026-12-17T00:00:00Z')`)
	tx2, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := DisableEndedKeysInTx(ctx, tx2, "dep-fail-1", "dep-fail-2"); err != nil {
		_ = tx2.Rollback()
		t.Fatalf("失败终态回收密钥报错: %v", err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}
	var upEnabled, dedEnabled int
	if err := store.SQL.QueryRowContext(ctx, `SELECT (SELECT enabled FROM gateway_keys WHERE id='k-fail-upgraded'), (SELECT enabled FROM gateway_keys WHERE id='k-fail-dedicated')`).Scan(&upEnabled, &dedEnabled); err != nil {
		t.Fatal(err)
	}
	if upEnabled != 1 || dedEnabled != 0 {
		t.Fatalf("失败终态期望升级密钥=1 专属密钥=0，实际 %d / %d", upEnabled, dedEnabled)
	}

	// 8. 验证升级守卫 SQL 满足 SQLite/PostgreSQL 双库方言兼容检查
	sampleSQL := `UPDATE gateway_keys SET enabled=0 WHERE enabled=1 AND NOT ` + UpgradedKeyConditionSQL
	if err := db.ValidateDialectCompatibility(db.DialectPostgres, sampleSQL); err != nil {
		t.Fatalf("升级密钥守卫 SQL 未通过双库方言兼容校验: %v", err)
	}
}

// TestS54REV3F05DisableEndedKeysPreservesMultiModelAndReboundKeys 验证 REV3-F05：
// 管理员将原部署专属密钥放宽为多模型白名单（如 ["A","B"]）或改绑为其他模型（如 ["B"]）后，
// 原部署停止或进入失败终态时不得将其静默停用；而仍仅限当前模型的单模型专属密钥（含空格排版/大小写差异）仍正常停用。
func TestS54REV3F05DisableEndedKeysPreservesMultiModelAndReboundKeys(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "rev3f05.db"), "")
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

	// 1. 多模型白名单（紧凑 JSON）→ 停服必须保留启用
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at)
		VALUES ('k-multi-compact','多模型紧凑','m1','pm1','["chat"]','["Qwen/Qwen3-8B","Qwen/Qwen3-14B"]',1,'2026-12-17T00:00:00Z')`)
	// 2. 多模型白名单（带空格排版）→ 停服必须保留启用
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at)
		VALUES ('k-multi-spaced','多模型带空格','m2','pm2','["chat"]','[ "Qwen/Qwen3-8B" , "Qwen/Qwen3-14B" ]',1,'2026-12-17T00:00:00Z')`)
	// 3. 改绑为其他单模型 → 停服必须保留启用
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at)
		VALUES ('k-rebound-other','改绑他模型','m3','pm3','["chat"]','["Qwen/Qwen3-14B"]',1,'2026-12-17T00:00:00Z')`)
	// 4. 对照：仍仅授权当前模型（带空格与大小写差异）→ 停服仍正常停用
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at)
		VALUES ('k-same-spaced','同模型带空格','m4','pm4','["chat"]','[ "qwen/qwen3-8b" ]',1,'2026-12-17T00:00:00Z')`)

	for i, keyID := range []string{"k-multi-compact", "k-multi-spaced", "k-rebound-other", "k-same-spaced"} {
		depID := "dep-r5-" + string(rune('a'+i))
		exec(`INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,model_name,status,api_key_id,mode,created_at)
			VALUES (?,'rec-1','测试模型','node-1','Qwen/Qwen3-8B','running',?,'simulation','2026-12-17T00:00:00Z')`, depID, keyID)
	}

	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	count, err := StopActiveInTx(ctx, tx, []StopTarget{
		{ID: "dep-r5-a"}, {ID: "dep-r5-b"}, {ID: "dep-r5-c"}, {ID: "dep-r5-d"},
	})
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("StopActiveInTx 失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if count != 4 {
		t.Fatalf("停服数量期望 4，实际 %d", count)
	}

	wantEnabled := map[string]int{
		"k-multi-compact": 1,
		"k-multi-spaced":  1,
		"k-rebound-other": 1,
		"k-same-spaced":   0,
	}
	for keyID, want := range wantEnabled {
		var got int
		if err := store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id=?`, keyID).Scan(&got); err != nil {
			t.Fatalf("查询密钥 %s 失败: %v", keyID, err)
		}
		if got != want {
			t.Errorf("停服后密钥 %s enabled 期望 %d，实际 %d", keyID, want, got)
		}
	}

	// 5. 失败终态直接调用 DisableEndedKeysInTx 同样保护多模型与改绑他模型密钥
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,enabled,created_at)
		VALUES ('k-fail-multi','失败多模型','m5','pm5','["chat"]','["Qwen/Qwen3-8B","Qwen/Qwen3-32B"]',1,'2026-12-17T00:00:00Z'),
		       ('k-fail-rebound','失败改绑','m6','pm6','["chat"]','["Qwen/Qwen3-32B"]',1,'2026-12-17T00:00:00Z')`)
	exec(`INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,model_name,status,api_key_id,mode,created_at)
		VALUES ('dep-r5-fail-1','rec-1','测试模型','node-1','Qwen/Qwen3-8B','failed','k-fail-multi','simulation','2026-12-17T00:00:00Z'),
		       ('dep-r5-fail-2','rec-1','测试模型','node-1','Qwen/Qwen3-8B','failed','k-fail-rebound','simulation','2026-12-17T00:00:00Z')`)
	tx2, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := DisableEndedKeysInTx(ctx, tx2, "dep-r5-fail-1", "dep-r5-fail-2"); err != nil {
		_ = tx2.Rollback()
		t.Fatalf("失败终态回收密钥报错: %v", err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}
	var failMulti, failRebound int
	if err := store.SQL.QueryRowContext(ctx, `SELECT (SELECT enabled FROM gateway_keys WHERE id='k-fail-multi'), (SELECT enabled FROM gateway_keys WHERE id='k-fail-rebound')`).Scan(&failMulti, &failRebound); err != nil {
		t.Fatal(err)
	}
	if failMulti != 1 || failRebound != 1 {
		t.Fatalf("失败终态期望多模型=1 改绑他模型=1，实际 %d / %d", failMulti, failRebound)
	}

	// 6. 验证新增多模型与改绑他模型守卫 SQL 满足 SQLite/PostgreSQL 双库方言兼容校验
	for _, sampleSQL := range []string{
		`UPDATE gateway_keys SET enabled=0 WHERE enabled=1 AND NOT ` + UpgradedOrReboundKeyConditionSQL,
		`UPDATE gateway_keys SET enabled=0 WHERE enabled=1 AND NOT EXISTS (SELECT 1 FROM recipe_deployments d WHERE d.api_key_id=gateway_keys.id AND TRIM(COALESCE(d.model_name,''))<>'' AND (` + UpgradedKeyConditionSQL + ` OR LOWER(REPLACE(TRIM(COALESCE(gateway_keys.allowed_models_json,'')),' ','')) <> LOWER('["' || REPLACE(TRIM(d.model_name),' ','') || '"]')))`,
	} {
		if err := db.ValidateDialectCompatibility(db.DialectPostgres, sampleSQL); err != nil {
			t.Fatalf("多模型/改绑守卫 SQL 未通过 PostgreSQL 双库方言兼容校验: %v\nSQL: %s", err, sampleSQL)
		}
	}
}
