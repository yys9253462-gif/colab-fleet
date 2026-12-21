// 本文件收录账号同步组（accounts-sync）燃速校准、账本分摊、延迟出账、批次对账、审计与自动对账的 S54 专项回归测试。
package accounts

import (
	"context"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54P130BurnRateAndDebitFilterByRemoteEndpoints 验证 P1-30：
// 同步在途窗口内新入池且未出现在本轮官方清单中的显卡（如并发抢卡胜出的 H100），
// 不得被摊入旧快照的官方燃速校准与实扣分摊；须保留其既有费率并将账号总燃速置为官方燃速与新卡费率之和。
func TestS54P130BurnRateAndDebitFilterByRemoteEndpoints(t *testing.T) {
	ctx := t.Context()
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	curNow := t0

	upstream := &stagedSyncResponse{
		balance: 100.0,
		rate:    1.96,
		nodes:   []colab.ListedAssignment{{Endpoint: "ep-p130-old", Accelerator: "T4"}},
	}
	svc, store, _, _ := newTestEnv(
		t,
		core.ModeLive,
		WithClock(func() time.Time { return curNow }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
	)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "P130-清单端点过滤",
		Email:     "p130@example.invalid",
		Tier:      "pro_plus",
		Role:      "compute",
		CUBalance: 100,
		CredentialsJSON: map[string]any{
			"access_token": "fixture",
			"expires_at":   t0.Add(24 * time.Hour).Format(time.RFC3339),
		},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	// T0：首次同步落库旧卡 ep-p130-old 与观测基准 100.0。
	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatal(err)
	}

	// T1：1 小时后官方扣费 1.96（余额 98.04），官方清单仅含旧卡 ep-p130-old；
	// 在同步请求上游的在途窗口内，并发抢卡落库一张新 H100-80GB（静态费率 22.0）。
	curNow = t1
	upstream.balance = 98.04
	upstream.rate = 1.96
	upstream.nodes = []colab.ListedAssignment{{Endpoint: "ep-p130-old", Accelerator: "T4"}}
	upstream.wait = func(context.Context) error {
		created := formatISOUTC(t1)
		_, execErr := store.SQL.Exec(`
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES ('node-p130-h100', '新入池H100', 'colab', ?, 'H100-80GB', 80, 22.0, 'running',
				'ep-p130-new-h100', 'live', 0, ?, ?, ?)`,
			acc.ID, created, created, created,
		)
		return execErr
	}

	res, err := svc.SyncAccount(ctx, acc.ID, "test")
	if err != nil {
		t.Fatalf("同步失败：%v", err)
	}

	var oldRate, h100Rate, accBurn float64
	if err := store.Reader().QueryRow(`SELECT cu_per_hour FROM pool_nodes WHERE account_id = ? AND colab_endpoint = 'ep-p130-old'`, acc.ID).Scan(&oldRate); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRow(`SELECT cu_per_hour FROM pool_nodes WHERE id = 'node-p130-h100'`).Scan(&h100Rate); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRow(`SELECT burn_rate_per_hour FROM accounts WHERE id = ?`, acc.ID).Scan(&accBurn); err != nil {
		t.Fatal(err)
	}
	state := readSyncedState(t, store, acc.ID)

	if oldRate != 1.96 || h100Rate != 22.0 || accBurn != 23.96 {
		t.Fatalf("在途新卡燃速被旧快照压扁或账号总燃速错误：oldRate=%.2f h100Rate=%.2f accBurn=%.2f (want 1.96 / 22.00 / 23.96)",
			oldRate, h100Rate, accBurn)
	}
	if res.CCUInfo.LoggedCUConsumed != 1.96 || state.charges != 1.96 || state.adjustments != 0 {
		t.Fatalf("在途新卡导致旧卡真实消费退化为未确认余额调整：logged=%.4f charges=%.4f adjustments=%.4f",
			res.CCUInfo.LoggedCUConsumed, state.charges, state.adjustments)
	}
}

// TestS54P269TPUZeroRatePreservesCalibrationAndDelayedBilling 验证 P2-69：
// 1. 张量处理器（V5E1/V6E1）经实测校准燃速后，单次官方零燃速回执不得抹零其 cu_per_hour 与账号燃速；
// 2. 张量处理器停机后（含校准前停机 cu_per_hour=0）在 72 小时保护窗内延迟出账，须准确归属而不掉入余额调整。
func TestS54P269TPUZeroRatePreservesCalibrationAndDelayedBilling(t *testing.T) {
	t.Run("零燃速回执保留已校准TPU燃速且停机延迟出账归属", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
		curNow := t0

		upstream := &stagedSyncResponse{
			balance: 100.0,
			rate:    4.0,
			nodes:   []colab.ListedAssignment{{Endpoint: "ep-p269-v5e1", Accelerator: "V5E1"}},
		}
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P269-TPU零燃速",
			Email:     "p269-a@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "fixture",
				"expires_at":   t0.Add(48 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		// 第 1 步：首次同步以官方实测 4.00/hr 校准 V5E1 节点。
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		var rate1 float64
		if err := store.Reader().QueryRow(`SELECT cu_per_hour FROM pool_nodes WHERE account_id=? AND colab_endpoint='ep-p269-v5e1'`, acc.ID).Scan(&rate1); err != nil {
			t.Fatal(err)
		}
		if rate1 != 4.0 {
			t.Fatalf("首次校准后 V5E1 燃速应为 4.00，实际 %.2f", rate1)
		}

		// 第 2 步：30 分钟后遇谷歌瞬时 0.00/hr 燃速回执，节点与账号燃速均不得被抹零。
		curNow = t0.Add(30 * time.Minute)
		upstream.rate = 0
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		var rate2, accBurn float64
		if err := store.Reader().QueryRow(`SELECT cu_per_hour FROM pool_nodes WHERE account_id=? AND colab_endpoint='ep-p269-v5e1'`, acc.ID).Scan(&rate2); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT burn_rate_per_hour FROM accounts WHERE id=?`, acc.ID).Scan(&accBurn); err != nil {
			t.Fatal(err)
		}
		if rate2 != 4.0 || accBurn != 4.0 {
			t.Fatalf("零燃速回执抹零了已校准的 TPU 燃速：nodeRate=%.2f accBurn=%.2f (want 4.00)", rate2, accBurn)
		}

		// 第 3 步：运行满 1 小时后云端回收（余额尚未出账），再过 6 小时谷歌延迟扣费 4.00 CU。
		curNow = t0.Add(time.Hour)
		upstream.nodes = nil
		upstream.rate = 0
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		curNow = t0.Add(7 * time.Hour)
		upstream.balance = 96.0
		res, err := svc.SyncAccount(ctx, acc.ID, "test")
		if err != nil {
			t.Fatal(err)
		}
		state := readSyncedState(t, store, acc.ID)
		if res.CCUInfo.LoggedCUConsumed != 4.0 || state.charges != 4.0 || state.adjustments != 0 {
			t.Fatalf("停机后 72h 窗口内 TPU 延迟扣费未归属：logged=%.4f charges=%.4f adjustments=%.4f",
				res.CCUInfo.LoggedCUConsumed, state.charges, state.adjustments)
		}
	})

	t.Run("校准前停机的未记录燃速TPU仍按兜底参考费率归属且拦异常暴跌", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
		tStop := t0.Add(time.Hour)
		tBill := tStop.Add(4 * time.Hour)

		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return tBill }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P269-未校准TPU停机",
			Email:     "p269-b@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at, stopped_at
			) VALUES ('node-p269-v6e1', 'V6E1停机卡', 'colab', ?, 'V6E1', 0.0, 'stopped',
				'ep-p269-v6e1', 'live', 1, ?, ?, ?, ?)`,
			acc.ID, formatISOUTC(tStop), formatISOUTC(t0), formatISOUTC(tStop), formatISOUTC(tStop),
		); err != nil {
			t.Fatal(err)
		}
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 100.0, 0, true, tStop.Add(15*time.Minute)); err != nil {
			t.Fatal(err)
		}
		// 1 小时 V6E1（包 A 权威基准 3.50 CU/h，含 30m 宽限上限 5.255 CU）延迟扣费 3.50 CU 应归属。
		logged, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 96.5, 0, true, tBill)
		if err != nil {
			t.Fatal(err)
		}
		if logged != 3.5 {
			t.Fatalf("校准前停机的 TPU 延迟扣费未按兜底上限归属：logged=%.4f want=3.5000", logged)
		}
		// 异常暴跌 80 CU 远超合理上限，必须仍落入余额调整而不误记算力消费。
		loggedHuge, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 16.5, 0, true, tBill.Add(15*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if loggedHuge != 0 {
			t.Fatalf("超出 TPU 兜底上限的异常余额暴跌不应误记算力消费：loggedHuge=%.4f", loggedHuge)
		}
	})
}

