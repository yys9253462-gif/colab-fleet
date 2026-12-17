package pool

import (
	"database/sql"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestS55M1704ClearStoppedSkipsStaticPrelockOnSQLite 验证 M17-04（S55-P2-44）：
// SQLite 方言下 ClearStoppedNodes 与 PurgeStoppedCloudNodes 在写事务内不再执行仅供 PostgreSQL
// 静态账号预锁使用的 N 次 `SELECT COALESCE(account_id,”) FROM pool_nodes` 冗余点查，
// 同时保持物理清除、五元组删除审计与 sync_applied_revision 推进逻辑完整无损。
func TestS55M1704ClearStoppedSkipsStaticPrelockOnSQLite(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })

	oldStopped := now.Add(-100 * time.Hour).Format("2006-01-02T15:04:05Z")
	recentStopped := now.Add(-time.Hour).Format("2006-01-02T15:04:05Z")

	seedAccountAndColabNode(t, e.store, "acc-m1704", "n-m1704-1", 100, 1.96, now.Add(-120*time.Hour).Format(time.RFC3339), "")
	seedO05Card(t, e, "acc-m1704", "n-m1704-2", "ep-m1704-2", now.Add(-120*time.Hour))
	seedO05Card(t, e, "acc-m1704", "n-m1704-3", "ep-m1704-3", now.Add(-120*time.Hour))
	seedO05Card(t, e, "acc-m1704", "n-m1704-purge-1", "ep-m1704-p1", now.Add(-120*time.Hour))
	seedO05Card(t, e, "acc-m1704", "n-m1704-purge-2", "ep-m1704-p2", now.Add(-120*time.Hour))

	for _, id := range []string{"n-m1704-1", "n-m1704-2", "n-m1704-3"} {
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1, stopped_at=? WHERE id=?`, recentStopped, id); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"n-m1704-purge-1", "n-m1704-purge-2"} {
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1, stopped_at=? WHERE id=?`, oldStopped, id); err != nil {
			t.Fatal(err)
		}
	}

	var prelockSelects atomic.Int32
	origSQL := e.store.SQL
	dsn := e.store.DSN + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)"
	wrapped := sql.OpenDB(&o06CountingConnector{
		base: origSQL.Driver(),
		dsn:  dsn,
		onQuery: func(query string) {
			if strings.Contains(query, "SELECT COALESCE(account_id,'') FROM pool_nodes") {
				prelockSelects.Add(1)
			}
		},
	})
	wrapped.SetMaxOpenConns(1)
	wrapped.SetMaxIdleConns(1)
	if err := wrapped.PingContext(ctx); err != nil {
		_ = wrapped.Close()
		t.Fatalf("打开 SQLite 观测连接失败：%v", err)
	}
	e.store.SQL = wrapped
	t.Cleanup(func() {
		e.store.SQL = origSQL
		_ = wrapped.Close()
	})

	var revBefore int64
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT sync_applied_revision FROM accounts WHERE id='acc-m1704'`).Scan(&revBefore); err != nil {
		t.Fatal(err)
	}

	res, err := e.svc.ClearStoppedNodes(ctx, []string{"n-m1704-1", "n-m1704-2", "n-m1704-3"}, "admin")
	if err != nil || res.Removed != 3 {
		t.Fatalf("ClearStoppedNodes 失败：res=%+v err=%v", res, err)
	}
	purged := e.svc.PurgeStoppedCloudNodes(ctx, "system")
	if purged != 2 {
		t.Fatalf("PurgeStoppedCloudNodes 应清理 2 条超窗留痕，实得=%d", purged)
	}
	if got := prelockSelects.Load(); got != 0 {
		t.Fatalf("SQLite 写事务内不应执行仅供 PostgreSQL 预锁使用的冗余点查，实得查询次数=%d", got)
	}

	var revAfter int64
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT sync_applied_revision FROM accounts WHERE id='acc-m1704'`).Scan(&revAfter); err != nil {
		t.Fatal(err)
	}
	if revAfter < revBefore+2 {
		t.Fatalf("两次清理均应推进账号 sync_applied_revision：before=%d after=%d", revBefore, revAfter)
	}
	var auditCount int
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM audit_logs WHERE action='pool.node_deleted' AND metadata_json LIKE '%"account_id":"acc-m1704"%'`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 5 {
		t.Fatalf("5 条被清理停机卡均应写入带 account_id 的删除审计，实得=%d", auditCount)
	}
}
