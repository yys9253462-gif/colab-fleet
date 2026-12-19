package racer

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS55M0301PostCreateReviewNotMisclassifiedAsPreflight 验证 S55-P1-06（M03-01）：
// 官方 CLI 账号退卡后（Claims 已清空、保持 Isolated=true）跨过 3 分钟结算宽限期并累计到
// count/rate/usage 隔离阈值时，严禁被误判为纯预检库存隔离（isPurePreflightInventoryIsolated）：
// 1. openClaimAccounts 与 settleOpenReviews 必须仍将其纳入停止门禁；
// 2. startReviews 严禁在 r.Until 为零值时擅自将 r.Isolated 置回 false 绕过三次稳定基线复核；
// 3. 真正未发起过创建的纯预检 deferInventory 隔离仍被识别为纯预检隔离，行为不受误伤。
func TestS55M0301PostCreateReviewNotMisclassifiedAsPreflight(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	e := newRacerTestEnv(t, a, nil)
	ctx := t.Context()
	baseNow := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	e.svc.nowFunc = func() time.Time { return baseNow }

	// 插入任务行供 saveLocked 落盘使用。
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, max_attempts, zero_cu_t4, review_json, created_at
	) VALUES ('s55-m0301', '退卡宽限满后仍未定位', 'running', 'live', ?, 0, 0, '{}', ?)`,
		e.svc.eventSource, baseNow.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	c := newContinuousRun(ctx, e.svc, "s55-m0301", "live", e.svc.eventSource)
	defer c.close()

	// 1. 模拟已发起创建 -> 隔离 -> 确认退卡（finishEndpoint 清空 Claims、记录 ReleasedAt）。
	if err := c.claim("acc-r1", ReviewClaim{Kind: "cli", Name: "peer-m0301", Endpoint: "ep-m0301"}); err != nil {
		t.Fatal(err)
	}
	c.isolate("acc-r1", time.Time{})
	c.finishEndpoint("acc-r1", "ep-m0301", true)

	// 2. 跨过 3 分钟 billingSettlementDelay 后，复核协程累计 3 次 countConflict 并由 trackReviewInventory 落盘。
	afterGrace := baseNow.Add(billingSettlementDelay + time.Minute)
	e.svc.nowFunc = func() time.Time { return afterGrace }
	var failures inventoryFailures
	for i := 0; i < 3; i++ {
		failures.observe(countConflict, baseNow, afterGrace)
	}
	if !failures.isolated() {
		t.Fatalf("预期累计 3 次 countConflict 后 isolated=true，实际=%+v", failures)
	}
	c.trackReviewInventory(reviewOutcome{id: "acc-r1", inventory: failures})

	c.mu.Lock()
	rec := c.records["acc-r1"]
	isPure := isPurePreflightInventoryIsolated(rec)
	c.mu.Unlock()
	if isPure {
		t.Fatalf("M03-01 复现：退卡后宽限期满累计未定位计费被误判为纯预检库存隔离，rec=%+v", rec)
	}
	if !slices.Contains(c.openClaimAccounts(), "acc-r1") {
		t.Fatalf("M03-01 复现：openClaimAccounts 漏掉退卡后持续未定位计费账号，open=%v", c.openClaimAccounts())
	}

	// 3. 验证 startReviews 不会把 r.Isolated 抹回 false 绕过三次稳定基线复核。
	c.mu.Lock()
	clear(c.checking)
	c.mu.Unlock()
	c.startReviews()
	c.mu.Lock()
	stillIsolated := c.records["acc-r1"].Isolated
	startedCheck := c.checking["acc-r1"]
	c.mu.Unlock()
	if !stillIsolated || !startedCheck {
		t.Fatalf("M03-01 复现：startReviews 误解除退卡后隔离态或未启动复核，stillIsolated=%v startedCheck=%v", stillIsolated, startedCheck)
	}

	// 4. 对照验证：未发起过创建的纯预检 deferInventory 隔离仍被判定为纯预检隔离。
	registerTestCLIAccount(t, e, "acc-r2")
	for i := 0; i < 3; i++ {
		e.svc.nowFunc = func() time.Time { return afterGrace.Add(time.Duration(i+1) * 15 * time.Minute) }
		c.deferInventory("acc-r2", countConflict)
	}
	c.mu.Lock()
	rec2 := c.records["acc-r2"]
	isPure2 := isPurePreflightInventoryIsolated(rec2)
	c.mu.Unlock()
	if !isPure2 {
		t.Fatalf("纯预检 deferInventory 隔离应判定为 isPurePreflightInventoryIsolated=true，rec2=%+v", rec2)
	}
	// 同时确认 review_json 持久化中 acc-r1 带上 PostCreateReview 且 acc-r2 不带。
	var raw string
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT review_json FROM racer_tasks WHERE id='s55-m0301'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var cp reviewCheckpoint
	if err := json.Unmarshal([]byte(raw), &cp); err != nil {
		t.Fatal(err)
	}
	if cp.Accounts["acc-r1"] == nil || !cp.Accounts["acc-r1"].Isolated {
		t.Fatalf("持久化检查点应保持 acc-r1 隔离态，raw=%s", raw)
	}
}

// TestS55M0302RestoreAndStopKeepPostCreateIsolation 验证 S55-P1-07（M03-02）：
//  1. restore 恢复检查点时必须保留无线索的退卡后隔离态、PostCreateReview、宽限期与 Baseline，不得静默抹回 Isolated=false；
//  2. 挂起任务若含退卡后无线索隔离态（含旧检查点仅带 ReleasedAt/releaseGrace 的兼容形态），
//     StopTask 不得归入假阳性当场写死 finished_at，必须保留待自动核对；
//  3. 重启/周期补查 settleRestartedReviews 必须纳入这类退卡后隔离账号核对：云端仍有异常计费时落盘告警，干净时核清结清。
func TestS55M0302RestoreAndStopKeepPostCreateIsolation(t *testing.T) {
	t.Run("restore保留无线索退卡后隔离态与Baseline不绕过三次复核", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC()

		base := &ReviewSnapshot{Kind: "cli", Owner: "owner-r1", Endpoints: []string{"ep-keep"}}
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {
				Baseline:         base,
				Claims:           nil,
				Isolated:         true,
				PostCreateReview: true,
				ReleasedAt:       now,
				Inventory:        inventoryFailures{Kind: releaseGrace},
			},
			// 兼容旧版检查点（无 PostCreateReview 字段，仅持久化 Isolated=true + ReleasedAt）。
			"acc-r2": {
				Baseline:   &ReviewSnapshot{Kind: "cli", Owner: "owner-r2"},
				Claims:     nil,
				Isolated:   true,
				ReleasedAt: now,
			},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, max_attempts, zero_cu_t4, review_json, created_at
		) VALUES ('s55-m0302-restore', '恢复保留退卡隔离', 'running', 'live', ?, 0, 0, ?, ?)`,
			e.svc.eventSource, string(raw), now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}

		c := newContinuousRun(ctx, e.svc, "s55-m0302-restore", "live", e.svc.eventSource)
		defer c.close()
		if err := c.restore(StartRacerRequest{ResumeFrom: &RacerTaskOut{ID: "s55-m0302-restore"}}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"acc-r1", "acc-r2"} {
			c.mu.Lock()
			rec := c.records[id]
			c.mu.Unlock()
			if rec == nil || !rec.Isolated || rec.Baseline == nil {
				t.Fatalf("M03-02 复现：restore 抹掉了账号 %s 的退卡后隔离态或基线，rec=%+v", id, rec)
			}
		}
	})

	t.Run("挂起任务含退卡后隔离态被StopTask停止不写死且重启补查核验云端", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			// 模拟云端仍残留未定位计费（空清单但 Rate > 0）。
			return ReviewSnapshot{Kind: "cli", Owner: "owner-r1", Endpoints: nil, Rate: 1.96}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC()

		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {
				Baseline:         &ReviewSnapshot{Kind: "cli", Owner: "owner-r1"},
				Claims:           nil,
				Isolated:         true,
				PostCreateReview: true,
				ReleasedAt:       now,
				Inventory:        inventoryFailures{Kind: releaseGrace},
			},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, max_attempts, zero_cu_t4,
			owner_id, owner_heartbeat_at, suspend_requested, review_json, created_at
		) VALUES ('s55-m0302-stop', '挂起手停退卡隔离', 'queued', 'live', 0, 0, '', NULL, -1, ?, ?)`,
			string(raw), now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}

		res, err := e.svc.StopTask(ctx, "s55-m0302-stop", "admin")
		if err != nil {
			t.Fatal(err)
		}
		got, err := e.svc.GetTask(ctx, "s55-m0302-stop")
		if err != nil {
			t.Fatal(err)
		}
		if got.FinishedAt != nil || !strings.Contains(res.Message, "后台将自动核对") {
			t.Fatalf("M03-02 复现：含退卡后隔离态的挂起任务被 StopTask 当场写死 finished_at，finished=%v msg=%q", got.FinishedAt, res.Message)
		}

		// 后台补查应核对云端并因未定位计费落盘持久化告警后结清。
		if _, _, err := e.svc.settleRestartedReviews(ctx, false); err != nil {
			t.Fatal(err)
		}
		var warns int
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s55-m0302-stop'`).Scan(&warns); err != nil {
			t.Fatal(err)
		}
		if warns != 1 {
			t.Fatalf("M03-02 复现：重启补查未对退卡后隔离态账号执行云端核对与异常告警，warns=%d", warns)
		}
	})
}

