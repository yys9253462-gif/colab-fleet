package ledger

import (
	"encoding/csv"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLedgerUTCCalendarWindowAcrossReports(t *testing.T) {
	env := newLedgerTestEnv(t)
	MountCSVExport(env.router, env.svc, env.authSvc)
	// 北京时间 3 月 2 日凌晨，UTC 仍是 3 月 1 日。七个自然日应从 2 月 23 日开始。
	env.svc.SetNowFunc(func() time.Time {
		return time.Date(2027, 3, 2, 4, 30, 0, 0, time.FixedZone("UTC+8", 8*3600))
	})
	fixtures := []struct {
		id, at string
		amount int
	}{
		{"before", "2027-02-22T23:59:59Z", 32},
		{"start-legacy", "2027-02-23 00:00:00", 1},
		{"start", "2027-02-23T00:00:00Z", 2},
		{"yesterday", "2027-02-28T23:59:59Z", 4},
		{"today-legacy", "2027-03-01 00:00:00", 8},
		{"now", "2027-03-01T20:30:00Z", 16},
		{"future-legacy", "2027-03-02 00:00:00", 64},
		{"future", "2027-03-02T00:00:00Z", 128},
	}
	for _, row := range fixtures {
		_, err := env.store.SQL.Exec(`INSERT INTO ledger_records(id,account_id,account_alias,gpu_type,cu_consumed,mode,note,created_at)
			VALUES (?,'window-account','窗口账号','T4',?,'live','测试',?)`, row.id, row.amount, row.at)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,detail,created_at)
			VALUES (?,'test','test.window','sample','ok','虚构记录',?)`, row.id, row.at); err != nil {
			t.Fatal(err)
		}
	}
	for _, window := range []struct {
		days   int
		want   []string
		amount float64
	}{
		{7, []string{"start", "start-legacy", "yesterday", "today-legacy", "now"}, 31},
		{1, []string{"today-legacy", "now"}, 24},
		{0, []string{"before", "start", "start-legacy", "yesterday", "today-legacy", "now", "future-legacy", "future"}, 255},
	} {
		t.Run(strconv.Itoa(window.days)+"天", func(t *testing.T) {
			days := strconv.Itoa(window.days)
			get := func(path string) string {
				t.Helper()
				rec := env.doJSON(t, http.MethodGet, path, nil, true)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s 返回 %d", path, rec.Code)
				}
				return rec.Body.String()
			}
			check := func(source string, ids []string, total int) {
				t.Helper()
				want := slices.Clone(window.want)
				slices.Sort(want)
				slices.Sort(ids)
				if total != len(want) || !slices.Equal(ids, want) {
					t.Errorf("%s 总数=%d，条目=%v，应为 %v", source, total, ids, want)
				}
			}
			if window.days > 0 {
				var sum LedgerSummaryOut
				if err := json.Unmarshal([]byte(get("/api/ledger/summary?mode=live&days="+days)), &sum); err != nil {
					t.Fatal(err)
				}
				if sum.WindowConsumedCU != window.amount || sum.TodayConsumedCU != 24 || len(sum.DailyCurve) != window.days ||
					len(sum.ByAccount) != 1 || sum.ByAccount[0].ConsumedCU != window.amount || len(sum.ByGPU) != 1 || sum.ByGPU[0].ConsumedCU != window.amount {
					t.Errorf("汇总窗口和分布不一致：窗口 %.0f、今日 %.0f、账号 %v、显卡 %v", sum.WindowConsumedCU, sum.TodayConsumedCU, sum.ByAccount, sum.ByGPU)
				}
				if window.days == 7 && (sum.DailyCurve[0].Date != "2027-02-23" || sum.DailyCurve[0].ConsumedCU != 3) {
					t.Error("首个自然日没有同时纳入旧格式和新格式的零点流水")
				}
			}
			var records struct {
				Items []LedgerRecordOut
				Total int
			}
			if err := json.Unmarshal([]byte(get("/api/ledger/records?mode=live&days="+days)), &records); err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, row := range records.Items {
				ids = append(ids, row.ID)
			}
			check("账单明细", ids, records.Total)
			rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(get("/api/ledger/export.csv?mode=live&days="+days), "\ufeff"))).ReadAll()
			if err != nil || len(rows) == 0 {
				t.Fatal("CSV 解析失败", err)
			}
			ids = nil
			for _, row := range rows[1:] {
				ids = append(ids, row[0])
			}
			check("导出 CSV", ids, len(rows)-1)
			// 脱敏审计导出与审计表共用此分页接口。
			ids = nil
			var total int
			for offset := 0; ; offset += 2 {
				var page struct {
					Items []AuditLogOut
					Total int
				}
				if err := json.Unmarshal([]byte(get("/api/ledger/audit?action=test.window&days="+days+"&limit=2&offset="+strconv.Itoa(offset))), &page); err != nil {
					t.Fatal(err)
				}
				total = page.Total
				for _, row := range page.Items {
					ids = append(ids, row.ID)
				}
				if offset+2 >= total || len(page.Items) == 0 {
					break
				}
			}
			check("审计分页与导出", ids, total)
		})
	}
}
