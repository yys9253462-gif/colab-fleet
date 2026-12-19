package pool

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type rev209LockOrderConnector struct {
	base    driver.Driver
	dsn     string
	mu      *sync.Mutex
	queries *[]string
	locked  *[]string
	deleted *bool
}

func (c *rev209LockOrderConnector) Connect(ctx context.Context) (driver.Conn, error) {
	var raw driver.Conn
	var err error
	if dc, ok := c.base.(driver.DriverContext); ok {
		conn, oErr := dc.OpenConnector(c.dsn)
		if oErr != nil {
			return nil, oErr
		}
		raw, err = conn.Connect(ctx)
	} else {
		raw, err = c.base.Open(c.dsn)
	}
	if err != nil {
		return nil, err
	}
	return &rev209LockOrderConn{
		Conn:    raw,
		mu:      c.mu,
		queries: c.queries,
		locked:  c.locked,
		deleted: c.deleted,
	}, nil
}

func (c *rev209LockOrderConnector) Driver() driver.Driver { return c.base }

type rev209LockOrderConn struct {
	driver.Conn
	mu      *sync.Mutex
	queries *[]string
	locked  *[]string
	deleted *bool
}

func (c *rev209LockOrderConn) record(query string, args []driver.NamedValue) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	*c.queries = append(*c.queries, query)
	if strings.Contains(query, "DELETE FROM pool_nodes") {
		*c.deleted = true
	}
	if strings.Contains(query, "pg_advisory_xact_lock") {
		return "SELECT 1"
	}
	if strings.Contains(query, "FROM accounts WHERE id=? FOR UPDATE") {
		if len(args) > 0 {
			if acc, ok := args[0].Value.(string); ok {
				prefix := "before_delete:"
				if *c.deleted {
					prefix = "after_delete:"
				}
				*c.locked = append(*c.locked, prefix+acc)
			}
		}
		return strings.ReplaceAll(query, " FOR UPDATE", "")
	}
	return query
}

func (c *rev209LockOrderConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q := c.record(query, args)
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, q, args)
	}
	return nil, driver.ErrSkip
}

func (c *rev209LockOrderConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	q := c.record(query, args)
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, q, args)
	}
	return nil, driver.ErrSkip
}

func (c *rev209LockOrderConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	q := strings.ReplaceAll(query, " FOR UPDATE", "")
	if strings.Contains(q, "pg_advisory_xact_lock") {
		q = "SELECT 1"
	}
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return pc.PrepareContext(ctx, q)
	}
	return c.Conn.Prepare(q)
}

func (c *rev209LockOrderConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

func (c *rev209LockOrderConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *rev209LockOrderConn) CheckNamedValue(nv *driver.NamedValue) error {
	if checker, ok := c.Conn.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

// TestS54REV209ClearStoppedPreLocksAccountStatically 验证：
// clearStoppedNodesInMode 在 PostgreSQL 实机模式下预锁账号行时仅按静态标识过滤
// （id/mode/source_type），移除动态 status='stopped' AND verified_stopped=1 条件，
// 确保并发停机尚未提交的候选节点所属账号也在任何 DELETE FROM pool_nodes 之前按字典序完成加锁。
func TestS54REV209ClearStoppedPreLocksAccountStatically(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })

	// 节点 1（acc-209-b）：已确认停机；节点 2（acc-209-a）：仍为 running（模拟并发 StopNode 尚未提交）。
	seedAccountAndColabNode(t, e.store, "acc-209-b", "node-stopped-209", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1, stopped_at=? WHERE id='node-stopped-209'`,
		now.Add(-10*time.Minute).Format("2006-01-02T15:04:05Z")); err != nil {
		t.Fatal(err)
	}
	seedAccountAndColabNode(t, e.store, "acc-209-a", "node-running-209", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")

	var mu sync.Mutex
	var queries []string
	var locked []string
	deleted := false

	origSQL := e.store.SQL
	origDialect := e.store.Dialect
	dsn := e.store.DSN + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)"
	wrapped := sql.OpenDB(&rev209LockOrderConnector{
		base:    origSQL.Driver(),
		dsn:     dsn,
		mu:      &mu,
		queries: &queries,
		locked:  &locked,
		deleted: &deleted,
	})
	wrapped.SetMaxOpenConns(1)
	wrapped.SetMaxIdleConns(1)
	if err := wrapped.PingContext(ctx); err != nil {
		_ = wrapped.Close()
		t.Fatalf("打开模拟锁序观测连接失败：%v", err)
	}
	e.store.SQL = wrapped
	e.store.Dialect = db.DialectPostgres
	t.Cleanup(func() {
		e.store.SQL = origSQL
		e.store.Dialect = origDialect
		_ = wrapped.Close()
	})

	res, err := e.svc.ClearStoppedNodes(ctx, []string{"node-stopped-209", "node-running-209"}, "admin")
	if err != nil {
		t.Fatalf("ClearStoppedNodes 执行失败：%v", err)
	}
	if res.Removed != 1 || res.Skipped != 1 {
		t.Fatalf("期望清除 1 条并跳过 1 条运行中节点，实得=%+v", res)
	}

	mu.Lock()
	gotLocked := append([]string(nil), locked...)
	gotQueries := append([]string(nil), queries...)
	mu.Unlock()

	// 1) 必须在 DELETE FROM pool_nodes 之前按字典序锁住全部候选节点对应账号（包含尚在运行中的 acc-209-a）。
	if len(gotLocked) != 2 || gotLocked[0] != "before_delete:acc-209-a" || gotLocked[1] != "before_delete:acc-209-b" {
		t.Fatalf("预锁账号必须按静态标识覆盖全部候选节点并按字典序在 DELETE 前执行 FOR UPDATE，实得=%v", gotLocked)
	}
	// 2) 预读 SQL 不得包含动态状态过滤 status = 'stopped' 或 verified_stopped = 1。
	for _, q := range gotQueries {
		if strings.Contains(q, "SELECT COALESCE(account_id,'') FROM pool_nodes") {
			if strings.Contains(q, "status = 'stopped'") || strings.Contains(q, "verified_stopped") {
				t.Fatalf("预读账号 SQL 不得携带动态状态条件，实得：%s", q)
			}
		}
	}
}
