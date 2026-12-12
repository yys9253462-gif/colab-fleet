package ledger

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestExportBackupSkipsUnrestorableRows(t *testing.T) {
	src, dst := newLedgerTestEnv(t), newLedgerTestEnv(t)
	const preset = "INSERT INTO racer_presets(id,name,gpu_tiers_json,account_ids_json,min_vram_gb,poll_interval_seconds,created_at,updated_at) VALUES(?,?,?,'null',?,0,'','')"
	const snippet = "INSERT INTO workbench_snippets(id,title,command,created_at,updated_at) VALUES(?,?,?,'','')"
	const recipe = "INSERT INTO recipes(id,name,category,description,estimated_disk_gb,workflow_json,extracted_params_json,created_at,updated_at) VALUES(?,?,?,'',?,'null','null','','')"
	insert := func(query string, values ...any) {
		t.Helper()
		if _, err := src.store.SQL.ExecContext(t.Context(), query, values...); err != nil {
			t.Fatal(err)
		}
	}
	// 可选的账号列表、工作流与参数为空仍可恢复。零轮询间隔沿用默认值。
	insert(preset, "keep-preset", "正常预设", `["T4"]`, 128)
	insert(snippet, "keep-snippet", "正常书签", "echo fixture")
	insert(recipe, "keep-recipe", "正常配方", "", 30)
	const marker = "不应出现在快照或警告中的测试文本"
	type invalidRow struct {
		id, section, reason, sql string
		args                     []any
	}
	cases := []invalidRow{
		{"null-tiers", "抢卡预设", "显卡档位", preset, []any{marker, "null", 8}},
		{"empty-tiers", "抢卡预设", "显卡档位", preset, []any{marker, "[]", 8}},
		{"bad-vram", "抢卡预设", "显存", preset, []any{marker, `["T4"]`, 129}},
		{"blank-command", "书签", "命令", snippet, []any{marker, " \n\t"}},
		{"blank-title", "书签", "标题", snippet, []any{"  ", marker}},
		{"bad-category", "自定义配方", "分类", recipe, []any{marker, marker, 30}},
		{"model-reserved", "自定义配方", "model-", recipe, []any{marker, "custom", 30}},
		{"bad-disk", "自定义配方", "磁盘", recipe, []any{marker, "custom", 0}},
	}
	for i, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			insert(tc.sql, append([]any{tc.id}, tc.args...)...)
			defer func() {
				table := map[string]string{preset: "racer_presets", snippet: "workbench_snippets", recipe: "recipes"}[tc.sql]
				if _, err := src.store.SQL.ExecContext(t.Context(), "DELETE FROM "+table+" WHERE id=?", tc.id); err != nil {
					t.Fatal(err)
				}
			}()
			exported := src.doJSON(t, http.MethodGet, "/api/system/backup", nil, true)
			var snap RedactedBackupSnapshot
			if exported.Code != http.StatusOK || json.Unmarshal(exported.Body.Bytes(), &snap) != nil {
				t.Fatalf("导出失败 HTTP %d", exported.Code)
			}
			if len(snap.Warnings) != 1 || !slices.ContainsFunc(snap.Warnings, func(w string) bool {
				return strings.Contains(w, tc.id) && strings.Contains(w, tc.section) && strings.Contains(w, tc.reason)
			}) {
				t.Errorf("缺少带类型、编号和原因的逐行警告，收到 %d 条", len(snap.Warnings))
			}
			if strings.Contains(exported.Body.String(), marker) {
				t.Error("无效行的名称或内容进入了快照")
			}
			restored := dst.doJSON(t, http.MethodPost, "/api/system/backup", snap, true)
			var receipt BackupRestoreResult
			if restored.Code != http.StatusOK || json.Unmarshal(restored.Body.Bytes(), &receipt) != nil {
				t.Fatalf("导出的快照无法在另一实例恢复，HTTP %d", restored.Code)
			}
			if !receipt.OK || receipt.RestoredSnippetsCount != 1 || receipt.RestoredPresetsCount != 1 || receipt.RestoredRecipesCount != 1 {
				t.Error("恢复回执未保留三个分节的正常记录")
			}
			if i == len(cases)-1 {
				got, err := dst.svc.ExportBackup(t.Context(), "test")
				if err != nil || len(got.Warnings) != 0 || len(got.RacerPresets) != 1 || got.RacerPresets[0].ID != "keep-preset" || len(got.WorkbenchSnippets) != 1 || got.WorkbenchSnippets[0].ID != "keep-snippet" || len(got.CustomRecipes) != 1 || got.CustomRecipes[0].ID != "keep-recipe" {
					t.Error("恢复后再次导出与原有正常记录不符")
				}
			}
		})
	}
}

func TestRestoreBackupRejectsUnrestorableRows(t *testing.T) {
	env := newLedgerTestEnv(t)
	for _, snap := range []RedactedBackupSnapshot{
		{RacerPresets: []BackupPresetItem{{ID: "invalid", Name: "测试", GPUTiers: []string{}}}},
		{RacerPresets: []BackupPresetItem{{ID: "invalid", Name: "测试", GPUTiers: []string{"T4"}, PollIntervalSeconds: 0.1}}},
		{WorkbenchSnippets: []BackupSnippetItem{{ID: "invalid", Title: "测试", Command: "  "}}},
		{CustomRecipes: []BackupCustomRecipeItem{{ID: "invalid", Name: "测试", Category: "unknown", EstimatedDiskGB: 1, EstimatedVRAMGB: 1}}},
	} {
		snap.Redacted = true
		snap.Settings = &BackupSettingsSection{SiteTitle: "无效恢复不得写入"}
		if _, err := env.svc.RestoreBackup(t.Context(), snap, "test"); !errors.Is(err, ErrInvalidLedgerInput) {
			t.Error("非法快照应整份拒绝")
		}
	}
	site, err := env.svc.GetSettings(t.Context())
	if err != nil || site.SiteTitle == "无效恢复不得写入" {
		t.Error("非法恢复已部分生效")
	}
}