// TestS54P132StoppedCardBatchBillingWhenPrevRateNonZero 验证 P1-32：
// 前次同步燃速非零但本次官方燃速已归零（卡片刚停机或消失）且单轮集中出账超过短窗上限时，
// 仍须回溯 72 小时停机保护窗归属真实消费，不得掉入未确认余额调整。
func TestS54P132StoppedCardBatchBillingWhenPrevRateNonZero(t *testing.T) {
	t.Run("运行2小时同轮停机集中出账24.70归属停机卡", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
		tPrev := t0.Add(105 * time.Minute) // 第 1 小时 45 分
		tStop := t0.Add(2 * time.Hour)     // 第 2 小时
		curNow := t0

		upstream := &stagedSyncResponse{
			balance: 100.0,
			rate:    12.35,
			nodes:   []colab.ListedAssignment{{Endpoint: "ep-p132-a100", Accelerator: "A100"}},
		}
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P132-集中出账",
			Email:     "p132-a@example.invalid",
			Tier:      "pro_plus",
			Role:      "compute",
			CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "fixture",
				"expires_at":   t0.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		// T0 首次同步入池 A100。
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		// T+1h45m 同步时谷歌尚未出账，余额仍 100.0，观测燃速 12.35。
		curNow = tPrev
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		// T+2h00m 谷歌回收实例并集中扣 2 小时费用 24.70（余额 75.30，燃速 0）。
		curNow = tStop
		upstream.balance = 75.30
		upstream.rate = 0
		upstream.nodes = nil
		res, err := svc.SyncAccount(ctx, acc.ID, "test")
		if err != nil {
			t.Fatal(err)
		}
		state := readSyncedState(t, store, acc.ID)
		if res.CCUInfo.LoggedCUConsumed != 24.70 || state.charges != 24.70 || state.adjustments != 0 {
			t.Fatalf("同轮停机集中出账掉入余额调整：logged=%.4f charges=%.4f adjustments=%.4f",
				res.CCUInfo.LoggedCUConsumed, state.charges, state.adjustments)
		}
	})

	t.Run("短时低价T4停机同轮扣出前序高价停机卡冲回费用", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 6, 0, 0, 0, time.UTC)
		tA100Stop := t0.Add(2 * time.Hour)
		tOffset := tA100Stop.Add(15 * time.Minute)
		tT4Start := tA100Stop.Add(time.Hour)
		tT4Prev := tT4Start.Add(10 * time.Minute)
		tT4Stop := tT4Start.Add(20 * time.Minute)

		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return tT4Stop }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P132-高价冲回",
			Email:     "p132-b@example.invalid",
			Tier:      "pro_plus",
			Role:      "compute",
			CUBalance: 100,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		// 1. 先有已确认停机的 A100-40GB 及一笔 24.0 CU 的停机估算冲回待出账记录。
		if _, err := store.SQL.Exec(`
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at, stopped_at
			) VALUES ('node-p132-high', '高价A100', 'colab', ?, 'A100-40GB', 12.35, 'stopped',
				'ep-p132-high', 'live', 1, ?, ?, ?, ?)`,
			acc.ID, formatISOUTC(tA100Stop), formatISOUTC(t0), formatISOUTC(tA100Stop), formatISOUTC(tA100Stop),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`
			INSERT INTO ledger_records (
				id, account_id, account_alias, node_id, gpu_type, duration_minutes,
				cu_consumed, balance_adjustment_cu, mode, note, created_at
			) VALUES ('led-offset-p132', ?, 'P132-高价冲回', 'node-p132-high', 'A100-40GB', 0,
				-24.0, 0, 'live', ?, ?)`,
			acc.ID, settlementOffsetNotePrefix+"（测试未出账回补 24.0000 CU）", formatISOUTC(tOffset),
		); err != nil {
			t.Fatal(err)
		}
		// 2. 后开短时低价 T4 并在本轮已停机，且上一轮同步观测燃速为 1.96。
		if _, err := store.SQL.Exec(`
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at, stopped_at
			) VALUES ('node-p132-t4', '短时T4', 'colab', ?, 'T4-16GB', 1.96, 'stopped',
				'ep-p132-t4', 'live', 1, ?, ?, ?, ?)`,
			acc.ID, formatISOUTC(tT4Stop), formatISOUTC(tT4Start), formatISOUTC(tT4Stop), formatISOUTC(tT4Stop),
		); err != nil {
			t.Fatal(err)
		}
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 100.0, 1.96, true, tT4Prev); err != nil {
			t.Fatal(err)
		}
		// 3. 本轮 T4 停机（officialRate=0），谷歌同时扣除 A100 的 24.0 CU。
		logged, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 76.0, 0, true, tT4Stop)
		if err != nil {
			t.Fatal(err)
		}
		var attributedNode string
		if err := tx.QueryRow(`SELECT COALESCE(node_id,'') FROM ledger_records WHERE account_id=? AND note LIKE ? ORDER BY created_at DESC LIMIT 1`,
			acc.ID, LiveBalanceSyncLedgerNotePrefix+"%").Scan(&attributedNode); err != nil {
			t.Fatalf("未生成归属实扣流水：logged=%.4f err=%v", logged, err)
		}
		if logged != 24.0 || attributedNode != "node-p132-high" {
			t.Fatalf("前序高价冲回卡延迟扣费未精准归属：logged=%.4f node=%s want=node-p132-high", logged, attributedNode)
		}
	})
}

