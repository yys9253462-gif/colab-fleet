package ledger

import (
	"strings"
	"testing"
)

// 脱敏快照导回同一库时，不能用占位符覆盖已有书签的完整命令。
func TestP1A10RedactedSnapshotKeepsExistingSnippet(t *testing.T) {
	e := newLedgerTestEnv(t)
	ctx := t.Context()
	const original = "curl https://fixture-user:fixture-pass-not-real@example.invalid/hook"
	if _, err := e.store.SQL.Exec(`INSERT INTO workbench_snippets (id, title, command, category, description, created_at, updated_at)
		VALUES ('snip-a10', '带凭据', ?, 'network', '', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z')`, original); err != nil {
		t.Fatal(err)
	}
	snap, err := e.svc.ExportBackup(ctx, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	var exported string
	for _, sn := range snap.WorkbenchSnippets {
		if sn.ID == "snip-a10" {
			exported = sn.Command
		}
	}
	if exported == original || exported == "" {
		t.Fatalf("测试前提不成立：导出未脱敏 %q", exported)
	}
	res, err := e.svc.RestoreBackup(ctx, snap, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	var got string
	if err := e.store.SQL.QueryRow(`SELECT command FROM workbench_snippets WHERE id='snip-a10'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	warned := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "snip-a10") {
			warned = true
		}
	}
	if got != original || !warned {
		t.Fatalf("脱敏占位覆盖了原书签：overwritten=%v restoreSnippetWarning=%v restored=%d command=%q", got != original, warned, res.RestoredSnippetsCount, got)
	}
}
