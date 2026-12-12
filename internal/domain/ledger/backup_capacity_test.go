package ledger

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestBackupRestoreMergedCapacity(t *testing.T) {
	for _, section := range []string{"预设", "书签"} {
		t.Run(section, func(t *testing.T) {
			env := newLedgerTestEnv(t)
			ctx := t.Context()
			limit := 50
			if section == "书签" {
				limit = 100
			}
			add := func(snap *RedactedBackupSnapshot, n int) {
				id := fmt.Sprintf("restore-%d", n)
				if section == "预设" {
					snap.RacerPresets = append(snap.RacerPresets, BackupPresetItem{ID: id, Name: "预设" + id, GPUTiers: []string{"T4"}})
				} else {
					snap.WorkbenchSnippets = append(snap.WorkbenchSnippets, BackupSnippetItem{ID: id, Title: "书签" + id, Command: "pwd"})
				}
			}
			read := func() RedactedBackupSnapshot {
				t.Helper()
				snap, err := env.svc.ExportBackup(ctx, "admin")
				if err != nil {
					t.Fatal(err)
				}
				return snap
			}
			count := func(snap RedactedBackupSnapshot) int { return len(snap.WorkbenchSnippets) + len(snap.RacerPresets) }
			save := func(snap RedactedBackupSnapshot) {
				t.Helper()
				if _, err := env.svc.RestoreBackup(ctx, snap, "admin"); err != nil {
					t.Fatal(err)
				}
			}
			initial := RedactedBackupSnapshot{Redacted: true}
			for i := 1; i < limit; i++ {
				add(&initial, i)
			}
			save(initial)
			last := RedactedBackupSnapshot{Redacted: true}
			add(&last, 1)
			add(&last, limit)
			save(last)
			if got := count(read()); got != limit {
				t.Fatalf("最后一个名额应允许一条更新和一条新增，实际 %d", got)
			}
			update := RedactedBackupSnapshot{Redacted: true}
			add(&update, 1)
			if section == "预设" {
				update.RacerPresets[0].ID = "restore-same-name"
				update.RacerPresets[0].Description = "同名更新"
			} else {
				update.WorkbenchSnippets[0].Title = "同编号更新"
			}
			save(update)
			before := read()
			if count(before) != limit {
				t.Fatal("同名或同编号更新占用了额外的名额")
			}
			over := RedactedBackupSnapshot{Redacted: true, Settings: &BackupSettingsSection{SiteTitle: "不应落盘的站名"}}
			add(&over, 2)
			add(&over, limit+1)
			if section == "预设" {
				over.RacerPresets[0].Description = "应当回滚"
			} else {
				over.WorkbenchSnippets[0].Command = "echo rollback"
			}
			_, err := env.svc.RestoreBackup(ctx, over, "admin")
			if !errors.Is(err, ErrInvalidLedgerInput) || !strings.Contains(err.Error(), fmt.Sprint(limit)) {
				t.Errorf("合并后超过 %d 应返回带上限的输入错误，实际 %v", limit, err)
			}
			after := read()
			if got := count(after); got != limit || after.Settings.SiteTitle != before.Settings.SiteTitle {
				t.Errorf("超限恢复未原子回滚，记录数 %d，站名保留 %t", got, after.Settings.SiteTitle == before.Settings.SiteTitle)
			}
			for _, p := range after.RacerPresets {
				if p.Description == "应当回滚" {
					t.Error("超限前的预设更新未回滚")
				}
			}
			for _, b := range after.WorkbenchSnippets {
				if b.Command == "echo rollback" {
					t.Error("超限前的书签更新未回滚")
				}
			}
			other := newLedgerTestEnv(t)
			if _, err := other.svc.RestoreBackup(ctx, after, "admin"); err != nil {
				t.Errorf("恢复后再次导出的快照无法导入空库：%v", err)
			}
		})
	}
}

func TestOlderOverCapacityBackupMayUpdateButNotGrow(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()
	for i := 1; i <= 51; i++ {
		id := fmt.Sprintf("old-%d", i)
		if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO racer_presets (id,name,gpu_tiers_json,created_at,updated_at) VALUES(?,?,'["T4"]','','')`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	snap := RedactedBackupSnapshot{Redacted: true, RacerPresets: []BackupPresetItem{{ID: "old-1", Name: "更新已有", GPUTiers: []string{"T4"}}}}
	if _, err := env.svc.RestoreBackup(ctx, snap, "admin"); err != nil {
		t.Fatalf("旧站点仍应可更正已有行：%v", err)
	}
	snap.RacerPresets[0].ID = "new"
	snap.RacerPresets[0].Name = "新增"
	if _, err := env.svc.RestoreBackup(ctx, snap, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
		t.Fatalf("旧站点不应进一步增长，得到 %v", err)
	}
}
