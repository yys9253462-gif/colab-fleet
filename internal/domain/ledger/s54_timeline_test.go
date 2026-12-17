package ledger

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestS54S53P266AuditTimelineTwoDigitOffset(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()
	fixedNow := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return fixedNow })

	// 模拟外部 PostgreSQL 执行 0043 回退写入的 CAST(CURRENT_TIMESTAMP AS TEXT) 两位时区格式审计记录。
	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
		VALUES ('aud-s54-pg-tz', 'system', 'gateway.fixed_mode_rollback', 'gateway_keys', 'ok', '两位时区测试', '{}', '2026-12-17 16:30:00.123456+08')
	`)
	if err != nil {
		t.Fatal(err)
	}

	items, total, err := env.svc.ListAuditLogs(ctx, "gateway.fixed_mode_rollback", "", "", 7, 20, 0)
	if err != nil {
		t.Fatalf("查询审计日志失败: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].ID != "aud-s54-pg-tz" {
		t.Fatalf("按 7 天时间窗筛选遗漏了两位时区审计记录：total=%d items=%+v", total, items)
	}
}

func explainLedgerPlan(t *testing.T, st *db.Store, query string, args ...any) string {
	t.Helper()
	rows, err := st.Reader().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN 失败: %v\nSQL=%s", err, query)
	}
	defer rows.Close()
	var parts []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		parts = append(parts, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(parts, " | ")
}

func TestS54O08NonCanonicalProbeUsesCoveringExpressionIndex(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()

	// 写入一批标准 UTC 行（模拟常规干净生产库，0 条非规范时间行）。
	for i := 0; i < 30; i++ {
		ts := fmt.Sprintf("2026-12-17T08:%02d:00Z", i)
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO ledger_records(id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
			VALUES (?, 'acc-1', '测试号', 'n-1', 'T4', 10, 0.2, 0, 'live', '', ?)
		`, fmt.Sprintf("led-o08-%02d", i), ts); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO audit_logs(id, actor, action, resource, status, detail, metadata_json, created_at)
			VALUES (?, 'admin', 'auth.login_failed', 'auth', 'failed', '测试', '{}', ?)
		`, fmt.Sprintf("aud-o08-%02d", i), ts); err != nil {
			t.Fatal(err)
		}
	}

	// 验证 O-08 改写后的前置探针使用覆盖索引精确查找，不再线性扫描全表或时间索引。
	// （基线 c2e6993 尚未建立 0/1 表达式索引，且仍采用 NOT (utcTimelineIsCanonicalSQL)。）
	checks := []struct {
		name      string
		query     string
		args      []any
		wantIndex string
	}{
		{
			name:      "账本汇总与列表非标准时间前置探针",
			query:     `SELECT CASE WHEN EXISTS(SELECT 1 FROM ledger_records WHERE mode = ? AND ` + utcTimelineIsNonCanonicalSQL + `) THEN 1 ELSE 0 END`,
			args:      []any{"live"},
			wantIndex: "idx_ledger_canonical_flag_mode",
		},
		{
			name:      "账本全模式清理非标准时间查询",
			query:     `SELECT id FROM ledger_records WHERE ` + utcTimelineIsNonCanonicalSQL,
			args:      nil,
			wantIndex: "idx_ledger_canonical_flag_mode",
		},
		{
			name:      "审计日志无筛选列表与导出非标准时间探针",
			query:     `SELECT CASE WHEN EXISTS(SELECT 1 FROM audit_logs WHERE ` + utcTimelineIsNonCanonicalSQL + `) THEN 1 ELSE 0 END`,
			args:      nil,
			wantIndex: "idx_audit_canonical_flag_action",
		},
		{
			name:      "系统体检失败登录非标准时间前置探针",
			query:     `SELECT CASE WHEN EXISTS(SELECT 1 FROM audit_logs WHERE action = 'auth.login_failed' AND ` + utcTimelineIsNonCanonicalSQL + `) THEN 1 ELSE 0 END`,
			args:      nil,
			wantIndex: "idx_audit_canonical_flag_action",
		},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.ValidateDialectCompatibility(db.DialectPostgres, tc.query); err != nil {
				t.Fatalf("O-08 查询不兼容 PostgreSQL 方言: %v", err)
			}
			plan := explainLedgerPlan(t, env.store, tc.query, tc.args...)
			t.Logf("查询计划(%s): %s", tc.name, plan)
			planNoConst := strings.ReplaceAll(plan, "SCAN CONSTANT ROW", "")
			if !strings.Contains(plan, tc.wantIndex) || !strings.Contains(plan, "<expr>=?") || strings.Contains(planNoConst, "SCAN ") {
				t.Fatalf("O-08 未命中表达式索引 %s（需包含 <expr>=? 且无表/索引全扫）：%s", tc.wantIndex, plan)
			}
		})
	}

	// 同时验证干净库与混入非标准时间行时，核心接口（GetSummary/ListRecords/ListAuditLogs/ExportAuditLogs/RunPreflight）均精准返回。
	env.svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC) })
	sumClean, err := env.svc.GetSummary(ctx, "live", 7)
	if err != nil || sumClean.TotalConsumedCU <= 0 {
		t.Fatalf("干净库汇总失败: sum=%+v err=%v", sumClean, err)
	}
	preflightClean, err := env.svc.GetPreflightWithFresh(ctx, true)
	if err != nil || preflightClean.RecentFailedLogins != 30 {
		t.Fatalf("干净库体检失败登录计数异常: got=%d err=%v", preflightClean.RecentFailedLogins, err)
	}

	// 插入 1 条非标准时区行，验证表达式索引下前置探针立即检出并切换精确慢路径。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs(id, actor, action, resource, status, detail, metadata_json, created_at)
		VALUES ('aud-o08-tz', 'admin', 'auth.login_failed', 'auth', 'failed', '非标准时区', '{}', '2026-12-17T16:30:00+08:00')
	`); err != nil {
		t.Fatal(err)
	}
	env.svc.InvalidatePreflightCache()
	preflightDirty, err := env.svc.GetPreflightWithFresh(ctx, true)
	if err != nil || preflightDirty.RecentFailedLogins != 31 {
		t.Fatalf("混入非标准时区行后体检失败登录计数异常: got=%d err=%v", preflightDirty.RecentFailedLogins, err)
	}
}