// TestS54P212MultiCardAllocationWeightsEffectiveHoursAndCapsNewCard 验证 P2-12：
// 同账号多卡并存时，实扣分摊须按本周期有效运行时长加权并结合单卡上限水填充，
// 防止刚启新卡超限将老卡真实消费作废为未确认余额调整，同时对确实超过全部新卡极限的暴跌仍拦截。
func TestS54P212MultiCardAllocationWeightsEffectiveHoursAndCapsNewCard(t *testing.T) {
	t.Run("老A100与刚启1分钟新A100并存不退化为余额调整", func(t *testing.T) {
		ctx := t.Context()
		tOldStart := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		tPrev := time.Date(2026, 12, 17, 11, 45, 0, 0, time.UTC)
		tNewStart := time.Date(2026, 12, 17, 11, 59, 0, 0, time.UTC)
		tNow := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return tNow }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P212-双A100",
			Email:     "p212-a@example.invalid",
			Tier:      "pro_plus",
			Role:      "compute",
			CUBalance: 100,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range []struct {
			id, ep, created string
		}{
			{"card-old", "ep-old", formatISOUTC(tOldStart)},
			{"card-new", "ep-new", formatISOUTC(tNewStart)},
		} {
			if _, err := store.SQL.Exec(`
				INSERT INTO pool_nodes (
					id, name, source_type, account_id, gpu_type, cu_per_hour, status,
					colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
				) VALUES (?, ?, 'colab', ?, 'A100-40GB', 12.35, 'running', ?, 'live', 0, ?, ?, ?)`,
				row.id, row.id, acc.ID, row.ep, row.created, row.created, row.created,
			); err != nil {
				t.Fatal(err)
			}
		}

		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 100.0, 12.35, true, tPrev); err != nil {
			t.Fatal(err)
		}
		// 12:00 同步，双卡总燃速 24.70，延迟入账 14.82 CU（< 双卡总上限 18.53）。
		logged, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 85.18, 24.70, true, tNow)
		if err != nil {
			t.Fatal(err)
		}
		var oldCU, newCU, adjCU float64
		if err := tx.QueryRow(`
			SELECT COALESCE(SUM(CASE WHEN node_id='card-old' THEN cu_consumed END),0),
			       COALESCE(SUM(CASE WHEN node_id='card-new' THEN cu_consumed END),0),
			       COALESCE(SUM(balance_adjustment_cu),0)
			FROM ledger_records WHERE account_id=?`, acc.ID).Scan(&oldCU, &newCU, &adjCU); err != nil {
			t.Fatal(err)
		}
		if logged != 14.82 || round4(oldCU+newCU) != 14.82 || adjCU != 0 || oldCU <= newCU {
			t.Fatalf("老卡与刚启新卡分摊失败：logged=%.4f old=%.4f new=%.4f adj=%.4f", logged, oldCU, newCU, adjCU)
		}
	})

	t.Run("高价新卡触发水填充封顶且余量归老卡", func(t *testing.T) {
		ctx := t.Context()
		tOldStart := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
		tPrev := time.Date(2026, 12, 17, 11, 45, 0, 0, time.UTC)
		tNewStart := time.Date(2026, 12, 17, 11, 50, 0, 0, time.UTC) // 新卡运行 10m，上限 = 22*(40/60)+0.005 = 14.6716
		tNow := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return tNow }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P212-水填充",
			Email:     "p212-b@example.invalid",
			Tier:      "pro_plus",
			Role:      "compute",
			CUBalance: 100,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES
			('card-old-t4', '老T4', 'colab', ?, 'T4-16GB', 1.96, 'running', 'ep-old-t4', 'live', 0, ?, ?, ?),
			('card-new-h100', '新H100', 'colab', ?, 'H100-80GB', 22.0, 'running', 'ep-new-h100', 'live', 0, ?, ?, ?)`,
			acc.ID, formatISOUTC(tOldStart), formatISOUTC(tOldStart), formatISOUTC(tOldStart),
			acc.ID, formatISOUTC(tNewStart), formatISOUTC(tNewStart), formatISOUTC(tNewStart),
		); err != nil {
			t.Fatal(err)
		}

		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 100.0, 1.96, true, tPrev); err != nil {
			t.Fatal(err)
		}
		// 总燃速 23.96，45 分钟总上限 17.975；本次扣费 17.50（按初始权重分给 H100 会超其 14.6716 上限，须水填充封顶并把余量归老 T4）。
		logged, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 82.50, 23.96, true, tNow)
		if err != nil {
			t.Fatal(err)
		}
		var oldCU, newCU, adjCU float64
		if err := tx.QueryRow(`
			SELECT COALESCE(SUM(CASE WHEN node_id='card-old-t4' THEN cu_consumed END),0),
			       COALESCE(SUM(CASE WHEN node_id='card-new-h100' THEN cu_consumed END),0),
			       COALESCE(SUM(balance_adjustment_cu),0)
			FROM ledger_records WHERE account_id=?`, acc.ID).Scan(&oldCU, &newCU, &adjCU); err != nil {
			t.Fatal(err)
		}
		if logged != 17.50 || round4(oldCU+newCU) != 17.50 || adjCU != 0 || newCU > 14.6716 {
			t.Fatalf("水填充未正确封顶高价新卡或余量未归老卡：logged=%.4f old=%.4f new=%.4f adj=%.4f", logged, oldCU, newCU, adjCU)
		}
	})

	t.Run("全为刚启新卡且总降幅超物理极限仍记入余额调整", func(t *testing.T) {
		ctx := t.Context()
		tPrev := time.Date(2026, 12, 17, 11, 45, 0, 0, time.UTC)
		tNewStart := time.Date(2026, 12, 17, 11, 59, 0, 0, time.UTC)
		tNow := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return tNow }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P212-全超限拦截",
			Email:     "p212-c@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES
			('new-t4-1', '新T4甲', 'colab', ?, 'T4-16GB', 1.96, 'running', 'ep-n1', 'live', 0, ?, ?, ?),
			('new-t4-2', '新T4乙', 'colab', ?, 'T4-16GB', 1.96, 'running', 'ep-n2', 'live', 0, ?, ?, ?)`,
			acc.ID, formatISOUTC(tNewStart), formatISOUTC(tNewStart), formatISOUTC(tNewStart),
			acc.ID, formatISOUTC(tNewStart), formatISOUTC(tNewStart), formatISOUTC(tNewStart),
		); err != nil {
			t.Fatal(err)
		}
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 100.0, 3.92, true, tPrev); err != nil {
			t.Fatal(err)
		}
		// 两张仅开机 1 分钟的 T4 单卡上限约 1.0176，合计约 2.0352；扣除 2.80 虽小于双卡 45m 总限 2.945，但超各自物理上限，须记入余额调整。
		logged, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 97.20, 3.92, true, tNow)
		if err != nil {
			t.Fatal(err)
		}
		var adjCU float64
		if err := tx.QueryRow(`SELECT COALESCE(SUM(balance_adjustment_cu),0) FROM ledger_records WHERE account_id=?`, acc.ID).Scan(&adjCU); err != nil {
			t.Fatal(err)
		}
		if logged != 0 || adjCU != -2.80 {
			t.Fatalf("两张新卡均超物理上限时仍应落入未确认余额调整：logged=%.4f adj=%.4f", logged, adjCU)
		}
	})
}

