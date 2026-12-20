package racer

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS65_P1_006_PostCreateReviewResetOnNormalResolveAndNonIsolatedFinish 验证 P1-006（S64-A2-01）：
// 1）普通无货闭合（Resolved=true）清空全部未闭合线索且账号未隔离时，必须复位 PostCreateReview=false，
//
//	确保后续纯预检用量/库存失败可正确识别为 isPurePreflightInventoryIsolated；
//
// 2）非隔离态下正常降级退卡完成（finishEndpoint）同样不得永久粘滞 PostCreateReview=true。
func TestS65_P1_006_PostCreateReviewResetOnNormalResolveAndNonIsolatedFinish(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	e := newRacerTestEnv(t, a, nil)
	seedStaggerCLIAccounts(t, e, "acc-r1", "acc-r2")
	insertRunningRacerTaskRow(t, e, "s65-p1006", "live", e.svc.eventSource)

	baseNow := time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)
	e.svc.nowFunc = func() time.Time { return baseNow }

	c := newContinuousRun(t.Context(), e.svc, "s65-p1006", "live", e.svc.eventSource)
	defer c.close()

	// 1) 普通一轮探测：发申请写线索 -> 上游 503 无货正常闭合
	if err := c.claim("acc-r1", ReviewClaim{Kind: "cli", Name: "n1"}); err != nil {
		t.Fatal(err)
	}
	if err := c.claim("acc-r1", ReviewClaim{Kind: "cli", Name: "n1", Resolved: true}); err != nil {
		t.Fatal(err)
	}
	// 随后纯预检连续 5 次遇到 CLI 用量读取失败
	for i := 0; i < 5; i++ {
		e.svc.nowFunc = func() time.Time { return baseNow.Add(time.Duration(i+1) * 15 * time.Minute) }
		c.deferInventory("acc-r1", usageFailure)
	}
	c.mu.Lock()
	isPure := isPurePreflightInventoryIsolated(c.records["acc-r1"])
	c.mu.Unlock()
	if !isPure {
		t.Fatalf("P1-006 复现：普通无货闭合后 PostCreateReview 未复位，导致纯预检库存隔离识别失败！")
	}
	if slices.Contains(c.openClaimAccounts(), "acc-r1") {
		t.Fatalf("P1-006 复现：纯预检隔离账号被错误列入 openClaimAccounts！")
	}

	// 2) 非隔离态下正常降级退卡完成不粘滞 PostCreateReview
	if err := c.claim("acc-r2", ReviewClaim{Kind: "cli", Name: "n2", Endpoint: "ep-dg2"}); err != nil {
		t.Fatal(err)
	}
	c.finishEndpoint("acc-r2", "ep-dg2", true)
	c.mu.Lock()
	rec2 := c.records["acc-r2"]
	stuck := rec2 != nil && rec2.PostCreateReview
	c.mu.Unlock()
	if stuck {
		t.Fatalf("P1-006 复现：非隔离态正常降级退卡后 PostCreateReview 仍粘滞为 true！")
	}
}

// TestS65_P1_007_SameReviewClaimMatchesAnonymousCLIByEndpoint 验证 P1-007（S64-A2-02）：
// 无会话名官方命令行线索（Kind="cli", Name=""）必须回退按 Endpoint 等价匹配，
// 防止后台复核 bind 必败导致死循环拒释云端无名计费卡。
func TestS65_P1_007_SameReviewClaimMatchesAnonymousCLIByEndpoint(t *testing.T) {
	a := ReviewClaim{Kind: "cli", Name: "", Endpoint: "m-s-anon1"}
	b := ReviewClaim{Kind: "cli", Name: "", Endpoint: "m-s-anon1"}
	if !sameReviewClaim(a, b) {
		t.Fatalf("P1-007 复现：sameReviewClaim 对空会话名同端点 CLI 线索返回 false！")
	}

	env := newRacerTestEnv(t, &autoAllocator{scriptedAllocator: &scriptedAllocator{}}, nil)
	seedStaggerCLIAccounts(t, env, "acc-r1")
	insertRunningRacerTaskRow(t, env, "s65-p1007", "live", env.svc.eventSource)
	c := newContinuousRun(t.Context(), env.svc, "s65-p1007", "live", env.svc.eventSource)
	defer c.close()

	anonCard := &AllocateResult{AccountID: "acc-r1", ManagedCLI: true, CLISessionName: "", ColabEndpoint: "m-s-anon1"}
	if err := c.rememberEndpoint(anonCard); err != nil {
		t.Fatal(err)
	}
	c.isolate("acc-r1", time.Time{})
	ok := c.bind(reviewOutcome{
		id:    "acc-r1",
		cards: []*AllocateResult{anonCard},
		bound: []ReviewClaim{b},
	})
	if !ok {
		t.Fatalf("P1-007 复现：无会话名官方 CLI 线索 c.bind 返回 false，导致后台复核死循环拒释！")
	}
}