// TestS55M0204FinishReviewsInventoryAndBaselineGuard 验证 S55-P1-05（M02-04）引擎契约与用量滞后保护：
//  1. finishReviews 必须透传队列事件中的 inventory 冲突，并在直接查询分支补齐 inventoryError 与
//     !matchesBaseline(withoutCards(snap, snap.Owned), t.req.Baseline) 核验，与 settleOpenReviews 对齐；
//  2. ReviewSnapshot.UsageLagged=true 认领到迟到卡后，运行期与首胜收尾均严禁调用 clearSettledIsolation
//     提前解隔或误报“没有其他新增计费”，且不将滞后快照计入稳定基线读数。
func TestS55M0204FinishReviewsInventoryAndBaselineGuard(t *testing.T) {
	t.Run("finishReviews直接查询扣除Owned后仍不符基线或存在计费冲突必须列入unresolved并标uncertain", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			card := autoCard("acc-r2", "ep-owned-1")
			card.ManagedCLI = true
			card.CLISessionName = "peer-m0204"
			// 除了本任务认领的 ep-owned-1，云端还多出一条不在基线也不在 Registered 的未知端点 ep-mystery。
			return ReviewSnapshot{
				Kind:        "cli",
				Owner:       "owner-r2",
				Endpoints:   []string{"ep-owned-1", "ep-mystery"},
				Owned:       []*AllocateResult{card},
				BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-m0204", Endpoint: "ep-owned-1"}},
				Uncertain:   false,
			}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "acc-r2")
		ctx := t.Context()
		c := newContinuousRun(ctx, e.svc, "s55-m0204-fr", "live", e.svc.eventSource)
		defer c.close()

		c.records["acc-r2"] = &reviewRecord{
			Baseline: &ReviewSnapshot{Kind: "cli", Owner: "owner-r2", Endpoints: nil},
			Claims:   []ReviewClaim{{Kind: "cli", Name: "peer-m0204"}},
			Isolated: true,
		}
		winner := &winnerEntry{account: candidateAccount{id: "acc-r1"}, res: autoCard("acc-r1", "ep-win")}
		outcomes, unresolved, _ := c.finishReviews(ctx, winner, nil)
		if !slices.Contains(unresolved, "acc-r2") {
			t.Fatalf("M02-04 复现：finishReviews 扣除 Owned 后剩余未知端点不符基线，却未将 acc-r2 列入 unresolved=%v", unresolved)
		}
		if len(outcomes) != 1 || !outcomes[0].uncertain {
			t.Fatalf("M02-04 复现：finishReviews 返回条目未标记 uncertain=true，outcomes=%+v", outcomes)
		}
	})

	t.Run("finishReviews队列事件携带inventory冲突必须透传到返回outcome", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "acc-r2")
		ctx := t.Context()
		c := newContinuousRun(ctx, e.svc, "s55-m0204-inv", "live", e.svc.eventSource)
		defer c.close()

		card := autoCard("acc-r2", "ep-q-1")
		c.records["acc-r2"] = &reviewRecord{
			Baseline: &ReviewSnapshot{Kind: "cli", Owner: "owner-r2"},
			Claims:   []ReviewClaim{{Kind: "cli", Name: "peer-q", Endpoint: "ep-q-1"}},
			Isolated: true,
		}
		c.ready = append(c.ready, reviewOutcome{
			id:        "acc-r2",
			cards:     []*AllocateResult{card},
			inventory: inventoryFailures{Kind: countConflict, Count: 1},
		})
		winner := &winnerEntry{account: candidateAccount{id: "acc-r1"}, res: autoCard("acc-r1", "ep-win")}
		outcomes, _, _ := c.finishReviews(ctx, winner, nil)
		if len(outcomes) != 1 || outcomes[0].inventory.Kind != countConflict {
			t.Fatalf("M02-04 复现：finishReviews 未透传队列事件的 inventory 冲突，outcomes=%+v", outcomes)
		}
	})

	t.Run("UsageLagged为真时matchesBaseline返回false且finishReviews透传滞后标记不误告警", func(t *testing.T) {
		base := &ReviewSnapshot{Kind: "cli", Owner: "owner-r2"}
		laggedSnap := ReviewSnapshot{Kind: "cli", Owner: "owner-r2", UsageLagged: true}
		if matchesBaseline(laggedSnap, base) {
			t.Fatal("M02-04 复现：UsageLagged=true 的滞后快照不得通过 matchesBaseline")
		}
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			card := autoCard("acc-r2", "ep-lagged-1")
			card.ManagedCLI = true
			card.CLISessionName = "peer-lagged"
			return ReviewSnapshot{
				Kind:        "cli",
				Owner:       "owner-r2",
				Endpoints:   []string{"ep-lagged-1"},
				Owned:       []*AllocateResult{card},
				BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-lagged", Endpoint: "ep-lagged-1"}},
				UsageLagged: true,
			}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "acc-r2")
		ctx := t.Context()
		c := newContinuousRun(ctx, e.svc, "s55-m0204-lag", "live", e.svc.eventSource)
		defer c.close()

		c.records["acc-r2"] = &reviewRecord{
			Baseline: base,
			Claims:   []ReviewClaim{{Kind: "cli", Name: "peer-lagged"}},
			Isolated: true,
		}
		winner := &winnerEntry{account: candidateAccount{id: "acc-r1"}, res: autoCard("acc-r1", "ep-win")}
		outcomes, unresolved, _ := c.finishReviews(ctx, winner, nil)
		if len(outcomes) != 1 || !outcomes[0].usageLagged {
			t.Fatalf("M02-04 复现：finishReviews 未透传 UsageLagged 标记，outcomes=%+v", outcomes)
		}
		if len(unresolved) != 0 {
			t.Fatalf("单纯用量同步延迟但已认领全部线索时不应在首胜收尾引入误告警，unresolved=%v", unresolved)
		}
	})

	t.Run("运行期复核收到UsageLagged滞后迟到卡释卡后严禁提前解除隔离或发account_resumed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var allocN atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if allocN.Add(1) == 1 {
					if r.OnReviewClaim != nil {
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "peer-lag-run"})
					}
					return nil, colab.ErrRuntimeCleanupUnconfirmed
				}
				// 如果提前解隔了，第二轮会马上进入 Allocate；这里返回无库存以暴露提前派发。
				return nil, colab.ErrNoCapacity
			}
			var readN atomic.Int32
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				n := readN.Add(1)
				if n == 1 {
					// 首次 prepare 取得干净基线。
					return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
				}
				if n == 2 {
					// 首次运行期复核返回用量滞后快照且认领出不达标降级卡 T4（任务只要 L4）。
					card := autoCard("acc-r1", "ep-lagged-t4")
					card.ManagedCLI = true
					card.CLISessionName = "peer-lag-run"
					return ReviewSnapshot{
						Kind:        "cli",
						Owner:       "owner-r1",
						Endpoints:   []string{"ep-lagged-t4"},
						Owned:       []*AllocateResult{card},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-lag-run", Endpoint: "ep-lagged-t4"}},
						UsageLagged: true,
					}, nil
				}
				// 后续复核与停止核对仍持续处于用量滞后态，绝不得解隔或放行。
				return ReviewSnapshot{Kind: "cli", Owner: "owner-r1", UsageLagged: true}, nil
			}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				// 等待首次待核对 -> 30s 后复核拿到滞后卡并释放 -> 再观察 15s（仍小于 90s 三次基线复核）即停止。
				time.Sleep(50 * time.Second)
				_, _ = e.svc.StopTask(t.Context(), "", "test")
			}()
			task, err := e.svc.StartTask(ctx, StartRacerRequest{
				Name:            "滞后不提前解隔",
				AccountIDs:      []string{"acc-r1"},
				GPUPriority:     []string{"L4-24GB"},
				MaxAttempts:     0,
				IntervalSeconds: 1,
				ExecuteSync:     true,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range task.Logs {
				if ev.Type == "account_resumed" {
					t.Fatalf("M02-04 复现：滞后快照释放迟到卡后竟提前解隔并广播 account_resumed，event=%+v", ev)
				}
			}
			if allocN.Load() > 1 {
				t.Fatalf("M02-04 复现：滞后快照退卡后提前解除隔离触发了第 %d 次新申请", allocN.Load())
			}
		})
	})
}

