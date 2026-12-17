package pool

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54S53P232StaleScanNeverRecreatesAfterStopAndClear 验证：
// 1）慢扫描在途期间同端点被纳管、停机结算并手动物理清除（ClearStoppedNodes / DeleteNode / ReconcileNode）后，
//
//	即使 pool_nodes 已无停机留痕行，慢扫描仍绝不重建节点或造成二次扣账；
//
// 2）停机留痕被物理清除后，72 小时旧端点复用防污染卫兵（hasStoppedEndpointAtOrAfter）仍能凭持久化停机审计
//
//	拦截早于停机时刻的旧会话开卡时间；
//
// 3）同一轮扫描自身先标停一张已消失旧卡时，不会误阻断本轮自身的库存观测与同账号另一张新卡纳管。
func TestS54S53P232StaleScanNeverRecreatesAfterStopAndClear(t *testing.T) {
	for _, clearMethod := range []string{"clear_stopped", "delete_node", "reconcile_delete"} {
		t.Run("慢扫描在途停机并通过"+clearMethod+"清除后不重建不重扣", func(t *testing.T) {
			e := newPoolTestEnv(t)
			ctx := t.Context()
			cur := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
			e.svc.SetNowFunc(func() time.Time { return cur })

			seedAccountAndColabNode(t, e.store, "acc-p232", "n-base", 100, 1.96, cur.Add(-2*time.Hour).Format(time.RFC3339), "")
			if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='n-base'`); err != nil {
				t.Fatal(err)
			}

			var balAfterStop float64
			var ledgerAfterStop int
			e.svc.operator = &p1A06SlowScanOperator{
				fakePoolOperator: e.op,
				beforeReturn: func() {
					// 模拟慢扫描耗时期间：另一轮扫描先纳管 ep-p232-gone，随后管理员释放停机并立刻手动清除停机留痕。
					created := cur.Add(-time.Hour).Format("2006-01-02T15:04:05Z")
					if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
						(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
						VALUES ('node-in-flight','期间纳管卡','colab','acc-p232','L4-24GB',24,4.82,'running',0,'ep-p232-gone','live',?,?,?)`,
						created, created, created); err != nil {
						t.Fatal(err)
					}
					cur = cur.Add(2 * time.Second)
					if _, err := e.svc.StopNode(ctx, "node-in-flight", StopNodeRequest{Force: true}, "admin"); err != nil {
						t.Fatalf("停机失败：%v", err)
					}
					if err := e.store.SQL.QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id='acc-p232'`).Scan(&balAfterStop); err != nil {
						t.Fatal(err)
					}
					if err := e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM ledger_records WHERE account_id='acc-p232'`).Scan(&ledgerAfterStop); err != nil {
						t.Fatal(err)
					}
					switch clearMethod {
					case "clear_stopped":
						if res, err := e.svc.ClearStoppedNodes(ctx, []string{"node-in-flight"}, "admin"); err != nil || res.Removed != 1 {
							t.Fatalf("ClearStoppedNodes 失败：res=%+v err=%v", res, err)
						}
					case "delete_node":
						if err := e.svc.DeleteNode(ctx, "node-in-flight", "admin"); err != nil {
							t.Fatalf("DeleteNode 失败：%v", err)
						}
					case "reconcile_delete":
						if res, err := e.svc.ReconcileNode(ctx, "node-in-flight", "admin"); err != nil || !res.Removed {
							t.Fatalf("ReconcileNode 清理失败：res=%+v err=%v", res, err)
						}
					}
					cur = cur.Add(2 * time.Second)
				},
			}
			e.op.orphans["acc-p232"] = []RemoteAssignment{
				{ColabEndpoint: "ep-p232-gone", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82},
			}

			out, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-p232"}, "admin")
			if err != nil {
				t.Fatalf("慢扫描执行失败：%v", err)
			}
			var count int
			if err := e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE colab_endpoint='ep-p232-gone'`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 0 || out.OrphansFound != 0 {
				t.Fatalf("通过 %s 清除停机留痕后，慢扫描仍重建了已停机节点：count=%d orphansFound=%d", clearMethod, count, out.OrphansFound)
			}

			// 账本与余额保持停机一次结算不变，绝不发生二次扣减。
			var balNow float64
			var ledgerNow int
			if err := e.store.SQL.QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id='acc-p232'`).Scan(&balNow); err != nil {
				t.Fatal(err)
			}
			if err := e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM ledger_records WHERE account_id='acc-p232'`).Scan(&ledgerNow); err != nil {
				t.Fatal(err)
			}
			if balNow != balAfterStop || ledgerNow != ledgerAfterStop {
				t.Fatalf("慢扫描影响了已结算账本：bal %.4f->%.4f ledger %d->%d", balAfterStop, balNow, ledgerAfterStop, ledgerNow)
			}
		})
	}

	t.Run("清除停机留痕后旧端点历史开卡时间仍受防污染卫兵拦截", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t1 := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)
		cur := t1
		e.svc.SetNowFunc(func() time.Time { return cur })

		seedAccountAndColabNode(t, e.store, "acc-p232-reuse", "n-reuse-old", 100, 4.82, t1.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-p232-reuse' WHERE id='n-reuse-old'`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.StopNode(ctx, "n-reuse-old", StopNodeRequest{Force: true}, "admin"); err != nil {
			t.Fatal(err)
		}
		if res, err := e.svc.ClearStoppedNodes(ctx, []string{"n-reuse-old"}, "admin"); err != nil || res.Removed != 1 {
			t.Fatalf("清除停机留痕失败：res=%+v err=%v", res, err)
		}

		// 5 分钟后同端点复用产生新扫描，但云端历史开卡时间误报为停机前的旧会话时间。
		cur = t1.Add(5 * time.Minute)
		staleCreated := t1.Add(-30 * time.Minute).Format(time.RFC3339)
		e.op.orphans["acc-p232-reuse"] = []RemoteAssignment{
			{ColabEndpoint: "ep-p232-reuse", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82, CreatedAt: staleCreated},
		}
		out, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-p232-reuse"}, "admin")
		if err != nil || out.OrphansFound != 1 {
			t.Fatalf("后续新轮次扫描应正常纳管复用端点新卡：out=%+v err=%v", out, err)
		}
		var newID, createdAt string
		var runtimeStarted *string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT id, created_at, runtime_started_at FROM pool_nodes WHERE colab_endpoint='ep-p232-reuse'`).Scan(&newID, &createdAt, &runtimeStarted); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(newID, "node-orphan-") || createdAt == staleCreated || runtimeStarted != nil {
			t.Fatalf("清除留痕后旧会话开卡时间污染了新卡：id=%s created_at=%s runtime_started_at=%v", newID, createdAt, runtimeStarted)
		}
	})

	t.Run("同轮扫描先标停已消失旧卡不阻断本轮库存观测与同账号新卡纳管", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 17, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-p232-mix", "n-mix-gone", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-mix-gone' WHERE id='n-mix-gone'`); err != nil {
			t.Fatal(err)
		}
		e.svc.operator = &a45InventoryOperator{
			fakePoolOperator: e.op,
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				// 旧卡 ep-mix-gone 已消失，但同账号有一张新卡 ep-mix-new，且官方计数报 2 台（1 台未定位）。
				return []RemoteAssignment{
					{ColabEndpoint: "ep-mix-new", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82},
				}, &colab.CCUInfo{AssignmentsCount: 2, ConsumptionRateHourly: 9.64}, nil
			},
			onConfirmAbsent: func(_ context.Context, _, ep string) (bool, error) {
				return ep == "ep-mix-gone", nil
			},
		}

		out, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-p232-mix"}, "admin")
		if err != nil {
			t.Fatalf("混合扫描失败：%v", err)
		}
		if out.OrphansFound != 1 {
			t.Fatalf("同轮扫描自身标停旧卡不应阻断本轮新卡纳管，实得 OrphansFound=%d", out.OrphansFound)
		}
		var obsRaw string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(inventory_observation, '') FROM accounts WHERE id='acc-p232-mix'`).Scan(&obsRaw); err != nil {
			t.Fatal(err)
		}
		obs := ReadInventoryObservation(obsRaw)
		if obs.Count != 2 || obs.Unlocated != 1 {
			t.Fatalf("同轮扫描自身标停旧卡不应阻断本轮库存观测写入，实得=%+v raw=%s", obs, obsRaw)
		}
	})
}
