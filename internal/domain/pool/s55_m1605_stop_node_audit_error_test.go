package pool

import (
	"testing"
	"time"
)

// TestS55M1605StopNodeChecksAuditWriteErrorAndRollsBack 验证 M16-05（S55-P2-40）：
// StopNode 写入 pool.node_stopped 防污染兜底审计失败时，绝不得丢弃错误继续提交事务，
// 必须返回错误触发回滚与重试；故障消除后重放停机可原子提交停机状态与五元组持久化审计。
func TestS55M1605StopNodeChecksAuditWriteErrorAndRollsBack(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 18, 12, 30, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })

	seedAccountAndColabNode(t, e.store, "acc-m1605", "n-m1605", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-m1605' WHERE id='n-m1605'`); err != nil {
		t.Fatal(err)
	}

	// 注入触发器模拟写入 pool.node_stopped 审计发生异常。
	if _, err := e.store.SQL.ExecContext(ctx, `
		CREATE TRIGGER trg_s55_m1605_fail_stop_audit
		BEFORE INSERT ON audit_logs
		WHEN NEW.action = 'pool.node_stopped'
		BEGIN
			SELECT RAISE(ABORT, 'inject_stop_audit_fail');
		END;`); err != nil {
		t.Fatal(err)
	}

	if _, err := e.svc.StopNode(ctx, "n-m1605", StopNodeRequest{Force: true}, "admin"); err == nil {
		t.Fatal("写入 pool.node_stopped 审计失败时 StopNode 必须返回错误并回滚，不得静默成功丢弃防污染证据")
	}
	var st string
	var vf int
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT status, verified_stopped FROM pool_nodes WHERE id='n-m1605'`).Scan(&st, &vf); err != nil {
		t.Fatal(err)
	}
	if st != "running" || vf != 0 {
		t.Fatalf("审计写入失败后事务应回滚，节点状态应保持 running/0，实得 %s/%d", st, vf)
	}

	// 移除故障触发器后重放停机应成功写入停机状态与五元组审计。
	if _, err := e.store.SQL.ExecContext(ctx, `DROP TRIGGER trg_s55_m1605_fail_stop_audit`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.StopNode(ctx, "n-m1605", StopNodeRequest{Force: true}, "admin"); err != nil {
		t.Fatalf("移除故障后 StopNode 应成功：%v", err)
	}
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT status, verified_stopped FROM pool_nodes WHERE id='n-m1605'`).Scan(&st, &vf); err != nil {
		t.Fatal(err)
	}
	if st != "stopped" || vf != 1 {
		t.Fatalf("重放停机后节点应为 stopped/1，实得 %s/%d", st, vf)
	}
	if _, err := e.svc.ClearStoppedNodes(ctx, []string{"n-m1605"}, "admin"); err != nil {
		t.Fatal(err)
	}
	hit, err := hasStoppedEndpointAtOrAfter(ctx, e.store.SQL, "acc-m1605", "live", "ep-m1605", now.Add(-time.Minute))
	if err != nil || !hit {
		t.Fatalf("清除留痕后持久化 pool.node_stopped 审计应支撑防污染卫兵命中，hit=%v err=%v", hit, err)
	}
}
