package mcp

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 让独立连接在读取消耗后、读取账号余额前提交结算，不依赖定时或并发调度。
type billingConnector struct {
	base   driver.Driver
	path   string
	settle func() error
}

func (c billingConnector) Driver() driver.Driver { return c.base }
func (c billingConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.path)
	if err != nil {
		return nil, err
	}
	return billingConn{Conn: conn, settle: c.settle}, nil
}

type billingConn struct {
	driver.Conn
	settle func() error
}

func (c billingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c billingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FROM accounts LEFT JOIN cu_batches") {
		if err := c.settle(); err != nil {
			return nil, err
		}
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func TestMCPBillingSnapshotAndRunway(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "snapshot.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := store.SQL.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO accounts(id,alias,email,role,cu_balance,created_at,updated_at) VALUES
        ('compute','计算','a@example.invalid','compute',20,'',''),
        ('storage','存储','b@example.invalid','storage',10,'','')`)
	exec(`INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,note)
        VALUES('batch','compute',20,20,'','2099-01-01T00:00:00Z','')`)
	exec(`INSERT INTO pool_nodes(id,name,source_type,account_id,gpu_type,status,mode,cu_per_hour,last_heartbeat_at,created_at,updated_at)
        VALUES('gpu','实机卡','colab','compute','T4','orphan','live',2,'','','')`)

	settled := false
	reader := sql.OpenDB(billingConnector{base: store.Reader().Driver(), path: store.DSN, settle: func() error {
		if settled {
			return nil
		}
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `UPDATE cu_batches SET remaining_cu=15 WHERE id='batch';
            UPDATE accounts SET cu_balance=15 WHERE id='compute';
            INSERT INTO ledger_records(id,account_id,gpu_type,cu_consumed,mode,created_at)
            VALUES('settlement','compute','T4',5,'live',CURRENT_TIMESTAMP)`); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		settled = true
		return nil
	}})
	defer reader.Close()
	reader.SetMaxOpenConns(1)
	svc := NewService(&db.Store{SQL: store.SQL, ReadSQL: reader, Dialect: store.Dialect}, WithDefaultMode(core.ModeLive))
	check := func(spent, balance, rate float64, runway any) {
		t.Helper()
		body, _ := svc.HandleJSONRPC(WithReadOnlyScope(ctx, true), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_billing_summary","arguments":{"days":7}}}`))
		var reply struct {
			Result struct {
				Data map[string]any `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(body, &reply); err != nil || reply.Result.Data == nil {
			t.Fatalf("账单读取失败：%s", body)
		}
		got := reply.Result.Data
		if got["window_cu_spent"] != spent || got["total_cu_balance"] != balance+10 || got["dispatchable_cu_remaining"] != balance {
			t.Errorf("消耗/总余额/可调度余额为 %v/%v/%v，应为同一快照的 %v/%v/%v", got["window_cu_spent"], got["total_cu_balance"], got["dispatchable_cu_remaining"], spent, balance+10, balance)
		}
		if hours, ok := got["estimated_runway_hours"]; !ok || hours != runway || got["burn_rate_per_hour"] != rate {
			t.Errorf("燃速 %v，续航字段存在=%v，值=%v，应为 %v CU/h、%v 小时", got["burn_rate_per_hour"], ok, hours, rate, runway)
		}
	}
	check(0, 20, 2, float64(10))
	if !settled {
		t.Fatal("未在读取余额前结算")
	}
	check(5, 15, 2, 7.5)
	exec("UPDATE pool_nodes SET cu_per_hour=300")
	exec("UPDATE cu_batches SET remaining_cu=0.0001")
	check(5, 0.0001, 300, 0.0001)
	// 未确认停机（verified_stopped=0）仍存在云端计费风险，必须保留燃速与续航风险。
	exec("UPDATE pool_nodes SET status='stopped', verified_stopped=0")
	check(5, 0.0001, 300, 0.0001)
	// 仅在云端确认停机（verified_stopped=1）后燃速清零且无续航折算。
	exec("UPDATE pool_nodes SET verified_stopped=1")
	check(5, 0.0001, 0, nil)

	// 演练模式不混用真实账号余额折算虚拟续航，estimated_runway_hours 必须为 nil。
	exec(`INSERT INTO pool_nodes(id,name,source_type,gpu_type,status,mode,cu_per_hour,last_heartbeat_at,created_at,updated_at)
        VALUES('gpu-sim','演练卡','colab','T4','running','simulation',12.35,'','','')`)
	simSvc := NewService(store, WithDefaultMode(core.ModeSimulation))
	simBody, _ := simSvc.HandleJSONRPC(WithReadOnlyScope(ctx, true), []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_billing_summary","arguments":{"days":7}}}`))
	var simReply struct {
		Result struct {
			Data map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(simBody, &simReply); err != nil || simReply.Result.Data == nil {
		t.Fatalf("演练模式账单读取失败：%s", simBody)
	}
	if simReply.Result.Data["estimated_runway_hours"] != nil {
		t.Fatalf("演练模式账单摘要不应折算虚拟续航，实际 %v", simReply.Result.Data["estimated_runway_hours"])
	}
}

func TestAuditPoolSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "snapshot.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := store.SQL.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO accounts(id,alias,email,role,cu_balance,created_at,updated_at) VALUES
        ('compute','计算','a@example.invalid','compute',20,'',''),
        ('storage','存储','b@example.invalid','storage',10,'','')`)
	exec(`INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,note)
        VALUES('batch','compute',20,20,'','2099-01-01T00:00:00Z','')`)
	exec(`INSERT INTO pool_nodes(id,name,source_type,gpu_type,status,mode,cu_per_hour,last_heartbeat_at,created_at,updated_at)
        VALUES('gpu','演练卡','colab','T4','orphan','simulation',2,'','','')`)

	settled := false
	reader := sql.OpenDB(billingConnector{base: store.Reader().Driver(), path: store.DSN, settle: func() error {
		if settled {
			return nil
		}
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `UPDATE cu_batches SET remaining_cu=15 WHERE id='batch';
            UPDATE accounts SET cu_balance=15 WHERE id='compute'; UPDATE pool_nodes SET cu_per_hour=5;
            INSERT INTO ledger_records(id,account_id,gpu_type,cu_consumed,mode,created_at)
            VALUES('settlement','compute','T4',5,'simulation',CURRENT_TIMESTAMP)`); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		settled = true
		return nil
	}})
	defer reader.Close()
	reader.SetMaxOpenConns(1)
	svc := NewService(&db.Store{SQL: store.SQL, ReadSQL: reader, Dialect: store.Dialect}, WithDefaultMode(core.ModeSimulation))

	data, err := svc.toolPoolOverview(ctx)
	if err != nil || !settled {
		t.Fatalf("未触发模拟并发结算：%v", err)
	}
	if rate := data["total_burn_rate_per_hour"].(float64); rate != 2 || data["total_cu_balance"] != float64(30) {
		t.Errorf("应读取同一事务的余额与燃速，得到 %v/%v", data["total_cu_balance"], rate)
	}
}
