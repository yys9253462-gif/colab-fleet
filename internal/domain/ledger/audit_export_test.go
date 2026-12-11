package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

const auditExportPath = "/api/ledger/audit/export"

func TestAuditExportFiltersAndPublicFields(t *testing.T) {
	e := newLedgerTestEnv(t)
	now := time.Date(2027, 3, 1, 23, 55, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })
	for _, row := range []struct{ id, at, action, actor, status string }{
		{"first", "2027-02-23 00:00:00", "ops.save%_batch", "operator", "ok"},
		{"later", "2027-03-01T00:00:00Z", "ops.save%_batch", "operator", "ok"},
		{"earlier", "2027-02-22T23:59:59Z", "ops.save%_batch", "operator", "ok"},
		{"future", "2027-03-02 00:00:00", "ops.save%_batch", "operator", "ok"},
		{"different-action", "2027-03-01T12:00:00Z", "ops.saveXYbatch", "operator", "ok"},
		{"different-status", "2027-03-01T12:00:00Z", "ops.save%_batch", "operator", "error"},
		{"system", "2027-03-01T12:00:00Z", "ops.save%_batch", "", "ok"},
	} {
		if _, err := e.store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
			VALUES(?,?,?,?,?,'详情','{"fixture":"仅限内部"}',?)`, row.id, row.actor, row.action, row.id, row.status, row.at); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.doJSON(t, http.MethodGet, auditExportPath, nil, false).Code; got != http.StatusUnauthorized {
		t.Errorf("未登录请求 HTTP %d，期望 401", got)
	}
	query := url.Values{"days": {"7"}, "action": {" SAVE%_ "}, "actor": {"operator"}, "status": {"ok"}}
	check := func(want []string) {
		t.Helper()
		r := e.doJSON(t, http.MethodGet, auditExportPath+"?"+query.Encode(), nil, true)
		if r.Code != http.StatusOK {
			t.Fatalf("导出返回 HTTP %d", r.Code)
		}
		var body struct {
			ExportedAt time.Time `json:"exported_at"`
			Days       int       `json:"window_days"`
			Total      int
			Sanitized  bool
			Items      []map[string]string
		}
		if err := json.Unmarshal(r.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if !body.ExportedAt.Equal(now) || !body.Sanitized || body.Total != len(want) || body.Items == nil || fmt.Sprint(body.Days) != query.Get("days") {
			t.Fatalf("导出时间、窗口、总数、标记或数组异常（天数 %d，总数 %d）", body.Days, body.Total)
		}
		var resources []string
		for _, item := range body.Items {
			if len(item) != 6 {
				t.Fatalf("每条公开审计应仅含六字段，实际 %d 个", len(item))
			}
			for _, field := range []string{"created_at", "actor", "action", "resource", "status", "detail"} {
				if _, ok := item[field]; !ok {
					t.Errorf("缺少公开字段 %s", field)
				}
			}
			if item["resource"] == "system" && item["actor"] != "系统" {
				t.Error("空操作者未按原有导出显示为系统")
			}
			resources = append(resources, item["resource"])
		}
		if !slices.Equal(resources, want) {
			t.Errorf("资源顺序 %v，希望 %v", resources, want)
		}
	}
	check([]string{"later", "first"})
	query.Set("days", "0")
	check([]string{"future", "later", "first", "earlier"})
	query.Del("actor")
	query.Set("days", "1")
	check([]string{"system", "later"})
	query.Set("status", "unmatched")
	check(nil)
}

func TestAuditExportLimitCountAndStableTies(t *testing.T) {
	e := newLedgerTestEnv(t)
	// 一次插入一小组，兼容两种数据库的参数数目上限。
	const count = 10001
	tx, err := e.store.SQL.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for base := 0; base < count; base += 200 {
		var values []string
		var args []any
		for i := base; i < min(count, base+200); i++ {
			id := fmt.Sprintf("fixture-%05d", i)
			values = append(values, "(?,'export-cap',?,'2027-02-01T00:00:00Z')")
			args = append(args, id, id)
		}
		if _, err := tx.Exec("INSERT INTO audit_logs(id,action,resource,created_at) VALUES "+strings.Join(values, ","), args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r := e.doJSON(t, http.MethodGet, auditExportPath+"?days=0&action=export-cap", nil, true)
	if r.Code != http.StatusOK {
		t.Fatalf("导出返回 HTTP %d", r.Code)
	}
	var body struct {
		Total int
		Items []struct{ Resource string }
	}
	if err := json.Unmarshal(r.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Total != count || len(body.Items) != 10000 {
		t.Fatalf("实际有 %d 条，回执总数 %d、导出 %d", count, body.Total, len(body.Items))
	}
	for i, item := range body.Items {
		if item.Resource != fmt.Sprintf("fixture-%05d", count-1-i) {
			t.Fatalf("同秒第 %d 条不稳定：%s", i, item.Resource)
		}
	}
}

func TestAuditExportReadsCommittedSnapshotWhileWriterIsBusy(t *testing.T) {
	e := newLedgerTestEnv(t)
	query := "INSERT INTO audit_logs(id,action,resource,created_at) VALUES (?,'snapshot',?,'2027-02-01T00:00:00Z')"
	if _, err := e.store.SQL.Exec(query, "one", "one"); err != nil {
		t.Fatal(err)
	}
	tx, err := e.store.SQL.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(query, "two", "two"); err != nil {
		t.Fatal(err)
	}
	check := func(want []string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, auditExportPath+"?action=snapshot", nil)
		req.Header.Set("Authorization", "Bearer "+e.token)
		r := httptest.NewRecorder()
		e.router.ServeHTTP(r, req)
		if r.Code != 200 {
			t.Fatalf("有未提交写事务时，导出 HTTP %d", r.Code)
		}
		var data struct {
			Total int
			Items []struct{ Resource string }
		}
		if err := json.Unmarshal(r.Body.Bytes(), &data); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, item := range data.Items {
			got = append(got, item.Resource)
		}
		if data.Total != len(want) || !slices.Equal(want, got) {
			t.Fatalf("已提交快照应为 %v，返回总数 %d、明细 %v", want, data.Total, got)
		}
	}
	check([]string{"one"})
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check([]string{"two", "one"})
}

func TestAuditExportPropagatesCancellationAndReadFailure(t *testing.T) {
	e := newLedgerTestEnv(t)
	reader := e.store.Reader()
	reader.SetMaxOpenConns(1)
	occupied, err := reader.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	before := reader.Stats().WaitCount
	go func() { _, err := e.svc.ExportAuditLogs(ctx, "", "", "", 0); done <- err }()
	until := time.Now().Add(3 * time.Second)
	for reader.Stats().WaitCount == before {
		if time.Now().After(until) {
			t.Fatal("导出没有经只读连接执行查询")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消后期望 context.Canceled，实际 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("请求已取消，导出仍在等待数据库")
	}
	if err := occupied.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec("ALTER TABLE audit_logs RENAME TO fixture_unavailable_audits"); err != nil {
		t.Fatal(err)
	}
	if got := e.doJSON(t, http.MethodGet, auditExportPath, nil, true).Code; got != http.StatusInternalServerError {
		t.Errorf("审计库不可读时返回 HTTP %d，期望 500", got)
	}
}
