package workbench_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 只在第一项请求落笔（或开始写事务）前放行另一服务的正常操作；其余语句均由真实 SQLite 执行。
type snippetTestConnector struct {
	base   driver.Driver
	dsn    string
	before func()
}

func (c snippetTestConnector) Driver() driver.Driver { return c.base }
func (c snippetTestConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return snippetTestConn{conn, c.before}, nil
}

type snippetTestConn struct {
	driver.Conn
	before func()
}

func (c snippetTestConn) Begin() (driver.Tx, error) { c.before(); return c.Conn.Begin() }
func (c snippetTestConn) Prepare(query string) (driver.Stmt, error) {
	q := strings.ToUpper(strings.TrimSpace(query))
	if strings.HasPrefix(q, "UPDATE WORKBENCH_SNIPPETS") || strings.HasPrefix(q, "INSERT INTO WORKBENCH_SNIPPETS") {
		c.before()
	}
	return c.Conn.Prepare(query)
}

func workbenchDuringWrite(t *testing.T, store *db.Store, before func()) *workbench.Service {
	t.Helper()
	writer := sql.OpenDB(snippetTestConnector{store.SQL.Driver(), store.DSN, sync.OnceFunc(before)})
	t.Cleanup(func() { writer.Close() })
	return workbench.NewService(&db.Store{SQL: writer, ReadSQL: store.Reader(), Dialect: store.Dialect})
}

func TestConcurrentSnippetEditsPreserveCommittedChanges(t *testing.T) {
	for _, action := range []string{"不同字段合并并返回实际值", "其他页面已删除"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			store, err := db.Open(ctx, filepath.Join(t.TempDir(), "edits.db"), "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			other := workbench.NewService(store)
			base, err := other.CreateSnippet(ctx, workbench.SnippetCreateInput{Title: "原名", Command: "演练正文", Description: "原说明"})
			if err != nil {
				t.Fatal(err)
			}
			title, category, blank := "更名", "显卡监控", "   "
			svc := workbenchDuringWrite(t, store, func() {
				if action == "其他页面已删除" {
					if err := other.DeleteSnippet(ctx, base.ID); err != nil {
						t.Fatal(err)
					}
					return
				}
				if _, err := other.UpdateSnippet(ctx, base.ID, workbench.SnippetPatchInput{Title: &title}); err != nil {
					t.Fatal(err)
				}
			})
			got, err := svc.UpdateSnippet(ctx, base.ID, workbench.SnippetPatchInput{Category: &category, Description: &blank})
			items, listErr := other.ListSnippets(ctx, "")
			if listErr != nil {
				t.Fatal(listErr)
			}
			if action == "其他页面已删除" {
				if !errors.Is(err, workbench.ErrSnippetNotFound) || got.ID != "" || len(items) != 0 {
					t.Errorf("删除后的编辑返回 id=%q、错误=%v、存量=%d，期望未找到", got.ID, err, len(items))
				}
				if err := other.DeleteSnippet(ctx, base.ID); !errors.Is(err, workbench.ErrSnippetNotFound) {
					t.Errorf("重复删除应报告未找到，实际 %v", err)
				}
				if _, err := other.UpdateSnippet(ctx, base.ID, workbench.SnippetPatchInput{Title: &blank}); !errors.Is(err, workbench.ErrSnippetNotFound) {
					t.Errorf("目标已删除时，旧表单仍应获得未找到回执，实际 %v", err)
				}
				return
			}
			if err != nil || len(items) != 1 {
				t.Fatalf("编辑失败或书签数异常：%v/%d", err, len(items))
			}
			if got != items[0] || got.Title != title || got.Category != "gpu" || got.Description != "" || got.Command != base.Command || got.CreatedAt != base.CreatedAt {
				t.Errorf("并发修改后的回执与数据库应保留新名称和分类、清空说明。回执 %+v，实存 %+v", got, items[0])
			}
		})
	}
}

func TestConcurrentSnippetCreatesRespectLastSlot(t *testing.T) {
	for _, scenario := range []string{"另一页面新增", "另一页面还原备份"} {
		t.Run(scenario, func(t *testing.T) { checkLastSnippetSlot(t, scenario) })
	}
}

func checkLastSnippetSlot(t *testing.T, scenario string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "capacity.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := 1; i < workbench.MaxSnippetsCount; i++ {
		id := fmt.Sprintf("existing-%d", i)
		if _, err := tx.ExecContext(ctx, `INSERT INTO workbench_snippets(id,title,command,created_at,updated_at) VALUES(?,?,?,'','')`, id, id, "演练正文"); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	other := workbench.NewService(store)
	restore := ledger.NewService(store, nil, core.Settings{Mode: core.ModeSimulation})
	svc := workbenchDuringWrite(t, store, func() {
		if scenario == "另一页面还原备份" {
			_, err := restore.RestoreBackup(ctx, ledger.RedactedBackupSnapshot{Redacted: true, SchemaVersion: "v2", WorkbenchSnippets: []ledger.BackupSnippetItem{{ID: "restored-slot", Title: "最后一项", Command: "演练备份正文"}}}, "fixture")
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		if _, err := other.CreateSnippet(ctx, workbench.SnippetCreateInput{Title: "先到", Command: "演练正文甲"}); err != nil {
			t.Fatal(err)
		}
	})
	_, err = svc.CreateSnippet(ctx, workbench.SnippetCreateInput{Title: "后到", Command: "演练正文乙"})
	items, readErr := other.ListSnippets(ctx, "")
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !errors.Is(err, workbench.ErrSnippetLimitReached) || len(items) != workbench.MaxSnippetsCount {
		t.Errorf("剩一个名额时，第二个保存错误=%v、总数=%d，期望达到上限且共 %d 条", err, len(items), workbench.MaxSnippetsCount)
	}
	// 兼容既有备份按编号恢复的语义，满库时也可原位还原旧书签。
	_, err = restore.RestoreBackup(ctx, ledger.RedactedBackupSnapshot{Redacted: true, SchemaVersion: "v2", WorkbenchSnippets: []ledger.BackupSnippetItem{
		{ID: "existing-1", Title: "已还原", Command: "演练备份正文"},
	}}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	items, err = other.ListSnippets(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.ID == "existing-1" && item.Title == "已还原" {
			return
		}
	}
	t.Error("满库恢复未保留按 ID 更新的旧行为")
}
