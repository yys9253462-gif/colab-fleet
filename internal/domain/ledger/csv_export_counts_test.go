package ledger

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/csv"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// SQLite 测试读连接在取明细前通知独立写连接，确定性地把一笔提交夹在 COUNT 和明细之间。
type csvSnapshotConnector struct {
	base    driver.Driver
	dsn     string
	onFetch func() error
}

func (c csvSnapshotConnector) Driver() driver.Driver { return c.base }

func (c csvSnapshotConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return csvSnapshotConn{Conn: conn, onFetch: c.onFetch}, nil
}

type csvSnapshotConn struct {
	driver.Conn
	onFetch func() error
}

func (c csvSnapshotConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c csvSnapshotConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FROM ledger_records") && strings.Contains(query, "ORDER BY") {
		if err := c.onFetch(); err != nil {
			return nil, err
		}
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func TestLedgerCSVExportCountsAndContents(t *testing.T) {
	e := newLedgerTestEnv(t)
	e.svc.SetNowFunc(func() time.Time { return time.Date(2027, 4, 12, 12, 0, 0, 0, time.UTC) })
	MountCSVExport(e.router, e.svc, e.authSvc)
	const insert = `INSERT INTO ledger_records(id,account_id,account_alias,gpu_type,mode,created_at)
		VALUES(?,?,'测试账号',?,?,?)`
	for _, row := range [][]any{
		{"first", "A", "T4", "simulation", "2027-04-10T03:00:00Z"},
		{"different-gpu", "A", "L4", "simulation", "2027-04-10T03:00:00Z"},
		{"different-account", "B", "T4", "simulation", "2027-04-10T03:00:00Z"},
		{"different-mode", "A", "T4", "live", "2027-04-10T03:00:00Z"},
		{"outside", "A", "T4", "simulation", "2027-04-01T03:00:00Z"},
	} {
		if _, err := e.store.SQL.ExecContext(t.Context(), insert, row...); err != nil {
			t.Fatal(err)
		}
	}
	written := false
	writeNext := func() error {
		if written {
			return nil
		}
		_, err := e.store.SQL.ExecContext(t.Context(), insert, "later", "A", "T4", "simulation", "2027-04-11T03:00:00Z")
		written = err == nil
		return err
	}
	if e.store.Dialect == db.DialectSQLite {
		original := e.store.ReadSQL
		observed := sql.OpenDB(csvSnapshotConnector{base: original.Driver(), dsn: e.store.DSN, onFetch: writeNext})
		e.store.ReadSQL = observed
		t.Cleanup(func() { e.store.ReadSQL = original; _ = observed.Close() })
	}
	check := func(account string, want ...string) {
		t.Helper()
		resp := e.doJSON(t, http.MethodGet, "/api/ledger/export.csv?mode=simulation&days=7&gpu_type=T4&account_id="+account, nil, true)
		if resp.Code != http.StatusOK || !bytes.HasPrefix(resp.Body.Bytes(), []byte("\uFEFF")) {
			t.Fatalf("CSV 下载失败或缺少 UTF-8 BOM，HTTP %d", resp.Code)
		}
		rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(resp.Body.String(), "\uFEFF"))).ReadAll()
		if err != nil || len(rows) < 1 || rows[0][0] != "流水编号" {
			t.Fatalf("CSV 文件头或数据格式错误：%v", err)
		}
		var ids []string
		for _, row := range rows[1:] {
			ids = append(ids, row[0])
		}
		n := strconv.Itoa(len(want))
		if !slices.Equal(ids, want) || resp.Header().Get("X-Nexus-Exported-Rows") != n || resp.Header().Get("X-Nexus-Matched-Rows") != n {
			t.Errorf("应导出 %v，实际 %v，响应计数为 %q/%q", want, ids, resp.Header().Get("X-Nexus-Exported-Rows"), resp.Header().Get("X-Nexus-Matched-Rows"))
		}
	}
	check("A", "first")
	if e.store.Dialect == db.DialectSQLite && !written {
		t.Fatal("未在读取明细前提交新流水")
	}
	if err := writeNext(); err != nil {
		t.Fatal(err)
	}
	check("A", "later", "first")
	check("missing")
}
