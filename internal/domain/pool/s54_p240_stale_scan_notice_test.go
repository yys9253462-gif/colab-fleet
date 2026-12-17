package pool

import (
	"context"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54P240StaleSlowScanVerifiesActiveNodeAndFreezesNoticeCutoff 验证：
// 1）慢扫描在途期间并发强制删除本地活跃卡后，落库写事务必须实查库中是否仍存在该端点活跃云卡，
//
//	不再凭扫描前陈旧内存 before.status 误关该端点任何未定位胜卡告警；
//
// 2）即使库中仍存在活跃卡（或执行复活/新纳管），写事务内关闭未定位胜卡告警的截止时刻
//
//	必须冻结在云端读取发起前（scanObservedAt），绝不使用滞后 itemNow 误关扫描在途新告警。
func TestS54P240StaleSlowScanVerifiesActiveNodeAndFreezesNoticeCutoff(t *testing.T) {
	t.Run("扫描在途并发强删本地活跃卡后绝不凭陈旧内存误关旧告警与新告警", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		cur := time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return cur })

		seedAccountAndColabNode(t, e.store, "acc-p240-del", "n-p240-del", 100, 1.96, cur.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='m-s-p240-del' WHERE id='n-p240-del'`); err != nil {
			t.Fatal(err)
		}
		// 扫描前已有旧告警。
		s53SeedWinnerNotice(t, e, "aud-p240-old", "acc-p240-del", "m-s-p240-del", cur.Add(-2*time.Minute))

		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(ctx context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				// 模拟远端扫描耗时 10 秒期间：本地节点被并发强制删除，同时产生同端点新告警。
				cur = cur.Add(5 * time.Second)
				if err := e.svc.ForceDeleteNode(ctx, "n-p240-del", "admin"); err != nil {
					t.Fatalf("并发强制删除节点失败：%v", err)
				}
				s53SeedWinnerNotice(t, e, "aud-p240-during", "acc-p240-del", "m-s-p240-del", cur)
				cur = cur.Add(5 * time.Second)
				return []RemoteAssignment{
					{ColabEndpoint: "m-s-p240-del", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
				}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}, nil
			},
		}

		if _, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-p240-del"}, "admin"); err != nil {
			t.Fatalf("游离扫描失败：%v", err)
		}
		if s53Acked(t, e, "aud-p240-old") {
			t.Fatal("本地活跃节点已被并发删除，慢扫描仍凭陈旧内存状态误关了旧未定位告警")
		}
		if s53Acked(t, e, "aud-p240-during") {
			t.Fatal("本地活跃节点已被并发删除，慢扫描仍误关了扫描在途新产生的未定位告警")
		}
	})

	t.Run("既有活跃老卡与复活及新纳管均以扫描发起时刻为截止不误关在途新告警", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		cur := time.Date(2026, 12, 17, 14, 30, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return cur })

		seedAccountAndColabNode(t, e.store, "acc-p240-live", "n-p240-live", 100, 1.96, cur.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='m-s-p240-live' WHERE id='n-p240-live'`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
			VALUES ('n-p240-revive','待复核卡','colab','acc-p240-live','T4-16GB',16,1.96,'stopped',0,'m-s-p240-revive','live',?,?,?)`,
			cur.Add(-time.Hour).Format(time.RFC3339), cur.Add(-time.Hour).Format(time.RFC3339), cur.Add(-time.Hour).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}

		// 扫描前三条端点各自已有旧告警。
		s53SeedWinnerNotice(t, e, "aud-live-before", "acc-p240-live", "m-s-p240-live", cur.Add(-time.Minute))
		s53SeedWinnerNotice(t, e, "aud-revive-before", "acc-p240-live", "m-s-p240-revive", cur.Add(-time.Minute))
		s53SeedWinnerNotice(t, e, "aud-adopt-before", "acc-p240-live", "m-s-p240-adopt", cur.Add(-time.Minute))

		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				// 扫描耗时间隔内产生晚于 scanObservedAt 的新告警。
				cur = cur.Add(5 * time.Second)
				s53SeedWinnerNotice(t, e, "aud-live-during", "acc-p240-live", "m-s-p240-live", cur)
				s53SeedWinnerNotice(t, e, "aud-revive-during", "acc-p240-live", "m-s-p240-revive", cur)
				s53SeedWinnerNotice(t, e, "aud-adopt-during", "acc-p240-live", "m-s-p240-adopt", cur)
				cur = cur.Add(5 * time.Second)
				return []RemoteAssignment{
					{ColabEndpoint: "m-s-p240-live", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
					{ColabEndpoint: "m-s-p240-revive", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
					{ColabEndpoint: "m-s-p240-adopt", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96},
				}, &colab.CCUInfo{AssignmentsCount: 3, ConsumptionRateHourly: 5.88}, nil
			},
		}

		if _, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-p240-live"}, "admin"); err != nil {
			t.Fatalf("游离扫描失败：%v", err)
		}
		for _, id := range []string{"aud-live-before", "aud-revive-before", "aud-adopt-before"} {
			if !s53Acked(t, e, id) {
				t.Fatalf("扫描发起前已存在的旧告警 %s 应被正常关闭", id)
			}
		}
		for _, id := range []string{"aud-live-during", "aud-revive-during", "aud-adopt-during"} {
			if s53Acked(t, e, id) {
				t.Fatalf("扫描在途期间新产生的告警 %s 不得被慢扫描的滞后 itemNow 误关", id)
			}
		}
	})
}
