package ledger

import (
	"strings"
	"testing"
)

func TestR35TimelinePrecisionPage(t *testing.T) {
	e := newLedgerTestEnv(t)
	if _, err := e.store.SQL.Exec(`INSERT INTO ledger_records(id,mode,gpu_type,created_at) VALUES
 ('a','live','T4','2026-12-10T12:00:00.0000000001Z'),
 ('z','live','T4','2026-12-10T12:00:00Z'),
 ('b','live','T4','2026-12-10 20:00:00,0000000002000+08:00'),
 ('tz','live','T4','2026-12-09T00:00:00+08:00');`); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"b", "a", "z", "tz"} {
		rows, n, err := e.svc.ListRecords(t.Context(), "live", "", "", 0, 1, i)
		if err != nil || n != 4 || len(rows) != 1 || rows[0].ID != id {
			t.Errorf("第 %d 页应为 %s，实际 %v 条 %v %v", i+1, id, n, rows, err)
		}
	}
}
func TestR35SnippetWarning(t *testing.T) {
	e := newLedgerTestEnv(t)
	for _, id := range []string{"first", "second", "broken"} {
		title := "demo"
		if id == "broken" {
			title += "\x00"
		}
		if _, err := e.store.SQL.Exec("INSERT INTO workbench_snippets(id,title,command,created_at,updated_at) VALUES(?,?,?,'','')", id, title, "export HF_TOKEN=fixture-private-value"); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := e.svc.ExportBackup(t.Context(), "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.WorkbenchSnippets) != 2 || len(snap.Warnings) != 3 {
		t.Errorf("有效 2 行，应只有 3 条逐行告警，收到 %d %v", len(snap.WorkbenchSnippets), snap.Warnings)
	}
	for _, id := range []string{"first", "second", "broken"} {
		matched := 0
		for _, w := range snap.Warnings {
			if strings.Contains(w, "fixture-private-value") {
				t.Fatal("告警泄露书签凭据")
			}
			if strings.Contains(w, id) && strings.Contains(w, "已跳过") == (id == "broken") {
				matched++
			}
		}
		if matched != 1 {
			t.Errorf("%s 告警数量 %d", id, matched)
		}
	}
}
