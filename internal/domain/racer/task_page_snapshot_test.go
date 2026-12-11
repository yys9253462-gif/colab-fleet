package racer

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 只在本测试的 SQLite 读连接取任务行前，由另一个连接提交模式和记录变化。
type racerPageConnector struct {
	base       driver.Driver
	dsn        string
	beforeRows func() error
}

func (c racerPageConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return racerPageConn{Conn: conn, beforeRows: c.beforeRows}, nil
}

type racerPageConn struct {
	driver.Conn
	beforeRows func() error
}

func (c racerPageConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c racerPageConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FROM racer_tasks") && strings.Contains(query, "ORDER BY") {
		if err := c.beforeRows(); err != nil {
			return nil, err
		}
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func (c racerPageConnector) Driver() driver.Driver { return c.base }

func TestRacerTaskPageKeepsModeRowsAndTotalsTogether(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	if e.store.Dialect != db.DialectSQLite {
		t.Skip("该测试通过 SQLite 读驱动控制写入时机")
	}
	writer := e.store.SQL
	const insert = "INSERT INTO racer_tasks(id,name,status,mode,created_at) VALUES(?, '临时记录', ?, ?, CURRENT_TIMESTAMP)"
	_, err := writer.Exec(`INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','')
		ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range [][]any{{"demo-first", "failed", "simulation"}, {"live-first", "won", "live"}, {"live-second", "failed", "live"}} {
		if _, err := writer.Exec(insert, row...); err != nil {
			t.Fatal(err)
		}
	}
	switched := false
	beforeRows := func() error {
		if switched {
			return nil
		}
		tx, err := writer.BeginTx(t.Context(), nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.Exec(`UPDATE system_settings SET value_json='"live"' WHERE key='runtime_mode'`); err != nil {
			return err
		}
		if _, err := tx.Exec(insert, "demo-later", "running", "simulation"); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		switched = true
		return nil
	}
	original := e.store.ReadSQL
	observed := sql.OpenDB(racerPageConnector{original.Driver(), e.store.DSN, beforeRows})
	e.store.ReadSQL = observed
	t.Cleanup(func() { e.store.ReadSQL = original; _ = observed.Close() })
	check := func(wantMode string, total, won int) {
		t.Helper()
		response := e.doJSON(t, http.MethodGet, "/api/racer/tasks?limit=1", nil, true)
		var page struct {
			Items   []RacerTaskOut
			Total   int
			Won     int `json:"won_count"`
			Running int `json:"running_count"`
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil || len(page.Items) != 1 {
			t.Fatalf("任务页返回异常，HTTP %d，条数 %d", response.Code, len(page.Items))
		}
		if page.Items[0].Mode != wantMode || page.Total != total || page.Won != won || page.Running != 0 {
			t.Fatalf("一次读取混用不同快照，实际 %s/%d/%d/%d，期望 %s/%d/%d/0",
				page.Items[0].Mode, page.Total, page.Won, page.Running, wantMode, total, won)
		}
	}
	check("simulation", 1, 0)
	if !switched {
		t.Fatal("测试期间未完成独立模式切换")
	}
	check("live", 2, 1)
}
