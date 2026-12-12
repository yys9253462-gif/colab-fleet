package ledger

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestUTCRecordAndAuditTimelinesPreserveRawTimes(t *testing.T) {
	e := newLedgerTestEnv(t)
	ctx := t.Context()
	MountCSVExport(e.router, e.svc, e.authSvc)
	e.svc.SetNowFunc(func() time.Time { return time.Date(2027, 4, 12, 16, 0, 0, 0, time.UTC) })
	rows := []struct{ id, stamp string }{
		{"before", "2027-04-11 23:59:59.999999999"},
		{"a-plain", "2027-04-12 08:45:00"},
		{"b-whole", "2027-04-12T08:45:00Z"},
		{"c-zero", "2027-04-12T08:45:00.000+00:00"},
		{"d-tenth", "2027-04-12T08:45:00.1Z"},
		{"e-tenth", "2027-04-12T08:45:00.100+00:00"},
		{"f-nano", "2027-04-12T08:45:00.100000001Z"},
		{"later", "2027-04-12 08:46:00"},
		{"earlier", "2027-04-12T07:45:00Z"},
		{"midnight", "2027-04-12 00:00:00"},
		{"end", "2027-04-13T00:00:00Z"},
	}
	raw := map[string]string{}
	for _, r := range rows {
		raw[r.id] = r.stamp
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO ledger_records(id,account_id,gpu_type,mode,created_at)
		 VALUES(?,'timeline','T4','simulation',?)`, r.id, r.stamp); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO audit_logs(id,actor,action,resource,status,created_at)
		 VALUES(?,'fixture','time.fixture',?,'ok',?)`, r.id, r.id, r.stamp); err != nil {
			t.Fatal(err)
		}
	}
	today := []string{"later", "f-nano", "e-tenth", "d-tenth", "c-zero", "b-whole", "a-plain", "earlier", "midnight"}
	all := append([]string{"end"}, today...)
	all = append(all, "before")
	for _, scope := range []struct {
		days int
		want []string
	}{{1, today}, {0, all}} {
		t.Run(fmt.Sprintf("%d天", scope.days), func(t *testing.T) {
			check := func(label string, ids []string, total int) {
				t.Helper()
				if total != len(scope.want) || !slices.Equal(ids, scope.want) {
					t.Errorf("%s 总数 %d，顺序 %v，应为 %v", label, total, ids, scope.want)
				}
			}
			get := func(path string) []byte {
				t.Helper()
				resp := e.doJSON(t, http.MethodGet, path, nil, true)
				if resp.Code != 200 {
					t.Fatalf("查询失败：HTTP %d", resp.Code)
				}
				return resp.Body.Bytes()
			}
			for _, source := range []string{"records", "audit"} {
				var ids []string
				total := 0
				for offset := 0; offset < len(scope.want)+3; offset += 3 {
					filter := "mode=simulation&account_id=timeline&gpu_type=T4"
					if source == "audit" {
						filter = "actor=fixture&action=time.fixture&status=ok"
					}
					b := get(fmt.Sprintf("/api/ledger/%s?%s&days=%d&limit=3&offset=%d", source, filter, scope.days, offset))
					var page struct {
						Total int
						Items []struct {
							ID        string
							CreatedAt string `json:"created_at"`
						}
					}
					if err := json.Unmarshal(b, &page); err != nil {
						t.Fatal(err)
					}
					total = page.Total
					for _, r := range page.Items {
						ids = append(ids, r.ID)
						if raw[r.ID] != r.CreatedAt {
							t.Errorf("%s 修改了原始时间", source)
						}
					}
				}
				check(source, ids, total)
			}
			b := get(fmt.Sprintf("/api/ledger/export.csv?mode=simulation&account_id=timeline&gpu_type=T4&days=%d", scope.days))
			csvRows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(string(b), "\ufeff"))).ReadAll()
			if err != nil || len(csvRows) == 0 {
				t.Fatal("CSV 无法读取")
			}
			var csvIDs []string
			for _, r := range csvRows[1:] {
				csvIDs = append(csvIDs, r[0])
				if r[1] != raw[r[0]] {
					t.Error("CSV 修改了原始时间")
				}
			}
			check("CSV", csvIDs, len(csvIDs))
			var a AuditExportOut
			if err := json.Unmarshal(get(fmt.Sprintf("/api/ledger/audit/export?action=time.fixture&actor=fixture&status=ok&days=%d", scope.days)), &a); err != nil {
				t.Fatal(err)
			}
			var auditIDs []string
			for _, r := range a.Items {
				auditIDs = append(auditIDs, r.Resource)
				if r.CreatedAt != raw[r.Resource] {
					t.Error("审计导出修改了原始时间")
				}
			}
			check("审计导出", auditIDs, a.Total)
		})
	}
}
