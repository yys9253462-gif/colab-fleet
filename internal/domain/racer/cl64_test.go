package racer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestCL64_B02_P1_2_IncrementalClaimWriteFailurePreservesEndpointAndIsolates 验证 B02-P1-2：
// 1）已发出创建的线索在增量补写 Endpoint/Operation 遇写库失败时，严禁回滚擦除内存云端追踪键，
//
//	且必须立置 Isolated=true 与 PostCreateReview=true 阻止同账号继续发起新申请；
//
// 2）主动解绑（ResetBinding=true）写库失败时仍回滚保留原追踪键。
func TestCL64_B02_P1_2_IncrementalClaimWriteFailurePreservesEndpointAndIsolates(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	e := newRacerTestEnv(t, a, nil)
	seedStaggerCLIAccounts(t, e, "acc-b02-p12", "acc-b02-reset")
	insertRunningRacerTaskRow(t, e, "cl64-b02-p12", "live", e.svc.eventSource)

	c := newContinuousRun(t.Context(), e.svc, "cl64-b02-p12", "live", e.svc.eventSource)
	defer c.close()

	// 先落盘两条初始线索：一条待增量补写，一条待主动解绑。
	if err := c.claim("acc-b02-p12", ReviewClaim{Kind: "cli", Name: "sess-inc"}); err != nil {
		t.Fatal(err)
	}
	if err := c.claim("acc-b02-reset", ReviewClaim{Kind: "cli", Name: "sess-rst", Endpoint: "nexus-old-ep", Operation: "operations/op-old"}); err != nil {
		t.Fatal(err)
	}

	// 通过修改任务 owner_id 触发条件写入 0 行受影响（模拟写库失败），验证内存保护行为。
	if _, err := e.store.SQL.ExecContext(t.Context(), `UPDATE racer_tasks SET owner_id='other-owner' WHERE id=?`, "cl64-b02-p12"); err != nil {
		t.Fatal(err)
	}

	// 场景 1：增量补写 Endpoint 与 Operation 写库失败 -> 保留追踪键并隔离账号。
	err := c.claim("acc-b02-p12", ReviewClaim{
		Kind:      "cli",
		Name:      "sess-inc",
		Endpoint:  "nexus-real-rt-01",
		Operation: "operations/op-real-01",
	})
	if !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		t.Fatalf("增量补写写库失败应返回 ErrRuntimeCleanupUnconfirmed，实际=%v", err)
	}
	c.mu.Lock()
	rec := c.records["acc-b02-p12"]
	var gotClaim ReviewClaim
	if rec != nil && len(rec.Claims) == 1 {
		gotClaim = rec.Claims[0]
	}
	isolated := rec != nil && rec.Isolated
	postCreate := rec != nil && rec.PostCreateReview
	c.mu.Unlock()

	if gotClaim.Endpoint != "nexus-real-rt-01" || gotClaim.Operation != "operations/op-real-01" {
		t.Fatalf("B02-P1-2 复现：写库失败回滚擦除了内存追踪键，got=%+v", gotClaim)
	}
	if !isolated || !postCreate {
		t.Fatalf("写库失败保留追踪键后必须置 Isolated=true 且 PostCreateReview=true，实际 isolated=%v postCreate=%v", isolated, postCreate)
	}

	// 场景 2：显式 ResetBinding 写库失败 -> 仍回滚恢复旧 Endpoint/Operation。
	err = c.claim("acc-b02-reset", ReviewClaim{
		Kind:         "cli",
		Name:         "sess-rst",
		ResetBinding: true,
	})
	if !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		t.Fatalf("ResetBinding 写库失败应返回 ErrRuntimeCleanupUnconfirmed，实际=%v", err)
	}
	c.mu.Lock()
	recRst := c.records["acc-b02-reset"]
	var gotRst ReviewClaim
	if recRst != nil && len(recRst.Claims) == 1 {
		gotRst = recRst.Claims[0]
	}
	c.mu.Unlock()
	if gotRst.Endpoint != "nexus-old-ep" || gotRst.Operation != "operations/op-old" {
		t.Fatalf("ResetBinding 写库失败应回滚原绑定，got=%+v", gotRst)
	}
}

