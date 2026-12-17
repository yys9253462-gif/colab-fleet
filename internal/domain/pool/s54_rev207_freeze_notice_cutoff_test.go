package pool

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type rev207KeepAliveOperator struct {
	*fakePoolOperator
	onPing func(ctx context.Context, req KeepAliveRequest) (KeepAliveResult, error)
}

func (o *rev207KeepAliveOperator) PingKeepAlive(ctx context.Context, req KeepAliveRequest) (KeepAliveResult, error) {
	if o.onPing != nil {
		return o.onPing(ctx, req)
	}
	return o.fakePoolOperator.PingKeepAlive(ctx, req)
}

// TestS54REV207VanishedAndKeepAliveFreezeNoticeCutoffBeforeCloudProbe 验证：
// 1）游离扫描离线二次复核（批量整账与逐端点）使用云端扫描前冻结的 scanObservedAt 关闭告警，
//
//	绝不误关外联核验在途期间同端点复用产生的新告警，同时停机时刻 stopped_at 仍用落库当前时刻；
//
// 2）独立调用 markVanishedCloudNodes 在外联核验前冻结截止时刻；
// 3）保活探测 PingKeepAlive 返回 SessionGone 时，以探针发起前冻结的 probeStarted 为告警截止时刻，
//
//	绝不误关探针耗时期间新产生的同端点未定位胜卡告警。
func TestS54REV207VanishedAndKeepAliveFreezeNoticeCutoffBeforeCloudProbe(t *testing.T) {
	t.Run("扫描离线批量复核冻结scanObservedAt不误关在途新告警", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 23, 0, 0, 0, time.UTC)
		cur := t0
		e.svc.SetNowFunc(func() time.Time { return cur })

		seedAccountAndColabNode(t, e.store, "acc-rev207-scan", "n-stay-207", 100, 1.96, t0.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-stay-207' WHERE id='n-stay-207'`); err != nil {
			t.Fatal(err)
		}
		seedO05Card(t, e, "acc-rev207-scan", "n-gone-1", "ep-gone-1", t0.Add(-time.Hour))
		seedO05Card(t, e, "acc-rev207-scan", "n-gone-2", "ep-gone-2", t0.Add(-time.Hour))

		// 扫描发起前已有的旧告警。
		s53SeedWinnerNotice(t, e, "aud-vanish-old", "acc-rev207-scan", "ep-gone-1", t0.Add(-5*time.Minute))

		var calls atomic.Int32
		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				n := calls.Add(1)
				if n == 2 {
					// 二次离线复核外联耗时期间产生同端点新告警。
					cur = t0.Add(3 * time.Second)
					s53SeedWinnerNotice(t, e, "aud-vanish-during", "acc-rev207-scan", "ep-gone-1", cur)
					cur = t0.Add(5 * time.Second)
				}
				return []RemoteAssignment{
					{ColabEndpoint: "ep-stay-207", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
				}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
			},
		}

		if _, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-rev207-scan"}, "admin"); err != nil {
			t.Fatal(err)
		}
		if !s53Acked(t, e, "aud-vanish-old") {
			t.Fatal("扫描发起前已存在的离线端点旧告警应被关闭")
		}
		if s53Acked(t, e, "aud-vanish-during") {
			t.Fatal("扫描离线复核外联在途期间新产生的同端点告警被滞后 now 误关")
		}
		var stoppedAt string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT stopped_at FROM pool_nodes WHERE id='n-gone-1'`).Scan(&stoppedAt); err != nil {
			t.Fatal(err)
		}
		if want := t0.Add(5 * time.Second).Format("2006-01-02T15:04:05Z"); stoppedAt != want {
			t.Fatalf("停机时刻 stopped_at 仍应采用落库当前时刻 %s，实得 %s", want, stoppedAt)
		}
	})

	t.Run("独立调用markVanishedCloudNodes外联前冻结告警截止时刻", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 23, 10, 0, 0, time.UTC)
		cur := t0
		e.svc.SetNowFunc(func() time.Time { return cur })

		seedAccountAndColabNode(t, e.store, "acc-rev207-dir", "n-dir-207", 100, 1.96, t0.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-dir-207' WHERE id='n-dir-207'`); err != nil {
			t.Fatal(err)
		}
		s53SeedWinnerNotice(t, e, "aud-dir-old", "acc-rev207-dir", "ep-dir-207", t0.Add(-time.Minute))

		e.svc.operator = &reconcileOperator{
			fakePoolOperator: *e.op,
			check: func(_, _ string) (bool, error) {
				cur = t0.Add(4 * time.Second)
				s53SeedWinnerNotice(t, e, "aud-dir-during", "acc-rev207-dir", "ep-dir-207", cur)
				cur = t0.Add(6 * time.Second)
				return true, nil
			},
		}
		candidates, err := e.svc.scanCandidates(ctx, "acc-rev207-dir", "live")
		if err != nil {
			t.Fatal(err)
		}
		if err := e.svc.markVanishedCloudNodes(ctx, "acc-rev207-dir", "live", candidates, map[string]bool{}, "admin"); err != nil {
			t.Fatal(err)
		}
		if !s53Acked(t, e, "aud-dir-old") {
			t.Fatal("核验前已有的旧告警应被关闭")
		}
		if s53Acked(t, e, "aud-dir-during") {
			t.Fatal("ConfirmRuntimeAbsent 外联期间新产生的同端点告警被误关")
		}
		var stoppedAt string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT stopped_at FROM pool_nodes WHERE id='n-dir-207'`).Scan(&stoppedAt); err != nil {
			t.Fatal(err)
		}
		if want := t0.Add(6 * time.Second).Format("2006-01-02T15:04:05Z"); stoppedAt != want {
			t.Fatalf("独立调用 markVanishedCloudNodes 停机时刻 stopped_at 应采用外联后落库时刻 %s，实得 %s", want, stoppedAt)
		}
	})

	t.Run("保活探测SessionGone冻结探针发起前时刻不误关在途新告警", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 23, 20, 0, 0, time.UTC)
		cur := t0
		e.svc.SetNowFunc(func() time.Time { return cur })

		seedAccountAndColabNode(t, e.store, "acc-rev207-ka", "n-ka-207", 100, 1.96, t0.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-ka-207' WHERE id='n-ka-207'`); err != nil {
			t.Fatal(err)
		}
		s53SeedWinnerNotice(t, e, "aud-ka-old", "acc-rev207-ka", "ep-ka-207", t0.Add(-time.Minute))

		e.svc.operator = &rev207KeepAliveOperator{
			fakePoolOperator: e.op,
			onPing: func(_ context.Context, _ KeepAliveRequest) (KeepAliveResult, error) {
				// 探针耗时期间同端点新产生告警。
				cur = t0.Add(3 * time.Second)
				s53SeedWinnerNotice(t, e, "aud-ka-during", "acc-rev207-ka", "ep-ka-207", cur)
				cur = t0.Add(5 * time.Second)
				return KeepAliveResult{SessionGone: true}, nil
			},
		}

		hb, err := e.svc.HeartbeatNode(ctx, "n-ka-207", "admin")
		if err != nil || !hb.SessionGone {
			t.Fatalf("保活回收失败：hb=%+v err=%v", hb, err)
		}
		if !s53Acked(t, e, "aud-ka-old") {
			t.Fatal("保活探针发起前已有的旧告警应被关闭")
		}
		if s53Acked(t, e, "aud-ka-during") {
			t.Fatal("保活探针外联在途期间新产生的同端点告警被滞后 now 误关")
		}
		var stoppedAt string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT stopped_at FROM pool_nodes WHERE id='n-ka-207'`).Scan(&stoppedAt); err != nil {
			t.Fatal(err)
		}
		if want := t0.Add(5 * time.Second).Format(time.RFC3339); stoppedAt != want {
			t.Fatalf("保活回收 stopped_at 应保持当前落库时刻 %s，实得 %s", want, stoppedAt)
		}
	})
}

// TestS55X701MarkVanishedSeparatesNoticeCutoffAndStoppedAt 验证 X7-01（S55-P2-81）：
// 独立调用 markVanishedCloudNodes 必须同时满足：
// 1）未定位胜卡告警核销截止冻结在外联前时刻 t0（不误关外联在途新告警）；
// 2）pool_nodes.stopped_at 与 pool.node_vanished 审计时间均推进至外联完成后落库时刻 t0+6s。
func TestS55X701MarkVanishedSeparatesNoticeCutoffAndStoppedAt(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	t0 := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC)
	cur := t0
	e.svc.SetNowFunc(func() time.Time { return cur })

	seedAccountAndColabNode(t, e.store, "acc-x701", "n-x701", 100, 1.96, t0.Add(-time.Hour).Format(time.RFC3339), "")
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-x701' WHERE id='n-x701'`); err != nil {
		t.Fatal(err)
	}
	s53SeedWinnerNotice(t, e, "aud-x701-old", "acc-x701", "ep-x701", t0.Add(-time.Minute))

	e.svc.operator = &reconcileOperator{
		fakePoolOperator: *e.op,
		check: func(_, _ string) (bool, error) {
			cur = t0.Add(4 * time.Second)
			s53SeedWinnerNotice(t, e, "aud-x701-during", "acc-x701", "ep-x701", cur)
			cur = t0.Add(6 * time.Second)
			return true, nil
		},
	}
	candidates, err := e.svc.scanCandidates(ctx, "acc-x701", "live")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.markVanishedCloudNodes(ctx, "acc-x701", "live", candidates, map[string]bool{}, "admin"); err != nil {
		t.Fatal(err)
	}
	if !s53Acked(t, e, "aud-x701-old") || s53Acked(t, e, "aud-x701-during") {
		t.Fatalf("告警核销未遵守外联前冻结截止：old=%v during=%v", s53Acked(t, e, "aud-x701-old"), s53Acked(t, e, "aud-x701-during"))
	}
	wantStopped := t0.Add(6 * time.Second).Format("2006-01-02T15:04:05Z")
	var stoppedAt, auditCreated string
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT stopped_at FROM pool_nodes WHERE id='n-x701'`).Scan(&stoppedAt); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT created_at FROM audit_logs WHERE action='pool.node_vanished' AND resource='n-x701'`).Scan(&auditCreated); err != nil {
		t.Fatal(err)
	}
	if stoppedAt != wantStopped || auditCreated != wantStopped {
		t.Fatalf("停机落库时刻与审计时刻应推进至外联后时刻 %s，实得 stopped_at=%s audit_created=%s", wantStopped, stoppedAt, auditCreated)
	}
}
