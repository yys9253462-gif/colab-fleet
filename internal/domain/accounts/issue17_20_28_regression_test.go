// 本文件为议题 #17（账号列表/详情/显卡池/账本四端同源续航）、议题 #20（常规同步保留实测物理显存）
// 与议题 #28（72 小时对账窗内单删/批清已确认停机节点不丢失延迟实扣归因证据）的真实跨包服务回归测试。
package accounts

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestIssue17_AccountsListDetailPoolLedgerRunwayParity(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC)
	obs4hAgo := now.Add(-4 * time.Hour).Format(time.RFC3339)
	start10mAgo := now.Add(-10 * time.Minute).Format(time.RFC3339)
	nowISO := now.Format(time.RFC3339)

	accSvc, store, vault, eventBus := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	poolSvc := pool.NewService(store, vault, eventBus, nil, core.ModeLive, nil)
	poolSvc.SetNowFunc(func() time.Time { return now })
	ledgerSvc := ledger.NewService(store, vault, core.Settings{Mode: core.ModeLive})
	ledgerSvc.SetNowFunc(func() time.Time { return now })

	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted,
			last_cu_observed_at, last_cu_observed_balance, last_cu_official_snapshot, burn_rate_per_hour, created_at, updated_at)
		VALUES ('acc-17-sync', '同源续航号', 'sync17@example.invalid', 'pro', 'compute', 'active',
			5.0, 5.0, ?, 5.0, '{"current_balance":5.0,"observed_stop_ids":[]}', 2.73, ?, ?)`,
		obs4hAgo, obs4hAgo, nowISO); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at, runtime_started_at)
		VALUES ('node-race-17-parity', 'L4刚开10m', 'colab', 'acc-17-sync', 'L4-24GB', 22.49, 2.73, 'running',
			'ep-17-parity', 'live', 0, ?, ?, ?, ?)`,
		nowISO, start10mAgo, nowISO, start10mAgo); err != nil {
		t.Fatal(err)
	}

	// 1. 账号列表
	listOut, err := accSvc.ListAccounts(ctx)
	if err != nil || len(listOut.Items) != 1 {
		t.Fatalf("ListAccounts 失败：len=%d err=%v", len(listOut.Items), err)
	}
	// 2. 账号详情
	detailOut, err := accSvc.GetAccount(ctx, "acc-17-sync")
	if err != nil {
		t.Fatalf("GetAccount 失败：%v", err)
	}
	// 3. 显卡池列表与节点详情
	nodes, _, err := poolSvc.ListNodes(ctx, "", "")
	if err != nil || len(nodes) != 1 {
		t.Fatalf("ListNodes 失败：len=%d err=%v", len(nodes), err)
	}
	nodeDetail, err := poolSvc.GetNode(ctx, "node-race-17-parity")
	if err != nil {
		t.Fatalf("GetNode 失败：%v", err)
	}
	// 4. 账本汇总
	sumOut, err := ledgerSvc.GetSummary(ctx, "live", 7)
	if err != nil {
		t.Fatalf("GetSummary 失败：%v", err)
	}

	checkRunway := func(label string, got *float64) {
		t.Helper()
		if got == nil || *got != 1.7 {
			t.Fatalf("%s 续航必须为 1.7h（精确约 1.665h，严禁退化为 0h），实际=%+v", label, got)
		}
	}
	checkRunway("账号列表.CurrentRunwayHours", listOut.Items[0].CurrentRunwayHours)
	checkRunway("账号列表.MinActiveAccountRunwayHours", listOut.MinActiveAccountRunwayHours)
	checkRunway("账号详情.CurrentRunwayHours", detailOut.CurrentRunwayHours)
	checkRunway("显卡池列表.EstimatedRunwayHours", nodes[0].EstimatedRunwayHours)
	checkRunway("显卡池详情.EstimatedRunwayHours", nodeDetail.EstimatedRunwayHours)
	checkRunway("账本汇总.EstimatedRunwayHours", sumOut.EstimatedRunwayHours)

	// 追加一张观测后才发现、起点不明的游离卡：账号列表与账号详情均应一致返回 nil（明确未知）。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at, runtime_started_at)
		VALUES ('node-orphan-17-gap', '游离不明起点卡', 'colab', 'acc-17-sync', 'T4-16GB', 16.0, 1.5, 'running',
			'ep-17-gap', 'live', 0, ?, ?, ?, NULL)`,
		nowISO, start10mAgo, nowISO); err != nil {
		t.Fatal(err)
	}
	listGap, err := accSvc.ListAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	detailGap, err := accSvc.GetAccount(ctx, "acc-17-sync")
	if err != nil {
		t.Fatal(err)
	}
	if listGap.Items[0].CurrentRunwayHours != nil || detailGap.CurrentRunwayHours != nil {
		t.Fatalf("含观测后新发现起点不明卡时，列表与详情续航均应明确为 nil，实际 list=%+v detail=%+v",
			listGap.Items[0].CurrentRunwayHours, detailGap.CurrentRunwayHours)
	}
}

func TestIssue20_AccountSyncPreservesObservedVRAM(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			_ = json.NewEncoder(w).Encode(map[string]any{"currentBalance": 20.0, "consumptionRateHourly": 2.73, "assignmentsCount": 1})
		case "/tun/m/assignments":
			_, _ = w.Write([]byte(`{"assignments":[{"accelerator":"L4","endpoint":"ep-i20-l4","variant":1}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	svc, store, _, _ := newTestEnv(t, core.ModeLive,
		WithClock(func() time.Time { return now }),
		WithColabClientFactory(func(string) (ColabAPI, error) {
			return colab.NewClient(colab.ClientOptions{BaseURL: upstream.URL, HTTPClient: upstream.Client()})
		}),
	)

	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "显存保真号", Email: "vram20@example.invalid", Role: "compute",
		CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": now.Add(time.Hour).Format(time.RFC3339)},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}

	// 1. 首次常规同步：写入名义规格显存 24.0 GB。
	snap1, err := svc.SyncAccount(ctx, acc.ID, "test")
	if err != nil || len(snap1.SyncedNodes) != 1 || snap1.SyncedNodes[0].VRAMTotalGB != 24.0 {
		t.Fatalf("首次同步应写入 L4 名义容量 24.0 GB，实际=%+v err=%v", snap1, err)
	}
	nodeID := snap1.SyncedNodes[0].ID

	// 2. 模拟远端探针/部署遥测回写实测物理显存 22.49 GB（vram_used_observed=TRUE）。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_total_gb = 22.49, vram_used_gb = 18.2, vram_used_observed = TRUE WHERE id = ?`, nodeID); err != nil {
		t.Fatal(err)
	}

	// 3. 再次执行常规账号同步：云端返回 L4（名义 24.0 GB），绝不得覆盖实测物理显存 22.49 GB！
	now = now.Add(5 * time.Minute)
	snap2, err := svc.SyncAccount(ctx, acc.ID, "test")
	if err != nil || len(snap2.SyncedNodes) != 1 {
		t.Fatalf("二次同步失败：%v", err)
	}
	if math.Abs(snap2.SyncedNodes[0].VRAMTotalGB-22.49) > 1e-4 {
		t.Fatalf("缺陷复现：常规账号同步把已实测显存 22.49 GB 倒退覆写为 %.2f GB", snap2.SyncedNodes[0].VRAMTotalGB)
	}

	// 4. 即使仅写入同型实测容量（vram_used_observed=FALSE），常规同卡型同步同样不得倒退回 24.0 GB。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_total_gb = 22.49, vram_used_observed = FALSE WHERE id = ?`, nodeID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	snap3, err := svc.SyncAccount(ctx, acc.ID, "test")
	if err != nil || math.Abs(snap3.SyncedNodes[0].VRAMTotalGB-22.49) > 1e-4 {
		t.Fatalf("同卡型常规同步不得覆写已有 22.49 GB 显存，实际=%.2f err=%v", snap3.SyncedNodes[0].VRAMTotalGB, err)
	}

	// 5. 当节点显存为空（<=0）时，常规同步仍正确补齐名义规格容量 24.0 GB。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_total_gb = 0, vram_used_observed = FALSE WHERE id = ?`, nodeID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	snap4, err := svc.SyncAccount(ctx, acc.ID, "test")
	if err != nil || snap4.SyncedNodes[0].VRAMTotalGB != 24.0 {
		t.Fatalf("节点无显存值时常规同步应补齐名义容量 24.0 GB，实际=%.2f err=%v", snap4.SyncedNodes[0].VRAMTotalGB, err)
	}
}