// TestCL64_B02_P1_3_CorruptCheckpointUnlimitedTaskNeverPersistsFailed 验证 B02-P1-3：
// 不限轮任务恢复遇损坏 review_json 时绝不可写 status='failed' 终态，必须写告警与审计并阻塞等待人工手动停止；
// 手动停止后仅写 status='cancelled' 且保留 finished_at IS NULL 防止绕过人工核对留置。
func TestCL64_B02_P1_3_CorruptCheckpointUnlimitedTaskNeverPersistsFailed(t *testing.T) {
	prevWait := corruptCheckpointWaitInterval
	corruptCheckpointWaitInterval = 30 * time.Millisecond
	t.Cleanup(func() { corruptCheckpointWaitInterval = prevWait })

	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	e := newRacerTestEnv(t, a, nil)
	seedStaggerCLIAccounts(t, e, "acc-corrupt")

	taskID := "cl64-corrupt-unlimited"
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	if _, err := e.store.SQL.ExecContext(t.Context(), `
		INSERT INTO racer_tasks (
			id, name, mode, status, gpu_priority_json, min_vram_gb, max_attempts,
			logs_json, review_json, owner_id, owner_heartbeat_at, created_at
		) VALUES (?, '损坏检查点不限轮测试', 'live', 'running', '["G4-Blackwell-96GB"]', 80, 0, '[]', '{not-valid-json', ?, ?, ?)`,
		taskID, e.svc.eventSource, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}

	taskCtx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.svc.executeTask(taskCtx, taskID, StartRacerRequest{
			Name:        "损坏检查点不限轮测试",
			GPUPriority: []string{"G4-Blackwell-96GB"},
			MinVRAMGB:   80,
			MaxAttempts: 0,
			OwnerID:     e.svc.eventSource,
			AccountIDs:  []string{"acc-corrupt"},
			ResumeFrom: &RacerTaskOut{
				ID:        taskID,
				Status:    "running",
				Mode:      "live",
				CreatedAt: nowISO,
			},
		}, nil, "admin", "live")
	}()

	// 等待写入 racer.restore_corrupt 审计，且确认任务仍处于非 failed 阻塞等待中（绝不自动落 failed 退出）。
	deadline := time.Now().Add(3 * time.Second)
	var auditCnt int
	for time.Now().Before(deadline) {
		_ = e.store.Reader().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM audit_logs WHERE action='racer.restore_corrupt' AND resource=?`, taskID).Scan(&auditCnt)
		if auditCnt > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if auditCnt == 0 {
		cancel()
		<-done
		t.Fatal("未观测到 racer.restore_corrupt 审计记录")
	}
	select {
	case <-done:
		var st string
		_ = e.store.Reader().QueryRowContext(t.Context(), `SELECT status FROM racer_tasks WHERE id=?`, taskID).Scan(&st)
		t.Fatalf("B02-P1-3 复现：不限轮任务遇损坏检查点未等待人工手动停止即提前退出，status=%s", st)
	case <-time.After(80 * time.Millisecond):
	}

	var midStatus string
	if err := e.store.Reader().QueryRowContext(t.Context(), `SELECT status FROM racer_tasks WHERE id=?`, taskID).Scan(&midStatus); err != nil {
		t.Fatal(err)
	}
	if midStatus == "failed" {
		cancel()
		<-done
		t.Fatalf("B02-P1-3 复现：等待期间任务状态不应变为 failed，status=%s", midStatus)
	}

	// 模拟人工手动停止（与 StopTask 契约一致：先将任务行置为 cancelled，再取消运行上下文）。
	if _, err := e.store.SQL.ExecContext(t.Context(), `UPDATE racer_tasks SET status='cancelled' WHERE id=?`, taskID); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("手动停止后不限轮损坏任务未及时退出")
	}

	var finalStatus string
	var finAtNil bool
	if err := e.store.Reader().QueryRowContext(t.Context(),
		`SELECT status, finished_at IS NULL FROM racer_tasks WHERE id=?`, taskID).Scan(&finalStatus, &finAtNil); err != nil {
		t.Fatal(err)
	}
	if finalStatus != "cancelled" {
		t.Fatalf("手动停止后应写 cancelled，实际=%s", finalStatus)
	}
	if !finAtNil {
		t.Fatal("损坏检查点任务手动停止后必须保持 finished_at IS NULL 防止绕过留置")
	}
}

// TestCL64_B02_P1_4_ResolveCoalescingAndPostCreateTimeout 验证 B02-P1-4：
// 1）已发请求回写/闭合的默认写库超时不低于 10 秒，消除 4 秒抖动误隔离；
// 2）并发多路纯闭合（Resolved=true）自动合并落盘，全部安全删除且数据库终态与内存一致；
// 3）单路纯闭合写库失败时精确回滚恢复该条线索并返回 ErrRuntimeCleanupUnconfirmed。
func TestCL64_B02_P1_4_ResolveCoalescingAndPostCreateTimeout(t *testing.T) {
	if checkpointWritePostCreateTimeout < 10*time.Second {
		t.Fatalf("已发请求回写/闭合超时应放宽至不少于 10 秒，实际=%v", checkpointWritePostCreateTimeout)
	}

	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	e := newRacerTestEnv(t, a, nil)
	const nAcc = 12
	accIDs := make([]string, 0, nAcc)
	for i := 0; i < nAcc; i++ {
		accIDs = append(accIDs, fmt.Sprintf("acc-coal-%02d", i))
	}
	seedStaggerCLIAccounts(t, e, accIDs...)
	insertRunningRacerTaskRow(t, e, "cl64-b02-p14", "live", e.svc.eventSource)

	c := newContinuousRun(t.Context(), e.svc, "cl64-b02-p14", "live", e.svc.eventSource)
	defer c.close()

	for i, id := range accIDs {
		if err := c.claim(id, ReviewClaim{Kind: "cli", Name: fmt.Sprintf("s-%02d", i)}); err != nil {
			t.Fatal(err)
		}
	}

	// 12 路同时并发执行纯闭合：验证全部无错、无竞态，且数据库 review_json 中线索全部清空。
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, nAcc)
	for i, id := range accIDs {
		wg.Add(1)
		go func(idx int, accID string) {
			defer wg.Done()
			<-startGate
			errs[idx] = c.claim(accID, ReviewClaim{Kind: "cli", Name: fmt.Sprintf("s-%02d", idx), Resolved: true})
		}(i, id)
	}
	close(startGate)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("并发闭合第 %d 路意外失败：%v", i, err)
		}
	}

	var raw string
	if err := e.store.Reader().QueryRowContext(t.Context(), `SELECT review_json FROM racer_tasks WHERE id=?`, "cl64-b02-p14").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var cp reviewCheckpoint
	if err := json.Unmarshal([]byte(raw), &cp); err != nil {
		t.Fatal(err)
	}
	for _, id := range accIDs {
		if rec := cp.Accounts[id]; rec != nil && len(rec.Claims) > 0 {
			t.Fatalf("账号 %s 的线索在合并闭合后仍残留在数据库：%v", id, rec.Claims)
		}
	}

	// 再验证纯闭合遇写库失败时的精确回滚语义。
	if err := c.claim("acc-coal-00", ReviewClaim{Kind: "cli", Name: "s-fail-rb"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.ExecContext(t.Context(), `UPDATE racer_tasks SET owner_id='lost-owner' WHERE id=?`, "cl64-b02-p14"); err != nil {
		t.Fatal(err)
	}
	if err := c.claim("acc-coal-00", ReviewClaim{Kind: "cli", Name: "s-fail-rb", Resolved: true}); !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		t.Fatalf("闭合写库失败应返回 ErrRuntimeCleanupUnconfirmed，实际=%v", err)
	}
	c.mu.Lock()
	left := len(c.records["acc-coal-00"].Claims)
	c.mu.Unlock()
	if left != 1 {
		t.Fatalf("闭合写库失败后应精确回滚保留该条线索，实际剩余=%d", left)
	}
}

// TestCL64_B02_P2_1_StaggerWaveBreakerSkipRoundsAndHealthyThrottle 验证 B02-P2-1：
// 错峰 5 波并发模式下：
// 1）熔断 skipRounds 按完整波周期换算（1 次熔断跳 2*5=10 波），不会在 3 个子波后提前放行；
// 2）冷却满后相邻子波（间隔 < 30s 且未跨完整 5 波周期）的健康回执不会把 strikes 洗白。
func TestCL64_B02_P2_1_StaggerWaveBreakerSkipRoundsAndHealthyThrottle(t *testing.T) {
	b := newProxyCircuitBreaker()
	b.setWaveScale(5)
	slot := &RegionExitSlot{
		RegionCode: "US",
		Candidates: []RegionCandidate{{NodeID: "us-a"}, {NodeID: "us-b"}},
	}
	t0 := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	b.trip("us-a", slot, 1, 1, t0)

	if got := b.skipRoundsFor("us-a"); got != 10 {
		t.Fatalf("5 波错峰首次熔断应跳过 10 波（2 个完整账号周期），实际=%d", got)
	}
	afterCool := t0.Add(proxyTripBaseCooldown + 10*time.Second)
	// 第 4 波（原非错峰已解封）在 5 波错峰下仍须拦截，直至第 12 波（1 + 10 + 1）才解封。
	if !b.isTrippedForRound("us-a", 4, afterCool) {
		t.Fatal("B02-P2-1 复现：5 波错峰仅过 3 个子波就提前解除熔断")
	}
	if !b.isTrippedForRound("us-a", 11, afterCool) {
		t.Fatal("第 11 波仍在 10 波跳过期内，应保持熔断")
	}
	if b.isTrippedForRound("us-a", 12, afterCool) {
		t.Fatal("第 12 波且时间冷却已满，应允许探测恢复")
	}

	// 验证连续 3 个相邻 7 秒子波的健康回执不能提前洗白 strikes。
	b.recordHealthy("us-a", 12, 2, afterCool)
	b.recordHealthy("us-a", 13, 2, afterCool.Add(7*time.Second))
	b.recordHealthy("us-a", 14, 2, afterCool.Add(14*time.Second))
	if entry, ok := b.entries["us-a"]; !ok || entry.strikes != 1 || entry.healthyStreak != 1 {
		t.Fatalf("B02-P2-1 复现：21 秒内相邻子波把 healthyStreak 快速攒满或洗白 strikes，ok=%v entry=%+v", ok, entry)
	}

	// 跨过完整 5 波周期且距上次观测 >= 30 秒，再记 2 次后 strikes 归零移除。
	b.recordHealthy("us-a", 17, 2, afterCool.Add(35*time.Second))
	b.recordHealthy("us-a", 22, 2, afterCool.Add(70*time.Second))
	if _, ok := b.entries["us-a"]; ok {
		t.Fatalf("跨完整波周期且满 30 秒门槛的连续 3 次健康后应清除熔断记录，实际仍存在=%+v", b.entries["us-a"])
	}
}

// TestCL64_B02_P2_3_AtomicRecheckSettleNoDuplicateAlert 验证 B02-P2-3：
// 重启/失联补查通过 settleRecheckWithAlerts 在单事务内原子写入告警、更新清理后 review_json 与 finished_at；
// 乐观锁冲突（review_json 或 owner_id 不匹配）时必须整体回滚，不写 audit_logs 且不广播重复事件流告警。
func TestCL64_B02_P2_3_AtomicRecheckSettleNoDuplicateAlert(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	e := newRacerTestEnv(t, a, nil)
	seedStaggerCLIAccounts(t, e, "acc-recheck")

	taskID := "cl64-b02-p23"
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	oldCP := reviewCheckpoint{
		Accounts: map[string]*reviewRecord{
			"acc-recheck": {Claims: []ReviewClaim{{Kind: "cli", Name: "s-unresolved", Endpoint: "gpu-g4-s-left"}}},
		},
	}
	oldRawBytes, _ := json.Marshal(oldCP)
	oldRaw := string(oldRawBytes)
	cleanRawBytes, _ := json.Marshal(reviewCheckpoint{})
	cleanRaw := string(cleanRawBytes)

	if _, err := e.store.SQL.ExecContext(t.Context(), `
		INSERT INTO racer_tasks (
			id, name, mode, status, gpu_priority_json, min_vram_gb, max_attempts,
			logs_json, review_json, owner_id, owner_heartbeat_at, created_at
		) VALUES (?, '原子补查测试', 'live', 'cancelled', '["G4-Blackwell-96GB"]', 80, 0, '[]', ?, 'owner-a', ?, ?)`,
		taskID, oldRaw, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}

	left := []restartUnresolvedAccount{{accountID: "acc-recheck"}}

	// 场景 1：owner_id 冲突 -> 必须整体回滚，0 行受影响、0 条审计、finished_at 仍为空。
	done, err := e.svc.settleRecheckWithAlerts(t.Context(), taskID, "live", "restart_stop_recheck", oldCP, left, &recheckFinishSpec{
		ownerID:      "owner-stale",
		oldReviewRaw: oldRaw,
		newReviewRaw: cleanRaw,
		finishedAt:   nowISO,
	})
	if err != nil || done != 0 {
		t.Fatalf("乐观锁失配时应返回 done=0, err=nil，实际 done=%d err=%v", done, err)
	}
	var auditCnt int
	_ = e.store.Reader().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource=?`, taskID).Scan(&auditCnt)
	if auditCnt != 0 {
		t.Fatalf("B02-P2-3 复现：结清未命中乐观锁时却提前写入了 %d 条告警审计", auditCnt)
	}

	// 场景 2：条件匹配 -> 单事务原子写入告警审计、清理后 review_json 与 finished_at。
	done, err = e.svc.settleRecheckWithAlerts(t.Context(), taskID, "live", "restart_stop_recheck", oldCP, left, &recheckFinishSpec{
		ownerID:      "owner-a",
		oldReviewRaw: oldRaw,
		newReviewRaw: cleanRaw,
		finishedAt:   nowISO,
	})
	if err != nil || done != 1 {
		t.Fatalf("条件匹配应原子结清 1 行，实际 done=%d err=%v", done, err)
	}
	var savedReview, savedFin string
	if err := e.store.Reader().QueryRowContext(t.Context(),
		`SELECT review_json, COALESCE(finished_at,'') FROM racer_tasks WHERE id=?`, taskID).Scan(&savedReview, &savedFin); err != nil {
		t.Fatal(err)
	}
	if savedReview != cleanRaw || savedFin != nowISO {
		t.Fatalf("单事务结清必须同步写回清理后的 review_json 与 finished_at：review=%s fin=%s", savedReview, savedFin)
	}
	_ = e.store.Reader().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource=?`, taskID).Scan(&auditCnt)
	if auditCnt != 1 {
		t.Fatalf("期望写入 1 条未定位审计，实际=%d", auditCnt)
	}
}

// TestCL64_B02_P2_4_CooldownTimestampComparisonAndAtomicUpdate 验证 B02-P2-4：
// 1）数据库存在带小数秒的更晚冷却截止时间时，markAccountCooldown 绝不因 ASCII '.' < 'Z' 字典序误判而覆写缩短；
// 2）loadEligibleAccountsWithReader 判断 deniedIDs 时改用 ParseUTCTimestamp，不被带小数秒冷却误判为已过冷却。
func TestCL64_B02_P2_4_CooldownTimestampComparisonAndAtomicUpdate(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	e := newRacerTestEnv(t, a, nil)
	seedStaggerCLIAccounts(t, e, "acc-cool-frac")

	baseNow := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	e.svc.nowFunc = func() time.Time { return baseNow }

	// 写入比 targetUntil(+30s) 晚 500ms 的带小数秒时间戳：
	// 字符串 "2026-12-20T10:00:30.500000Z" 按 ASCII 字典序小于 "2026-12-20T10:00:30Z"（'.'=46 < 'Z'=90）。
	laterFrac := "2026-12-20T10:00:30.500000Z"
	if _, err := e.store.SQL.ExecContext(t.Context(),
		`UPDATE accounts SET cooldown_until=? WHERE id=?`, laterFrac, "acc-cool-frac"); err != nil {
		t.Fatal(err)
	}

	e.svc.markAccountCooldown(t.Context(), "acc-cool-frac", 30)
	var after string
	if err := e.store.Reader().QueryRowContext(t.Context(),
		`SELECT cooldown_until FROM accounts WHERE id=?`, "acc-cool-frac").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != laterFrac {
		t.Fatalf("B02-P2-4 复现：带小数秒更晚冷却期被文本字典序误判缩短：got=%s want=%s", after, laterFrac)
	}

	// 再测试在无 G4 权限且处于带小数秒冷却期（比 baseNow 晚 500ms，但字典序小于 baseNow "Z"）时，
	// loadEligibleAccountsWithReader 绝不能将其误判为冷却已过并塞入 deniedIDs。
	entRaw := `{"ineligible_gpus":["G4"],"checked_at":"2026-12-20T09:50:00Z"}`
	stillCoolFrac := "2026-12-20T10:00:00.500000Z"
	if _, err := e.store.SQL.ExecContext(t.Context(),
		`UPDATE accounts SET cooldown_until=?, colab_entitlements=? WHERE id=?`, stillCoolFrac, entRaw, "acc-cool-frac"); err != nil {
		t.Fatal(err)
	}
	var cooldownSkips int
	_, skipped, err := e.svc.loadEligibleAccountsWithReader(
		t.Context(),
		e.store.Reader(),
		"live",
		StartRacerRequest{GPUPriority: []string{"G4-Blackwell-96GB"}, AccountIDs: []string{"acc-cool-frac"}},
		&cooldownSkips,
		func(string, string, string, string, string, int) {},
		1,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(skipped.deniedIDs, ","), "acc-cool-frac") {
		t.Fatalf("B02-P2-4 复现：处于带小数秒冷却期的账号被文本字典序误判为已过冷却加入 deniedIDs：%v", skipped.deniedIDs)
	}
}