// TestS54P215DelayedBillingSkipsCPUNodesAndKeepsTPU 验证 P2-15：
// 延迟出账的三处停机归属查询（活跃计费节点计数、72 小时停机窗候选、本窗口停机候选）
// 均须跳过无卡（None/CPU）节点，同时保留张量处理器（V5E1/V6E1/TPU）参与延迟归属与活跃计数。
func TestS54P215DelayedBillingSkipsCPUNodesAndKeepsTPU(t *testing.T) {
	t.Run("活跃无卡行不阻断72h回溯且停机None行不抢占唯一显卡候选", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
		tStop := t0.Add(time.Hour)
		tBill := tStop.Add(3 * time.Hour)

		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return tBill }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P215-72h去无卡",
			Email:     "p215-a@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		// 活跃 CPU 会话 + 停机 None 行 + 唯一真实停机 T4。
		if _, err := store.SQL.Exec(`
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at, stopped_at
			) VALUES
			('node-p215-active-cpu', '活跃无卡', 'colab', ?, 'CPU', 0.0, 'running', 'ep-cpu-run', 'live', 0, ?, ?, ?, ''),
			('node-p215-stop-none', '存量无卡', 'colab', ?, 'None', 0.0, 'stopped', 'ep-none-stop', 'live', 1, ?, ?, ?, ?),
			('node-p215-stop-t4', '真实T4', 'colab', ?, 'T4-16GB', 1.96, 'stopped', 'ep-t4-stop', 'live', 1, ?, ?, ?, ?)`,
			acc.ID, formatISOUTC(tStop), formatISOUTC(t0), formatISOUTC(tStop),
			acc.ID, formatISOUTC(tStop), formatISOUTC(t0), formatISOUTC(tStop), formatISOUTC(tStop),
			acc.ID, formatISOUTC(tStop), formatISOUTC(t0), formatISOUTC(tStop), formatISOUTC(tStop),
		); err != nil {
			t.Fatal(err)
		}
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		cand, err := lookupStoppedNodeForDelayedBillingTx(ctx, tx, acc.ID, tStop.Add(time.Hour), tBill, 1.96)
		if err != nil {
			t.Fatal(err)
		}
		if cand == nil || cand.id != "node-p215-stop-t4" {
			t.Fatalf("活跃 CPU 或停机 None 节点干扰了 72h 延迟出账归属：cand=%+v want=node-p215-stop-t4", cand)
		}
		// 端到端验证存在活跃无卡 CPU 行时，完整余额对账仍把延迟扣费归属到停机 T4。
		if _, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 100.0, 0, true, tStop.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		loggedE2E, err := reconcileLiveCUBalanceTx(ctx, tx, acc.ID, 98.04, 0, true, tBill)
		if err != nil {
			t.Fatal(err)
		}
		var e2eNode string
		if err := tx.QueryRow(`SELECT COALESCE(MAX(node_id),'') FROM ledger_records WHERE account_id=? AND note LIKE ?`, acc.ID, LiveBalanceSyncLedgerNotePrefix+"%").Scan(&e2eNode); err != nil {
			t.Fatal(err)
		}
		if loggedE2E != 1.96 || e2eNode != "node-p215-stop-t4" {
			t.Fatalf("活跃 CPU 行干扰了端到端 72h 实扣归属：logged=%.4f node=%s", loggedE2E, e2eNode)
		}

		// 将活跃行换为张量处理器 V5E1 时，TPU 属于计费节点，必须阻断 72h 零活跃卡回溯。
		if _, err := tx.ExecContext(ctx, `UPDATE pool_nodes SET gpu_type = 'V5E1', cu_per_hour = 4.0 WHERE id = 'node-p215-active-cpu'`); err != nil {
			t.Fatal(err)
		}
		candWithTPU, err := lookupStoppedNodeForDelayedBillingTx(ctx, tx, acc.ID, tStop.Add(time.Hour), tBill, 1.96)
		if err != nil {
			t.Fatal(err)
		}
		if candWithTPU != nil {
			t.Fatalf("活跃 TPU 节点必须参与计费判定、不得当成无卡忽略：got=%+v", candWithTPU)
		}
	})

	t.Run("本观测窗口停机候选跳过CPU行归属唯一停机显卡", func(t *testing.T) {
		ctx := t.Context()
		tPrev := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		tStop := tPrev.Add(10 * time.Minute)
		tNow := tPrev.Add(15 * time.Minute)

		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return tNow }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P215-本窗去无卡",
			Email:     "p215-b@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at, stopped_at
			) VALUES
			('node-p215-win-cpu', '窗口CPU', 'colab', ?, 'CPU', 0.0, 'stopped', 'ep-win-cpu', 'live', 1, ?, ?, ?, ?),
			('node-p215-win-t4', '窗口T4', 'colab', ?, 'T4-16GB', 1.96, 'stopped', 'ep-win-t4', 'live', 1, ?, ?, ?, ?)`,
			acc.ID, formatISOUTC(tStop), formatISOUTC(tPrev.Add(-time.Hour)), formatISOUTC(tStop), formatISOUTC(tStop),
			acc.ID, formatISOUTC(tStop), formatISOUTC(tPrev.Add(-time.Hour)), formatISOUTC(tStop), formatISOUTC(tStop),
		); err != nil {
			t.Fatal(err)
		}
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		logged, err := writeBalanceSyncLedgerTx(ctx, tx, acc.ID, 100.0, 99.5, 0.5, 1.96, formatISOUTC(tNow), formatISOUTC(tNow), formatISOUTC(tPrev), nil)
		if err != nil {
			t.Fatal(err)
		}
		var nodeID string
		var adj float64
		if err := tx.QueryRow(`SELECT COALESCE(MAX(node_id),''), COALESCE(SUM(balance_adjustment_cu),0) FROM ledger_records WHERE account_id=?`, acc.ID).Scan(&nodeID, &adj); err != nil {
			t.Fatal(err)
		}
		if logged != 0.5 || nodeID != "node-p215-win-t4" || adj != 0 {
			t.Fatalf("本观测窗口停机 CPU 行导致真实 T4 实扣退化为余额调整：logged=%.4f nodeID=%s adj=%.4f", logged, nodeID, adj)
		}
	})
}

// TestS54P131UnconfirmedManualBatchUnwindsBeforeRegularAdjust 验证 P1-31：
// 1. 路径甲：90 天官方批遇停机估算预扣后再加 1 天手工批，同步官方未增额时须先撤回 1 天手工批并回补 90 天官方批，次日到期不吞真实扣费；
// 2. 路径乙：10 天临期官方批叠加 90 天未印证手工批，同步官方未增额时须扣回 90 天手工批而不反扣 10 天官方批；
// 3. 路径丙：10 天官方批遇停机估算预扣后加 90 天手工批，同步撤回手工批后的回补不得灌回刚撤回的 90 天手工批。
func TestS54P131UnconfirmedManualBatchUnwindsBeforeRegularAdjust(t *testing.T) {
	t.Run("路径甲_短效手工批先撤回且次日不吞真实扣费", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
		curNow := t0

		upstream := &stagedSyncResponse{
			balance: 100.0,
			rate:    12.35,
			nodes:   []colab.ListedAssignment{{Endpoint: "ep-p131-a", Accelerator: "A100"}},
		}
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P131-路径甲",
			Email:     "p131-a@example.invalid",
			Tier:      "pro_plus",
			Role:      "compute",
			CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "fixture",
				"expires_at":   t0.Add(72 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		// 第 1 步：官方同步落 90 天官方批 100.0。
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		// 第 2 步：模拟云卡停机估算预扣 20.0（谷歌尚未出账，90 天官方批剩 80.0）。
		curNow = t0.Add(5 * time.Minute)
		estISO := formatISOUTC(curNow)
		if _, err := store.SQL.Exec(`UPDATE cu_batches SET remaining_cu = remaining_cu - 20.0 WHERE account_id = ?`, acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`UPDATE accounts SET cu_balance = 80.0 WHERE id = ?`, acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`
			INSERT INTO ledger_records (
				id, account_id, account_alias, node_id, gpu_type, duration_minutes,
				cu_consumed, balance_adjustment_cu, mode, note, created_at
			) VALUES ('led-p131-est', ?, 'P131-路径甲', NULL, 'A100-40GB', 90, 20.0, 0, 'live', '节点停机估算（测试）', ?)`,
			acc.ID, estISO,
		); err != nil {
			t.Fatal(err)
		}
		// 第 3 步：管理员手工追加 30.0、有效期 1 天的短效手工批（本地余额变为 110.0）。
		manualBatch, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 30.0, ValidDays: 1, Note: "手工短效批"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		// 第 4 步：15 分钟后常规同步测得官方余额仍为 100.0。
		curNow = t0.Add(15 * time.Minute)
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		var manualRem float64
		if err := store.Reader().QueryRow(`SELECT remaining_cu FROM cu_batches WHERE id = ?`, manualBatch.ID).Scan(&manualRem); err != nil {
			t.Fatal(err)
		}
		if manualRem != 0 {
			t.Fatalf("未获官方印证的 1 天手工批未被优先撤回：manualRem=%.4f want=0", manualRem)
		}
		// 第 5 步：25 小时后（1 天手工批已过期），官方余额因真实消耗降为 85.0（实扣 15.0）。
		beforeNext := readSyncedState(t, store, acc.ID)
		curNow = t0.Add(25 * time.Hour)
		upstream.balance = 85.0
		res, err := svc.SyncAccount(ctx, acc.ID, "test")
		if err != nil {
			t.Fatal(err)
		}
		afterNext := readSyncedState(t, store, acc.ID)
		if res.CCUInfo.LoggedCUConsumed != 15.0 || round4(afterNext.charges-beforeNext.charges) != 15.0 || afterNext.adjustments != beforeNext.adjustments {
			t.Fatalf("次日 1 天手工批到期后吞掉真实官方扣费：logged=%.4f deltaCharges=%.4f deltaAdj=%.4f",
				res.CCUInfo.LoggedCUConsumed, afterNext.charges-beforeNext.charges, afterNext.adjustments-beforeNext.adjustments)
		}
	})

	t.Run("路径乙_默认90天手工批不反扣10天临期官方批", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
		curNow := t0

		upstream := &stagedSyncResponse{
			balance: 100.0,
			rate:    0,
		}
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P131-路径乙",
			Email:     "p131-b@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "fixture",
				"expires_at":   t0.Add(72 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		// 将原官方批次到期日设为剩余 10 天（14 天内临期批）。
		if _, err := store.SQL.Exec(`UPDATE cu_batches SET expires_at = ? WHERE account_id = ?`, formatISOUTC(t0.AddDate(0, 0, 10)), acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		// 追加默认 90 天 30.0 手工批。
		manualBatch, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 30.0, ValidDays: 90, Note: "默认90天手工批"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		// 15 分钟同步测得官方余额仍为 100.0。
		curNow = t0.Add(15 * time.Minute)
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		var manualRem, officialRem float64
		if err := store.Reader().QueryRow(`SELECT remaining_cu FROM cu_batches WHERE id = ?`, manualBatch.ID).Scan(&manualRem); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT remaining_cu FROM cu_batches WHERE account_id = ? AND id <> ?`, acc.ID, manualBatch.ID).Scan(&officialRem); err != nil {
			t.Fatal(err)
		}
		if manualRem != 0 || officialRem != 100.0 {
			t.Fatalf("未印证的 90 天手工批反扣了 10 天临期官方批：manualRem=%.4f officialRem=%.4f", manualRem, officialRem)
		}
		summary, err := svc.ListBatches(ctx, acc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if summary.ExpiringSoonCU != 100.0 {
			t.Fatalf("14 天临期预警金额被破坏：got=%.4f want=100.0", summary.ExpiringSoonCU)
		}
	})

	t.Run("路径丙_长效手工批叠加停机估算回补不得灌回手工批", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
		curNow := t0

		upstream := &stagedSyncResponse{
			balance: 100.0,
			rate:    0,
		}
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P131-路径丙",
			Email:     "p131-c@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "fixture",
				"expires_at":   t0.Add(72 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`UPDATE cu_batches SET expires_at = ? WHERE account_id = ?`, formatISOUTC(t0.AddDate(0, 0, 10)), acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		// 停机估算预扣 20.0（10 天官方批剩 80.0），再手工追加 90 天 30.0 批次。
		curNow = t0.Add(5 * time.Minute)
		if _, err := store.SQL.Exec(`UPDATE cu_batches SET remaining_cu = 80.0 WHERE account_id = ?`, acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`UPDATE accounts SET cu_balance = 80.0 WHERE id = ?`, acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`
			INSERT INTO ledger_records (
				id, account_id, account_alias, node_id, gpu_type, duration_minutes,
				cu_consumed, balance_adjustment_cu, mode, note, created_at
			) VALUES ('led-p131-est-c', ?, 'P131-路径丙', NULL, 'A100-40GB', 90, 20.0, 0, 'live', '节点停机估算（测试）', ?)`,
			acc.ID, formatISOUTC(curNow),
		); err != nil {
			t.Fatal(err)
		}
		manualBatch, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 30.0, ValidDays: 90, Note: "长效手工批"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		curNow = t0.Add(15 * time.Minute)
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		var manualRem, officialRem float64
		if err := store.Reader().QueryRow(`SELECT remaining_cu FROM cu_batches WHERE id = ?`, manualBatch.ID).Scan(&manualRem); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT remaining_cu FROM cu_batches WHERE account_id = ? AND id <> ?`, acc.ID, manualBatch.ID).Scan(&officialRem); err != nil {
			t.Fatal(err)
		}
		if manualRem != 0 || officialRem != 100.0 {
			t.Fatalf("停机估算回补被灌回刚撤回的长效手工批：manualRem=%.4f officialRem=%.4f", manualRem, officialRem)
		}
	})
}

// TestS54S53P227DeleteExpiredBatchesPreservesObservedBalance 验证 S53-P2-27：
// DeleteExpiredBatches 清理已过期或已耗尽批次时只刷新本地 cu_balance，绝不得覆写官方观测基准 last_cu_observed_balance。
func TestS54S53P227DeleteExpiredBatchesPreservesObservedBalance(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "S53P227-清理过期批",
		Email:     "s53p227@example.invalid",
		Tier:      "pro",
		Role:      "compute",
		CUBalance: 0,
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	nowISO := formatISOUTC(now)
	// 预设官方观测基准为 100.0，但本地因停机估算扣减后有效批次余 80.0，另含 1 笔已过期残批与 1 笔已耗尽批。
	if _, err := store.SQL.Exec(`
		UPDATE accounts SET cu_balance = 80.0, last_cu_observed_at = ?, last_cu_observed_balance = 100.0 WHERE id = ?`,
		nowISO, acc.ID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
		('batch-p227-active', ?, 100.0, 80.0, ?, ?, '有效官方批', 1),
		('batch-p227-expired', ?, 10.0, 5.0, ?, ?, '已过期残批', 1),
		('batch-p227-zero', ?, 10.0, 0.0, ?, ?, '已耗尽批', 1)`,
		acc.ID, nowISO, formatISOUTC(now.AddDate(0, 0, 30)),
		acc.ID, nowISO, formatISOUTC(now.Add(-time.Hour)),
		acc.ID, nowISO, formatISOUTC(now.AddDate(0, 0, 30)),
	); err != nil {
		t.Fatal(err)
	}

	deleted, err := svc.DeleteExpiredBatches(ctx, acc.ID, "admin")
	if err != nil {
		t.Fatalf("清理过期批次失败：%v", err)
	}
	if deleted != 2 {
		t.Fatalf("期望清理 2 笔，实际 %d", deleted)
	}
	var cuBal, obsBal float64
	if err := store.Reader().QueryRow(`SELECT cu_balance, last_cu_observed_balance FROM accounts WHERE id = ?`, acc.ID).Scan(&cuBal, &obsBal); err != nil {
		t.Fatal(err)
	}
	if cuBal != 80.0 || obsBal != 100.0 {
		t.Fatalf("DeleteExpiredBatches 覆写了官方观测基准：cuBal=%.4f obsBal=%.4f (want 80.0 / 100.0)", cuBal, obsBal)
	}
}

