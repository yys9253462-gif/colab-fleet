package ledger

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"
)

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
	const insertRecipe = "INSERT INTO recipes (id,name,category,description,workflow_json,extracted_params_json,created_at,updated_at) "
	tests := []struct{ name, setup string }{
		{"scan", insertPreset + "VALUES ('p','测试','[]','[]','非数值','','')"},
		{"preset_tiers", insertPreset + "VALUES ('p','测试','[','[]',0,'','')"},
		{"preset_accounts", insertPreset + "VALUES ('p','测试','[]','[',0,'','')"},
		{"recipe_workflow", insertRecipe + "VALUES ('r','测试','custom','','{','[]','','')"},
		{"recipe_params", insertRecipe + "VALUES ('r','测试','custom','','{}','[','','')"},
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
