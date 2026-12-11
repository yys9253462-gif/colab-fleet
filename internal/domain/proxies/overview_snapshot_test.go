package proxies

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"
)

type overviewConnector struct {
	base   driver.Driver
	path   string
	before func(string)
}

func (c overviewConnector) Driver() driver.Driver { return c.base }
func (c overviewConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.path)
	if err != nil {
		return nil, err
	}
	return overviewConn{Conn: conn, before: c.before}, nil
}

type overviewConn struct {
	driver.Conn
	before func(string)
}

func (c overviewConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}
func (c overviewConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.before(query)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func TestProxyOverviewUsesOneCommittedView(t *testing.T) {
	e := newPhase2ProxyEnv(t)
	ctx := t.Context()
	if _, err := e.store.SQL.Exec("INSERT INTO proxy_subscriptions(id,name,created_at,updated_at) VALUES('fixture','演练订阅',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec("INSERT INTO proxy_nodes(id,subscription_id,name,protocol,region_code,enabled,last_test_ok,created_at,updated_at) VALUES('node','fixture','演练节点','http','JP',1,1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)"); err != nil {
		t.Fatal(err)
	}
	var changed bool
	var nodeReads int
	base := e.store.ReadSQL
	reader := sql.OpenDB(overviewConnector{base: base.Driver(), path: e.store.DSN, before: func(query string) {
		if strings.Contains(query, "FROM proxy_nodes") {
			nodeReads++
		}
		// 在总览分别读取节点和订阅期间提交另一连接上的停用操作。
		if !changed && strings.Contains(query, "FROM proxy_subscriptions") {
			changed = true
			if _, err := e.store.SQL.Exec("UPDATE proxy_nodes SET enabled=0 WHERE id='node'"); err != nil {
				t.Fatal(err)
			}
		}
	}})
	e.store.ReadSQL = reader
	t.Cleanup(func() { e.store.ReadSQL = base; reader.Close() })
	out, err := e.svc.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !changed || len(out.Subscriptions) != 1 || len(out.Nodes) != 1 || len(out.Regions) != 1 {
		t.Fatal("没有读到完整的演练节点与订阅")
	}
	if out.HealthyNodes != out.Subscriptions[0].HealthyNodeCount || out.HealthyNodes != out.Regions[0].HealthyNodes {
		t.Errorf("同一份总览的健康数不一致：总计 %d、订阅 %d、地区 %d", out.HealthyNodes, out.Subscriptions[0].HealthyNodeCount, out.Regions[0].HealthyNodes)
	}
	if nodeReads != 1 {
		t.Errorf("总览完整读取节点表 %d 次，预期一次", nodeReads)
	}
}
