package racer

import (
	"context"
	"testing"
	"time"
)

func TestRetryPreservesWinnerKeepAlivePolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		seconds int
	}{
		{"关闭保活", false, 420},
		{"自定义周期", true, 720},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			env := newRacerTestEnv(t, defaultSimulationAllocator{}, nil)
			orig, err := env.svc.StartTask(ctx, StartRacerRequest{
				AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"L4-24GB"},
				MaxAttempts: 1, ExecuteSync: true, AutoKeepAlive: &tc.enabled,
				KeepAliveIntervalSec: tc.seconds,
			}, "admin")
			if err != nil {
				t.Fatal(err)
			}
			confirmFixtureWinnerStopped(t, env, orig)
			retry, err := env.svc.RetryTask(ctx, orig.ID, "admin")
			if err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(5 * time.Second); retry.WinnerNodeID == nil && time.Now().Before(deadline); {
				time.Sleep(10 * time.Millisecond)
				retry, err = env.svc.GetTask(ctx, retry.ID)
				if err != nil {
					t.Fatal(err)
				}
			}
			if retry.WinnerNodeID == nil {
				t.Fatalf("重试未获卡: %s", retry.Status)
			}
			var enabled bool
			var seconds int
			err = env.store.Reader().QueryRowContext(ctx, "SELECT keep_alive_enabled,keep_alive_interval_seconds FROM pool_nodes WHERE id=?", *retry.WinnerNodeID).Scan(&enabled, &seconds)
			if err != nil {
				t.Fatal(err)
			}
			if enabled != tc.enabled || seconds != tc.seconds {
				t.Fatalf("重试保活 = (%v, %d)，原配置 = (%v, %d)", enabled, seconds, tc.enabled, tc.seconds)
			}
		})
	}
}