func TestIssue28_DeletedStoppedNodePreserves72hDelayedBillingAttribution(t *testing.T) {
	runDelayedCase := func(t *testing.T, action string, delayedDelta time.Duration, extraStoppedCard bool, zeroCUT4 bool) (consumed float64, adjustment float64, todaySum float64) {
		t.Helper()
		ctx := t.Context()
		tStart := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
		tStop := tStart.Add(time.Hour)              // 10:00 确认停机
		tObs1 := tStop.Add(5 * time.Minute)         // 10:05 官方余额 10，费率 0
		tDel := tStop.Add(6 * time.Minute)          // 10:06 用户删除/清空已确认停机节点
		tObs2 := tStop.Add(delayedDelta)            // 默认 10:15（15m 后）官方余额降到 9，费率 0
		curNow := tObs1

		upstream := &stagedSyncResponse{
			balance: 10.0,
			rate:    0.0,
			nodes:   nil,
		}
		accSvc, store, vault, eventBus := newTestEnv(
			t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		poolSvc := pool.NewService(store, vault, eventBus, nil, core.ModeLive, nil)
		poolSvc.SetNowFunc(func() time.Time { return curNow })
		ledgerSvc := ledger.NewService(store, vault, core.Settings{Mode: core.ModeLive})
		ledgerSvc.SetNowFunc(func() time.Time { return curNow })

		acc, err := accSvc.CreateAccount(ctx, AccountCreateInput{
			Alias: "延迟归因号-" + action, Email: "i28-" + action + "@example.invalid",
			Tier: "pro", Role: "compute", CUBalance: 10.0,
			CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": tStart.Add(96 * time.Hour).Format(time.RFC3339)},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		// T=10:05 同步建立基准余额观测：10.0 CU，费率 0。
		if _, err := accSvc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("建立基准观测失败：%v", err)
		}

		// 写入已确认停止的云端 L4（生命周期 09:00–10:00，费率 2.73 CU/h；零费率子例为 0 CU T4）。
		gpu := "L4-24GB"
		rate := 2.73
		zeroFlag := 0
		if zeroCUT4 {
			gpu = "T4-16GB"
			rate = 0
			zeroFlag = 1
		}
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, zero_cu_t4,
			status, verified_stopped, stopped_at, colab_endpoint, mode, last_heartbeat_at, created_at, updated_at, runtime_started_at
		) VALUES ('node-i28-main', '已确认停机L4', 'colab', ?, ?, 24.0, ?, ?,
			'stopped', 1, ?, 'ep-i28-main', 'live', ?, ?, ?, ?)`,
			acc.ID, gpu, rate, zeroFlag,
			tStop.Format(time.RFC3339), tStop.Format(time.RFC3339),
			tStart.Format(time.RFC3339), tStop.Format(time.RFC3339), tStart.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		if extraStoppedCard {
			if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, zero_cu_t4,
				status, verified_stopped, stopped_at, colab_endpoint, mode, last_heartbeat_at, created_at, updated_at, runtime_started_at
			) VALUES ('node-i28-second', '另一张已停机L4', 'colab', ?, 'L4-24GB', 24.0, 2.73, 0,
				'stopped', 1, ?, 'ep-i28-second', 'live', ?, ?, ?, ?)`,
				acc.ID,
				tStop.Add(-10*time.Minute).Format(time.RFC3339), tStop.Add(-10*time.Minute).Format(time.RFC3339),
				tStart.Add(-time.Hour).Format(time.RFC3339), tStop.Add(-10*time.Minute).Format(time.RFC3339), tStart.Add(-time.Hour).Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
		}

		// T=10:06 执行对照操作（保留 / 单删 / 批量清空）。
		curNow = tDel
		switch action {
		case "keep":
		case "delete_one":
			if err := poolSvc.DeleteNode(ctx, "node-i28-main", "admin"); err != nil {
				t.Fatalf("单节点删除失败：%v", err)
			}
			if extraStoppedCard {
				if err := poolSvc.DeleteNode(ctx, "node-i28-second", "admin"); err != nil {
					t.Fatalf("删除第二张停机卡失败：%v", err)
				}
			}
		case "clear_batch":
			ids := []string{"node-i28-main"}
			if extraStoppedCard {
				ids = append(ids, "node-i28-second")
			}
			res, err := poolSvc.ClearStoppedNodes(ctx, ids, "admin")
			if err != nil || res.Removed != len(ids) {
				t.Fatalf("批量清空停机节点失败：%+v err=%v", res, err)
			}
		}

		if action != "keep" {
			var remain int
			_ = store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=?`, acc.ID).Scan(&remain)
			if remain != 0 {
				t.Fatalf("删除/清空后显卡池列表不应再展示已停机节点，剩余=%d", remain)
			}
		}

		// T=tObs2 官方延迟出账 1 CU（余额 10 -> 9，费率 0）。
		curNow = tObs2
		upstream.balance = 9.0
		upstream.rate = 0.0
		if _, err := accSvc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("延迟实扣同步失败：%v", err)
		}

		state := readSyncedState(t, store, acc.ID)
		sum, err := ledgerSvc.GetSummary(ctx, "live", 7)
		if err != nil {
			t.Fatalf("GetSummary 失败：%v", err)
		}
		return state.charges, state.adjustments, sum.TodayConsumedCU
	}

	// A 对照（保留节点）、B 单删、C 批清：三者结果必须完全一致，延迟实扣 1.0 CU 准确归因并计入今日消费！
	cKeep, aKeep, sKeep := runDelayedCase(t, "keep", 15*time.Minute, false, false)
	cDel, aDel, sDel := runDelayedCase(t, "delete_one", 15*time.Minute, false, false)
	cClear, aClear, sClear := runDelayedCase(t, "clear_batch", 15*time.Minute, false, false)
	if cKeep != 1.0 || aKeep != 0 || sKeep != 1.0 {
		t.Fatalf("对照组（保留停机卡）结果异常：consumed=%.4f adj=%.4f today=%.4f", cKeep, aKeep, sKeep)
	}
	if cDel != cKeep || aDel != aKeep || sDel != sKeep {
		t.Fatalf("单节点删除后丢失延迟实扣归因：del=(%.4f,%.4f,%.4f) vs keep=(%.4f,%.4f,%.4f)",
			cDel, aDel, sDel, cKeep, aKeep, sKeep)
	}
	if cClear != cKeep || aClear != aKeep || sClear != sKeep {
		t.Fatalf("批量清空后丢失延迟实扣归因：clear=(%.4f,%.4f,%.4f) vs keep=(%.4f,%.4f,%.4f)",
			cClear, aClear, sClear, cKeep, aKeep, sKeep)
	}

	// D 超过 72 小时对账窗口：严禁归因，保守转入账号余额调整（cu_consumed=0, adj=-1）。
	cExpired, aExpired, sExpired := runDelayedCase(t, "delete_one", 73*time.Hour, false, false)
	if cExpired != 0 || aExpired != -1.0 || sExpired != 0 {
		t.Fatalf("超过 72 小时窗口后应保守落入余额调整，实际 consumed=%.4f adj=%.4f today=%.4f", cExpired, aExpired, sExpired)
	}

	// E 72 小时窗内多候选不明确：保守落入账号余额调整，绝不把未知调整盲目当官方消费。
	cAmbig, aAmbig, sAmbig := runDelayedCase(t, "clear_batch", 15*time.Minute, true, false)
	if cAmbig != 0 || aAmbig != -1.0 || sAmbig != 0 {
		t.Fatalf("多候选不明确时必须保守落入余额调整，实际 consumed=%.4f adj=%.4f today=%.4f", cAmbig, aAmbig, sAmbig)
	}

	// F 零费率 0 CU T4 删除后延迟余额下降：保守不归因，落入余额调整。
	cZero, aZero, sZero := runDelayedCase(t, "delete_one", 15*time.Minute, false, true)
	if cZero != 0 || aZero != -1.0 || sZero != 0 {
		t.Fatalf("已删零费率 0 CU T4 不得承接延迟扣费归因，实际 consumed=%.4f adj=%.4f today=%.4f", cZero, aZero, sZero)
	}
}
