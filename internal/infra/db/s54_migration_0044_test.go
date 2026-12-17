package db

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
)

func explainQueryPlan(t *testing.T, st *Store, query string, args ...any) string {
	t.Helper()
	rows, err := st.Reader().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN 失败: %v\nSQL=%s", err, query)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(details, " | ")
}

func TestS54O07Migration0044RecipeDeploymentsIndex(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "s54_o07.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 写入一批测试部署行供查询优化器评估索引路径。
	for i := 0; i < 20; i++ {
		_, err := st.SQL.ExecContext(ctx, `
			INSERT INTO recipe_deployments(id, recipe_id, recipe_name, node_id, model_name, status, mode, created_at)
			VALUES (?, 'r1', 'demo', 'n1', 'm1', 'running', 'live', '2026-12-17T00:00:00Z')
		`, "dep-o07-"+string(rune('a'+i)))
		if err != nil {
			t.Fatal(err)
		}
	}

	listPlan := explainQueryPlan(t, st, `
		SELECT d.id, d.created_at
		FROM recipe_deployments d
		LEFT JOIN gateway_keys k ON k.id = d.api_key_id
		WHERE d.mode = ?
		ORDER BY d.created_at DESC, d.id DESC
		LIMIT ? OFFSET ?`, "live", 20, 0)
	if !strings.Contains(listPlan, "idx_deployments_mode_created_id") || strings.Contains(listPlan, "TEMP B-TREE") {
		t.Fatalf("O-07 部署分页列表未命中 idx_deployments_mode_created_id 或仍使用临时排序树：%s", listPlan)
	}

	watchPlan := explainQueryPlan(t, st, `
		SELECT id FROM recipe_deployments
		WHERE mode = ? AND status IN ('starting', 'loading', 'downloading')
		ORDER BY created_at DESC LIMIT 20`, "live")
	if !strings.Contains(watchPlan, "idx_deployments_mode_created_id") || strings.Contains(watchPlan, "TEMP B-TREE") {
		t.Fatalf("O-07 后台启动巡检未命中 idx_deployments_mode_created_id 或仍使用临时排序树：%s", watchPlan)
	}

	// 验证 0044 Down 回退与二次 Up 幂等可逆。
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, st.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 43); err != nil {
		t.Fatalf("0044 Down 回退至 43 失败: %v", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("0044 二次 Up 升级失败: %v", err)
	}
}
