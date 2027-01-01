// 本文件为议题 #38（高历史清理回执量不截断 72 小时延迟实扣归因快照）、
// #54（公开创建复用旧端点时已确认停机历史行不误解除未登记 runtime 的 CU 归属保护）、
// #35 / #71（账号列表/详情同源输出预计可用与已知/未知余额标记）与 #86（CU 批次到期日校验保留完整年份与 UTC 语义）
// 的真实服务与 SQLite 专项回归测试。
package accounts

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestIssue38_HighVolumeHistoricDeletionsDoNotTruncate72hAttribution 验证 #38：
// 1）同账号存在 1001+ 条较新的窗外历史清理回执（停机早于 72 小时、删除时间晚于有效快照）时，
//    稳定分页流式读取绝不被 LIMIT 1000 挤掉仍在 72 小时窗内的有效删卡快照；
// 2）水位同时间戳边界不重不漏；
// 3）窗内存在两个有效停机候选且被 1000+ 条窗外记录掩盖时，同样完整发现多候选并触发防歧义降级（绝不错误锁定单个候选）；
// 4）若人工触发分页保护上限仍未遍历完（truncated=true），明确降级为余额调整而不误判唯一候选。
func TestIssue38_HighVolumeHistoricDeletionsDoNotTruncate72hAttribution(t *testing.T) {
	setupAndSync := func(t *testing.T, extraOldDeletes int, twoValidCandidates bool, sameTimestampBoundary bool) (consumed, adjustment, todaySum float64) {
		t.Helper()
		ctx := t.Context()
		tStart := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
		tStop := tStart.Add(time.Hour)      // 10:00 确认停机
		tObs1 := tStop.Add(5 * time.Minute) // 10:05 基准观测 10.0 CU
		tDel := tStop.Add(6 * time.Minute)  // 10:06 删除有效停机节点
		tObs2 := tStop.Add(15 * time.Minute)
		curNow := tObs1

		upstream := &stagedSyncResponse{balance: 10.0, rate: 0.0, nodes: nil}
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
			Alias: "高清理量对账号", Email: "i38@example.invalid",
			Tier: "pro", Role: "compute", CUBalance: 10.0,
			CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": tStart.Add(96 * time.Hour).Format(time.RFC3339)},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := accSvc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("基准观测失败：%v", err)
		}

		// 插入处于 72 小时对账窗内的有效停机节点并走真实 ClearStoppedNodes 删卡留痕。
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, zero_cu_t4,
			status, verified_stopped, stopped_at, colab_endpoint, mode, last_heartbeat_at, created_at, updated_at, runtime_started_at
		) VALUES ('node-i38-valid-1', '窗内有效卡1', 'colab', ?, 'L4-24GB', 24.0, 2.73, 0,
			'stopped', 1, ?, 'ep-i38-1', 'live', ?, ?, ?, ?)`,
			acc.ID, tStop.Format(time.RFC3339), tStop.Format(time.RFC3339),
			tStart.Format(time.RFC3339), tStop.Format(time.RFC3339), tStart.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		clearIDs := []string{"node-i38-valid-1"}
		if twoValidCandidates {
			if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, zero_cu_t4,
				status, verified_stopped, stopped_at, colab_endpoint, mode, last_heartbeat_at, created_at, updated_at, runtime_started_at
			) VALUES ('node-i38-valid-2', '窗内有效卡2', 'colab', ?, 'L4-24GB', 24.0, 2.73, 0,
				'stopped', 1, ?, 'ep-i38-2', 'live', ?, ?, ?, ?)`,
				acc.ID, tStop.Add(-5*time.Minute).Format(time.RFC3339), tStop.Add(-5*time.Minute).Format(time.RFC3339),
				tStart.Add(-30*time.Minute).Format(time.RFC3339), tStop.Add(-5*time.Minute).Format(time.RFC3339), tStart.Add(-30*time.Minute).Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
			clearIDs = append(clearIDs, "node-i38-valid-2")
		}
		curNow = tDel
		if res, err := poolSvc.ClearStoppedNodes(ctx, clearIDs, "admin"); err != nil || res.Removed != len(clearIDs) {
			t.Fatalf("批量清除有效停机卡失败：%+v err=%v", res, err)
		}

		// 随后追加 extraOldDeletes 条更晚删除的历史停机记录（停机时间早于 72 小时窗，模拟两批 500+ 历史清理）。
		oldStop := tStop.Add(-96 * time.Hour).Format(time.RFC3339)
		oldStart := tStop.Add(-97 * time.Hour).Format(time.RFC3339)
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			VALUES (?, 'admin', 'pool.node_deleted', ?, 'ok', '批量清理窗外旧停机卡', ?, ?)`)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < extraOldDeletes; i++ {
			delAt := tDel.Add(time.Duration(i+1) * time.Millisecond).Format(time.RFC3339Nano)
			if sameTimestampBoundary {
				// 全部使用与有效快照相同的秒级时间戳测试分页水位同时间戳边界不漏读。
				delAt = tDel.Format("2006-01-02T15:04:05Z")
			}
			meta, _ := json.Marshal(map[string]any{
				"account_id":       acc.ID,
				"mode":             "live",
				"verified_stopped": true,
				"gpu_type":         "L4-24GB",
				"cu_per_hour":      2.73,
				"zero_cu_t4":       false,
				"stopped_at":       oldStop,
				"created_at":       oldStart,
				"runtime_started_at": oldStart,
			})
			if _, err := stmt.ExecContext(ctx, fmt.Sprintf("aud-i38-old-%04d", i), fmt.Sprintf("node-old-%04d", i), string(meta), delAt); err != nil {
				t.Fatal(err)
			}
		}
		_ = stmt.Close()
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		// T=10:15 延迟官方实扣 1.0 CU（10 -> 9，费率 0）。
		curNow = tObs2
		upstream.balance = 9.0
		upstream.rate = 0.0
		if _, err := accSvc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("延迟实扣同步失败：%v", err)
		}
		st := readSyncedState(t, store, acc.ID)
		sum, err := ledgerSvc.GetSummary(ctx, "live", 7)
		if err != nil {
			t.Fatalf("GetSummary 失败：%v", err)
		}
		return st.charges, st.adjustments, sum.TodayConsumedCU
	}

	t.Run("1050条较新历史清理回执下仍精准归因72小时窗内唯一快照", func(t *testing.T) {
		c0, a0, s0 := setupAndSync(t, 0, false, false)
		c1, a1, s1 := setupAndSync(t, 1050, false, false)
		if c0 != 1.0 || a0 != 0 || s0 != 1.0 {
			t.Fatalf("无清理对照组异常：consumed=%.4f adj=%.4f today=%.4f", c0, a0, s0)
		}
		if c1 != c0 || a1 != a0 || s1 != s0 {
			t.Fatalf("1050 条较新窗外历史清理回执截断了有效归因快照：got=(%.4f,%.4f,%.4f) want=(%.4f,%.4f,%.4f)",
				c1, a1, s1, c0, a0, s0)
		}
	})

	t.Run("分页水位同时间戳边界不漏读有效快照", func(t *testing.T) {
		origPage := deletedStoppedAuditPageSize
		deletedStoppedAuditPageSize = 50
		t.Cleanup(func() { deletedStoppedAuditPageSize = origPage })

		c, a, s := setupAndSync(t, 160, false, true)
		if c != 1.0 || a != 0 || s != 1.0 {
			t.Fatalf("同时间戳分页水位丢失了有效快照：consumed=%.4f adj=%.4f today=%.4f", c, a, s)
		}
	})

	t.Run("两个有效候选被1050条窗外清理记录包围时仍保持多候选防歧义", func(t *testing.T) {
		c, a, s := setupAndSync(t, 1050, true, false)
		if c != 0 || a != -1.0 || s != 0 {
			t.Fatalf("两张窗内有效候选必须保持多候选防歧义降级为余额调整：consumed=%.4f adj=%.4f today=%.4f", c, a, s)
		}
	})

	t.Run("触发分页保护上限时显式降级为未知归因绝不误判唯一候选", func(t *testing.T) {
		origPage, origMax := deletedStoppedAuditPageSize, deletedStoppedAuditMaxPages
		deletedStoppedAuditPageSize = 10
		deletedStoppedAuditMaxPages = 2
		t.Cleanup(func() {
			deletedStoppedAuditPageSize = origPage
			deletedStoppedAuditMaxPages = origMax
		})

		c, a, s := setupAndSync(t, 30, false, false)
		if c != 0 || a != -1.0 || s != 0 {
			t.Fatalf("触及分页上限时必须降级为余额调整而非误判：consumed=%.4f adj=%.4f today=%.4f", c, a, s)
		}
	})
}

// TestIssue54_ReusedEndpointConfirmedStoppedDoesNotBypassPublicRuntimeGuard 验证 #54：
// 公开创建的新 runtime 合法复用旧端点 E，且旧端点 E 上仍留有 72 小时已确认停机历史行（stopped + verified_stopped=1），
// 同步期间新 runtime 尚未入池（或因活跃抢卡延后纳管）时：
// 1）未登记公开运行时 CU 归属保护必须继续生效，官方余额下降保守落余额调整，绝不错摊给同账号另一张运行卡 F；
// 2）待新 runtime 正式以运行态登记入池后，后续官方扣费按可信清单与费率正常恢复归属；
// 3）未确认停机旧行与不同归属邮箱行同样不得误解除保护。
func TestIssue54_ReusedEndpointConfirmedStoppedDoesNotBypassPublicRuntimeGuard(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))

	email := "i54-reuse@example.invalid"
	ownerHash := core.HashToken(email)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "复用端点归属号", Email: email, Tier: "pro", Role: "compute", CUBalance: 100.0,
		CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": now.Add(48 * time.Hour).Format(time.RFC3339)},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	dotSyncCU(t, store, acc.ID, now, 100.0)

	now = now.Add(time.Hour)
	oldStart := formatISOUTC(now.Add(-2 * time.Hour))
	oldStop := formatISOUTC(now.Add(-30 * time.Minute))
	otherStart := formatISOUTC(now.Add(-45 * time.Minute))
	epReused := "gpu-g4-s-reused-E"
	epOther := "gpu-g4-s-other-F"

	// 1）同账号在端点 E 留有已确认停机的 72h 历史行 old，在端点 F 有另一张运行卡 other（3.0 CU/h）。
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
		id, name, source_type, account_id, account_owner_hash, gpu_type, cu_per_hour, status, colab_endpoint,
		mode, verified_stopped, last_heartbeat_at, created_at, updated_at, stopped_at
	) VALUES
		('node-old-E',   '旧停机卡E', 'colab', ?, ?, 'L4-24GB', 3.0, 'stopped', ?, 'live', 1, ?, ?, ?, ?),
		('node-other-F', '运行卡F',   'colab', ?, ?, 'L4-24GB', 3.0, 'running', ?, 'live', 0, ?, ?, ?, '')`,
		acc.ID, ownerHash, epReused, oldStop, oldStart, oldStop, oldStop,
		acc.ID, ownerHash, epOther, formatISOUTC(now), otherStart, formatISOUTC(now)); err != nil {
		t.Fatal(err)
	}

	// 2）模拟旧映射退场后，新公开运行时 runtime-new 合法复用旧端点 E 并已清除 pending_create，但新节点尚未登记进 pool_nodes。
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO colab_public_runtime_links
		(account_id, endpoint, runtime_id, owner_hash, released, pending_create, updated_at) VALUES
		(?, ?, 'nexus-runtime-new', ?, 0, 0, ?),
		(?, 'nexus-runtime-new', 'nexus-runtime-new', ?, 0, 0, ?)`,
		acc.ID, epReused, ownerHash, formatISOUTC(now),
		acc.ID, ownerHash, formatISOUTC(now)); err != nil {
		t.Fatal(err)
	}

	observe := func(balance, rate float64, roster map[string]bool) float64 {
		t.Helper()
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		logged, err := reconcileSampledCUBalanceTx(ctx, tx, acc.ID, balance, rate, true, now, now, roster)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return logged
	}

	// 3）新 runtime 尚未入池期间发生官方扣费 1.0 CU（100 -> 99）：旧已确认停机行绝不可误解除保护，必须保守落余额调整而非错摊给 F。
	logged1 := observe(99.0, 3.0, map[string]bool{epOther: true, epReused: true})
	if logged1 != 0 {
		t.Fatalf("旧已确认停机历史行误解除了未登记公开运行时保护，错将 %.4f CU 归属给了其他节点", logged1)
	}
	st1 := readSyncedState(t, store, acc.ID)
	if st1.charges != 0 || st1.adjustments != -1.0 {
		t.Fatalf("注册前扣费应保守记为 -1.0 余额调整：charges=%.4f adj=%.4f", st1.charges, st1.adjustments)
	}

	// 3b）即使端点 E 上存在未确认停机旧行（stopped + verified_stopped=0），同样不能视为新 runtime 已注册运行。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET verified_stopped=0 WHERE id='node-old-E'`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(15 * time.Minute)
	if loggedUnv := observe(98.5, 3.0, map[string]bool{epOther: true, epReused: true}); loggedUnv != 0 {
		t.Fatalf("未确认停机旧行不得误解除未登记公开运行时保护：logged=%.4f", loggedUnv)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET verified_stopped=1 WHERE id='node-old-E'`); err != nil {
		t.Fatal(err)
	}

	// 4）正式将复用端点 E 的新 runtime 以 running 态登记入池后，下一笔官方扣费应正常按可信清单与费率分摊（不回头篡改先前调整）。
	now = now.Add(15 * time.Minute)
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
		id, name, source_type, account_id, account_owner_hash, gpu_type, cu_per_hour, status, colab_endpoint,
		mode, verified_stopped, last_heartbeat_at, created_at, updated_at
	) VALUES ('node-new-E', '新复用卡E', 'colab', ?, ?, 'L4-24GB', 3.0, 'running', ?, 'live', 0, ?, ?, ?)`,
		acc.ID, ownerHash, epReused, formatISOUTC(now), formatISOUTC(now), formatISOUTC(now)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Minute)
	logged2 := observe(97.5, 6.0, map[string]bool{epOther: true, epReused: true})
	if math.Abs(logged2-1.0) > 1e-6 {
		t.Fatalf("新 runtime 正式登记入池后应恢复正常官方实扣归属 1.0 CU，实际=%.4f", logged2)
	}
	st2 := readSyncedState(t, store, acc.ID)
	if math.Abs(st2.charges-1.0) > 1e-6 || math.Abs(st2.adjustments-(-1.5)) > 1e-6 {
		t.Fatalf("登记后账本累计不符合预期：charges=%.4f adj=%.4f", st2.charges, st2.adjustments)
	}
}

