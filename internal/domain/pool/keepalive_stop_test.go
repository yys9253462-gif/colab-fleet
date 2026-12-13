package pool

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestToggleKeepAliveCannotReenableNodeAfterStop(t *testing.T) {
	for _, tc := range []struct {
		name     string
		verified bool
		wantErr  error
	}{
		{"停机待复核", false, ErrNodeStateConflict},
		{"停机验明并保留护账窗", true, ErrNodeStateConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			env := newPoolTestEnv(t)
			const nodeID = "node-stop"
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			seedAccountAndColabNode(t, env.store, "owner", nodeID, 100, 12, start.Format(time.RFC3339), "")
			env.op.releaseVerified = tc.verified
			env.svc.SetNowFunc(func() time.Time { return start.Add(time.Minute) })

			// 启用请求已读取运行态。使用独立服务在其写入前完成真实的本地停机流程。
			toggle := NewService(env.store, env.vault, env.memBus, env.memBus, env.svc.mode, env.op)
			toggle.SetNowFunc(func() time.Time {
				check := false
				stop, err := env.svc.StopNode(ctx, nodeID, StopNodeRequest{EnforceDoubleCheck: &check}, "stopper")
				if err != nil || !stop.OK || stop.VerifiedStopped != tc.verified {
					t.Fatalf("停机失败，已复核=%v，错误=%v", stop.VerifiedStopped, err)
				}
				return start.Add(2 * time.Minute)
			})
			interval := 360
			result, err := toggle.ToggleKeepAlive(ctx, nodeID, KeepAliveToggleRequest{Enabled: true, IntervalSeconds: &interval}, "toggler")
			if !errors.Is(err, tc.wantErr) || result.OK {
				t.Errorf("停机后的启用结果 OK=%v、错误=%v，期望 %v", result.OK, err, tc.wantErr)
			}
			node, err := env.svc.GetNode(ctx, nodeID)
			if err != nil {
				t.Fatal(err)
			}
			if node.Status != "stopped" || node.VerifiedStopped != tc.verified || node.KeepAliveEnabled || node.KeepAliveIntervalSeconds != 120 {
				t.Errorf("停机记录被改写，状态=%s、复核=%v、保活=%v、周期=%d", node.Status, node.VerifiedStopped, node.KeepAliveEnabled, node.KeepAliveIntervalSeconds)
			}
			var count int
			if err := env.store.Reader().QueryRowContext(ctx,
				"SELECT COUNT(*) FROM audit_logs WHERE resource = ? AND action = 'pool.keep_alive_updated' AND status = 'ok'", nodeID,
			).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 0 {
				t.Errorf("未生效的开启操作留下 %d 条成功审计", count)
			}
		})
	}
}
