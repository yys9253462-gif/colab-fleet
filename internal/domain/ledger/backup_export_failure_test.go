package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestExportBackupSkipsInvalidJSONWithWarnings(t *testing.T) {
	env := newLedgerTestEnv(t)
	const preset = "INSERT INTO racer_presets(id,name,gpu_tiers_json,account_ids_json,created_at,updated_at) VALUES(?,?,?,?,'','')"
	const recipe = "INSERT INTO recipes(id,name,category,description,workflow_json,extracted_params_json,created_at,updated_at) VALUES(?,?,'custom','',?,?,'','')"
	if _, err := env.store.SQL.Exec(preset, "keep-preset", "正常预设", `["T4-16GB"]`, "[]"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec(recipe, "keep-recipe", "正常配方", "{}", "[]"); err != nil {
		t.Fatal(err)
	}
	const marker = "不应进入快照的测试内容"
	tests := []struct{ id, insert, first, second, section, field string }{
		{"bad-tiers", preset, "[" + marker, "[]", "抢卡预设", "显卡档位"},
		{"bad-accounts", preset, `["T4-16GB"]`, "{" + marker, "抢卡预设", "账号列表"},
		{"bad-workflow", recipe, "{" + marker, "[]", "自定义配方", "工作流"},
		{"bad-params", recipe, "{}", `{"test":"` + marker + `"}`, "自定义配方", "提取参数"},
	}
	for i, tc := range tests {
		if _, err := env.store.SQL.Exec(tc.insert, tc.id, "损坏记录", tc.first, tc.second); err != nil {
			t.Fatal(err)
		}
		res := env.doJSON(t, http.MethodGet, "/api/system/backup", nil, true)
		if res.Code != http.StatusOK {
			t.Fatalf("含 %s 的脱敏备份应成功导出，实际 HTTP %d", tc.id, res.Code)
		}
		var got struct {
			Presets  []BackupPresetItem       `json:"racer_presets"`
			Recipes  []BackupCustomRecipeItem `json:"custom_recipes"`
			Warnings []string                 `json:"warnings"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Presets) != 1 || got.Presets[0].ID != "keep-preset" || len(got.Recipes) != 1 || got.Recipes[0].ID != "keep-recipe" {
			t.Fatal("未正确保留正常条目或跳过损坏条目")
		}
		if len(got.Warnings) != i+1 || strings.Contains(res.Body.String(), marker) {
			t.Fatalf("导出警告数量或脱敏内容异常，警告数 %d", len(got.Warnings))
		}
		for _, bad := range tests[:i+1] {
			found := slices.ContainsFunc(got.Warnings, func(warning string) bool {
				return strings.Contains(warning, bad.id) && strings.Contains(warning, bad.section) &&
					strings.Contains(warning, bad.field) && strings.Contains(warning, "JSON")
			})
			if !found {
				t.Errorf("缺少 %s %s 的 %s JSON 解析警告", bad.section, bad.id, bad.field)
			}
		}
	}
}

func assertBackupAuditCount(t *testing.T, env *ledgerTestEnv, want int) {
	t.Helper()
	var count int
	err := env.store.SQL.QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action = 'system.backup_exported' AND status = 'ok'").Scan(&count)
	if err != nil || count != want {
		t.Errorf("成功导出审计应有 %d 条，实际 %d 条，查询错误 %v", want, count, err)
	}
}

func assertBackupRejected(t *testing.T, env *ledgerTestEnv, ctx context.Context) error {
	t.Helper()
	snap, err := env.svc.ExportBackup(ctx, "tester")
	if err == nil {
		t.Error("部分配置无法读取时仍报告导出成功")
	}
	if !reflect.DeepEqual(snap, RedactedBackupSnapshot{}) {
		t.Error("读取失败时返回了部分配置快照")
	}
	assertBackupAuditCount(t, env, 0)
	return err
}

func TestExportBackupRejectsUnreadableSection(t *testing.T) {
	for _, table := range []string{"system_settings", "gateway_config", "racer_presets", "workbench_snippets", "recipes", "accounts"} {
		t.Run(table, func(t *testing.T) {
			env := newLedgerTestEnv(t)
			if _, err := env.store.SQL.Exec("ALTER TABLE " + table + " RENAME TO unavailable_section"); err != nil {
				t.Fatal(err)
			}
			assertBackupRejected(t, env, context.Background())
			if table == "workbench_snippets" {
				res := env.doJSON(t, http.MethodGet, "/api/system/backup", nil, true)
				if res.Code != http.StatusInternalServerError {
					t.Errorf("不完整备份的下载应失败，实际 HTTP %d", res.Code)
				}
			}
		})
	}
}

func TestExportBackupRejectsUnreadableRow(t *testing.T) {
	const insertPreset = "INSERT INTO racer_presets (id,name,gpu_tiers_json,account_ids_json,min_vram_gb,created_at,updated_at) "
	tests := []struct{ name, setup string }{
		{"scan", insertPreset + "VALUES ('p','测试','[]','[]','非数值','','')"},
		{"cursor", `ALTER TABLE workbench_snippets RENAME TO original_snippets;
			CREATE VIEW workbench_snippets AS
			SELECT 's' AS id, '巡检' AS title, '' AS command, 'general' AS category,
			       abs(-9223372036854775808) AS description, '' AS updated_at`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newLedgerTestEnv(t)
			if _, err := env.store.SQL.Exec(tt.setup); err != nil {
				t.Fatal(err)
			}
			assertBackupRejected(t, env, context.Background())
		})
	}
}

func TestExportBackupCancellationAfterSettings(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	// GetSettings 首次取时，随后填写 ExportedAt 时配置段已读取完成。
	env.svc.SetNowFunc(func() time.Time {
		calls++
		if calls == 2 {
			cancel()
		}
		return time.Unix(0, 0).UTC()
	})
	if err := assertBackupRejected(t, env, ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("导出应传递请求取消，实际 %v", err)
	}
}

func TestExportBackupWarnsWhenOnlyWebhookConfigIsDamaged(t *testing.T) {
	e := newLedgerTestEnv(t)
	ctx := t.Context()
	const title = "其他设置仍可导出"
	if res := e.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{"site_title": title}, true); res.Code != http.StatusOK {
		t.Fatalf("准备演练配置失败：HTTP %d", res.Code)
	}
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO workbench_snippets(id,title,command,created_at,updated_at)
		VALUES('snapshot-fixture','演练书签','仅用于导出的文本','','')`); err != nil {
		t.Fatal(err)
	}
	// 故意缺失数组结尾。标记和地址只用于确认不会被带入备份。
	const marker = "不可导出的演练标记"
	const host = "notice.example.invalid"
	for _, tc := range []struct {
		name, raw string
		damaged   bool
	}{
		{"没有告警记录", "", false},
		{"显式空列表", "[]", false},
		{"仅告警记录损坏", `[{"name":"` + marker + `","url":"https://` + host + `/fixture"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.raw != "" {
				if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO system_settings(key,value_json,updated_at) VALUES('webhooks',?,'')
					ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`, tc.raw); err != nil {
					t.Fatal(err)
				}
			}
			res := e.doJSON(t, http.MethodGet, "/api/system/backup", nil, true)
			if res.Code != http.StatusOK {
				t.Fatalf("脱敏备份返回 HTTP %d", res.Code)
			}
			var out RedactedBackupSnapshot
			if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if !out.Redacted || out.Settings == nil || out.Settings.SiteTitle != title || out.GatewayConfig == nil || len(out.WorkbenchSnippets) != 1 || out.WorkbenchSnippets[0].ID != "snapshot-fixture" {
				t.Error("仍可读取的设置、网关或书签没有完整导出")
			}
			if !tc.damaged {
				if len(out.Warnings) != 0 {
					t.Errorf("合法空告警不应警告，实际 %d 条", len(out.Warnings))
				}
				return
			}
			var raw struct{ Settings map[string]json.RawMessage }
			if err := json.Unmarshal(res.Body.Bytes(), &raw); err != nil {
				t.Fatal(err)
			}
			if _, ok := raw.Settings["webhooks"]; ok {
				t.Error("损坏的告警配置不应出现在快照设置中")
			}
			if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "告警通道配置") || !strings.Contains(out.Warnings[0], "JSON") {
				t.Errorf("备份漏报已跳过的告警通道配置或原因，警告数 %d", len(out.Warnings))
			}
			if strings.Contains(res.Body.String(), marker) || strings.Contains(res.Body.String(), host) {
				t.Error("备份不应包含损坏原文或测试回调地址")
			}
		})
	}
	if _, err := e.store.SQL.ExecContext(ctx, "ALTER TABLE system_settings RENAME TO fixture_unavailable_settings"); err != nil {
		t.Fatal(err)
	}
	if got := e.doJSON(t, http.MethodGet, "/api/system/backup", nil, true).Code; got != http.StatusInternalServerError {
		t.Errorf("设置表读取失败应返回 HTTP 500，实际 %d", got)
	}
	assertBackupAuditCount(t, e, 3)
}

func TestExportBackupEmptySectionsKeepDefaultGateway(t *testing.T) {
	env := newLedgerTestEnv(t)
	if _, err := env.store.SQL.Exec("DELETE FROM gateway_config WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	snap, err := env.svc.ExportBackup(context.Background(), "tester")
	if err != nil || snap.GatewayConfig == nil || snap.GatewayConfig.RoutingStrategy != "lowest_latency" || !snap.Redacted {
		t.Fatalf("空站应成功导出默认网关策略与脱敏标记，错误 %v", err)
	}
	if snap.RacerPresets == nil || snap.WorkbenchSnippets == nil || snap.CustomRecipes == nil || snap.AccountsSummary == nil {
		t.Error("无记录的导出段应保留空列表")
	}
	assertBackupAuditCount(t, env, 1)
}
