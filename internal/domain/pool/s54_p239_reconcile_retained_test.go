package pool

import (
	"testing"
	"time"
)

// TestS54P239ReconcileRetainedStoppedNodeNeverClosesNewWinnerNotice 验证：
// 1）清理 72 小时已确认停机留痕记录时零次访问云端，绝不关闭同端点后续复用产生的新未定位胜卡告警；
// 2）真正发起云端核对（转入 72 小时停机护账窗）时，截止时刻冻结在核对发起前，
//
//	正常关闭核对前的旧告警，绝不误关核对在途期间新产生的同端点告警。
func TestS54P239ReconcileRetainedStoppedNodeNeverClosesNewWinnerNotice(t *testing.T) {
	t.Run("清理昨日72小时已停留痕零云端请求绝不误关今日复用端点新告警", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
		yesterday := now.Add(-24 * time.Hour)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-p239", "node-yesterday", 100, 1.96, yesterday.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes
			SET status='stopped', verified_stopped=1, stopped_at=?, colab_endpoint='m-s-reused-239'
			WHERE id='node-yesterday'`, yesterday.Format("2006-01-02T15:04:05Z")); err != nil {
			t.Fatal(err)
		}
		// 今日同账号复用同一端点产生新未定位胜卡告警（仍在云端计费）。
		s53SeedWinnerNotice(t, e, "aud-today-reused", "acc-p239", "m-s-reused-239", now.Add(-5*time.Minute))

		cloudCalls := 0
		e.svc.operator = &reconcileOperator{
			fakePoolOperator: *e.op,
			check: func(string, string) (bool, error) {
				cloudCalls++
				return true, nil
			},
		}

		res, err := e.svc.ReconcileNode(ctx, "node-yesterday", "admin")
		if err != nil {
			t.Fatalf("清理 72h 已确认停机留痕失败：%v", err)
		}
		if !res.Removed || cloudCalls != 0 {
			t.Fatalf("期望零云端请求并清理留痕，实际 removed=%v cloudCalls=%d", res.Removed, cloudCalls)
		}
		if s53Acked(t, e, "aud-today-reused") {
			t.Fatal("清理昨日 72h 留痕卡发云端请求 0 次，却误关了今日同端点复用产生的新未定位胜卡告警")
		}
	})

	t.Run("活跃卡云端核对冻结发起时刻不误关核对在途新告警", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		cur := time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return cur })

		seedAccountAndColabNode(t, e.store, "acc-p239-live", "node-live-239", 100, 1.96, cur.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='m-s-live-239' WHERE id='node-live-239'`); err != nil {
			t.Fatal(err)
		}
		// 核对开始前已存在的旧告警。
		s53SeedWinnerNotice(t, e, "aud-before-check", "acc-p239-live", "m-s-live-239", cur.Add(-10*time.Minute))

		e.svc.operator = &reconcileOperator{
			fakePoolOperator: *e.op,
			check: func(string, string) (bool, error) {
				// 模拟云端核对耗时 5 秒期间，同端点复用产生了一条新告警。
				cur = cur.Add(5 * time.Second)
				s53SeedWinnerNotice(t, e, "aud-during-check", "acc-p239-live", "m-s-live-239", cur.Add(-time.Second))
				return true, nil
			},
		}

		res, err := e.svc.ReconcileNode(ctx, "node-live-239", "admin")
		if err != nil || !res.Removed {
			t.Fatalf("单卡核对失败：res=%+v err=%v", res, err)
		}
		if !s53Acked(t, e, "aud-before-check") {
			t.Fatal("核对发起前已存在的同端点旧告警应被关闭")
		}
		if s53Acked(t, e, "aud-during-check") {
			t.Fatal("核对在途期间新产生的同端点告警不应被本次滞后核对误关")
		}
	})
}