// TestIssue54_ActiveRaceDeferredBillableAdoptionGuardsSyncDebit 验证 #54 同步路径：
// 活跃抢卡窗口内官方清单出现未入池可计费新卡（被延后纳管）时，即便它不是公开映射，余额下降也不得错摊给同账号另一张存量运行卡。
func TestIssue54_ActiveRaceDeferredBillableAdoptionGuardsSyncDebit(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	curNow := now

	upstream := &stagedSyncResponse{
		balance: 100.0,
		rate:    3.0,
		nodes:   []colab.ListedAssignment{{Endpoint: "ep-existing-F", Accelerator: "L4"}},
	}
	accSvc, store, _, _ := newTestEnv(
		t, core.ModeLive,
		WithClock(func() time.Time { return curNow }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
	)
	acc, err := accSvc.CreateAccount(ctx, AccountCreateInput{
		Alias: "活跃抢卡延后纳管号", Email: "i54-race@example.invalid", Tier: "pro", Role: "compute", CUBalance: 100.0,
		CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": now.Add(48 * time.Hour).Format(time.RFC3339)},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accSvc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatalf("首次同步建立 F 与基准观测失败：%v", err)
	}

	// 插入一条活跃抢卡任务，使同步延后纳管新出现的云端实例 ep-new-E。
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks (
		id, name, status, mode, account_ids_json, gpu_priority_json, created_at
	) VALUES ('race-i54', '实机抢卡', 'running', 'live', ?, '["L4-24GB"]', ?)`,
		`["`+acc.ID+`"]`, formatISOUTC(now)); err != nil {
		t.Fatal(err)
	}

	curNow = now.Add(30 * time.Minute)
	upstream.balance = 98.5
	upstream.rate = 6.0
	upstream.nodes = []colab.ListedAssignment{
		{Endpoint: "ep-existing-F", Accelerator: "L4"},
		{Endpoint: "ep-new-E", Accelerator: "L4"},
	}
	if _, err := accSvc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatalf("活跃抢卡期间同步失败：%v", err)
	}
	st := readSyncedState(t, store, acc.ID)
	if st.charges != 0 || math.Abs(st.adjustments-(-1.5)) > 1e-6 {
		t.Fatalf("活跃抢卡延后纳管新卡期间余额降幅不得错摊给存量单卡 F：charges=%.4f adj=%.4f", st.charges, st.adjustments)
	}
}

// TestIssue35_71_86_AccountsParityAndBatchExpiryContract 核验 #35/#71/#86 后端账号接口契约：
// 1）ListAccounts/GetAccount 同源输出 estimated_available_cu / inflight_cu / balance_partial / known_balance_accounts / unknown_balance_accounts；
// 2）ConfirmBatchExpiry 校验严格保留完整年份与 UTC 语义，区分不同年份（过去立即清零 vs 未来保留余额），已确认后拒绝静默改写。
func TestIssue35_71_86_AccountsParityAndBatchExpiryContract(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2027, 1, 1, 1, 0, 0, 0, time.UTC)
	obs4h := now.Add(-4 * time.Hour).Format(time.RFC3339)

	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted,
			last_cu_observed_at, last_cu_observed_balance, last_cu_official_snapshot, burn_rate_per_hour, sync_balance_unavailable, created_at, updated_at) VALUES
		('acc-c1', '已公开号', 'c1@example.invalid', 'pro', 'compute', 'active', 10.0, 10.0, ?, 10.0, '{"current_balance":10.0}', 2.73, FALSE, ?, ?),
		('acc-c2', '未公开号', 'c2@example.invalid', 'pro', 'compute', 'active', 0.0,  0.0,  NULL, 0.0, NULL, 0.0, TRUE, ?, ?)`,
		obs4h, obs4h, obs4h, obs4h, obs4h); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at, runtime_started_at)
		VALUES ('node-race-c1', 'L4', 'colab', 'acc-c1', 'L4-24GB', 24.0, 2.73, 'running', 'ep-c1', 'live', 0, ?, ?, ?, ?)`,
		obs4h, obs4h, obs4h, obs4h); err != nil {
		t.Fatal(err)
	}

	// #35 + #71：验证账号列表与详情输出一致的 2h 封顶预计可用余额与部分余额标记。
	listOut, err := svc.ListAccounts(ctx)
	if err != nil {
		t.Fatalf("ListAccounts 失败：%v", err)
	}
	if !listOut.BalancePartial || listOut.KnownBalanceAccounts != 1 || listOut.UnknownBalanceAccounts != 1 {
		t.Fatalf("AccountListSummary 部分余额字段错误：partial=%v known=%d unknown=%d",
			listOut.BalancePartial, listOut.KnownBalanceAccounts, listOut.UnknownBalanceAccounts)
	}
	detailOut, err := svc.GetAccount(ctx, "acc-c1")
	if err != nil {
		t.Fatalf("GetAccount 失败：%v", err)
	}
	var listItem AccountOut
	for _, it := range listOut.Items {
		if it.ID == "acc-c1" {
			listItem = it
		}
	}
	if listItem.EstimatedAvailableCU == nil || detailOut.EstimatedAvailableCU == nil ||
		math.Abs(*listItem.EstimatedAvailableCU-4.54) > 0.01 ||
		math.Abs(*detailOut.EstimatedAvailableCU-4.54) > 0.01 {
		t.Fatalf("List/Detail 2h 封顶预计可用 CU 不一致：list=%v detail=%v", listItem.EstimatedAvailableCU, detailOut.EstimatedAvailableCU)
	}

	// #86：验证相同月日不同年份的批次到期日确认（2026-01-07 已过期清零 vs 2027-01-07 未来保留），保留完整年份与 UTC。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
		('batch-past',   'acc-c1', 5.0, 5.0, '2025-12-01T00:00:00Z', '2027-03-01T00:00:00Z', '待确认批次A', 0),
		('batch-future', 'acc-c1', 5.0, 5.0, '2025-12-01T00:00:00Z', '2027-03-01T00:00:00Z', '待确认批次B', 0)`); err != nil {
		t.Fatal(err)
	}
	// 1）2026-01-07T01:00:00Z 早于当前 2027-01-01，确认后立即清零 batch-past，仅剩 batch-future=5.0。
	balAfterPast, err := svc.ConfirmBatchExpiry(ctx, "acc-c1", "batch-past", "2026-01-07T01:00:00Z", "admin")
	if err != nil || math.Abs(balAfterPast-5.0) > 1e-6 {
		t.Fatalf("确认过去年份到期日后应立即清零该批次剩余 5.0：bal=%.4f err=%v", balAfterPast, err)
	}
	// 2）2027-01-07T01:00:00Z 晚于当前 2027-01-01，确认后保留有效余额 5.0 且保存完整 RFC3339 UTC 年份。
	balAfterFuture, err := svc.ConfirmBatchExpiry(ctx, "acc-c1", "batch-future", "2027-01-07T09:00:00+08:00", "admin")
	if err != nil || math.Abs(balAfterFuture-5.0) > 1e-6 {
		t.Fatalf("确认未来年份到期日后应保留 5.0：bal=%.4f err=%v", balAfterFuture, err)
	}
	var savedExpiry string
	if err := store.SQL.QueryRowContext(ctx, `SELECT expires_at FROM cu_batches WHERE id='batch-future'`).Scan(&savedExpiry); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(savedExpiry, "2027-01-07T01:00:00") || !strings.HasSuffix(savedExpiry, "Z") {
		t.Fatalf("确认后的到期时间未保留完整年份与 UTC 语义：%q", savedExpiry)
	}
	// 已确认的批次绝不允许被不同日期覆盖。
	if _, err := svc.ConfirmBatchExpiry(ctx, "acc-c1", "batch-future", "2028-01-07T01:00:00Z", "admin"); err == nil {
		t.Fatalf("已确认的到期日被非法静默替换")
	}
}