// TestS65_P1_008_ReviewRefreshesClaimsFromRecordsEachLoop 验证 P1-008（S64-A2-03）：
// 后台复核协程 review() 在每轮查询云端前必须从 c.records 重新刷新最新 Claims，
// 确保启动复核后同账号迟到/补录的计费端点能被及时认领释放，绝不因持有静态旧快照永久空转。
func TestS65_P1_008_ReviewRefreshesClaimsFromRecordsEachLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			for _, cl := range q.Claims {
				if cl.Endpoint == "ep-late-added" {
					return ReviewSnapshot{
						Kind:      "cli",
						Owner:     "owner-r1",
						Endpoints: []string{"ep-late-added"},
						Owned:     []*AllocateResult{autoCard("acc-r1", "ep-late-added")},
						BoundClaims: []ReviewClaim{{
							Kind:     "cli",
							Name:     cl.Name,
							Endpoint: "ep-late-added",
						}},
					}, nil
				}
			}
			// 线索不含 ep-late-added 时，云端出现未知端点只能判 Uncertain
			return ReviewSnapshot{Kind: "cli", Owner: "owner-r1", Endpoints: []string{"ep-late-added"}, Uncertain: true}, nil
		}
		e := newRacerTestEnv(t, a, nil)
		seedStaggerCLIAccounts(t, e, "acc-r1")
		insertRunningRacerTaskRow(t, e, "s65-p1008", "live", e.svc.eventSource)
		c := newContinuousRun(t.Context(), e.svc, "s65-p1008", "live", e.svc.eventSource)
		defer c.close()

		if err := c.claim("acc-r1", ReviewClaim{Kind: "cli", Name: "s1"}); err != nil {
			t.Fatal(err)
		}
		c.isolate("acc-r1", time.Time{})
		c.startReviews()

		// 复核协程已启动 5 秒后，同号另一路降级释卡失败补录 ep-late-added
		time.Sleep(5 * time.Second)
		if err := c.rememberEndpoint(&AllocateResult{AccountID: "acc-r1", ManagedCLI: true, CLISessionName: "s2", ColabEndpoint: "ep-late-added"}); err != nil {
			t.Fatal(err)
		}

		// 等待首轮 30 秒查询完成，应立刻认领出 ep-late-added
		select {
		case ev := <-c.events:
			if len(ev.cards) != 1 || ev.cards[0].ColabEndpoint != "ep-late-added" {
				t.Fatalf("P1-008 复现：后台 review() 未刷新最新 Claims，未能认领迟到补录卡 ep-late-added！ev=%+v", ev)
			}
		case <-time.After(45 * time.Second):
			t.Fatal("等待后台复核事件超时")
		}
	})
}

// TestS65_P1_009_FinishReviewsIncludesPostCreateEmptyClaimsConflict 验证 P1-009（S64-A2-04）：
// 退卡后 Claims 已清空但仍处创建后未结清计费冲突隔离态（Isolated=true, PostCreateReview=true）的同伴账号，
// 在他号胜出调用 finishReviews 时绝不可因 len(Claims)==0 被跳过静默吞掉风险。
func TestS65_P1_009_FinishReviewsIncludesPostCreateEmptyClaimsConflict(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
		return ReviewSnapshot{
			Kind:            "cli",
			Owner:           "owner-r1",
			BillingConflict: colab.ErrUnlocatedCount,
		}, nil
	}
	e := newRacerTestEnv(t, a, nil)
	seedStaggerCLIAccounts(t, e, "acc-r1", "acc-r2")
	insertRunningRacerTaskRow(t, e, "s65-p1009", "live", e.svc.eventSource)
	c := newContinuousRun(t.Context(), e.svc, "s65-p1009", "live", e.svc.eventSource)
	defer c.close()

	c.mu.Lock()
	c.records["acc-r1"] = &reviewRecord{
		Isolated:         true,
		PostCreateReview: true,
		Baseline:         &ReviewSnapshot{Kind: "cli", Owner: "owner-r1"},
		Inventory:        inventoryFailures{Kind: countConflict, Count: 3},
	}
	c.mu.Unlock()

	winner := &winnerEntry{account: candidateAccount{id: "acc-r2"}, res: autoCard("acc-r2", "ep-win-2")}
	_, unresolved, _ := c.finishReviews(t.Context(), winner, nil)
	if !slices.Contains(unresolved, "acc-r1") {
		t.Fatalf("P1-009 复现：finishReviews 因 Claims 为空跳过了退卡后计费冲突隔离账号 acc-r1！unresolved=%v", unresolved)
	}
}

