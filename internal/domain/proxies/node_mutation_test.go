package proxies_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func localNodeFixture(t *testing.T) *testEnv {
	t.Helper()
	env := setupTestEnv(t)
	_, err := env.store.SQL.Exec(`INSERT INTO proxy_subscriptions(id,name,source_type,node_count,region_count,created_at,updated_at)
		VALUES('source','本地节点测试','content',2,1,'','')`)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		_, err := env.store.SQL.Exec(`INSERT INTO proxy_nodes(id,subscription_id,name,protocol,region_code,region_label,server,port,config_encrypted,enabled,created_at,updated_at)
			VALUES(?,'source',?,'http','JP','日本','127.0.0.1',8080,'unused',1,'','')`, id, "JP-"+id)
		if err != nil {
			t.Fatal(err)
		}
	}
	return env
}

type nodeTestConnector struct {
	driver    driver.Driver
	dsn       string
	onBegin   func()
	failCount bool
}

func (c nodeTestConnector) Driver() driver.Driver { return c.driver }
func (c nodeTestConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return nodeTestConn{conn, c}, nil
}

type nodeTestConn struct {
	driver.Conn
	hook nodeTestConnector
}

func (c nodeTestConn) Begin() (driver.Tx, error) {
	if c.hook.onBegin != nil {
		c.hook.onBegin()
	}
	return c.Conn.Begin()
}
func (c nodeTestConn) Prepare(query string) (driver.Stmt, error) {
	q := strings.ToLower(query)
	if c.hook.failCount && strings.Contains(q, "count(distinct") && strings.Contains(q, "proxy_nodes") {
		return nil, errors.New("模拟订阅统计不可读")
	}
	return c.Conn.Prepare(query)
}
func nodeTestService(t *testing.T, env *testEnv, hook nodeTestConnector) *proxies.Service {
	t.Helper()
	hook.driver, hook.dsn = env.store.SQL.Driver(), env.store.DSN
	writer := sql.OpenDB(hook)
	t.Cleanup(func() { writer.Close() })
	return proxies.NewService(&db.Store{SQL: writer, ReadSQL: env.store.Reader(), Dialect: db.DialectSQLite}, env.vault)
}

func nodeMutationAudit(t *testing.T, env *testEnv, id, action string) int {
	t.Helper()
	var count int
	if err := env.store.Reader().QueryRow("SELECT COUNT(*) FROM audit_logs WHERE resource=? AND action=? AND status='ok'", "proxy_node:"+id, action).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func assertNodeCounts(t *testing.T, env *testEnv, nodes, regions int) {
	t.Helper()
	var cachedNodes, cachedRegions, actualNodes, actualRegions int
	err := env.store.Reader().QueryRow(`SELECT node_count,region_count,(SELECT COUNT(*) FROM proxy_nodes WHERE subscription_id=s.id),
		(SELECT COUNT(DISTINCT region_code) FROM proxy_nodes WHERE subscription_id=s.id) FROM proxy_subscriptions s WHERE id='source'`).Scan(&cachedNodes, &cachedRegions, &actualNodes, &actualRegions)
	if err != nil || cachedNodes != nodes || cachedRegions != regions || actualNodes != nodes || actualRegions != regions {
		t.Errorf("订阅保存的节点/地区=%d/%d，明细=%d/%d，期望=%d/%d，错误=%v", cachedNodes, cachedRegions, actualNodes, actualRegions, nodes, regions, err)
	}
}

func assertNodeOverview(t *testing.T, env *testEnv, nodes, regions int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	panel, err := env.proxySvc.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if panel.TotalNodes != nodes || len(panel.Nodes) != nodes || len(panel.Regions) != regions ||
		len(panel.Subscriptions) != 1 || panel.Subscriptions[0].NodeCount != nodes || panel.Subscriptions[0].RegionCount != regions {
		t.Errorf("已提交的节点/地区应为 %d/%d，概览为 %d/%d", nodes, regions, panel.TotalNodes, len(panel.Regions))
	}
}

func TestNodeMutationReadsCurrentFieldsAtWrite(t *testing.T) {
	for _, kind := range []string{"切换时保留新名称和地区", "重复删除", "删除后才收到停用请求"} {
		t.Run(kind, func(t *testing.T) {
			env := localNodeFixture(t)
			entered, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			svc := nodeTestService(t, env, nodeTestConnector{onBegin: sync.OnceFunc(func() { close(entered); <-release })})
			outcome := make(chan error, 1)
			off := false
			go func() {
				if kind == "重复删除" {
					outcome <- svc.DeleteNode(t.Context(), "a", "迟到请求")
					return
				}
				_, err := svc.UpdateNode(t.Context(), "a", proxies.UpdateNodeInput{Enabled: &off}, "迟到请求")
				outcome <- err
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("请求未到达本地写事务")
			}
			if kind == "切换时保留新名称和地区" {
				name := "US-新名称"
				if _, err := env.proxySvc.UpdateNode(t.Context(), "a", proxies.UpdateNodeInput{Name: &name}, "先完成的改名"); err != nil {
					t.Fatal(err)
				}
				resume()
				if err := <-outcome; err != nil {
					t.Fatal(err)
				}
				nodes, err := env.proxySvc.ListNodes(t.Context(), proxies.NodeFilter{RegionCode: "US"})
				if err != nil || len(nodes) != 1 || nodes[0].Name != name || nodes[0].Enabled {
					t.Errorf("只停用节点覆盖了已保存的改名/地区，US 节点数=%d，错误=%v", len(nodes), err)
				}
				assertNodeCounts(t, env, 2, 2)
			} else {
				if err := env.proxySvc.DeleteNode(t.Context(), "a", "已提交的删除"); err != nil {
					t.Fatal(err)
				}
				resume()
				if err := <-outcome; !errors.Is(err, proxies.ErrNotFound) {
					t.Errorf("节点已删除，应报告不存在，实际 %v", err)
				}
				if nodeMutationAudit(t, env, "a", "proxies.node_deleted") != 1 || nodeMutationAudit(t, env, "a", "proxies.node_updated") != 0 {
					t.Error("迟到操作为已删除节点重复记录成功审计")
				}
				assertNodeCounts(t, env, 1, 1)
			}
		})
	}
}

func TestNodeMutationRollsBackWhenCountsFail(t *testing.T) {
	for _, kind := range []string{"修改地区", "删除"} {
		t.Run(kind, func(t *testing.T) {
			env := localNodeFixture(t)
			svc := nodeTestService(t, env, nodeTestConnector{failCount: true})
			name := "US-新名称"
			var err error
			if kind == "删除" {
				err = svc.DeleteNode(t.Context(), "a", "test")
			} else {
				_, err = svc.UpdateNode(t.Context(), "a", proxies.UpdateNodeInput{Name: &name}, "test")
			}
			if err == nil || !strings.Contains(err.Error(), "模拟订阅统计不可读") {
				t.Errorf("计数失败应返回原因，实际 %v", err)
			}
			assertNodeCounts(t, env, 2, 1)
			if nodeMutationAudit(t, env, "a", "proxies.node_deleted") != 0 || nodeMutationAudit(t, env, "a", "proxies.node_updated") != 0 {
				t.Error("失败的节点事务留下成功审计")
			}
		})
	}
}

func TestRepeatedNodePatchAuditsOnlyAnActualChange(t *testing.T) {
	env := localNodeFixture(t)
	name, enabled := "US-同一配置", false
	for range 2 {
		node, err := env.proxySvc.UpdateNode(t.Context(), "a", proxies.UpdateNodeInput{Name: &name, Enabled: &enabled}, "test")
		if err != nil || node.Name != name || node.RegionCode != "US" || node.Enabled {
			t.Fatalf("重复提交相同字段未返回当前节点：%v", err)
		}
	}
	if n := nodeMutationAudit(t, env, "a", "proxies.node_updated"); n != 1 {
		t.Errorf("一次实际变更写入 %d 条成功审计", n)
	}
	assertNodeCounts(t, env, 2, 2)
}

func TestLateSubscriptionDeletionRecognizesRemovedSource(t *testing.T) {
	env := localNodeFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	svc := nodeTestService(t, env, nodeTestConnector{onBegin: sync.OnceFunc(func() { close(entered); <-release })})
	out := make(chan error, 1)
	go func() { out <- svc.DeleteSubscription(t.Context(), "source", "迟到的删除") }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("删除订阅未进入写事务")
	}
	if err := env.proxySvc.DeleteSubscription(t.Context(), "source", "首次删除"); err != nil {
		t.Fatal(err)
	}
	resume()
	if err := <-out; !errors.Is(err, proxies.ErrNotFound) {
		t.Errorf("已移除的订阅不应重复报告删除成功：%v", err)
	}
	var audits int
	if err := env.store.Reader().QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action='proxies.subscription_deleted' AND status='ok'").Scan(&audits); err != nil || audits != 1 {
		t.Errorf("一次成功删除对应审计 %d 条，错误 %v", audits, err)
	}
}

