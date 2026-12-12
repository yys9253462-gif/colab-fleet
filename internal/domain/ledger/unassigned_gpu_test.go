package ledger

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLedgerUnassignedGPUFilterAcrossRecordsAndCSV(t *testing.T) {
	e := newLedgerTestEnv(t)
	MountCSVExport(e.router, e.svc, e.authSvc)
	e.svc.SetNowFunc(func() time.Time { return time.Date(2027, 4, 12, 20, 0, 0, 0, time.UTC) })
	ctx := t.Context()
	for _, r := range []struct {
		id, account, gpu, mode, stamp, note string
		spent, adjust                       float64
	}{
		{"t4", "A", "T4-16GB", "simulation", "2027-04-12T11:45:00Z", "演练正常用量", 2, 0},
		{"l4", "B", "L4-24GB", "simulation", "2027-04-12T10:45:00Z", "演练正常用量", 3, 0},
		{"adjust-A", "A", "", "simulation", "2027-04-12T09:45:00Z", "演练余额校准", 0, -1.25},
		{"refund-A", "A", "", "simulation", "2027-04-12T08:45:00Z", "停机估算冲回", -.75, 0},
		{"unlinked-B", "B", "", "simulation", "2027-04-12T07:45:00Z", "未关联显卡的用量", .25, 0},
		{"yesterday", "A", "", "simulation", "2027-04-11 23:59:59", "前一日", .5, 0},
		{"live-A", "A", "", "live", "2027-04-12T11:30:00Z", "另一口径", .125, 0},
	} {
		_, err := e.store.SQL.ExecContext(ctx, `INSERT INTO ledger_records(id,account_id,account_alias,gpu_type,cu_consumed,balance_adjustment_cu,mode,note,created_at)
			VALUES(?,?,?,?,?,?,?,?,?)`, r.id, r.account, r.account, r.gpu, r.spent, r.adjust, r.mode, r.note, r.stamp)
		if err != nil {
			t.Fatal(err)
		}
	}
	recordsIDs := func(t *testing.T, raw string) ([]string, int) {
		t.Helper()
		rec := e.doJSON(t, http.MethodGet, "/api/ledger/records?"+raw, nil, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("账本明细 HTTP %d", rec.Code)
		}
		var page struct {
			Items []LedgerRecordOut
			Total int
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if page.Items == nil {
			t.Fatal("明细缺少 items 数组")
		}
		var ids []string
		for _, r := range page.Items {
			ids = append(ids, r.ID)
			switch r.ID {
			case "adjust-A":
				if r.CUConsumed != 0 || r.BalanceAdjustmentCU != -1.25 {
					t.Error("调账的额度或用量失真")
				}
			case "refund-A":
				if r.CUConsumed != -.75 || r.BalanceAdjustmentCU != 0 {
					t.Error("停机估算冲回的负消耗失真")
				}
			}
		}
		return ids, page.Total
	}
	parseIDs := func(t *testing.T, raw []byte) []string {
		t.Helper()
		if !bytes.HasPrefix(raw, []byte("\uFEFF")) {
			t.Fatal("CSV 缺少中文 BOM")
		}
		rows, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\uFEFF")))).ReadAll()
		if err != nil || len(rows) < 1 || rows[0][0] != "流水编号" {
			t.Fatal("CSV 文件头或内容不可读")
		}
		var ids []string
		for _, r := range rows[1:] {
			ids = append(ids, r[0])
		}
		return ids
	}
	allToday := []string{"t4", "l4", "adjust-A", "refund-A", "unlinked-B"}
	emptyToday := []string{"adjust-A", "refund-A", "unlinked-B"}
	for _, tc := range []struct {
		name, query string
		want        []string
	}{
		{"旧客户端未传筛选", "mode=simulation&days=1", allToday},
		{"显式空档位仍是全部", "mode=simulation&days=1&gpu_type=", allToday},
		{"显式关闭仅空筛选", "mode=simulation&days=1&gpu_unassigned=false", allToday},
		{"未关联显卡", "mode=simulation&days=1&gpu_unassigned=true", emptyToday},
		{"空gpu参数加未关联", "mode=simulation&days=1&gpu_type=&gpu_unassigned=true", emptyToday},
		{"账号与未关联显卡", "mode=simulation&days=1&account_id=A&gpu_unassigned=true", []string{"adjust-A", "refund-A"}},
		{"其他账号未关联", "mode=simulation&days=1&account_id=B&gpu_unassigned=true", []string{"unlinked-B"}},
		{"另一模式隔离", "mode=live&days=1&gpu_unassigned=true", []string{"live-A"}},
		{"全部历史无档位", "mode=simulation&days=0&gpu_unassigned=true", []string{"adjust-A", "refund-A", "unlinked-B", "yesterday"}},
		{"旧客户端指定T4", "mode=simulation&days=1&gpu_type=T4-16GB", []string{"t4"}},
		{"指定L4加显式false", "mode=simulation&days=1&gpu_type=L4-24GB&gpu_unassigned=false", []string{"l4"}},
		{"没有匹配", "mode=simulation&days=1&account_id=absent&gpu_unassigned=true", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids, total := recordsIDs(t, tc.query)
			if total != len(tc.want) || !slices.Equal(ids, tc.want) {
				t.Errorf("明细总数 %d、流水 %v；期望 %v", total, ids, tc.want)
			}
			download := e.doJSON(t, http.MethodGet, "/api/ledger/export.csv?"+tc.query, nil, true)
			if download.Code != http.StatusOK {
				t.Fatalf("CSV HTTP %d", download.Code)
			}
			csvIDs := parseIDs(t, download.Body.Bytes())
			n := strconv.Itoa(len(tc.want))
			if !slices.Equal(csvIDs, tc.want) || download.Header().Get("X-Nexus-Exported-Rows") != n || download.Header().Get("X-Nexus-Matched-Rows") != n {
				t.Errorf("CSV 实际流水 %v，导出和匹配计数 %s/%s；期望 %v", csvIDs, download.Header().Get("X-Nexus-Exported-Rows"), download.Header().Get("X-Nexus-Matched-Rows"), tc.want)
			}
		})
	}
	page, total := recordsIDs(t, "mode=simulation&days=1&account_id=A&gpu_unassigned=true&limit=1&offset=1")
	if total != 2 || !slices.Equal(page, []string{"refund-A"}) {
		t.Errorf("第二页应只有冲回行且总数为 2，得到 %v/%d", page, total)
	}
	end, total := recordsIDs(t, "mode=simulation&days=1&account_id=A&gpu_unassigned=true&limit=1&offset=20")
	if total != 2 || len(end) != 0 {
		t.Errorf("超末页应保留真实匹配数，得到 %v/%d", end, total)
	}

	both := url.Values{"mode": {"simulation"}, "gpu_type": {"T4-16GB"}, "gpu_unassigned": {"true"}}
	for _, path := range []string{"/api/ledger/records", "/api/ledger/export.csv"} {
		res := e.doJSON(t, http.MethodGet, path+"?"+both.Encode(), nil, true)
		var detail struct{ Detail string }
		if res.Code != http.StatusBadRequest || json.Unmarshal(res.Body.Bytes(), &detail) != nil || detail.Detail == "" ||
			!strings.Contains(detail.Detail, "显卡") || res.Header().Get("Content-Disposition") != "" {
			t.Errorf("互斥查询 %s 应返回清晰 HTTP 400，实际 HTTP %d", path, res.Code)
		}
	}
	// 已有 Go 调用继续用空 gpuType 选择全部。
	legacyRecords, n, err := e.svc.ListRecords(ctx, "simulation", "A", "", 1, 10, 0)
	if err != nil || n != 3 || len(legacyRecords) != 3 {
		t.Error("公开 ListRecords 的旧调用不兼容")
	}
	legacyCSV, _, err := e.svc.ExportRecordsCSV(ctx, "simulation", "A", "", 1)
	if err != nil || !slices.Equal(parseIDs(t, legacyCSV), []string{"t4", "adjust-A", "refund-A"}) {
		t.Error("公开 ExportRecordsCSV 的旧调用不兼容")
	}
}