// TestS54P235SyncAndBatchAuditsAtomicWithTransaction 验证 P2-35：
//  1. account.sync_live 审计必须在同步写事务内随余额与冲回/调整原子提交，事务提交后即使上下文立即取消，
//     也不得丢失同步边界审计、且下期月度套餐区间判定保持确定；
//  2. account.batch_add 与 account.batch_deleted 审计同样随批次写事务原子提交，不受提交后上下文取消影响。
func TestS54P235SyncAndBatchAuditsAtomicWithTransaction(t *testing.T) {
	t.Run("同步写事务提交后断连不丢失account.sync_live且下期套餐区间确定", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		tSample := t0.Add(15 * time.Minute)
		tListDone := tSample.Add(3 * time.Second)
		curNow := t0

		upstream := &stagedSyncResponse{
			balance: 100.0,
			rate:    0,
			nodes:   nil,
		}
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P235-同步审计原子性",
			Email:     "p235-sync@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "fixture",
				"expires_at":   t0.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		// T0 建立基线观察（余额 100）。
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		// 挂一张待消失旧卡，使本轮同步在 tx.Commit() 后必然触发 onNodeInvalidated 回调。
		if _, err := store.SQL.Exec(`
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES ('node-p235-gone', '待消失卡', 'colab', ?, 'T4-16GB', 1.96, 'running',
				'ep-p235-gone', 'live', 0, ?, ?, ?)`,
			acc.ID, formatISOUTC(t0), formatISOUTC(t0), formatISOUTC(t0),
		); err != nil {
			t.Fatal(err)
		}

		// T1：余额骤降 50（触发同轮账号余额调整），且清单跨 3 秒返回。
		curNow = tSample
		upstream.balance = 50.0
		upstream.rate = 0
		upstream.nodes = nil
		upstream.wait = func(context.Context) error {
			curNow = tListDone
			return nil
		}

		syncCtx, cancelSync := context.WithCancel(ctx)
		defer cancelSync()
		// 在 tx.Commit() 之后、旧版事务外 writeAuditLog 之前立刻取消上下文。
		svc.SetOnNodeInvalidated(func(string) { cancelSync() })

		_, _ = svc.SyncAccount(syncCtx, acc.ID, "test")

		// 确认事务本身已提交（节点已停、余额已变 50）。
		var bal float64
		if err := store.Reader().QueryRow(`SELECT cu_balance FROM accounts WHERE id = ?`, acc.ID).Scan(&bal); err != nil {
			t.Fatal(err)
		}
		if bal != 50.0 {
			t.Fatalf("测试前提未满足：同步写事务应已提交余额 50，实际 %.2f", bal)
		}

		// 核验 account.sync_live 审计已随事务原子落盘，且能被 plan_history 识别以排除同轮余额调整。
		var syncAudits int
		if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE resource = ? AND action = 'account.sync_live' AND status = 'ok'`, acc.ID).Scan(&syncAudits); err != nil {
			t.Fatal(err)
		}
		if syncAudits != 2 {
			t.Fatalf("事务提交后上下文取消导致 account.sync_live 审计丢失：syncAudits=%d want=2", syncAudits)
		}
		bal50 := 50.0
		c := entitlementCache{
			LastBalanceAt:       formatISOUTC(tSample),
			LastReportedBalance: &bal50,
		}
		if err := svc.readPlanInterval(ctx, acc.ID, &c, 150.0, tSample.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if c.pending.uncertain {
			t.Fatalf("同轮跨秒余额调整未被原子落盘的 account.sync_live 归回起点采样，致下期套餐窗口被标为不确定")
		}
	})

	t.Run("手工加批与删批在事务提交后断连不丢失审计", func(t *testing.T) {
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P235-批次审计原子性",
			Email:     "p235-batch@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		addCtx, cancelAdd := context.WithCancel(ctx)
		defer cancelAdd()
		svc.SetOnBatchesChanged(func() { cancelAdd() })
		added, err := svc.AddBatch(addCtx, acc.ID, AddBatchInput{GrantedCU: 10, ValidDays: 30, Note: "手工加批"}, "admin")
		if err != nil {
			t.Fatalf("加批失败：%v", err)
		}

		delCtx, cancelDel := context.WithCancel(ctx)
		defer cancelDel()
		svc.SetOnBatchesChanged(func() { cancelDel() })
		if _, err := svc.DeleteBatch(delCtx, acc.ID, added.ID, "admin"); err != nil {
			t.Fatalf("删批失败：%v", err)
		}

		var addCnt, delCnt int
		if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE resource = ? AND action = 'account.batch_add' AND status = 'ok'`, acc.ID).Scan(&addCnt); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE resource = ? AND action = 'account.batch_deleted' AND status = 'ok'`, acc.ID).Scan(&delCnt); err != nil {
			t.Fatal(err)
		}
		if addCnt != 1 || delCnt != 1 {
			t.Fatalf("批次提交后上下文取消导致审计丢失：addCnt=%d delCnt=%d (want 1, 1)", addCnt, delCnt)
		}
	})
}

// TestS54S53P221ReconcileScheduleIncludesPendingStopAndUnlocatedWinner 验证 S53-P2-21：
// 后台自动对账调度必须纳入：
// 1. 存在 status='stopped' AND verified_stopped=0（未核实停机云卡）的活跃计算/混合账号；
// 2. 存在未核销 racer.winner_unlocated（mode='live'，7 天内）告警的空闲活跃计算/混合账号；
// 同时排除已确认停机卡、已核销告警、演练模式告警及非活跃/纯存储账号。
func TestS54S53P221ReconcileScheduleIncludesPendingStopAndUnlocatedWinner(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
	nowISO := formatISOUTC(now)

	mkAcc := func(alias, role, status string) string {
		a, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: alias, Email: alias + "@example.invalid", Role: role, Tier: "pro", CUBalance: 100,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if status != "active" {
			if _, err := store.SQL.Exec(`UPDATE accounts SET status = ? WHERE id = ?`, status, a.ID); err != nil {
				t.Fatal(err)
			}
		}
		return a.ID
	}

	// 1. 应纳入：待复核停机云卡（verified_stopped=0）。
	accPendingStop := mkAcc("p221-pending-stop", "compute", "active")
	if _, err := store.SQL.Exec(`
		INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-p221-pending', '待复核卡', 'colab', ?, 'T4-16GB', 0, 'stopped',
			'ep-p221-pending', 'live', 0, ?, ?, ?)`,
		accPendingStop, nowISO, nowISO, nowISO,
	); err != nil {
		t.Fatal(err)
	}

	// 2. 应排除：已确认停机云卡（verified_stopped=1）。
	accVerifiedStop := mkAcc("p221-verified-stop", "compute", "active")
	if _, err := store.SQL.Exec(`
		INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-p221-verified', '已停卡', 'colab', ?, 'T4-16GB', 0, 'stopped',
			'ep-p221-verified', 'live', 1, ?, ?, ?)`,
		accVerifiedStop, nowISO, nowISO, nowISO,
	); err != nil {
		t.Fatal(err)
	}

	// 3. 应纳入：存在未核销 live 未定位胜卡告警的空闲账号。
	accUnlocated := mkAcc("p221-unlocated", "hybrid", "active")
	addNotice44(t, store, "notice-p221-open", accUnlocated, "ep-p221-unloc", "", now.Add(-2*time.Hour))

	// 4. 应排除：未定位胜卡告警已写入 wack- 确认核销的空闲账号。
	accAcked := mkAcc("p221-acked", "compute", "active")
	addNotice44(t, store, "notice-p221-acked", accAcked, "ep-p221-acked", "", now.Add(-2*time.Hour))
	if _, err := store.SQL.Exec(`
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, created_at)
		VALUES ('wack-notice-p221-acked', 'system', 'pool.winner_reviewed', 'notice-p221-acked', 'ok', '已核销', ?)`,
		now.Add(-time.Hour).Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}

	// 5. 应排除：仅有 8 天前超窗未定位告警或纯存储/冻结账号。
	accStale := mkAcc("p221-stale", "compute", "active")
	addNotice44(t, store, "notice-p221-stale", accStale, "ep-p221-stale", "", now.Add(-8*24*time.Hour))
	accFrozen := mkAcc("p221-frozen", "compute", "frozen")
	addNotice44(t, store, "notice-p221-frozen", accFrozen, "ep-p221-frozen", "", now.Add(-time.Hour))

	ids, err := svc.ListActiveColabAccountIDsForReconcile(ctx)
	if err != nil {
		t.Fatalf("查询自动对账目标失败：%v", err)
	}
	gotSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		gotSet[id] = true
	}
	if !gotSet[accPendingStop] || !gotSet[accUnlocated] || len(gotSet) != 2 {
		t.Fatalf("自动对账调度筛选遗漏或误纳：got=%v want=[%s, %s]", ids, accPendingStop, accUnlocated)
	}
}

// TestS54REV205ExhaustedManualBatchDoesNotRefillOnSettlementOffset 验证 REV2-05（P1-31 复审相邻漏口）：
// 1. 未获官方印证的手工批次在同步前已被停机估算耗尽至 0 时，后续冲回估算必须排除手工批、回补原临期官方批，严禁复活手工批；
// 2. 部分印证（officialGain > 0 且 unwind > 0）且手工批已耗尽时，手工批回补上限不得超过已获官方印证额度，其余回补原临期官方批。
func TestS54REV205ExhaustedManualBatchDoesNotRefillOnSettlementOffset(t *testing.T) {
	t.Run("未印证手工批被停机估算耗尽后不得被冲回重新灌满", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
		curNow := t0

		upstream := &stagedSyncResponse{
			balance: 5.0,
			rate:    0,
		}
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "REV205-耗尽手工批",
			Email:     "rev205-a@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "fixture",
				"expires_at":   t0.Add(72 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		// 10 天到期官方批 off1（granted=100, remaining=5，官方观测=5）。
		if _, err := store.SQL.Exec(`UPDATE cu_batches SET expires_at = ?, remaining_cu = 5.0 WHERE account_id = ?`, formatISOUTC(t0.AddDate(0, 0, 10)), acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`UPDATE accounts SET cu_balance = 5.0 WHERE id = ?`, acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		// 用户手工追加 90 天批 m1（10.0 CU），本地余额 15.0。
		m1, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 10.0, ValidDays: 90, Note: "长效手工批"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		// 停机估算按 FIFO 扣减 15.0 CU，将 off1 与 m1 全部扣至 0。
		curNow = t0.Add(5 * time.Minute)
		if _, err := store.SQL.Exec(`UPDATE cu_batches SET remaining_cu = 0 WHERE account_id = ?`, acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`UPDATE accounts SET cu_balance = 0 WHERE id = ?`, acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`
			INSERT INTO ledger_records (
				id, account_id, account_alias, node_id, gpu_type, duration_minutes,
				cu_consumed, balance_adjustment_cu, mode, note, created_at
			) VALUES ('led-rev205-est-a', ?, 'REV205-耗尽手工批', NULL, 'A100-40GB', 60, 15.0, 0, 'live', '节点停机估算（耗尽测试）', ?)`,
			acc.ID, formatISOUTC(curNow),
		); err != nil {
			t.Fatal(err)
		}

		// 15 分钟同步测得官方余额仍为 5.0（未印证 m1）。
		curNow = t0.Add(15 * time.Minute)
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		var manualRem, officialRem float64
		if err := store.Reader().QueryRow(`SELECT remaining_cu FROM cu_batches WHERE id = ?`, m1.ID).Scan(&manualRem); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT remaining_cu FROM cu_batches WHERE account_id = ? AND id <> ?`, acc.ID, m1.ID).Scan(&officialRem); err != nil {
			t.Fatal(err)
		}
		if manualRem != 0 || officialRem != 5.0 {
			t.Fatalf("已耗尽的未印证手工批被停机估算冲回重新灌满：manualRem=%.4f officialRem=%.4f (want 0 / 5.0)", manualRem, officialRem)
		}
	})

	t.Run("部分印证且手工批已耗尽时回补上限不超过官方已印证增额", func(t *testing.T) {
		ctx := t.Context()
		t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
		curNow := t0

		upstream := &stagedSyncResponse{
			balance: 5.0,
			rate:    0,
		}
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "REV205-部分印证",
			Email:     "rev205-b@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "fixture",
				"expires_at":   t0.Add(72 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`UPDATE cu_batches SET expires_at = ?, remaining_cu = 5.0 WHERE account_id = ?`, formatISOUTC(t0.AddDate(0, 0, 10)), acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`UPDATE accounts SET cu_balance = 5.0 WHERE id = ?`, acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		// 手工加 90 天批 10.0 CU，随后停机估算扣 15.0 使两批均归零。
		m1, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 10.0, ValidDays: 90, Note: "部分印证手工批"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		curNow = t0.Add(5 * time.Minute)
		if _, err := store.SQL.Exec(`UPDATE cu_batches SET remaining_cu = 0 WHERE account_id = ?`, acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`UPDATE accounts SET cu_balance = 0 WHERE id = ?`, acc.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`
			INSERT INTO ledger_records (
				id, account_id, account_alias, node_id, gpu_type, duration_minutes,
				cu_consumed, balance_adjustment_cu, mode, note, created_at
			) VALUES ('led-rev205-est-b', ?, 'REV205-部分印证', NULL, 'A100-40GB', 60, 15.0, 0, 'live', '节点停机估算（部分印证测试）', ?)`,
			acc.ID, formatISOUTC(curNow),
		); err != nil {
			t.Fatal(err)
		}

		// 官方余额由 5.0 增至 9.0（真实增额 officialGain=4.0，未印证 unwind=6.0）。
		curNow = t0.Add(15 * time.Minute)
		upstream.balance = 9.0
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatal(err)
		}
		var manualRem, officialRem float64
		if err := store.Reader().QueryRow(`SELECT remaining_cu FROM cu_batches WHERE id = ?`, m1.ID).Scan(&manualRem); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT remaining_cu FROM cu_batches WHERE account_id = ? AND id <> ?`, acc.ID, m1.ID).Scan(&officialRem); err != nil {
			t.Fatal(err)
		}
		if manualRem != 4.0 || officialRem != 5.0 {
			t.Fatalf("部分印证场景手工批回补超过官方印证额或未回补原官方批：manualRem=%.4f officialRem=%.4f (want 4.0 / 5.0)", manualRem, officialRem)
		}
	})
}
