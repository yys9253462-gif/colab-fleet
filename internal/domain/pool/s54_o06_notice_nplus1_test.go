package pool

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type o06CountingConnector struct {
	base    driver.Driver
	dsn     string
	onQuery func(query string)
}

func (c *o06CountingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if dc, ok := c.base.(driver.DriverContext); ok {
		conn, err := dc.OpenConnector(c.dsn)
		if err != nil {
			return nil, err
		}
		raw, err := conn.Connect(ctx)
		if err != nil {
			return nil, err
		}
		return &o06CountingConn{Conn: raw, onQuery: c.onQuery}, nil
	}
	raw, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &o06CountingConn{Conn: raw, onQuery: c.onQuery}, nil
}

func (c *o06CountingConnector) Driver() driver.Driver { return c.base }

type o06CountingConn struct {
	driver.Conn
	onQuery func(query string)
}

func (c *o06CountingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if c.onQuery != nil {
		c.onQuery(query)
	}
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return pc.PrepareContext(ctx, query)
	}
	return c.Conn.Prepare(query)
}

func (c *o06CountingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.onQuery != nil {
		c.onQuery(query)
	}
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *o06CountingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *o06CountingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

func (c *o06CountingConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *o06CountingConn) CheckNamedValue(nv *driver.NamedValue) error {
	if checker, ok := c.Conn.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func attachWriteSQLNoticeCounter(t *testing.T, e *poolTestEnv) *atomic.Int32 {
	t.Helper()
	var counter atomic.Int32
	origSQL := e.store.SQL
	dsn := e.store.DSN + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)"
	wrapped := sql.OpenDB(&o06CountingConnector{
		base: origSQL.Driver(),
		dsn:  dsn,
		onQuery: func(query string) {
			if strings.Contains(query, "audit_logs") && strings.Contains(query, "racer.winner_unlocated") {
				counter.Add(1)
			}
		},
	})
	wrapped.SetMaxOpenConns(1)
	wrapped.SetMaxIdleConns(1)
	if err := wrapped.PingContext(t.Context()); err != nil {
		_ = wrapped.Close()
		t.Fatalf("打开计数写连接失败：%v", err)
	}
	e.store.SQL = wrapped
	t.Cleanup(func() {
		e.store.SQL = origSQL
		_ = wrapped.Close()
	})
	return &counter
}

// TestS54O06ScanEliminatesWriteTxAuditLogsNPlus1 验证：
// 1）账号无未定位胜卡告警时，无论存在多少张既有活跃老卡、复活卡或新纳管卡，
//
//	游离扫描写事务内对 audit_logs（racer.winner_unlocated）的查询次数为 0（彻底消除 N+1）；
//
// 2）仅单张端点存在未定位胜卡告警时，复用入口冻结快照在写事务内精准关闭该端点告警，
//
//	其余未命中端点零查库，且命中端点在写锁内同样零 LIKE 全表扫描；
//
// 3）入口冻结的无 owner 旧告警在扫描在途遇到换绑又换回的极端并发窗口时，仍受写事务内换绑边界防护。
func TestS54O06ScanEliminatesWriteTxAuditLogsNPlus1(t *testing.T) {
	t.Run("无未定位告警时7张卡写事务内零次查询audit_logs", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 20, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-o06-zero", "n-old-0", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-old-0' WHERE id='n-old-0'`); err != nil {
			t.Fatal(err)
		}
		remotes := []RemoteAssignment{{ColabEndpoint: "ep-old-0", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96}}
		for i := 1; i < 5; i++ {
			id := fmt.Sprintf("n-old-%d", i)
			ep := fmt.Sprintf("ep-old-%d", i)
			seedO05Card(t, e, "acc-o06-zero", id, ep, now.Add(-time.Hour))
			remotes = append(remotes, RemoteAssignment{ColabEndpoint: ep, GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96})
		}
		// 1 张待复核复活卡 + 1 张全新待纳管卡。
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
			(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
			VALUES ('n-revive-o06','待复核','colab','acc-o06-zero','T4-16GB',16,1.96,'stopped',0,'ep-revive-o06','live',?,?,?)`,
			now.Add(-time.Hour).Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		remotes = append(remotes,
			RemoteAssignment{ColabEndpoint: "ep-revive-o06", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
			RemoteAssignment{ColabEndpoint: "ep-adopt-o06", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
		)

		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return remotes, &colab.CCUInfo{AssignmentsCount: len(remotes), ConsumptionRateHourly: float64(len(remotes)) * 1.96}, nil
			},
		}

		writeAuditSelects := attachWriteSQLNoticeCounter(t, e)
		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-o06-zero"}, "admin")
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("扫描失败：err=%v errors=%v", err, res.Errors)
		}
		if got := writeAuditSelects.Load(); got != 0 {
			t.Fatalf("账号无未定位告警时写事务内不应重复查询 audit_logs（N+1），实得查询次数=%d", got)
		}
	})

	t.Run("仅单卡命中告警时精准关闭且写事务零LIKE查询", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		// 使用带亚秒精度的扫描时刻，既验证恰好等于 scanObservedAt 的纳秒告警可闭区间核销，又与整秒历史告警保守边界兼容。
		now := time.Date(2026, 12, 17, 20, 30, 0, 500_000_000, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-o06-hit", "n-hit-0", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-hit-0' WHERE id='n-hit-0'`); err != nil {
			t.Fatal(err)
		}
		remotes := []RemoteAssignment{{ColabEndpoint: "ep-hit-0", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96}}
		for i := 1; i < 5; i++ {
			id := fmt.Sprintf("n-hit-%d", i)
			ep := fmt.Sprintf("ep-hit-%d", i)
			seedO05Card(t, e, "acc-o06-hit", id, ep, now.Add(-time.Hour))
			remotes = append(remotes, RemoteAssignment{ColabEndpoint: ep, GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96})
		}
		// 仅 ep-hit-2 存在待关闭未定位胜卡告警（含恰好等于 scanObservedAt 时刻的告警）。
		s53SeedWinnerNotice(t, e, "aud-o06-hit", "acc-o06-hit", "ep-hit-2", now)

		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return remotes, &colab.CCUInfo{AssignmentsCount: len(remotes), ConsumptionRateHourly: float64(len(remotes)) * 1.96}, nil
			},
		}

		writeAuditSelects := attachWriteSQLNoticeCounter(t, e)
		res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-o06-hit"}, "admin")
		if err != nil || len(res.Errors) != 0 {
			t.Fatalf("扫描失败：err=%v errors=%v", err, res.Errors)
		}
		if !s53Acked(t, e, "aud-o06-hit") {
			t.Fatal("命中的未定位胜卡告警 aud-o06-hit 应被关闭")
		}
		if got := writeAuditSelects.Load(); got != 0 {
			t.Fatalf("复用入口冻结快照核销后写事务内不应执行 LIKE 扫描 audit_logs，实得查询次数=%d", got)
		}
	})

	t.Run("扫描在途发生换绑又换回时写事务仍守住换绑时间边界", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		cur := time.Date(2026, 12, 17, 21, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return cur })

		seedAccountAndColabNode(t, e.store, "acc-o06-flip", "n-flip", 100, 1.96, cur.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET email='orig@example.test' WHERE id='acc-o06-flip'`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-flip' WHERE id='n-flip'`); err != nil {
			t.Fatal(err)
		}
		// 扫描前存在一条无 owner 历史告警。
		s53SeedWinnerNotice(t, e, "aud-o06-flip-legacy", "acc-o06-flip", "ep-flip", cur.Add(-10*time.Minute))

		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				// 极端并发：扫描在途期间账号经历一次换绑审计并被改回原邮箱。
				cur = cur.Add(2 * time.Second)
				seedP207EmailChanged(t, e, "acc-o06-flip", cur)
				return []RemoteAssignment{
					{ColabEndpoint: "ep-flip", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
				}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
			},
		}

		if _, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-o06-flip"}, "admin"); err != nil {
			t.Fatal(err)
		}
		if s53Acked(t, e, "aud-o06-flip-legacy") {
			t.Fatal("扫描在途发生换绑审计后，旧无 owner 历史告警仍被误关")
		}
	})

	_ = errors.New
}
