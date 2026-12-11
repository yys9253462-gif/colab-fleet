package pool

import (
	"context"
	"testing"
)

type overlappingHeartbeat struct {
	*fakePoolOperator
	first bool
	newer func()
}

func (o *overlappingHeartbeat) PingKeepAlive(context.Context, KeepAliveRequest) (KeepAliveResult, error) {
	if o.first {
		o.first = false
		o.newer()
		return KeepAliveResult{SessionGone: true}, nil
	}
	return KeepAliveResult{Alive: true}, nil
}

func TestOlderHeartbeatCannotStopNewerConfirmedRuntime(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	seedAccountAndColabNode(t, env.store, "owner", "node", 100, 12, "2000-01-01T00:00:00Z", "")
	if _, err := env.store.SQL.Exec("UPDATE pool_nodes SET keep_alive_enabled=1 WHERE id='node'"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,status,mode,created_at) VALUES('d','r','fixture','node','running','live','2000')`); err != nil {
		t.Fatal(err)
	}
	env.svc.operator = &overlappingHeartbeat{fakePoolOperator: env.op, first: true, newer: func() {
		result, err := env.svc.HeartbeatNode(ctx, "node", "test")
		if err != nil || !result.OK {
			t.Fatal("new heartbeat did not persist")
		}
	}}
	result, err := env.svc.HeartbeatNode(ctx, "node", "test")
	if err != nil || result.SessionGone || result.OK {
		t.Fatal("outdated absence was applied")
	}
	if result.KeepAliveCount != 1 {
		t.Fatalf("迟到回收回执应反映最近成功心跳，实得 %d", result.KeepAliveCount)
	}
	n, err := env.svc.GetNode(ctx, "node")
	if err != nil || n.Status != "running" || n.VerifiedStopped || !n.KeepAliveEnabled || n.KeepAliveCount != 1 {
		t.Fatal("newer heartbeat changed")
	}
	var st string
	if err := env.store.SQL.QueryRow("SELECT status FROM recipe_deployments WHERE id='d'").Scan(&st); err != nil || st != "running" {
		t.Fatal("deployment retired")
	}
}
