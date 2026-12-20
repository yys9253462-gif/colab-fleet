package recipes

import (
	"os"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 单连接临时表只在本测试会话内可见，不迁移或写入已有业务表。
func TestPostgresProbeTransitionKeepsFailureEvidence(t *testing.T) {
	dsn := os.Getenv("NEXUS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("未指定隔离的 PostgreSQL 测试实例")
	}
	ctx := t.Context()
	store, err := db.OpenPostgresWithOptions(ctx, dsn, db.PostgresPoolOptions{
		SkipMigrate: true, MaxOpenConns: 1, MaxIdleConns: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, stmt := range []string{
		"SET search_path TO pg_temp",
		"CREATE TEMP TABLE recipe_deployments(id text PRIMARY KEY, status text, ready_at text, logs_json text, api_key_id text, model_name text NOT NULL DEFAULT '')",
		"CREATE TEMP TABLE gateway_keys(id text PRIMARY KEY, enabled integer, fixed_model text NOT NULL DEFAULT '', allowed_models_json text NOT NULL DEFAULT '[]', scopes_json text NOT NULL DEFAULT '[\"chat\"]')",
		`INSERT INTO recipe_deployments VALUES ('sample','starting','','["已下发"]','test-id','test/model')`,
		`INSERT INTO gateway_keys (id,enabled,allowed_models_json,scopes_json) VALUES ('test-id',1,'["test/model"]','["chat"]')`,
	} {
		if _, err := store.SQL.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	svc := &Service{store: store, nodeLocks: bus.NewMemoryBus()}
	dep := RecipeDeploymentOut{ID: "sample", NodeID: "test-node", Status: "starting", Mode: "simulation"}
	const at = "2026-12-12T12:00:00Z"
	if _, err = svc.persistProbeTransition(ctx, dep, "running", at, nil, 0, gpuProbeTicket{}, 0); err != nil {
		t.Fatal(err)
	}
	dep.Status = "running"
	if _, err = svc.persistProbeTransition(ctx, dep, "failed", "2026-12-12T12:01:00Z", []string{failurePrefix + "KV 缓存不足。"}, 0, gpuProbeTicket{}, 0); err != nil {
		t.Fatal(err)
	}
	var status, ready, logs string
	var enabled int
	err = store.Reader().QueryRowContext(ctx, "SELECT status,ready_at,logs_json,enabled FROM recipe_deployments d JOIN gateway_keys g ON d.api_key_id=g.id WHERE d.id='sample'").Scan(&status, &ready, &logs, &enabled)
	if err != nil {
		t.Fatal(err)
	}
	if status != "failed" || ready != at || logs != `["已下发","[部署诊断] KV 缓存不足。"]` || enabled != 0 {
		t.Fatal("应保留原时间和日志、追加失败证据并停用专属凭据")
	}
}