// TestS65_P2_005_FinishRecheckAndSettleRespectRegisteredPoolEndpoints 验证 P2-005（S64-A2-05）。
func TestS65_P2_005_FinishRecheckAndSettleRespectRegisteredPoolEndpoints(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
		if q.AccountID == "acc-r1" {
			return ReviewSnapshot{
				Kind:       "cli",
				Owner:      "owner-r1",
				Endpoints:  []string{"ep-synced"},
				Registered: []string{"ep-synced"},
				Owned:      nil,
			}, nil
		}
		return ReviewSnapshot{
			Kind:       "cli",
			Owner:      "owner-r2",
			Endpoints:  []string{"ep-pooled", "ep-unpooled"},
			Registered: []string{"ep-pooled"},
			Owned:      []*AllocateResult{autoCard("acc-r2", "ep-unpooled")},
		}, nil
	}
	e := newRacerTestEnv(t, a, nil)
	seedStaggerCLIAccounts(t, e, "acc-r1", "acc-r2", "acc-win")
	insertRunningRacerTaskRow(t, e, "s65-p2005", "live", e.svc.eventSource)
	c := newContinuousRun(t.Context(), e.svc, "s65-p2005", "live", e.svc.eventSource)
	defer c.close()

	c.mu.Lock()
	c.records["acc-r1"] = &reviewRecord{
		Isolated:         true,
		PostCreateReview: true,
		Baseline:         &ReviewSnapshot{Kind: "cli", Owner: "owner-r1"},
		Claims:           []ReviewClaim{{Kind: "cli", Name: "n1", Endpoint: "ep-synced"}},
	}
	c.records["acc-r2"] = &reviewRecord{
		Isolated:         true,
		PostCreateReview: true,
		Baseline:         &ReviewSnapshot{Kind: "cli", Owner: "owner-r2"},
		Claims: []ReviewClaim{
			{Kind: "cli", Name: "n2a", Endpoint: "ep-pooled"},
			{Kind: "cli", Name: "n2b", Endpoint: "ep-unpooled"},
		},
	}
	c.mu.Unlock()

	winner := &winnerEntry{account: candidateAccount{id: "acc-win"}, res: autoCard("acc-win", "ep-w")}
	_, unresolved, _ := c.finishReviews(t.Context(), winner, map[string]bool{"acc-r2": true})
	if slices.Contains(unresolved, "acc-r1") {
		t.Fatalf("P2-005 复现(finishReviews)：已入池端点 ep-synced(Registered) 仍将 acc-r1 判为 unresolved=%v", unresolved)
	}
	_, left := c.recheckDelayed(map[string]bool{"acc-r1": true}, winner)
	if slices.Contains(left, "acc-r1") {
		t.Fatalf("P2-005 复现(recheckDelayed)：已入池端点 ep-synced(Registered) 仍将 acc-r1 列入 left=%v", left)
	}
	_, found := c.settleOpenReviews()
	for _, item := range found {
		if item.id == "acc-r2" && item.expected != 1 {
			t.Fatalf("P2-005 复现(settleOpenReviews)：混合 1 已入池 + 1 未入池双线索应扣减已入池项使 expected=1，实际=%d", item.expected)
		}
	}
}