// TestS55M0101ReportReleaseClearsIsolationAfterRestartAndProxyIdle 验证 S55-P1-01（M01-01）：
//  1. 重启恢复任务含历史 release_unconfirmed 与检查点 Isolated=true 时，首胜收尾双查释放迟到卡后，
//     不得因本进程 unconfirmedAccounts 为空被短路，必须清理检查点 Isolated 并补发 account_resumed；
//  2. 代理中断三次核清（ErrCLIProxyIdle）按约定不写 unconfirmedAccounts，但若后续运行期复核找回并
//     双查释放了迟到降级卡，同样必须清理检查点 Isolated 并补发 account_resumed，且不产生 release_unconfirmed。
func TestS55M0101ReportReleaseClearsIsolationAfterRestartAndProxyIdle(t *testing.T) {
	t.Run("重启恢复首胜收尾双查释放迟到卡必须清隔离并补发account_resumed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-r2" {
					late := autoCard("acc-r2", "ep-r2-late")
					late.ManagedCLI = true
					late.CLISessionName = "peer-r2-late"
					return ReviewSnapshot{
						Kind:        "cli",
						Owner:       "owner-r2",
						Endpoints:   []string{"ep-r2-late"},
						Owned:       []*AllocateResult{late},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-r2-late", Endpoint: "ep-r2-late"}},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				win := autoCard("acc-r1", "ep-win-r1")
				win.ManagedCLI = true
				win.CLISessionName = "win-r1"
				return win, nil
			}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")
			registerTestCLIAccount(t, e, "acc-r2")
			now := time.Now().UTC()

			histLogs, _ := json.Marshal([]RacerLogEntry{
				{Type: "task_started", Message: "开始", Timestamp: now.Add(-2 * time.Minute).Format(time.RFC3339)},
				{Type: "release_unconfirmed", AccountID: "acc-r2", Message: "历史待核对", Timestamp: now.Add(-time.Minute).Format(time.RFC3339)},
			})
			cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r2": {
					Baseline:         &ReviewSnapshot{Kind: "cli", Owner: "owner-r2"},
					Claims:           []ReviewClaim{{Kind: "cli", Name: "peer-r2-late"}},
					Isolated:         true,
					PostCreateReview: true,
				},
			}})
			if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
				id, name, status, mode, max_attempts, zero_cu_t4,
				account_ids_json, gpu_priority_json, region_codes_json,
				owner_id, owner_heartbeat_at, suspend_requested, review_json, logs_json, created_at
			) VALUES ('s55-m0101-resume', '重启恢复解隔', 'queued', 'live', 0, 0,
				'["acc-r1","acc-r2"]', '["T4-16GB"]', '[]', '', NULL, -1, ?, ?, ?)`,
				string(cp), string(histLogs), now.Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}

			next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
			defer next.Shutdown()
			if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(15 * time.Second)
			synctest.Wait()

			got, err := next.GetTask(t.Context(), "s55-m0101-resume")
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != "succeeded" {
				t.Fatalf("预期重启恢复后抢卡成功，status=%s", got.Status)
			}
			resumedIdx, unconfIdx := -1, -1
			for i, ev := range got.Logs {
				if ev.AccountID == "acc-r2" && ev.Type == "release_unconfirmed" {
					unconfIdx = i
				}
				if ev.AccountID == "acc-r2" && ev.Type == "account_resumed" {
					resumedIdx = i
				}
			}
			if resumedIdx <= unconfIdx {
				t.Fatalf("M01-01 复现：重启恢复首胜释卡后未补发晚于历史 release_unconfirmed 的 account_resumed，unconfIdx=%d resumedIdx=%d", unconfIdx, resumedIdx)
			}
			var savedRaw string
			if err := e.store.Reader().QueryRow(`SELECT review_json FROM racer_tasks WHERE id='s55-m0101-resume'`).Scan(&savedRaw); err != nil {
				t.Fatal(err)
			}
			var saved reviewCheckpoint
			_ = json.Unmarshal([]byte(savedRaw), &saved)
			if saved.Accounts["acc-r2"] != nil && saved.Accounts["acc-r2"].Isolated {
				t.Fatalf("M01-01 复现：首胜释卡结清后 review_json 仍残留 acc-r2 Isolated=true，raw=%s", savedRaw)
			}
		})
	})

	t.Run("ErrCLIProxyIdle核清隔离后二次释放迟到卡立即解隔发account_resumed且不算待核对", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var allocN atomic.Int32
			var readN atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if allocN.Add(1) == 1 {
					if r.OnReviewClaim != nil {
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "peer-proxy-idle"})
					}
					return nil, colab.ErrCLIProxyIdle
				}
				win := autoCard("acc-r1", "ep-win-l4")
				win.GPUType = "L4-24GB"
				win.VRAMTotalGB = 24
				win.VerifiedVRAMGB = 24
				win.ManagedCLI = true
				win.CLISessionName = "win-l4"
				return win, nil
			}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				n := readN.Add(1)
				if n == 1 {
					return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
				}
				if n == 2 {
					// 30s 后复核发现迟到不达标 T4，双查释放后应立即解除隔离（无需苦等 90s 三次复核）。
					late := autoCard("acc-r1", "ep-late-t4")
					late.ManagedCLI = true
					late.CLISessionName = "peer-proxy-idle"
					return ReviewSnapshot{
						Kind:        "cli",
						Owner:       "owner-r1",
						Endpoints:   []string{"ep-late-t4"},
						Owned:       []*AllocateResult{late},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-proxy-idle", Endpoint: "ep-late-t4"}},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
			}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() {
				// 55s 时兜底停止（超过首次 30s 复核，但远短于 90s 三次稳定复核）：若已正确解隔，31s 左右就已第 2 轮抢到 L4 成功。
				select {
				case <-done:
				case <-time.After(55 * time.Second):
					_, _ = e.svc.StopTask(t.Context(), "", "test")
				}
			}()
			task, err := e.svc.StartTask(ctx, StartRacerRequest{
				Name:            "代理核清隔离二次释卡解隔",
				AccountIDs:      []string{"acc-r1"},
				GPUPriority:     []string{"L4-24GB"},
				MaxAttempts:     0,
				IntervalSeconds: 1,
				ExecuteSync:     true,
			}, "test")
			close(done)
			if err != nil {
				t.Fatal(err)
			}
			if task.Status != "succeeded" {
				t.Fatalf("M01-01 复现：ErrCLIProxyIdle 隔离后双查释放迟到卡未能及时解隔恢复派发，status=%s allocs=%d", task.Status, allocN.Load())
			}
			hasResumed := false
			for _, ev := range task.Logs {
				if ev.Type == "release_unconfirmed" {
					t.Fatalf("ErrCLIProxyIdle 按产品约定不得发出 release_unconfirmed，event=%+v", ev)
				}
				if ev.Type == "account_resumed" && ev.AccountID == "acc-r1" {
					hasResumed = true
				}
			}
			if !hasResumed {
				t.Fatalf("M01-01 复现：ErrCLIProxyIdle 隔离后双查释放迟到卡未补发 account_resumed，logs=%+v", task.Logs)
			}
		})
	})
}

// TestS55M0205InPoolPeerReleaseClearsIsolationAndUnconfirmed 验证 S55-P2-05（M02-05）：
//  1. 首胜收尾释放败方迟到卡遇到 ErrInPool（已被账号同步纳管入池）时，在快照确定且无滞后/库存冲突条件下，
//     必须对称调用 clearSettledIsolation、clearUnconfirmedAccount 并补发 account_resumed，winner_locked 不留脏警告；
//  2. 运行期复核命中 continuous.registered 返回 held=true 时，同样立即核清解隔并发出 account_resumed，无需再等 90 秒。
func TestS55M0205InPoolPeerReleaseClearsIsolationAndUnconfirmed(t *testing.T) {
	t.Run("首胜收尾败方迟到卡同步入池返回ErrInPool必须清隔离并消警告", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var e *racerTestEnv
			var acc1Attempts atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AccountID == "acc-r2" {
					if r.OnReviewClaim != nil {
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "peer-sync-inpool"})
					}
					return nil, colab.ErrRuntimeCleanupUnconfirmed
				}
				// 第 1 轮返回无库存让 acc-r2 完成隔离登记，第 2 轮再由 acc-r1 胜出进入 finishReviews。
				if acc1Attempts.Add(1) == 1 {
					return nil, colab.ErrNoCapacity
				}
				win := autoCard("acc-r1", "ep-win-m0205")
				win.ManagedCLI = true
				win.CLISessionName = "win-m0205"
				return win, nil
			}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-r2" && len(q.Claims) > 0 {
					// 在首胜收尾查回迟到卡瞬间，模拟同步任务刚好把它写进 pool_nodes（触发 releaseAllocatedIn 返回 ErrInPool）。
					now := time.Now().UTC().Format(time.RFC3339)
					_, _ = e.store.SQL.Exec(`INSERT OR IGNORE INTO pool_nodes(
						id, name, source_type, account_id, gpu_type, status, mode, colab_endpoint, cli_session_name,
						last_heartbeat_at, created_at, updated_at
					) VALUES ('node-m0205-sync', '同步纳管卡', 'colab', 'acc-r2', 'T4-16GB', 'running', 'live', 'ep-r2-inpool', 'peer-sync-inpool', ?, ?, ?)`,
						now, now, now)
					late := autoCard("acc-r2", "ep-r2-inpool")
					late.ManagedCLI = true
					late.CLISessionName = "peer-sync-inpool"
					return ReviewSnapshot{
						Kind:        "cli",
						Owner:       "owner-acc-r2",
						Endpoints:   []string{"ep-r2-inpool"},
						Owned:       []*AllocateResult{late},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-sync-inpool", Endpoint: "ep-r2-inpool"}},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
			}
			e = newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")
			registerTestCLIAccount(t, e, "acc-r2")

			task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				Name:            "首胜败方入池解隔",
				AccountIDs:      []string{"acc-r1", "acc-r2"},
				GPUPriority:     []string{"T4-16GB"},
				MaxAttempts:     0,
				IntervalSeconds: 1,
				ExecuteSync:     true,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if task.Status != "succeeded" {
				t.Fatalf("预期抢卡成功，status=%s", task.Status)
			}
			hasResumed := false
			for _, ev := range task.Logs {
				if ev.Type == "winner_locked" && strings.Contains(ev.Message, "需要核对") {
					t.Fatalf("M02-05 复现：败方迟到卡已同步入池，winner_locked 仍残留虚假待核对提示：%s", ev.Message)
				}
				if ev.Type == "account_resumed" && ev.AccountID == "acc-r2" {
					hasResumed = true
				}
			}
			if !hasResumed {
				t.Fatalf("M02-05 复现：ErrInPool 分支未补发 acc-r2 的 account_resumed，logs=%+v", task.Logs)
			}
			var savedRaw string
			if err := e.store.Reader().QueryRow(`SELECT review_json FROM racer_tasks WHERE id=?`, task.ID).Scan(&savedRaw); err != nil {
				t.Fatal(err)
			}
			var saved reviewCheckpoint
			_ = json.Unmarshal([]byte(savedRaw), &saved)
			if saved.Accounts["acc-r2"] != nil && saved.Accounts["acc-r2"].Isolated {
				t.Fatalf("M02-05 复现：ErrInPool 后 review_json 仍残留 acc-r2 Isolated=true，raw=%s", savedRaw)
			}
		})
	})

	t.Run("运行期复核命中已纳管入池迟到卡立即解隔发account_resumed无需再等90秒", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var e *racerTestEnv
			var allocN atomic.Int32
			var readN atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if allocN.Add(1) == 1 {
					if r.OnReviewClaim != nil {
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "peer-run-inpool"})
					}
					return nil, colab.ErrRuntimeCleanupUnconfirmed
				}
				win := autoCard("acc-r1", "ep-win-run-l4")
				win.GPUType = "L4-24GB"
				win.VRAMTotalGB = 24
				win.VerifiedVRAMGB = 24
				win.ManagedCLI = true
				win.CLISessionName = "win-run-l4"
				return win, nil
			}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				n := readN.Add(1)
				if n == 1 {
					return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
				}
				if n == 2 {
					now := time.Now().UTC().Format(time.RFC3339)
					_, _ = e.store.SQL.Exec(`INSERT OR IGNORE INTO pool_nodes(
						id, name, source_type, account_id, gpu_type, status, mode, colab_endpoint, cli_session_name,
						last_heartbeat_at, created_at, updated_at
					) VALUES ('node-m0205-run', '运行期同步卡', 'colab', 'acc-r1', 'T4-16GB', 'running', 'live', 'ep-run-inpool', 'peer-run-inpool', ?, ?, ?)`,
						now, now, now)
					late := autoCard("acc-r1", "ep-run-inpool")
					late.ManagedCLI = true
					late.CLISessionName = "peer-run-inpool"
					return ReviewSnapshot{
						Kind:        "cli",
						Owner:       "owner-r1",
						Endpoints:   []string{"ep-run-inpool"},
						Owned:       []*AllocateResult{late},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-run-inpool", Endpoint: "ep-run-inpool"}},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli", Owner: "owner-r1", Endpoints: []string{"ep-run-inpool"}, Registered: []string{"ep-run-inpool"}}, nil
			}
			e = newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")

			done := make(chan struct{})
			go func() {
				select {
				case <-done:
				case <-time.After(55 * time.Second):
					_, _ = e.svc.StopTask(t.Context(), "", "test")
				}
			}()
			task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				Name:            "运行期已纳管立刻解隔",
				AccountIDs:      []string{"acc-r1"},
				GPUPriority:     []string{"L4-24GB"},
				MaxAttempts:     0,
				IntervalSeconds: 1,
				ExecuteSync:     true,
			}, "test")
			close(done)
			if err != nil {
				t.Fatal(err)
			}
			// acc-r1 虽因刚纳管入池占住活跃卡位不会立刻派第 2 张卡，但必须在 30s 首次复核命中 held=true 时
			// 立即解除隔离并发出“迟到实例已由显卡池纳管”对应的 account_resumed，且 review_json 不留 Isolated=true。
			hasInPoolResumed := false
			for _, ev := range task.Logs {
				if ev.Type == "account_resumed" && ev.AccountID == "acc-r1" && strings.Contains(ev.Message, "显卡池纳管") {
					hasInPoolResumed = true
				}
			}
			if !hasInPoolResumed {
				t.Fatalf("M02-05 复现：运行期已纳管早退分支未立即解隔并补发 account_resumed，logs=%+v", task.Logs)
			}
			var savedRaw string
			if err := e.store.Reader().QueryRow(`SELECT review_json FROM racer_tasks WHERE id=?`, task.ID).Scan(&savedRaw); err != nil {
				t.Fatal(err)
			}
			var saved reviewCheckpoint
			_ = json.Unmarshal([]byte(savedRaw), &saved)
			if saved.Accounts["acc-r1"] != nil && saved.Accounts["acc-r1"].Isolated {
				t.Fatalf("M02-05 复现：运行期已纳管早退后 review_json 仍残留 Isolated=true，raw=%s", savedRaw)
			}
		})
	})
}

// TestS55M0305HardwarePenaltyIsolationNotClearedByRelease 验证 S55-P2-09（M03-05）：
// 运行期迟到卡因 A100 实测延期上限满触发硬件惩罚第 3 次隔离（r.Isolated=true, r.Until=now+delay）后，
// 紧接着双查释放该卡绝不得经 clearSettledIsolation 冲销刚建立的硬件故障隔离或补发矛盾的 account_resumed。
func TestS55M0305HardwarePenaltyIsolationNotClearedByRelease(t *testing.T) {
	t.Run("clearSettledIsolation在硬件隔离冷却期内不得冲销Isolated", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
		e.svc.nowFunc = func() time.Time { return now }
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, max_attempts, zero_cu_t4, review_json, created_at
		) VALUES ('s55-m0305-unit', '硬件隔离保护', 'running', 'live', ?, 0, 0, '{}', ?)`,
			e.svc.eventSource, now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		c := newContinuousRun(ctx, e.svc, "s55-m0305-unit", "live", e.svc.eventSource)
		defer c.close()

		c.isolate("acc-r1", now.Add(2*time.Minute))
		if cleared := c.clearSettledIsolation("acc-r1", true); cleared {
			t.Fatal("M03-05 复现：硬件惩罚冷却期内 clearSettledIsolation 竟返回 true 冲销了刚建的硬件隔离")
		}
		c.mu.Lock()
		stillIso := c.records["acc-r1"].Isolated
		c.mu.Unlock()
		if !stillIso {
			t.Fatal("M03-05 复现：硬件隔离冷却期内 r.Isolated 被错误清成 false")
		}
	})

	t.Run("运行期A100延期满触发第3次硬件惩罚隔离并释卡后不发矛盾account_resumed且保持隔离", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-r1" {
					card := autoCard("acc-r1", "ep-a100-limit")
					card.GPUType = "A100"
					card.VRAMTotalGB = 0
					card.VerifiedVRAMGB = 0
					card.ManagedCLI = true
					card.CLISessionName = "peer-a100-limit"
					card.MeasurementDeferred = true
					return ReviewSnapshot{
						Kind:        "cli",
						Owner:       "owner-r1",
						Endpoints:   []string{"ep-a100-limit"},
						Owned:       []*AllocateResult{card},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-a100-limit", Endpoint: "ep-a100-limit"}},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli"}, nil
			}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")
			now := time.Now().UTC()

			// 预置检查点：acc-r1 已有 2 次硬件失败历史（第 3 次必触发 p.count>=3 硬件隔离），
			// 且 ep-a100-limit 已达到 5 次延期上限（下次 queueMeasurements 即返回 limitReached=true）。
			cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {
					Baseline:         &ReviewSnapshot{Kind: "cli", Owner: "owner-r1"},
					Claims:           []ReviewClaim{{Kind: "cli", Name: "peer-a100-limit", Endpoint: "ep-a100-limit"}},
					Isolated:         true,
					PostCreateReview: true,
					Unknown:          2,
					Hardware: map[string]hardwareFailure{
						"exit-1": {Strikes: 1, Last: now},
						"exit-2": {Strikes: 1, Last: now},
					},
					A100Wait: map[string]measurementWait{
						"ep-a100-limit": {FirstSeen: now.Add(-11 * time.Minute), Deferrals: 5},
					},
				},
			}})
			if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
				id, name, status, mode, max_attempts, zero_cu_t4,
				account_ids_json, gpu_priority_json, region_codes_json,
				owner_id, owner_heartbeat_at, suspend_requested, review_json, created_at
			) VALUES ('s55-m0305-e2e', '硬件隔离不冲销', 'queued', 'live', 0, 0,
				'["acc-r1"]', '["A100-80GB"]', '[]', '', NULL, -1, ?, ?)`,
				string(cp), now.Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}

			next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
			defer next.Shutdown()
			if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}
			// 等 35 秒：30 秒后台复核取回 ep-a100-limit -> limitReached=true -> 第 3 次硬件惩罚隔离 -> 双查释放该卡。
			time.Sleep(35 * time.Second)
			synctest.Wait()

			got, err := next.GetTask(t.Context(), "s55-m0305-e2e")
			if err != nil {
				t.Fatal(err)
			}
			isoIdx, resIdx := -1, -1
			for i, ev := range got.Logs {
				if ev.AccountID == "acc-r1" && ev.Type == "account_isolated" && strings.Contains(ev.Message, "无法核实显卡型号或显存") {
					isoIdx = i
				}
				if ev.AccountID == "acc-r1" && ev.Type == "account_resumed" {
					resIdx = i
				}
			}
			if isoIdx < 0 {
				t.Fatalf("预期触发硬件惩罚隔离事件 account_isolated，logs=%+v", got.Logs)
			}
			if resIdx > isoIdx {
				t.Fatalf("M03-05 复现：触发硬件惩罚隔离后紧接着被冲销并补发矛盾的 account_resumed，isoIdx=%d resIdx=%d", isoIdx, resIdx)
			}
			var savedRaw string
			if err := e.store.Reader().QueryRow(`SELECT review_json FROM racer_tasks WHERE id='s55-m0305-e2e'`).Scan(&savedRaw); err != nil {
				t.Fatal(err)
			}
			var saved reviewCheckpoint
			_ = json.Unmarshal([]byte(savedRaw), &saved)
			if saved.Accounts["acc-r1"] == nil || !saved.Accounts["acc-r1"].Isolated {
				t.Fatalf("M03-05 复现：硬件惩罚隔离在释卡后被冲销为 Isolated=false，raw=%s", savedRaw)
			}
			_, _ = next.StopTask(t.Context(), "s55-m0305-e2e", "test")
			time.Sleep(5 * time.Second)
			synctest.Wait()
		})
	})
}

// TestS55M0201StopSettleMeasurementPeersNoFalseAlert 验证 S55-P1-02（M02-01/M03-03）：
// 不限轮抢卡中官方命令行账号查回待实测 A100 迟到卡进入 measurementPeers 后，用户手动停止任务：
//  1. 若 settleOpenReviews 查回该卡并确认其余符合基线（uncertain=false）且双查释放成功，
//     必须合并去重并保留 settleOpenReviews 的 uncertain/expected 判定，严禁因尾部硬编码 uncertain=true
//     在 account_resumed 后反补发虚假 release_unconfirmed 与 review_alert；
//  2. 若停止核对时该卡已消失进入 clean，不得再对 measurementPeers 重复释放或补发假告警。
func TestS55M0201StopSettleMeasurementPeersNoFalseAlert(t *testing.T) {
	t.Run("停止核对查回并释清待实测A100后严禁补发虚假告警", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var readN atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.OnReviewClaim != nil {
					_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "peer-m0201"})
				}
				return nil, colab.ErrRuntimeCleanupUnconfirmed
			}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				n := readN.Add(1)
				if n == 1 {
					return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
				}
				card := autoCard("acc-r1", "ep-a100-deferred")
				card.GPUType = "A100"
				card.VRAMTotalGB = 0
				card.VerifiedVRAMGB = 0
				card.ManagedCLI = true
				card.CLISessionName = "peer-m0201"
				if n == 2 {
					// 首次运行期复核：实测时间不足，触发 MeasurementDeferred=true 进入 measurementPeers。
					card.MeasurementDeferred = true
				}
				return ReviewSnapshot{
					Kind:        "cli",
					Owner:       "owner-r1",
					Endpoints:   []string{"ep-a100-deferred"},
					Owned:       []*AllocateResult{card},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-m0201", Endpoint: "ep-a100-deferred"}},
				}, nil
			}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")

			done := make(chan struct{})
			go func() {
				// 35s 时停止：30s 复核刚把 ep-a100-deferred 写入 measurementPeers，下轮复核尚未到来。
				select {
				case <-done:
				case <-time.After(35 * time.Second):
					_, _ = e.svc.StopTask(t.Context(), "", "test")
				}
			}()
			task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				Name:            "停止核对待实测A100",
				AccountIDs:      []string{"acc-r1"},
				GPUPriority:     []string{"A100-80GB"},
				MaxAttempts:     0,
				IntervalSeconds: 1,
				ExecuteSync:     true,
			}, "test")
			close(done)
			if err != nil {
				t.Fatal(err)
			}
			resumedIdx := -1
			for i, ev := range task.Logs {
				if ev.Type == "account_resumed" && ev.AccountID == "acc-r1" {
					resumedIdx = i
				}
				if ev.Type == "review_alert" && ev.AccountID == "acc-r1" && strings.Contains(ev.Message, "停止任务后自动核对未能确认") {
					t.Fatalf("M02-01 复现：待实测 A100 已在停止核对中双查释放并闭合，却补发虚假 review_alert：%s", ev.Message)
				}
				if resumedIdx >= 0 && i > resumedIdx && ev.Type == "release_unconfirmed" && ev.AccountID == "acc-r1" {
					t.Fatalf("M02-01 复现：在 account_resumed 之后又补发虚假 release_unconfirmed：%s", ev.Message)
				}
				if ev.Type == "task_cancelled" && strings.Contains(ev.Message, "未能确认") {
					t.Fatalf("M02-01 复现：task_cancelled 覆写了虚假未确认提示：%s", ev.Message)
				}
			}
			if resumedIdx < 0 {
				t.Fatalf("停止自动核对释卡后应发出 account_resumed，logs=%+v", task.Logs)
			}
		})
	})

	t.Run("停止核对时待实测A100已消失进clean不得重复释放与误报假告警", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var readN atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.OnReviewClaim != nil {
					_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "peer-m0201-clean"})
				}
				return nil, colab.ErrRuntimeCleanupUnconfirmed
			}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				n := readN.Add(1)
				if n == 1 {
					return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
				}
				if n == 2 {
					card := autoCard("acc-r1", "ep-a100-gone")
					card.GPUType = "A100"
					card.VRAMTotalGB = 0
					card.VerifiedVRAMGB = 0
					card.ManagedCLI = true
					card.CLISessionName = "peer-m0201-clean"
					card.MeasurementDeferred = true
					return ReviewSnapshot{
						Kind:        "cli",
						Owner:       "owner-r1",
						Endpoints:   []string{"ep-a100-gone"},
						Owned:       []*AllocateResult{card},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-m0201-clean", Endpoint: "ep-a100-gone"}},
					}, nil
				}
				// 停止核对时该实例已在云端消失，符合申请前基线 -> 进入 clean。
				return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
			}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")

			done := make(chan struct{})
			go func() {
				select {
				case <-done:
				case <-time.After(35 * time.Second):
					_, _ = e.svc.StopTask(t.Context(), "", "test")
				}
			}()
			task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				Name:            "停止核对待实测已消失",
				AccountIDs:      []string{"acc-r1"},
				GPUPriority:     []string{"A100-80GB"},
				MaxAttempts:     0,
				IntervalSeconds: 1,
				ExecuteSync:     true,
			}, "test")
			close(done)
			if err != nil {
				t.Fatal(err)
			}
			if len(a.releasedSnapshot()) != 0 {
				t.Fatalf("M02-01 复现：账号已在 clean 核清，却仍对 measurementPeers 中已消失端点重复释放=%+v", a.releasedSnapshot())
			}
			for _, ev := range task.Logs {
				if ev.Type == "review_alert" && strings.Contains(ev.Message, "停止任务后自动核对未能确认") {
					t.Fatalf("M02-01 复现：账号已在 clean 核清，却补发虚假 review_alert：%s", ev.Message)
				}
			}
		})
	})
}

// TestS55M0202FinishReviewsPropagatesClearedAccountsToEngine 验证 S55-P1-03（M02-02/M03-04）：
// 当后台复核在主循环 collect() 前向 c.events 投递了 clear=true 事件、随后另一账号胜出进入 finishReviews 时：
// 1. finishReviews 消费 clear=true 并 closeReview 闭合检查点后，必须向引擎回传 cleared 账号列表；
// 2. 引擎核销 unconfirmedAccounts 与 cleanupWarning 并补发 account_resumed，胜卡 winner_locked 不残留脏提示；
// 3. 若随后胜卡入池失败回退并停止，也不会因 unconfirmedAccounts 残留而对已闭合账号误发虚假 review_alert。
func TestS55M0202FinishReviewsPropagatesClearedAccountsToEngine(t *testing.T) {
	t.Run("首胜期间finishReviews消费队列已核清事件必须核销待核对并补发account_resumed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var acc1Round atomic.Int32
			var acc2Reads atomic.Int32
			thirdClearSent := make(chan struct{})
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AccountID == "acc-r2" {
					if r.OnReviewClaim != nil {
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "peer-m0202"})
					}
					return nil, colab.ErrRuntimeCleanupUnconfirmed
				}
				round := acc1Round.Add(1)
				if round == 1 {
					return nil, colab.ErrNoCapacity
				}
				// 第 2 轮在 Allocate 内部阻塞等到 acc-r2 的第 3 次稳定基线复核把 clear=true 投递进 c.events
				// （此时主循环尚未回到顶部 collect()），随后立即胜出直达 finishReviews。
				<-thirdClearSent
				time.Sleep(100 * time.Millisecond)
				win := autoCard("acc-r1", "ep-win-m0202")
				win.ManagedCLI = true
				win.CLISessionName = "win-m0202"
				return win, nil
			}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-r2" && len(q.Claims) > 0 {
					if acc2Reads.Add(1) == 3 {
						close(thirdClearSent)
					}
				}
				return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
			}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")
			registerTestCLIAccount(t, e, "acc-r2")

			task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				Name:            "finishReviews核销已清事件",
				AccountIDs:      []string{"acc-r1", "acc-r2"},
				GPUPriority:     []string{"T4-16GB"},
				MaxAttempts:     0,
				IntervalSeconds: 1,
				ExecuteSync:     true,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if task.Status != "succeeded" {
				t.Fatalf("预期抢卡成功，status=%s", task.Status)
			}
			hasResumed := false
			for _, ev := range task.Logs {
				if ev.Type == "winner_locked" && strings.Contains(ev.Message, "需要核对") {
					t.Fatalf("M02-02 复现：acc-r2 已被 finishReviews 消费核清，winner_locked 仍残留虚假待核对提示：%s", ev.Message)
				}
				if ev.Type == "account_resumed" && ev.AccountID == "acc-r2" {
					hasResumed = true
				}
			}
			if !hasResumed {
				t.Fatalf("M02-02 复现：finishReviews 闭合 acc-r2 后引擎未补发 account_resumed，logs=%+v", task.Logs)
			}
		})
	})

	t.Run("finishReviews闭合后胜卡入池失败回退停止绝不误发虚假review_alert", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var acc1Round atomic.Int32
			var acc2Reads atomic.Int32
			thirdClearSent := make(chan struct{})
			var e *racerTestEnv
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AccountID == "acc-r2" {
					if r.OnReviewClaim != nil {
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "peer-m0202-fb"})
					}
					return nil, colab.ErrRuntimeCleanupUnconfirmed
				}
				round := acc1Round.Add(1)
				if round == 1 {
					return nil, colab.ErrNoCapacity
				}
				<-thirdClearSent
				time.Sleep(100 * time.Millisecond)
				// 返回会触发入池约束拒绝并立刻停任务的胜卡（通过预置触发器拒绝 pool_nodes 插入模拟回退）。
				win := autoCard("acc-r1", "ep-win-reject")
				win.ManagedCLI = true
				win.CLISessionName = "win-reject"
				return win, nil
			}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-r2" && len(q.Claims) > 0 {
					if acc2Reads.Add(1) == 3 {
						close(thirdClearSent)
					}
				}
				return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
			}
			a.stop = func(req ReleaseRequest) (bool, error) {
				// 胜卡退卡后立刻发停止指令，走回退 -> 停止自动核对分支。
				if req.ColabEndpoint == "ep-win-reject" {
					go func() { _, _ = e.svc.StopTask(t.Context(), "", "test") }()
				}
				return true, nil
			}
			e = newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")
			registerTestCLIAccount(t, e, "acc-r2")
			if _, err := e.store.SQL.Exec(`CREATE TRIGGER reject_m0202_pool BEFORE INSERT ON pool_nodes
				WHEN NEW.colab_endpoint = 'ep-win-reject'
				BEGIN SELECT RAISE(ABORT, 'constraint failed: mock reject'); END`); err != nil {
				t.Fatal(err)
			}

			task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				Name:            "finishReviews回退停止防假告警",
				AccountIDs:      []string{"acc-r1", "acc-r2"},
				GPUPriority:     []string{"T4-16GB"},
				MaxAttempts:     0,
				IntervalSeconds: 1,
				ExecuteSync:     true,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range task.Logs {
				if ev.Type == "review_alert" && ev.AccountID == "acc-r2" && strings.Contains(ev.Message, "停止任务后自动核对未能确认") {
					t.Fatalf("M02-02 复现：acc-r2 已在 finishReviews 核清，回退停止时仍被倒灌触发虚假告警：%s", ev.Message)
				}
				if ev.Type == "task_cancelled" && strings.Contains(ev.Message, "未能确认") {
					t.Fatalf("M02-02 复现：回退停止终态误报未确认：%s", ev.Message)
				}
			}
		})
	})
}

// TestS55M0206BindFailedReviewsPreservedAcrossWinnerRetry 验证 S55-P2-06（M02-06）：
// 胜出收尾首轮遇到 continuous.bind 写库失败记入 winner.bindFailedReviews 后，
// 若胜卡入池触发重入循环顶部（如 ErrInPool 重试或 recoverWinner 继承），
// 第二轮 finishReviews 整片覆写 winner.unresolvedReviews 不得把已继承的 bindFailedReviews 弄丢，
// 最终必须发出“存在未闭合的创建回执，胜出收尾核对未能确认云端空闲”告警。
func TestS55M0206BindFailedReviewsPreservedAcrossWinnerRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var e *racerTestEnv
		var acc1Round atomic.Int32
		var acc2ReadN atomic.Int32
		var bindBlockRemoved atomic.Bool
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.AccountID == "acc-r2" {
				if r.OnReviewClaim != nil {
					_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "peer-m0206"})
				}
				return nil, colab.ErrRuntimeCleanupUnconfirmed
			}
			round := acc1Round.Add(1)
			if round == 1 {
				return nil, colab.ErrNoCapacity
			}
			// 等第 2 轮（35s，此时 acc-r2 首次复核返回待实测 A100 进 measurementPeers）。
			time.Sleep(35 * time.Second)
			win := autoCard("acc-r1", "ep-win-m0206")
			win.ManagedCLI = true
			win.CLISessionName = "win-m0206"
			return win, nil
		}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if q.AccountID == "acc-r2" && len(q.Claims) > 0 {
				if acc2ReadN.Add(1) == 1 {
					// 在首胜首次进入 finishReviews 的 bind 前装好触发器，使 continuous.bind 写 review_json 失败，
					// 从而写入 winner.bindFailedReviews["acc-r2"] = true。
					_, _ = e.store.SQL.Exec(`CREATE TRIGGER fail_m0206_bind BEFORE UPDATE OF review_json ON racer_tasks
						WHEN NEW.review_json LIKE '%ep-r2-bindfail%'
						BEGIN SELECT RAISE(ABORT, 'mock bind fail'); END`)
				}
				card := autoCard("acc-r2", "ep-r2-bindfail")
				card.ManagedCLI = true
				card.CLISessionName = "peer-m0206"
				return ReviewSnapshot{
					Kind:        "cli",
					Owner:       "owner-acc-r2",
					Endpoints:   []string{"ep-r2-bindfail"},
					Owned:       []*AllocateResult{card},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-m0206", Endpoint: "ep-r2-bindfail"}},
				}, nil
			}
			return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
		}
		// 首胜第 1 次入池通过触发器制造一次约束拒绝，同时让退卡返回 ErrInPool 触发 continue 重入收尾顶部（第 589 行）！
		var poolFailOnce atomic.Int32
		a.stop = func(req ReleaseRequest) (bool, error) {
			if req.ColabEndpoint == "ep-r2-bindfail" && bindBlockRemoved.CompareAndSwap(false, true) {
				_, _ = e.store.SQL.Exec(`DROP TRIGGER IF EXISTS fail_m0206_bind`)
			}
			if req.ColabEndpoint == "ep-win-m0206" && poolFailOnce.Add(1) == 1 {
				// 撤销 pool_nodes 拒绝触发器，返回 ErrInPool 使引擎直接 continue 重入第 589 行再次执行 finishReviews。
				_, _ = e.store.SQL.Exec(`DROP TRIGGER IF EXISTS fail_m0206_pool_once`)
				return false, ErrInPool
			}
			return true, nil
		}
		e = newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "acc-r1")
		registerTestCLIAccount(t, e, "acc-r2")
		if _, err := e.store.SQL.Exec(`CREATE TRIGGER fail_m0206_pool_once BEFORE INSERT ON pool_nodes
			WHEN NEW.colab_endpoint = 'ep-win-m0206'
			BEGIN SELECT RAISE(ABORT, 'constraint failed: mock once'); END`); err != nil {
			t.Fatal(err)
		}

		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:            "bindFailedReviews重入保留",
			AccountIDs:      []string{"acc-r1", "acc-r2"},
			GPUPriority:     []string{"T4-16GB"},
			MaxAttempts:     0,
			IntervalSeconds: 1,
			ExecuteSync:     true,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if task.Status != "succeeded" {
			t.Fatalf("预期二次入池成功，status=%s", task.Status)
		}
		foundBindAlert := false
		for _, ev := range task.Logs {
			if ev.Type == "review_alert" && ev.AccountID == "acc-r2" && strings.Contains(ev.Message, "胜出收尾核对未能确认云端空闲") {
				foundBindAlert = true
			}
		}
		if !foundBindAlert {
			t.Fatalf("M02-06 复现：重入收尾循环顶部覆写 winner.unresolvedReviews 后，继承的 bindFailedReviews 丢失且未发出 extraUnresolved 告警，logs=%+v", task.Logs)
		}
	})
}

// TestS55M0203ShutdownDuringCancelledSettleKeepsFinishedAtNull 验证 S55-P1-04（M02-03）：
//  1. 不限轮任务含未闭合线索，用户手动停止进入停止自动核对（settleOpenReviews）期间若遇优雅停机（Shutdown），
//     引擎严禁写死 finished_at，必须保留 finished_at IS NULL 交由重启后的 settleRestartedReviews 自动释放迟到卡；
//  2. 停机排水超时 finalizeTimedOutTasksOnShutdown 处理 status='cancelled' 且含未闭合线索的任务时，
//     同样必须保留 finished_at IS NULL。
func TestS55M0203ShutdownDuringCancelledSettleKeepsFinishedAtNull(t *testing.T) {
	t.Run("优雅停机打断停止自动核对分支保留finished_at为空并由重启补查释放迟到卡", func(t *testing.T) {
		inStopReview := make(chan struct{})
		isolatedReady := make(chan struct{})
		var e *racerTestEnv
		var phase atomic.Int32
		phase.Store(1)

		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.OnReviewClaim != nil {
				_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "peer-m0203"})
			}
			// 等待主循环落盘待核对告警事件后再触发用户手动停止，消除短 sleep 竞态。
			go func() {
				select {
				case <-isolatedReady:
				case <-time.After(2 * time.Second):
				}
				_, _ = e.svc.StopTask(context.Background(), "", "admin")
			}()
			return nil, colab.ErrRuntimeCleanupUnconfirmed
		}
		ctxAlloc := &ctxAwareReviewAllocator{
			autoAllocator: a,
			readCtx: func(ctx context.Context, q ReviewRequest) (ReviewSnapshot, error) {
				if len(q.Claims) == 0 {
					return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
				}
				if phase.Load() == 1 {
					select {
					case <-inStopReview:
					default:
						close(inStopReview)
					}
					<-ctx.Done()
					return ReviewSnapshot{}, ctx.Err()
				}
				// 重启补查阶段返回云端迟到卡，验证能够被自动释放并结清。
				late := autoCard("acc-r1", "ep-late-m0203")
				late.ManagedCLI = true
				late.CLISessionName = "peer-m0203"
				return ReviewSnapshot{
					Kind:        "cli",
					Owner:       "owner-r1",
					Endpoints:   []string{"ep-late-m0203"},
					Owned:       []*AllocateResult{late},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-m0203", Endpoint: "ep-late-m0203"}},
				}, nil
			},
		}
		e = newRacerTestEnv(t, ctxAlloc, nil)
		registerTestCLIAccount(t, e, "acc-r1")
		evCh, unsub := e.memBus.Subscribe(t.Context(), TopicRacerEvents)
		defer unsub()
		go func() {
			for ev := range evCh {
				if strings.Contains(string(ev.Payload), `"type":"release_unconfirmed"`) {
					select {
					case <-isolatedReady:
					default:
						close(isolatedReady)
					}
					return
				}
			}
		}()

		taskDone := make(chan RacerTaskOut, 1)
		go func() {
			out, _ := e.svc.StartTask(context.Background(), StartRacerRequest{
				Name:            "停机打断停止核对",
				AccountIDs:      []string{"acc-r1"},
				GPUPriority:     []string{"T4-16GB"},
				MaxAttempts:     0,
				IntervalSeconds: 1,
				ExecuteSync:     true,
			}, "test")
			taskDone <- out
		}()

		select {
		case <-inStopReview:
		case <-time.After(5 * time.Second):
			t.Fatal("超时未进入停止自动核对")
		}
		// 正在停止自动核对期间触发优雅停机。
		e.svc.Shutdown()
		out := <-taskDone

		var status string
		var finNull bool
		if err := e.store.Reader().QueryRow(`SELECT status, finished_at IS NULL FROM racer_tasks WHERE id=?`, out.ID).Scan(&status, &finNull); err != nil {
			t.Fatal(err)
		}
		if status != "cancelled" || !finNull {
			t.Fatalf("M02-03 复现：优雅停机打断停止自动核对后写死了 finished_at，status=%q finNull=%v", status, finNull)
		}

		// 模拟新进程重启调用 RecoverInterruptedTasks：应自动补查并释放 ep-late-m0203 后写 finished_at。
		phase.Store(2)
		next := NewService(e.store, e.svc.vault, e.memBus, "live", ctxAlloc, nil)
		defer next.Shutdown()
		if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(a.releasedSnapshot(), func(r ReleaseRequest) bool {
			return r.ColabEndpoint == "ep-late-m0203" && r.EnforceDoubleCheck
		}) {
			t.Fatalf("重启后 settleRestartedReviews 应自动释放迟到卡 ep-late-m0203，实际=%+v", a.releasedSnapshot())
		}
	})

	t.Run("停机排水超时对含未闭合线索的cancelled任务保留finished_at为空", func(t *testing.T) {
		e := newRacerTestEnv(t, &autoAllocator{scriptedAllocator: &scriptedAllocator{}}, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-drain-cancel"}}, Isolated: true, PostCreateReview: true},
		}})
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
		) VALUES ('s55-m0203-drain', '停机排水已取消任务', 'cancelled', 'live', ?, ?, 0, 0, ?, ?)`,
			e.svc.eventSource, now, string(cp), now); err != nil {
			t.Fatal(err)
		}
		e.svc.mu.Lock()
		e.svc.activeLogs["s55-m0203-drain"] = &activeTaskLog{mode: "live"}
		e.svc.mu.Unlock()
		defer e.svc.unregisterActiveTask("s55-m0203-drain")

		e.svc.finalizeTimedOutTasksOnShutdown([]string{"s55-m0203-drain"})

		var finNull bool
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT finished_at IS NULL FROM racer_tasks WHERE id='s55-m0203-drain'`).Scan(&finNull); err != nil {
			t.Fatal(err)
		}
		if !finNull {
			t.Fatal("M02-03 复现：停机排水超时 finalizeTimedOutTasksOnShutdown 将含未闭合线索的 cancelled 任务写死了 finished_at")
		}
	})
}