func TestUnassignedGPUCSVLimitUsesFilteredTotal(t *testing.T) {
	e := newLedgerTestEnv(t)
	MountCSVExport(e.router, e.svc, e.authSvc)
	tx, err := e.store.SQL.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for base := 0; base < 5002; base += 100 {
		var marks []string
		var args []any
		for i := base; i < min(5002, base+100); i++ {
			gpu := ""
			if i == 5001 {
				gpu = "T4-16GB"
			}
			marks = append(marks, "(?,?,'simulation','2027-04-12T11:00:00Z')")
			args = append(args, fmt.Sprintf("cap-%04d", i), gpu)
		}
		if _, err := tx.ExecContext(t.Context(), "INSERT INTO ledger_records(id,gpu_type,mode,created_at) VALUES "+strings.Join(marks, ","), args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	res := e.doJSON(t, http.MethodGet, "/api/ledger/export.csv?mode=simulation&gpu_unassigned=true", nil, true)
	if res.Code != 200 {
		t.Fatalf("筛选后的大 CSV 返回 HTTP %d", res.Code)
	}
	if res.Header().Get("X-Nexus-Exported-Rows") != "5000" || res.Header().Get("X-Nexus-Matched-Rows") != "5001" {
		t.Error("CSV 行数上限或匹配总数未按无档位筛选")
	}
	r, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(res.Body.String(), "\uFEFF"))).ReadAll()
	if err != nil || len(r) != 5001 {
		t.Fatalf("CSV 实际条数错误：共 %d 行", len(r))
	}
	for _, row := range r[1:] {
		if row[3] != "" {
			t.Fatal("无档位 CSV 混入了有显卡档位的流水")
		}
	}
}