// TestS65_P2_006_ClaimRollbackDoesNotEraseConcurrentIsolatePostCreate 验证 P2-006（S64-A2-06）：
// claimForRound 锁外写库失败回滚时，绝不可用旧 priorPostCreate=false 覆盖期间并发 isolate() 写入的 PostCreateReview=true。
func TestS65_P2_006_ClaimRollbackDoesNotEraseConcurrentIsolatePostCreate(t *testing.T) {
	e := newRacerTestEnv(t, &autoAllocator{scriptedAllocator: &scriptedAllocator{}}, nil)
	seedStaggerCLIAccounts(t, e, "acc-r1")
	// 故意不插入任务行（或将 owner_id 改异主），触发 writeCheckpointSnapshot 失败，
	// 但在回滚前先通过已取消的上下文模拟写库必败，并在先置位并发隔离的记录上验证回滚行为。
	insertRunningRacerTaskRow(t, e, "s65-p2006", "live", "other-owner")
	c := newContinuousRun(t.Context(), e.svc, "s65-p2006", "live", e.svc.eventSource)
	defer c.close()

	// 先有一条待闭合线索，随后模拟账号因另一路异常先处于 Isolated=true & PostCreateReview=true，
	// 或者利用已有非隔离线索在写库失败回滚窗口被并发 isolate() 置位：
	// 这里直接通过触发器或抢占模拟：先把一条已有线索放在内存中（priorPostCreate=false），
	// 然后把数据库该行设为 suspend_requested=1 让 writeCheckpointSnapshot 失败，并在 SQLite 写库失败返回前由并发钩子隔离账号。
	// 更简洁稳定的确定性复现方式：使用自定义 ctx 在写库前把隔离状态通过 SQLite TRIGGER 无法触发 Go 内存，
	// 因此直接验证回滚分支：先放一条既有线索且 priorPostCreate=false，在写库瞬间并发调用 isolate()。
	c.mu.Lock()
	c.records["acc-r1"] = &reviewRecord{
		Claims:           []ReviewClaim{{Kind: "cli", Name: "n1"}},
		PostCreateReview: false,
	}
	c.mu.Unlock()

	// 在数据库上创建一个事务锁阻塞 writeCheckpointSnapshot，使我们在 claimForRound 释放 c.mu 后、回滚执行前精确调用 isolate("acc-r1")。
	tx, err := e.store.SQL.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(), `UPDATE racer_tasks SET owner_id='other-owner' WHERE id='s65-p2006'`); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() {
		// 更新已有线索（i >= 0 -> beforeCreate=false），等待 tx 释放后因 owner_id 不匹配返回失败。
		errCh <- c.claim("acc-r1", ReviewClaim{Kind: "cli", Name: "n1", Endpoint: "ep-1"})
	}()

	// 等待 claimForRound 进入锁外写库并已将 c.records["acc-r1"].PostCreateReview 改为 true。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		entered := c.records["acc-r1"].PostCreateReview && len(c.records["acc-r1"].Claims) == 1 && c.records["acc-r1"].Claims[0].Endpoint == "ep-1"
		c.mu.Unlock()
		if entered {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 并发调用 isolate("acc-r1")：只修改内存状态且先持 c.mu（flushCheckpoint 会等 tx 释放后亦因 owner_id 失败而保持 Isolated=true）。
	c.mu.Lock()
	c.records["acc-r1"].Isolated = true
	c.records["acc-r1"].PostCreateReview = true
	c.mu.Unlock()

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err == nil {
		t.Fatal("预期 owner_id 不匹配导致 claim 写库失败")
	}

	c.mu.Lock()
	rec := c.records["acc-r1"]
	isolated := rec.Isolated
	postCreate := rec.PostCreateReview
	c.mu.Unlock()
	if !isolated || !postCreate {
		t.Fatalf("P2-006 复现：claimForRound 写库失败回滚覆盖了并发 isolate() 写入的 PostCreateReview！isolated=%v postCreate=%v", isolated, postCreate)
	}
}

// TestS65_P2_007_AccountLabelWorksAfterContextCancelled 验证 P2-007（S64-A2-07）。
func TestS65_P2_007_AccountLabelWorksAfterContextCancelled(t *testing.T) {
	e := newRacerTestEnv(t, &autoAllocator{scriptedAllocator: &scriptedAllocator{}}, nil)
	seedStaggerCLIAccounts(t, e, "acc-r1")
	_, _ = e.store.SQL.ExecContext(t.Context(), `UPDATE accounts SET alias='主力竞速号A' WHERE id='acc-r1'`)
	ctx, cancel := context.WithCancel(t.Context())
	c := newContinuousRun(ctx, e.svc, "s65-p2007", "live", e.svc.eventSource)
	defer c.close()
	cancel()
	if got := c.accountLabel("acc-r1"); got != "主力竞速号A" {
		t.Fatalf("P2-007 复现：c.ctx 取消后 accountLabel 退化为 %q，期望 '主力竞速号A'", got)
	}
}

