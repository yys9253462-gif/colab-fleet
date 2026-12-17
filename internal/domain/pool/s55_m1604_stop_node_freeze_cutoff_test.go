package pool

import (
	"context"
	"testing"
	"time"
)

type s55ReleaseHookOperator struct {
	*fakePoolOperator
	onRelease func(ctx context.Context, req ReleaseRuntimeRequest) (bool, error)
}

func (o *s55ReleaseHookOperator) ReleaseRuntime(ctx context.Context, req ReleaseRuntimeRequest) (bool, error) {
	if o.onRelease != nil {
		return o.onRelease(ctx, req)
	}
	return o.fakePoolOperator.ReleaseRuntime(ctx, req)
}

// TestS55M1604StopNodeFreezesWinnerNoticeCutoffBeforeRelease 验证 M16-04（S55-P2-39）：
// StopNode 在外联执行 ReleaseRuntime 之前冻结未定位胜卡告警核销截止时刻 releaseStarted：
// 1）释放前已存在的旧告警正常关闭；
// 2）ReleaseRuntime 耗时期间同端点复用新产生的告警绝不被滞后 now 误关；
// 3）节点的 stopped_at 仍保持外联完成后的落库时刻 now，且未核实停机二次复核升级路径口径完全一致。
func TestS55M1604StopNodeFreezesWinnerNoticeCutoffBeforeRelease(t *testing.T) {
	for _, tc := range []struct {
		name              string
		preStoppedUnverif bool
	}{
		{"活跃卡停机释放前冻结告警截止时刻", false},
		{"未核实停机卡二次复核升级前冻结告警截止时刻", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPoolTestEnv(t)
			ctx := t.Context()
			t0 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
			cur := t0
			e.svc.SetNowFunc(func() time.Time { return cur })

			seedAccountAndColabNode(t, e.store, "acc-m1604", "n-m1604", 100, 1.96, t0.Add(-time.Hour).Format(time.RFC3339), "")
			if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-m1604' WHERE id='n-m1604'`); err != nil {
				t.Fatal(err)
			}
			if tc.preStoppedUnverif {
				if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=0, stopped_at='' WHERE id='n-m1604'`); err != nil {
					t.Fatal(err)
				}
			}

			// 停机释放前已有的旧告警。
			s53SeedWinnerNotice(t, e, "aud-m1604-old", "acc-m1604", "ep-m1604", t0.Add(-time.Minute))

			e.svc.operator = &s55ReleaseHookOperator{
				fakePoolOperator: e.op,
				onRelease: func(_ context.Context, _ ReleaseRuntimeRequest) (bool, error) {
					// 模拟云端 ReleaseRuntime 外联耗时期间，同端点复用新落库未定位告警。
					cur = t0.Add(3 * time.Second)
					s53SeedWinnerNotice(t, e, "aud-m1604-during", "acc-m1604", "ep-m1604", cur)
					cur = t0.Add(6 * time.Second)
					return true, nil
				},
			}

			if _, err := e.svc.StopNode(ctx, "n-m1604", StopNodeRequest{Force: true}, "admin"); err != nil {
				t.Fatalf("StopNode 执行失败：%v", err)
			}
			if !s53Acked(t, e, "aud-m1604-old") {
				t.Fatal("停机释放前已存在的同端点旧告警应被关闭")
			}
			if s53Acked(t, e, "aud-m1604-during") {
				t.Fatal("ReleaseRuntime 外联耗时期间新产生的同端点告警被滞后 now 误关")
			}
			var stoppedAt string
			if err := e.store.SQL.QueryRowContext(ctx, `SELECT stopped_at FROM pool_nodes WHERE id='n-m1604'`).Scan(&stoppedAt); err != nil {
				t.Fatal(err)
			}
			if want := t0.Add(6 * time.Second).Format("2006-01-02T15:04:05Z"); stoppedAt != want {
				t.Fatalf("stopped_at 应保持外联完成后的落库时刻 %s，实得 %s", want, stoppedAt)
			}
		})
	}
}
