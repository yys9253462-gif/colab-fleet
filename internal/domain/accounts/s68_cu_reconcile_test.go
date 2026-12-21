// 包 accounts S68 专项回归测试：覆盖燃速滞后围栏、停机 72 小时退避延迟出账、微抖累计、防误锁 35 天、四层续航与演练模式零污染。
package accounts

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestS68_TC02_BurnRateLagFence_ZeroPreserve_And_PerNodeCap(t *testing.T) {
	ctx := t.Context()
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	curNow := t0

	// 场景 A（TC-02）：A100-40GB + T4-16GB 同账号运行，T0+3m 停掉 A100-40GB，
	// T0+5m 收到谷歌滞后总燃速 13.0 CU/h，此时唯一在跑的 T4-16GB 不得被歪写为 13.0，须保留原校准值 1.32。
	upstream := &stagedSyncResponse{
		balance: 100.0,
		rate:    13.09,
		nodes: []colab.ListedAssignment{
			{Endpoint: "ep-a100", Accelerator: "A100"},
			{Endpoint: "ep-t4", Accelerator: "T4"},
		},
	}
	svc, store, _, _ := newTestEnv(
		t, core.ModeLive,
		WithClock(func() time.Time { return curNow }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
	)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "TC02-滞后围栏", Email: "tc02@example.invalid", Tier: "pro_plus", Role: "compute", CUBalance: 100,
		CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": t0.Add(24 * time.Hour).Format(time.RFC3339)},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatal(err)
	}

	// 核验初始两卡按包 A 权威权重（11.77 : 1.32）分摊：总计 13.09 => A100=11.77, T4=1.32。
	var a100Rate, t4Rate float64
	_ = store.SQL.QueryRowContext(ctx, `SELECT cu_per_hour FROM pool_nodes WHERE account_id=? AND colab_endpoint='ep-a100'`, acc.ID).Scan(&a100Rate)
	_ = store.SQL.QueryRowContext(ctx, `SELECT cu_per_hour FROM pool_nodes WHERE account_id=? AND colab_endpoint='ep-t4'`, acc.ID).Scan(&t4Rate)
	if math.Abs(a100Rate-11.77) > 0.001 || math.Abs(t4Rate-1.32) > 0.001 {
		t.Fatalf("多卡权威权重分摊异常：a100=%.4f t4=%.4f", a100Rate, t4Rate)
	}

	// T0+3m：将 A100 标记为已停机。
	curNow = t0.Add(3 * time.Minute)
	if _, err := store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes SET status='stopped', verified_stopped=1, stopped_at=?, updated_at=?
		WHERE account_id=? AND colab_endpoint='ep-a100'`,
		curNow.Format(time.RFC3339), curNow.Format(time.RFC3339), acc.ID); err != nil {
		t.Fatal(err)
	}

	// T0+5m：谷歌侧账单仍有滞后，返回总燃速 13.0，仅剩 ep-t4 在线。
	curNow = t0.Add(5 * time.Minute)
	upstream.balance = 99.0
	upstream.rate = 13.0
	upstream.nodes = []colab.ListedAssignment{{Endpoint: "ep-t4", Accelerator: "T4"}}
	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatal(err)
	}
	_ = store.SQL.QueryRowContext(ctx, `SELECT cu_per_hour FROM pool_nodes WHERE account_id=? AND colab_endpoint='ep-t4'`, acc.ID).Scan(&t4Rate)
	if t4Rate > 2.2 {
		t.Fatalf("TC-02 失败：停高阶卡 10 分钟内滞后燃速 13.0 污染了残余 T4 卡，t4Rate=%.4f", t4Rate)
	}
	if math.Abs(t4Rate-1.32) > 0.001 {
		t.Fatalf("TC-02 滞后保护应保留 T4 原校准值 1.32，实际 %.4f", t4Rate)
	}

	// 场景 B：常规 GPU 稳态运行已校准 1.45，单次遇到 officialRate == 0 必须保留已校准值，不再抹回静态表 1.17。
	curNow = t0.Add(30 * time.Minute)
	upstream.balance = 98.5
	upstream.rate = 1.45
	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatal(err)
	}
	curNow = t0.Add(45 * time.Minute)
	upstream.balance = 98.0
	upstream.rate = 0
	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatal(err)
	}
	_ = store.SQL.QueryRowContext(ctx, `SELECT cu_per_hour FROM pool_nodes WHERE account_id=? AND colab_endpoint='ep-t4'`, acc.ID).Scan(&t4Rate)
	if math.Abs(t4Rate-1.45) > 0.001 {
		t.Fatalf("稳态单卡遇单次 officialRate==0 应保留已校准值 1.45，实际 %.4f", t4Rate)
	}

	// 场景 C：4 位小数最大余额法精确分摊（DistributeOfficialBurnRate）。
	rates := DistributeOfficialBurnRate([]rateNode{
		{ID: "n1", GPUType: "T4-16GB"},
		{ID: "n2", GPUType: "T4-16GB"},
		{ID: "n3", GPUType: "T4-16GB"},
	}, 10.0)
	if len(rates) != 3 {
		t.Fatalf("分摊长度异常：%v", rates)
	}
	sumRates := round4(rates["n1"] + rates["n2"] + rates["n3"])
	if sumRates != 10.0 {
		t.Fatalf("4 位精度最大余额法总和必须精确等于 10.0，实际 %.4f (%v)", sumRates, rates)
	}
	if rates["n1"] != 3.3334 || rates["n2"] != 3.3333 || rates["n3"] != 3.3333 {
		t.Fatalf("预期 4 位最大余额法分布 n1=3.3334 n2=3.3333 n3=3.3333，实际 %v", rates)
	}

	// 场景 D：多卡包含存量合规老卡 + 异常单卡时，仅截断/剔除违规卡，绝不整批连坐把合规老卡清零转余额调整。
	accMix, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "多卡不连坐", Email: "mix-nocap@example.invalid", Tier: "pro_plus", Role: "compute", CUBalance: 100,
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	tPrev := t0.Add(-time.Hour)
	tNowMix := t0
	// 老卡创建于 tPrev 之前（合规），另一张卡创建于未来时刻（单卡违规），多卡共存时合规老卡仍须正常入账。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at) VALUES
		('mix-old-ok',  '合规老卡', 'colab', ?, 'L4-24GB', 2.73, 'running', 'ep-mix-old', 'live', 0, ?, ?, ?),
		('mix-bad-fut', '异常新卡', 'colab', ?, 'T4-16GB', 1.32, 'running', 'ep-mix-bad', 'live', 0, ?, ?, ?)`,
		accMix.ID, formatISOUTC(tPrev), formatISOUTC(tPrev.Add(-time.Hour)), formatISOUTC(tPrev),
		accMix.ID, formatISOUTC(tNowMix), formatISOUTC(tNowMix.Add(10*time.Minute)), formatISOUTC(tNowMix)); err != nil {
		t.Fatal(err)
	}
	txMix, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reconcileLiveCUBalanceTx(ctx, txMix, accMix.ID, 100.0, 4.05, true, tPrev); err != nil {
		_ = txMix.Rollback()
		t.Fatal(err)
	}
	loggedMix, err := reconcileLiveCUBalanceTx(ctx, txMix, accMix.ID, 96.0, 4.05, true, tNowMix)
	if err != nil {
		_ = txMix.Rollback()
		t.Fatal(err)
	}
	var oldCardLogged, mixAdj float64
	_ = txMix.QueryRowContext(ctx, `SELECT COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE account_id=? AND node_id='mix-old-ok'`, accMix.ID).Scan(&oldCardLogged)
	_ = txMix.QueryRowContext(ctx, `SELECT COALESCE(SUM(balance_adjustment_cu),0) FROM ledger_records WHERE account_id=?`, accMix.ID).Scan(&mixAdj)
	_ = txMix.Rollback()
	if loggedMix <= 0 || oldCardLogged <= 0 || mixAdj >= 0 {
		t.Fatalf("多卡含异常单卡时必须保护合规老卡入账且仅将异常单卡转调整，实际 loggedMix=%.4f oldCardLogged=%.4f mixAdj=%.4f", loggedMix, oldCardLogged, mixAdj)
	}
}

