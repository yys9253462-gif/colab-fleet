package ledger

import (
	"context"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
	"math"
	"strings"
	"testing"
	"time"
)

func TestR33TimelineCastGuard(t *testing.T) {
	if !strings.Contains(utcTimelineIsCanonicalSQL, "THEN") || strings.Index(utcTimelineIsCanonicalSQL, "THEN") > strings.Index(utcTimelineIsCanonicalSQL, "CAST(") {
		t.Fatal("年份转型缺少独立 CASE 守卫")
	}
}
func TestR33MaskedUserInfo(t *testing.T) {
	got := MaskWebhookURL("https://test:example@example.org")
	if got != "https://***@example.org" || !isMaskedWebhookURL(got) {
		t.Fatalf("未标识根路径凭据 %q", got)
	}
}

func TestR33LedgerBoundaries(t *testing.T) {
	if math.Signbit(RoundFloat(-1e-8, 4)) || math.Signbit(cu.Round(-1e-8)) || math.IsInf(RoundFloat(1e305, 4), 0) {
		t.Error("负零或缩放溢出")
	}
	for _, cell := range []string{"\ufeff=1", "\x00@x", "\u200b +2"} {
		if !strings.HasPrefix(sanitizeCSVCell(cell), "'") {
			t.Error("CSV 公式未防护")
		}
	}
	e := newLedgerTestEnv(t)
	now := time.Date(2026, 12, 10, 23, 59, 59, 0, time.UTC)
	calls := 0
	e.svc.SetNowFunc(func() time.Time { calls++; return now.Add(time.Duration(calls-1) * time.Second) })
	if _, name, err := e.svc.ExportRecordsCSV(t.Context(), "live", "", "", 1); err != nil || !strings.Contains(name, "20261210") || calls != 1 {
		t.Errorf("导出双时钟 %s %d %v", name, calls, err)
	}
	e.svc.SetNowFunc(func() time.Time { return now })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	e.svc.writeAudit(ctx, "test", "r33.fixture", "test", "ok", "", nil)
	var count int
	if err := e.store.SQL.QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action='r33.fixture'").Scan(&count); err != nil || count != 1 {
		t.Errorf("断连丢失审计 %v %v", count, err)
	}
	if _, err := e.store.SQL.Exec(`INSERT INTO ledger_records(id,account_id,account_alias,gpu_type,mode,cu_consumed,balance_adjustment_cu,created_at)
 VALUES('a','old','first','T4','live',4,0,'2026-12-10T00:00:00Z'),('b','old','second','T4','live',0,1,'2026-12-11T01:00:00+08:00');
 INSERT INTO workbench_snippets(id,title,command,description,created_at,updated_at) VALUES('fixture','demo','export HF_TOKEN=example-only','https://x:pass@example.invalid','','');
 INSERT INTO accounts(id,alias,email,status,created_at,updated_at) VALUES('low','low','low@example.invalid','low_balance','','');
 INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,expiry_confirmed) VALUES('b','low',4,4,'2026-12-01T00:00:00Z','2026-12-12T00:00:00Z',1);`); err != nil {
		t.Fatal(err)
	}
	if summary, err := e.svc.GetSummary(t.Context(), "live", 1); err != nil || len(summary.ByAccount) != 1 || summary.ByAccount[0].AccountAlias != "second" {
		t.Errorf("校准别名 %v %v", summary.ByAccount, err)
	}
	if amount, _, err := e.svc.preflightExpiry(t.Context(), now); err != nil || amount != 4 {
		t.Errorf("临期 %v %v", amount, err)
	}
	snap, err := e.svc.ExportBackup(t.Context(), "test")
	if err != nil || len(snap.WorkbenchSnippets) != 1 {
		t.Fatal(err)
	}
	sn := snap.WorkbenchSnippets[0]
	if strings.Contains(sn.Command, "example-only") || strings.Contains(sn.Description, ":pass") || len(snap.Warnings) == 0 {
		t.Error("书签未脱敏")
	}
}
func TestR33AuditOnlyReadsPage(t *testing.T) {
	e := newLedgerTestEnv(t)
	_, err := e.store.SQL.Exec(`ALTER TABLE audit_logs RENAME TO original_audit;
 CREATE VIEW audit_logs AS
 SELECT 'latest' AS id,'a' AS actor,'r33' AS action,'' AS resource,'ok' AS status,'' AS detail,'{}' AS metadata_json,'2026-12-10T12:00:00Z' AS created_at
 UNION ALL SELECT 'old','a','r33','','ok','',NULL,'2026-12-10T12:00:00+08:00'`)
	if err != nil {
		t.Fatal(err)
	}
	items, n, err := e.svc.ListAuditLogs(t.Context(), "r33", "", "", 0, 1, 0)
	if err != nil || n != 2 || len(items) != 1 || items[0].ID != "latest" {
		t.Errorf("读取了页外元数据 %d %v", n, err)
	}
}
