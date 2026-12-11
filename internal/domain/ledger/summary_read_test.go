package ledger

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestLedgerViewsReadCommittedDataWhileWriterIsBusy(t *testing.T) {
	env := newLedgerTestEnv(t)
	_, err := env.store.SQL.Exec(`INSERT INTO ledger_records
		(id,account_alias,gpu_type,duration_minutes,cu_consumed,mode,note,created_at)
		VALUES ('committed','演练号','T4',60,2,'simulation','演练账单','2026-12-11T00:00:00Z');
		INSERT INTO audit_logs (id,actor,action,resource,status,detail,metadata_json,created_at)
		VALUES ('committed','reader-test','ledger.check','测试','ok','','{}','2026-12-11T00:00:00Z');
		INSERT INTO system_settings (key,value_json,updated_at) VALUES ('runtime_mode','"simulation"','2026-12-11T00:00:00Z')
		ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := env.store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE ledger_records SET cu_consumed=7 WHERE id='committed'"); err != nil {
		t.Fatal(err)
	}
	for _, view := range []string{"汇总", "流水", "审计"} {
		t.Run(view, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			start := time.Now()
			defer func() { t.Logf("查询用时 %v", time.Since(start)) }()
			switch view {
			case "汇总":
				summary, err := env.svc.GetSummary(ctx, "", 1)
				if err != nil || summary.Mode != "simulation" || summary.TotalConsumedCU != 2 {
					t.Fatalf("汇总未读到已提交的演练账单，模式 %q，消耗 %v，错误 %v", summary.Mode, summary.TotalConsumedCU, err)
				}
			case "流水":
				items, total, err := env.svc.ListRecords(ctx, "", "", "T4", 0, 1, 0)
				if err != nil || total != 1 || len(items) != 1 || items[0].CUConsumed != 2 {
					t.Fatalf("流水读取错误，返回 %d 条，总数 %d，错误 %v", len(items), total, err)
				}
			case "审计":
				items, total, err := env.svc.ListAuditLogs(ctx, "ledger.check", "reader-test", "ok", 0, 1, 0)
				if err != nil || total != 1 || len(items) != 1 || items[0].ID != "committed" {
					t.Fatalf("审计读取错误，返回 %d 条，总数 %d，错误 %v", len(items), total, err)
				}
			}
		})
	}
}

func TestLedgerSummaryFailsWhenASectionCannotBeRead(t *testing.T) {
	cols := []string{"id", "mode", "cu_consumed", "created_at", "balance_adjustment_cu", "account_id", "account_alias", "gpu_type", "duration_minutes"}
	for _, tc := range []struct {
		name, field, expression, section string
	}{
		{"累计查询失败", "cu_consumed", "abs(-9223372036854775808)", "分口径总消耗"},
		{"每日查询失败", "created_at", "abs(-9223372036854775808)", "每日账单曲线"},
		{"累计分组读取到空口径", "mode", "CASE WHEN id='second' THEN NULL ELSE mode END", "分口径总消耗"},
		{"每日曲线读取第二日溢出", "duration_minutes", "CASE WHEN id IN ('second','third') THEN 9223372036854775807 ELSE duration_minutes END", "每日账单曲线"},
		{"账号分布查询失败", "account_alias", "abs(-9223372036854775808)", "账号消耗分布"},
		{"显卡分布查询失败", "gpu_type", "abs(-9223372036854775808)", "显卡消耗分布"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newLedgerTestEnv(t)
			_, err := env.store.SQL.Exec(`INSERT INTO ledger_records
				(id,account_alias,gpu_type,duration_minutes,cu_consumed,mode,note,created_at)
				VALUES ('first','主账号','T4',60,2,'live','','2026-12-10T00:00:00Z'),
				       ('second','主账号','A100',60,2,'live','','2026-12-11T00:00:00Z'),
				       ('third','主账号','L4',60,2,'live','','2026-12-11T01:00:00Z');
				ALTER TABLE ledger_records RENAME TO source_records`)
			if err != nil {
				t.Fatal(err)
			}
			env.svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC) })
			selects := append([]string(nil), cols...)
			for i, col := range cols {
				if col == tc.field {
					selects[i] = tc.expression + " AS " + col
				}
			}
			if _, err := env.store.SQL.Exec("CREATE VIEW ledger_records AS SELECT " + strings.Join(selects, ",") + " FROM source_records"); err != nil {
				t.Fatal(err)
			}
			if _, err := env.svc.GetSummary(context.Background(), "live", 2); err == nil || !strings.Contains(err.Error(), tc.section) {
				t.Errorf("应返回%v的读取错误，实际 %v", tc.section, err)
			}
			if rec := env.doJSON(t, http.MethodGet, "/api/ledger/summary?mode=live&days=2", nil, true); rec.Code != http.StatusInternalServerError {
				t.Errorf("不完整汇总应返回 HTTP 500，实际 %d", rec.Code)
			}
		})
	}
}