func TestS68_TC03_Stopped72hBackoffQueueAndProportionalReversalDuration(t *testing.T) {
	ctx := t.Context()
	t0 := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	curNow := t0

	upstream := &stagedSyncResponse{
		balance: 100.0,
		rate:    2.0,
		nodes:   []colab.ListedAssignment{{Endpoint: "ep-delay", Accelerator: "L4"}},
	}
	svc, store, _, _ := newTestEnv(
		t, core.ModeLive,
		WithClock(func() time.Time { return curNow }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
	)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "TC03-延迟出账", Email: "tc03@example.invalid", Tier: "pro_plus", Role: "compute", CUBalance: 100,
		CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": t0.Add(96 * time.Hour).Format(time.RFC3339)},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatal(err)
	}

	// T0+1h：节点停机并写入一笔 2.0 CU / 60m 的停机估算流水。
	curNow = t0.Add(time.Hour)
	stopISO := curNow.Format(time.RFC3339)
	var nodeID string
	_ = store.SQL.QueryRowContext(ctx, `SELECT id FROM pool_nodes WHERE account_id=?`, acc.ID).Scan(&nodeID)
	if _, err := store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes SET status='stopped', verified_stopped=1, stopped_at=?, updated_at=? WHERE id=?`,
		stopISO, stopISO, nodeID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records(id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
		VALUES('led-stop-est', ?, ?, ?, 'L4-24GB', 60.0, 2.0, 0.0, 'live', '节点停机估算：测试手动停机', ?)`,
		acc.ID, acc.Alias, nodeID, stopISO); err != nil {
		t.Fatal(err)
	}
	// 手动把账号余额也模拟停机估算扣除 2.0 => 98.0
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET cu_balance=98.0 WHERE id=?`, acc.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE cu_batches SET remaining_cu=98.0 WHERE account_id=?`, acc.ID); err != nil {
		t.Fatal(err)
	}

	// T0+1h30m（停机后 30 分钟）：ListActiveColabAccountIDsForReconcile 必须通过 72h 停机退避队列拉起该账号。
	curNow = t0.Add(90 * time.Minute)
	dueIDs, err := svc.ListActiveColabAccountIDsForReconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, id := range dueIDs {
		if id == acc.ID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("TC-03 失败：停机 30 分钟后账号必须仍在 72h 退避对账队列内，实际 due=%v", dueIDs)
	}

	// 同步返回延迟实扣 1.0 CU（官方余额降至 99.0，相对估算 98.0 需冲回 1.0 CU 并按比例扣减 duration_minutes）。
	upstream.balance = 99.0
	upstream.rate = 0
	upstream.nodes = nil
	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatal(err)
	}
	var sumCU, sumDur float64
	_ = store.SQL.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(cu_consumed),0), COALESCE(SUM(duration_minutes),0)
		FROM ledger_records WHERE account_id=? AND mode='live' AND balance_adjustment_cu=0`, acc.ID).Scan(&sumCU, &sumDur)
	if math.Abs(sumCU-1.0) > 0.01 {
		t.Fatalf("停机延迟实扣+部分冲回后账本净消耗应为 1.0 CU，实际 %.4f", sumCU)
	}
	// 冲回 1.0/2.0=50% 时，原停机估算 60m 的冲回流水须对应扣回 30m，避免 duration_minutes 永远虚高。
	var reversalDur float64
	_ = store.SQL.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(duration_minutes),0) FROM ledger_records
		WHERE account_id=? AND cu_consumed < 0`, acc.ID).Scan(&reversalDur)
	if reversalDur >= 0 {
		t.Fatalf("冲回停机估算流水必须同步按比例扣减 duration_minutes（负值），实际=%.2f", reversalDur)
	}

	// 停机超过 72 小时后不再进入延迟对账队列。
	curNow = t0.Add(75 * time.Hour)
	expiredIDs, err := svc.ListActiveColabAccountIDsForReconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range expiredIDs {
		if id == acc.ID {
			t.Fatalf("停机超过 72 小时后必须退出延迟对账队列，实际仍命中 %s", id)
		}
	}
}

