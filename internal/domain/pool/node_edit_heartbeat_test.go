package pool

import (
	"testing"
	"time"
)

func TestNodeMetadataDoesNotDeferFirstHeartbeat(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	old := "2026-12-01T08:00:00Z"
	now := time.Date(2026, 12, 1, 8, 10, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
		(id,name,source_type,gpu_type,status,mode,keep_alive_enabled,keep_alive_interval_seconds,created_at,updated_at,last_heartbeat_at)
		VALUES ('manual-node','原名','ssh','T4','running','live',1,180,?,?,?)`, old, old, old); err != nil {
		t.Fatal(err)
	}
	name, note := "测试主机", "夜间维护"
	node, err := e.svc.UpdateNode(ctx, "manual-node", UpdateNodeRequest{Name: &name, Note: &note}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if node.LastHeartbeatAt != old || node.Name != name || node.Note != note {
		t.Errorf("编辑后名称或备注未保存，或把上次真实连通 %s 更新成了 %v", old, node.LastHeartbeatAt)
	}
	processed, err := e.svc.RunKeepAliveTick(ctx)
	if err != nil || processed != 1 || e.op.keepAliveCalls != 1 {
		t.Fatalf("仅改资料后，应当执行已到期的首次心跳一次：处理 %d、实际调用 %d、错误 %v", processed, e.op.keepAliveCalls, err)
	}
	node, err = e.svc.GetNode(ctx, "manual-node")
	if err != nil || node.LastHeartbeatAt != now.Format(time.RFC3339) || node.KeepAliveCount != 1 {
		t.Fatalf("真实心跳完成后未记录时间和次数：%v、%d、%v", node.LastHeartbeatAt, node.KeepAliveCount, err)
	}
}

func TestTelemetryPatchPublishesOnlyAfterSuccessfulSave(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	old := "2026-12-01T08:00:00Z"
	now := time.Date(2026, 12, 1, 8, 10, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
		(id,name,source_type,gpu_type,status,mode,created_at,updated_at,last_heartbeat_at)
		VALUES ('report-node','测试主机','ssh','T4','running','live',?,?,?)`, old, old, old); err != nil {
		t.Fatal(err)
	}
	temp := 34.0
	node, err := e.svc.UpdateNode(ctx, "report-node", UpdateNodeRequest{GPUTemperatureC: &temp}, "test")
	if err != nil || node.LastHeartbeatAt != now.Format(time.RFC3339) || node.GPUTemperatureC == nil || *node.GPUTemperatureC != temp {
		t.Fatalf("有效温度上报应更新时间和采样：%v", err)
	}
	now = now.Add(time.Minute)
	badPort, wrongTemp := 0, 65.0
	if _, err := e.svc.UpdateNode(ctx, "report-node", UpdateNodeRequest{SSHPort: &badPort, GPUTemperatureC: &wrongTemp}, "test"); err == nil {
		t.Fatal("非法端口应拒绝这次更新")
	}
	after, err := e.svc.GetNode(ctx, "report-node")
	if err != nil || after.GPUTemperatureC == nil || *after.GPUTemperatureC != temp || after.LastHeartbeatAt != node.LastHeartbeatAt {
		t.Fatal("未成功保存的请求覆盖了此前有效的温度或连通时间")
	}
}
