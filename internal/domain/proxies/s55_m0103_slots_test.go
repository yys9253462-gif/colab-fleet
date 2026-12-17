// 本文件为 S55-P2-02（M01-03）代理多区域槽位读库瞬时重试与报错透传回归测试。
package proxies_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type slotFaultConnector struct {
	driver   driver.Driver
	dsn      string
	onQuery  func(query string) error
	hitCount *atomic.Int32
}

func (c *slotFaultConnector) Driver() driver.Driver { return c.driver }
func (c *slotFaultConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &slotFaultConn{raw: conn, hook: c}, nil
}

// slotFaultConn 仅暴露标准 Conn 接口，确保 QueryContext 统一经过 Prepare 钩子受控触发。
type slotFaultConn struct {
	raw  driver.Conn
	hook *slotFaultConnector
}

func (c *slotFaultConn) Prepare(query string) (driver.Stmt, error) {
	if c.hook.onQuery != nil && strings.Contains(strings.ToLower(query), "from proxy_nodes") {
		if c.hook.hitCount != nil {
			c.hook.hitCount.Add(1)
		}
		if err := c.hook.onQuery(query); err != nil {
			return nil, err
		}
	}
	return c.raw.Prepare(query)
}

func (c *slotFaultConn) Close() error              { return c.raw.Close() }
func (c *slotFaultConn) Begin() (driver.Tx, error) { return c.raw.Begin() }

func newFaultProxyService(t *testing.T, env *testEnv, onQuery func(query string) error, hitCount *atomic.Int32) *proxies.Service {
	t.Helper()
	conn := &slotFaultConnector{
		driver:   env.store.SQL.Driver(),
		dsn:      env.store.DSN,
		onQuery:  onQuery,
		hitCount: hitCount,
	}
	writer := sql.OpenDB(conn)
	t.Cleanup(func() { _ = writer.Close() })
	return proxies.NewService(&db.Store{
		SQL:     writer,
		ReadSQL: env.store.Reader(),
		Dialect: env.store.Dialect,
	}, env.vault)
}

func TestS55M0103ListRegionCandidatesTransientRetry(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	seedProxyNodeRow(t, env, "pn-s55-us-1", "美国主节点", "US", "美国", 1, 1, 80, 1)

	var attempts atomic.Int32
	svc := newFaultProxyService(t, env, func(_ string) error {
		if attempts.Load() <= 2 {
			return errors.New("database is locked (SQLITE_BUSY)")
		}
		return nil
	}, &attempts)

	slots, err := svc.ListRegionCandidates(ctx, []string{"US"}, true)
	if err != nil {
		t.Fatalf("瞬时锁忙应自动重试成功，实际失败：%v（尝试次数=%d）", err, attempts.Load())
	}
	if attempts.Load() != 3 {
		t.Fatalf("期望重试至第 3 次成功，实际查询次数=%d", attempts.Load())
	}
	if len(slots) != 2 || slots[0].RegionCode != "US" || len(slots[0].Candidates) != 1 || !slots[1].IsDirect {
		t.Fatalf("重试成功后返回槽位不完整：slots=%+v", slots)
	}
}

func TestS55M0103ListRegionCandidatesErrorNeverFakesEmpty(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	seedProxyNodeRow(t, env, "pn-s55-us-2", "美国节点", "US", "美国", 1, 1, 90, 1)

	sentinelErr := errors.New("disk I/O error: fatal read failure")
	var attempts atomic.Int32
	svc := newFaultProxyService(t, env, func(_ string) error {
		return sentinelErr
	}, &attempts)

	// 即使 includeDirect=true，读库失败时也必须向上透传错误并返 nil 切片，绝不伪造空集或仅直连集。
	slots, err := svc.ListRegionCandidates(ctx, []string{"US"}, true)
	if err == nil {
		t.Fatalf("读库故障必须向上报错，实际返 nil 错误与 slots=%+v", slots)
	}
	if !errors.Is(err, sentinelErr) {
		t.Fatalf("向上透传的错误必须保留原始错误链，实际：%v", err)
	}
	if slots != nil {
		t.Fatalf("读库报错时必须返回 nil 槽位切片，实际返回：%#v", slots)
	}
	if attempts.Load() != 1 {
		t.Fatalf("不可重试读错不应盲目重试，实际查询次数=%d", attempts.Load())
	}
}

func TestS55M0103DialNodeByIDTransientRetry(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	seedProxyNodeRow(t, env, "pn-s55-dial-1", "美国拨号节点", "US", "美国", 1, 1, 75, 1)

	var attempts atomic.Int32
	svc := newFaultProxyService(t, env, func(_ string) error {
		if attempts.Load() <= 1 {
			return errors.New("database is locked (SQLITE_BUSY)")
		}
		return nil
	}, &attempts)

	// 不存在的节点在重试后仍返回 ErrNoAvailableNode；存在的节点在瞬时锁忙后应查询成功（即便拨号器构建阶段走真实逻辑也已读到行）。
	if _, err := svc.DialNodeByID(ctx, "pn-s55-missing"); !errors.Is(err, proxies.ErrNoAvailableNode) {
		t.Fatalf("瞬时锁忙恢复后查无节点应返回 ErrNoAvailableNode，实际：%v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("期望 DialNodeByID 重试 1 次后命中查询，实际尝试次数=%d", attempts.Load())
	}
}