func TestS68_TC04_MicroDropAccumulation_And_PlanForecastMicroIncreaseTolerance(t *testing.T) {
	ctx := t.Context()
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	curNow := t0

	upstream := &stagedSyncResponse{
		balance: 100.0,
		rate:    1.17,
		nodes:   []colab.ListedAssignment{{Endpoint: "ep-micro", Accelerator: "T4"}},
	}
	svc, store, _, _ := newTestEnv(
		t, core.ModeLive,
		WithClock(func() time.Time { return curNow }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
	)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "TC04-微抖累计", Email: "tc04@example.invalid", Tier: "pro", Role: "compute", CUBalance: 100,
		CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": t0.Add(24 * time.Hour).Format(time.RFC3339)},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatal(err)
	}

	// 连续 3 次单次 0.002 微幅扣减（单次 <= 0.005）：
	// 前 2 次累计 0.004 存入 pending_micro_drop_cu 暂不记账；第 3 次累计 0.006 > 0.005 合并记账 0.006！
	for i := 1; i <= 3; i++ {
		curNow = curNow.Add(5 * time.Minute)
		upstream.balance = round4(100.0 - float64(i)*0.002)
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
	}
	var ledgerCount int
	var totalCU float64
	var gpuType string
	_ = store.SQL.QueryRowContext(ctx, `
		SELECT COUNT(1), COALESCE(SUM(cu_consumed),0), COALESCE(MAX(gpu_type),'')
		FROM ledger_records WHERE account_id=? AND mode='live' AND balance_adjustment_cu=0`, acc.ID).Scan(&ledgerCount, &totalCU, &gpuType)
	if ledgerCount != 1 || math.Abs(totalCU-0.006) > 0.0005 {
		t.Fatalf("TC-04 失败：3 次 0.002 微抖累计满 0.005 后应合并写入 1 笔 0.006 流水，实际 count=%d sum=%.4f", ledgerCount, totalCU)
	}
	if gpuType != "T4-16GB" {
		t.Fatalf("账本写入的显卡型号必须为规范档位名 T4-16GB，实际=%q", gpuType)
	}
	// 检查快照中的 pending_micro_drop_cu 已归零。
	var snapRaw string
	_ = store.SQL.QueryRowContext(ctx, `SELECT COALESCE(last_cu_official_snapshot,'') FROM accounts WHERE id=?`, acc.ID).Scan(&snapRaw)
	var snap map[string]any
	_ = json.Unmarshal([]byte(snapRaw), &snap)
	if v, ok := snap["pending_micro_drop_cu"].(float64); ok && v > 0.0001 {
		t.Fatalf("合并入账后 pending_micro_drop_cu 应清零，实际=%v", v)
	}

	// 验证 plan_forecast：余额仅浮点微增 0.008（<= 0.01）严禁触发 35 天 ConflictAt 误锁。
	initBal := 100.0
	cache := entitlementCache{
		LastReportedBalance: &initBal,
		LastBalanceAt:       t0.Format(time.RFC3339),
	}
	cache.observeBalance(&colab.CCUInfo{CurrentBalance: 100.008}, t0.Add(time.Hour))
	if cache.ConflictAt != "" {
		t.Fatalf("余额微增 0.008 (<=0.01) 不应误触发 35 天 ConflictAt 锁定，实际=%q", cache.ConflictAt)
	}
}

