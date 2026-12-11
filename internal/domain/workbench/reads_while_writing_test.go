package workbench_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
)

func TestWorkbenchReadsCommittedDataWhileWriterIsBusy(t *testing.T) {
	store, _, svc, router, token := setupWorkbenchTest(t, core.ModeLive, nil)
	ctx := t.Context()
	const nodeID = "node-wb-run"
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO system_settings(key,value_json,updated_at)
		VALUES ('runtime_mode','"simulation"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateSnippet(ctx, workbench.SnippetCreateInput{Title: "查看时间", Command: "date"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ExecCode(ctx, nodeID, workbench.ExecRequest{Language: "bash", Code: "pwd"}); err != nil {
		t.Fatal(err)
	}
	read := func(t *testing.T, ctx context.Context, path string) string {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("工作台读取失败（HTTP %d，期限状态 %v）", rec.Code, ctx.Err())
		}
		return rec.Body.String()
	}
	const nodePath = "/api/workbench/" + nodeID
	checks := []struct {
		name, path, committed string
	}{
		{name: "执行历史", path: nodePath + "/exec/history"},
		{name: "命令书签", path: "/api/workbench/snippets"},
		{name: "目录列表", path: nodePath + "/files"},
		{name: "文件预览", path: nodePath + "/files/content?path=README.md"},
	}
	for i := range checks {
		checks[i].committed = read(t, ctx, checks[i].path)
	}
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`UPDATE system_settings SET value_json='"live"' WHERE key='runtime_mode'`,
		`UPDATE pool_nodes SET status='stopped' WHERE id='node-wb-run'`,
		`UPDATE workbench_snippets SET title='未提交的编辑'`,
		`UPDATE workbench_executions SET stdout='未提交的输出'`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("运行模式", func(t *testing.T) {
		wait, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if mode := svc.RuntimeMode(wait); mode != core.ModeSimulation {
			t.Fatalf("运行模式应为已提交的演练模式，实际 %s（%v）", mode, wait.Err())
		}
	})
	t.Run("节点状态", func(t *testing.T) {
		wait, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		node, err := svc.GetNode(wait, nodeID)
		if err != nil || node.Status != "running" {
			t.Fatalf("节点应为已提交的正常运行状态，实际 %s（%v）", node.Status, err)
		}
	})
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			wait, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if got := read(t, wait, check.path); got != check.committed {
				t.Fatal("工作台响应未反映已提交的数据")
			}
		})
	}
}