func TestConcurrentNodeChangesKeepSubscriptionCounts(t *testing.T) {
	for _, kind := range []string{"并发改为同一地区", "并发删除"} {
		t.Run(kind, func(t *testing.T) {
			env := localNodeFixture(t)
			ctx := t.Context()
			hold, err := env.store.SQL.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer hold.Rollback()
			if env.store.Dialect == db.DialectPostgres {
				var id string
				if err := hold.QueryRowContext(ctx, "SELECT id FROM proxy_subscriptions WHERE id='source' FOR UPDATE").Scan(&id); err != nil {
					t.Fatal(err)
				}
			}
			results := make(chan error, 2)
			for _, id := range []string{"a", "b"} {
				go func() {
					if kind == "并发删除" {
						results <- env.proxySvc.DeleteNode(ctx, id, "test")
						return
					}
					name := "US-" + id
					_, err := env.proxySvc.UpdateNode(ctx, id, proxies.UpdateNodeInput{Name: &name}, "test")
					results <- err
				}()
			}
			if env.store.Dialect == db.DialectPostgres {
				// 两个事务都等到同一订阅的锁，再放行，确定性重现基于两个旧明细快照回写缓存。
				waiting := 0
				deadline := time.Now().Add(5 * time.Second)
				for waiting < 2 && time.Now().Before(deadline) {
					if err := env.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database()
				AND pid<>pg_backend_pid() AND wait_event_type='Lock' AND query LIKE '%proxy_subscriptions%'`).Scan(&waiting); err != nil {
						t.Fatal(err)
					}
					if waiting < 2 {
						time.Sleep(10 * time.Millisecond)
					}
				}
				if waiting < 2 {
					t.Fatalf("等待相同订阅的事务数=%d", waiting)
				}
			}
			assertNodeOverview(t, env, 2, 1)
			if err := hold.Commit(); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := <-results; err != nil {
					t.Fatalf("并发节点操作失败：%v", err)
				}
			}
			if kind == "并发删除" {
				assertNodeCounts(t, env, 0, 0)
				assertNodeOverview(t, env, 0, 0)
			} else {
				assertNodeCounts(t, env, 2, 1)
				assertNodeOverview(t, env, 2, 1)
			}
		})
	}
}