// TestS65_P2_008_ReviewInheritsInventoryAndGateDoesNotClearInventory 验证 P2-008（S64-A2-08）。
func TestS65_P2_008_ReviewInheritsInventoryAndGateDoesNotClearInventory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{}, &RateLimitError{StatusCode: 429, CooldownSeconds: 90, Message: "HTTP 429"}
		}
		e := newRacerTestEnv(t, a, nil)
		seedStaggerCLIAccounts(t, e, "acc-r1")
		insertRunningRacerTaskRow(t, e, "s65-p2008", "live", e.svc.eventSource)
		c := newContinuousRun(t.Context(), e.svc, "s65-p2008", "live", e.svc.eventSource)
		defer c.close()

		c.mu.Lock()
		c.records["acc-r1"] = &reviewRecord{
			Isolated:         true,
			PostCreateReview: true,
			Inventory:        inventoryFailures{Kind: countConflict, Count: 5},
		}
		c.mu.Unlock()

		c.startReviews()
		ev := <-c.events
		c.trackReviewInventory(ev)
		c.mu.Lock()
		inv := c.records["acc-r1"].Inventory
		c.mu.Unlock()
		if inv.Kind != countConflict || inv.Count != 5 {
			t.Fatalf("P2-008 复现：后台复核遇 429 限流清空了既有持久化计费冲突状态！got=%+v", inv)
		}
	})
}

// TestS65_P2_009_StartReviewsHardwareExpiryAndExpireCooldownsGuard 验证 P2-009（S64-A2-09）。
func TestS65_P2_009_StartReviewsHardwareExpiryAndExpireCooldownsGuard(t *testing.T) {
	e := newRacerTestEnv(t, &autoAllocator{scriptedAllocator: &scriptedAllocator{}}, nil)
	seedStaggerCLIAccounts(t, e, "acc-r1", "acc-r2")
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	e.svc.nowFunc = func() time.Time { return now }

	c := newContinuousRun(t.Context(), e.svc, "s65-p2009", "live", e.svc.eventSource)
	defer c.close()

	// 路径 A：7 小时前过期硬件失败项不得绕过 10 分钟 auth 冷却
	c.mu.Lock()
	c.records["acc-r1"] = &reviewRecord{
		Isolated:         true,
		PostCreateReview: true,
		Until:            now.Add(10 * time.Minute),
		AccessGate:       "auth",
		Hardware:         map[string]hardwareFailure{"pn-us-1": {Last: now.Add(-7 * time.Hour), Strikes: 1}},
	}
	// 路径 B：纯预检未定位隔离到期后，在预检 30s 冷却结束时不得误发虚假 account_resumed
	c.records["acc-r2"] = &reviewRecord{
		Isolated:  true,
		Inventory: inventoryFailures{Kind: countConflict, Count: 3},
		Until:     now.Add(-time.Second),
	}
	c.mu.Unlock()

	c.startReviews()
	c.mu.Lock()
	checking1 := c.checking["acc-r1"]
	hwLen1 := len(c.records["acc-r1"].Hardware)
	c.mu.Unlock()
	if checking1 || hwLen1 != 0 {
		t.Fatalf("P2-009 复现(路径A)：过期硬件故障未清理或绕过了 10 分钟 auth 冷却！checking=%v hwLen=%d", checking1, hwLen1)
	}

	c.cooldown("acc-r2", 30*time.Second)
	e.svc.nowFunc = func() time.Time { return now.Add(31 * time.Second) }
	resumed := c.expireCooldowns()
	if slices.Contains(resumed, "acc-r2") {
		t.Fatalf("P2-009 复现(路径B)：仍处于未定位计费隔离态的 acc-r2 被 expireCooldowns 误发虚假 account_resumed！")
	}
}

func insertRunningRacerTaskRow(t *testing.T, e *racerTestEnv, id, mode, owner string) {
	t.Helper()
	nowISO := time.Now().UTC().Format(time.RFC3339)
	if _, err := e.store.SQL.ExecContext(t.Context(), `
		INSERT INTO racer_tasks (
			id, name, status, mode, owner_id, max_attempts, zero_cu_t4, review_json, created_at
		) VALUES (?, ?, 'running', ?, ?, 0, 0, '{}', ?)
	`, id, id, mode, owner, nowISO); err != nil {
		t.Fatal(err)
	}
}
