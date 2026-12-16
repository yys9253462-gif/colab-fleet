package app

import (
	"context"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"testing"
	"time"
)

func TestClusterAccountAndBatchMutationsBroadcast(t *testing.T) {
	a := newTestApp(t, core.RoleControl, core.ModeSimulation)
	sub, stop := a.Bus.Subscribe(t.Context(), bus.TopicClusterControl)
	defer stop()
	acc, err := a.Accounts.CreateAccount(t.Context(), accounts.AccountCreateInput{Alias: "fixture", Email: "fixture@example.invalid", Role: "compute", Tier: "pro", CUBalance: 10}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Accounts.AddBatch(t.Context(), acc.ID, accounts.AddBatchInput{GrantedCU: 1}, "test"); err != nil {
		t.Fatal(err)
	}
	if err := a.Accounts.DeleteAccount(t.Context(), acc.ID, "test"); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	deadline := time.After(time.Second)
	for !found["account_invalidate"] || !found["preflight_invalidate"] {
		select {
		case ev := <-sub:
			msg, err := bus.ParseClusterControl(ev.Payload)
			if err != nil {
				t.Fatal(err)
			}
			if msg.Action == "account_invalidate" && msg.Target != acc.ID {
				t.Fatal("账号事件未指定账号")
			}
			found[msg.Action] = true
		case <-deadline:
			t.Fatalf("账号和批次变更未跨副本发送：%v", found)
		}
	}
}

type monitoredBus struct {
	bus.Bus
	ctxs []context.Context
}

func (b *monitoredBus) Subscribe(ctx context.Context, topic string) (<-chan bus.Event, func()) {
	b.ctxs = append(b.ctxs, ctx)
	return b.Bus.Subscribe(ctx, topic)
}

func (b *monitoredBus) SubscribeReady(ctx context.Context, topic string) (<-chan bus.Event, func(), error) {
	b.ctxs = append(b.ctxs, ctx)
	return bus.SubscribeReady(ctx, b.Bus, topic)
}
func TestCloseDrainsWorkersWithUncancelledCaller(t *testing.T) {
	app := newTestApp(t, core.RoleWorker, core.ModeSimulation)
	observer := &monitoredBus{Bus: app.Bus}
	app.Bus = observer
	external, cancel := context.WithCancel(t.Context())
	defer cancel()
	app.StartWorkers(external)
	if len(observer.ctxs) < 2 {
		t.Fatal("未接入测试总线")
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	for _, ctx := range observer.ctxs {
		if ctx.Err() == nil {
			t.Fatal("关库时告警订阅仍在运行")
		}
	}
}

func TestClusterInvalidatesRouteCLIAndPreflight(t *testing.T) {
	a := newTestApp(t, core.RoleControl, core.ModeSimulation)
	a.bridge.routeCache.put("route", "node", resolvedRoute{})
	a.bridge.routeCache.put("other", "other", resolvedRoute{})
	a.bridge.cliVerifyCache = map[string]cliVerifyCacheEntry{"account": {}, "other": {}}
	if _, err := a.Ledger.GetPreflight(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.SQL.Exec("INSERT INTO accounts(id,alias,email,created_at,updated_at) VALUES('account','fixture','fixture@example.invalid','2025','2025')"); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []bus.ClusterControlMessage{
		{Action: bus.ControlInvalidateNodeTunnel, Target: "node"},
		{Action: bus.ControlInvalidatePreflight},
		{Action: bus.ControlInvalidateAccount, Target: "account"},
	} {
		a.handleClusterControl(msg)
	}
	if _, ok := a.bridge.routeCache.get("route"); ok {
		t.Fatal("被失效的节点仍可命中")
	}
	if _, ok := a.bridge.routeCache.get("other"); !ok {
		t.Fatal("误清其他节点")
	}
	if _, ok := a.bridge.cliVerifyCache["account"]; ok || len(a.bridge.cliVerifyCache) != 1 {
		t.Fatal("账号缓存失效范围错误")
	}
	if report, err := a.Ledger.GetPreflight(t.Context()); err != nil || report.TableCounts["accounts"] != 1 {
		t.Fatal("预检仍看到旧统计", err)
	}
}
func TestClusterReapsOnlyExpiredOwnedTasks(t *testing.T) {
	a := newTestApp(t, core.RoleWorker, core.ModeSimulation)
	var n int
	if err := a.Store.Reader().QueryRow("SELECT count(*) FROM pragma_table_info('racer_tasks') WHERE name='owner_heartbeat_at'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatal("缺少执行者心跳迁移")
	}
	for id, stamp := range map[string]any{"legacy": nil, "stale": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), "recent": core.UTCNowISO()} {
		if _, err := a.Store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,mode,created_at,owner_heartbeat_at) VALUES(?,?,'running','simulation',?,?)", id, id, core.UTCNowISO(), stamp); err != nil {
			t.Fatal(err)
		}
	}
	// 仅切换清理策略，仍使用 New 创建的内存总线，不建立 Redis 连接。
	a.Settings.RedisURL = "fixture"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a.StartWorkers(ctx)
	end := time.Now().Add(2 * time.Second)
	for {
		var stale, active int
		if err := a.Store.Reader().QueryRow("SELECT sum(CASE WHEN id='stale' AND status='cancelled' THEN 1 ELSE 0 END),sum(CASE WHEN id<>'stale' AND status='running' THEN 1 ELSE 0 END) FROM racer_tasks").Scan(&stale, &active); err != nil {
			t.Fatal(err)
		}
		if stale == 1 && active == 2 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("过期任务回收 %d，正常及旧版保留 %d", stale, active)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