func TestS68_AccountOutRunway_DualGPUKeys_UnconfirmedFlag_And_SimModeCleanBurn(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	nowISO := now.Format(time.RFC3339)

	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))

	// 写入 3 个可调度号（TC-06）+ 1 个无主卡 + 1 个冻结号卡（TC-07）。
	_, err := store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at) VALUES
		('acc-a', '号A', 'a@example.invalid', 'pro', 'compute', 'active', 20.0, 20.0, 10.0, ?, ?),
		('acc-b', '号B', 'b@example.invalid', 'pro_plus', 'compute', 'active', 100.0, 100.0, 10.0, ?, ?),
		('acc-c', '号C闲置', 'c@example.invalid', 'free', 'compute', 'active', 80.0, 80.0, 0.0, ?, ?),
		('acc-frz', '冻结号', 'frz@example.invalid', 'pro', 'compute', 'frozen', 50.0, 50.0, 8.0, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatal(err)
	}
	// 给号 A 一笔未确认到期批（假过期 100 天，不得清零，且 has_unconfirmed_expiry == true）。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed)
		VALUES ('b-a-unconf', 'acc-a', 20.0, 20.0, ?, ?, '自动同步盲写', 0)`,
		now.AddDate(0, 0, -190).Format(time.RFC3339), now.AddDate(0, 0, -100).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	// 节点：acc-a 烧 10.0，acc-b 烧 10.0，冻结号烧 8.0，无主卡烧 15.0。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at) VALUES
		('n-a', '卡A', 'colab', 'acc-a', 'A100-40GB', 10.0, 'running', 'live', ?, ?, ?),
		('n-b', '卡B', 'colab', 'acc-b', 'A100-40GB', 10.0, 'running', 'live', ?, ?, ?),
		('n-frz', '冻结卡', 'colab', 'acc-frz', 'L4-24GB', 8.0, 'running', 'live', ?, ?, ?),
		('n-orphan', '无主卡', 'colab', '', 'H100-80GB', 15.0, 'running', 'live', ?, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}

	list, err := svc.ListAccounts(ctx)
	if err != nil {
		t.Fatalf("ListAccounts 失败: %v", err)
	}
	// 验证 TC-06 / TC-07 汇总口径
	if list.MinActiveAccountRunwayHours == nil || *list.MinActiveAccountRunwayHours != 2.0 {
		t.Fatalf("TC-06 最快断卡最短板预期 2.0h，实际 %+v", list.MinActiveAccountRunwayHours)
	}
	if list.ActivePoolRunwayHours == nil || *list.ActivePoolRunwayHours != 6.0 {
		t.Fatalf("TC-06 在跑账号池加权可续预期 6.0h (120/20)，实际 %+v", list.ActivePoolRunwayHours)
	}
	if list.IdleStandbyCUBalance != 80.0 {
		t.Fatalf("TC-06 闲置备用计算单元预期 80.0，实际 %.4f", list.IdleStandbyCUBalance)
	}
	if list.RunwayBurnRateCUPerHour != 20.0 {
		t.Fatalf("TC-07 续航分母必须排除无主卡(15)与冻结号卡(8)，预期 20.0，实际 %.4f", list.RunwayBurnRateCUPerHour)
	}
	if list.PoolRunwayHoursAtCurrentBurn == nil || *list.PoolRunwayHoursAtCurrentBurn != 2.0 {
		t.Fatalf("决策 2 方案 A：主续航数字 pool_runway_hours_at_current_burn 预期对齐最快断卡 2.0h，实际 %+v", list.PoolRunwayHoursAtCurrentBurn)
	}

	// 验证单账号字段：current_runway_hours、has_unconfirmed_expiry、estimated_hours_by_gpu 双键兼容 + 排除 free 不可用高阶卡。
	var outA, outC *AccountOut
	for i := range list.Items {
		switch list.Items[i].ID {
		case "acc-a":
			outA = &list.Items[i]
		case "acc-c":
			outC = &list.Items[i]
		}
	}
	if outA == nil || outC == nil {
		t.Fatalf("未找到测试账号 A 或 C")
	}
	if !outA.HasUnconfirmedExpiry {
		t.Fatalf("号 A 含未确认到期批次，has_unconfirmed_expiry 必须为 true")
	}
	if outA.CurrentRunwayHours == nil || *outA.CurrentRunwayHours != 2.0 {
		t.Fatalf("号 A 实时续航预期 2.0h，实际 %+v", outA.CurrentRunwayHours)
	}
	if outA.EstimatedHoursByGPU["T4-16GB"] <= 0 || outA.EstimatedHoursByGPU["T4"] <= 0 ||
		outA.EstimatedHoursByGPU["L4-24GB"] <= 0 || outA.EstimatedHoursByGPU["L4"] <= 0 {
		t.Fatalf("estimated_hours_by_gpu 必须同时保留规范键与兼容简写键：%+v", outA.EstimatedHoursByGPU)
	}
	// free 档位不可用 H100/G4 等 IneligibleGPUs，必须剔除。
	if _, hasH100 := outC.EstimatedHoursByGPU["H100-80GB"]; hasH100 {
		t.Fatalf("free 档位账号的 estimated_hours_by_gpu 必须剔除 IneligibleGPUs(H100-80GB)：%+v", outC.EstimatedHoursByGPU)
	}

	// 验证演练模式下 GET /api/accounts 严禁残留 live 模式的旧 burn_rate_per_hour。
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO system_settings(key, value_json, updated_at) VALUES('runtime_mode', '"simulation"', ?) ON CONFLICT(key) DO UPDATE SET value_json='"simulation"'`, nowISO); err != nil {
		t.Fatal(err)
	}
	simList, err := svc.ListAccounts(ctx)
	if err != nil {
		t.Fatalf("演练模式 ListAccounts 失败: %v", err)
	}
	for _, it := range simList.Items {
		if it.BurnRatePerHour != 0 {
			t.Fatalf("演练模式无演练节点时账号 %s 不得残留实机旧 burn_rate_per_hour=%.4f", it.ID, it.BurnRatePerHour)
		}
	}
}
