package racer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func boolPtr(v bool) *bool { return &v }

func makeTestCandidates(n int) []candidateAccount {
	out := make([]candidateAccount, n)
	for i := range n {
		id := fmt.Sprintf("acc-s%d", i+1)
		out[i] = candidateAccount{
			id:           id,
			alias:        fmt.Sprintf("号%d", i+1),
			gpuPriority:  []string{"G4-Blackwell-96GB"},
			accelerators: []string{"G4"},
			nativeCLI:    true,
		}
	}
	return out
}

func seedStaggerCLIAccounts(t *testing.T, e *racerTestEnv, ids ...string) {
	t.Helper()
	// 移除夹具默认账号，确保测试内参与账号集合精确可控。
	if _, err := e.store.SQL.Exec(`DELETE FROM accounts WHERE id = 'acc-r1'`); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		registerTestCLIAccount(t, e, id)
	}
}

func TestS57StaggerSchedulerWaveCountsAndAdaptiveEMA(t *testing.T) {
	wantWaves := map[int]int{1: 1, 2: 2, 3: 3, 4: 4, 5: 4, 6: 4, 7: 4, 8: 4, 9: 5, 10: 5, 11: 5}
	for n, want := range wantWaves {
		if got := staggerWaveCount(n); got != want {
			t.Fatalf("账号数=%d 波次数期望 %d，实得 %d", n, want, got)
		}
	}

	// 9 账号 G4：首波估算 32s + 5s = 37s，分 5 波，波距 7.4s，每波规模为 2,2,2,2,1。
	now := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	sched := newStaggerScheduler(makeTestCandidates(9), 5*time.Second, "live", []string{"G4-Blackwell-96GB"}, now, 3*time.Minute, 0, 0, 0)
	gotSizes := make([]int, 0, 5)
	seen := make(map[string]bool)
	cur := now
	for i := range 5 {
		dec := sched.nextWave(cur, func(string) bool { return true })
		if len(dec.picked) == 0 {
			t.Fatalf("第 %d 波应立即发车，实际决策=%+v", i+1, dec)
		}
		if dec.totalWaves != 5 || dec.waveSlot != i+1 {
			t.Fatalf("第 %d 波元信息异常：%d/%d", i+1, dec.waveSlot, dec.totalWaves)
		}
		if dec.step != 7400*time.Millisecond {
			t.Fatalf("首轮波距期望 7.4s，实得 %v", dec.step)
		}
		gotSizes = append(gotSizes, len(dec.picked))
		for _, acc := range dec.picked {
			if seen[acc.id] {
				t.Fatalf("账号 %s 在同一轮 5 波内重复分配", acc.id)
			}
			seen[acc.id] = true
			sched.noteTargetStart(acc.id, cur)
		}
		// 刚发车后马上再问，应等待完整步长而非再次发车。
		early := sched.nextWave(cur.Add(time.Second), func(string) bool { return true })
		if len(early.picked) != 0 || early.wait != 6400*time.Millisecond {
			t.Fatalf("步长未满时应等待 6.4s，实得 picked=%d wait=%v", len(early.picked), early.wait)
		}
		cur = cur.Add(dec.step)
	}
	if !slices.Equal(gotSizes, []int{2, 2, 2, 2, 1}) {
		t.Fatalf("9 账号 5 波规模期望 [2 2 2 2 1]，实得 %v", gotSizes)
	}
	// 所有账号均在途时，第 6 次询问应进入 waitForOutcome 而非空转。
	busyDec := sched.nextWave(cur, func(string) bool { return true })
	if !busyDec.waitForOutcome || busyDec.wait != 0 || len(busyDec.picked) != 0 {
		t.Fatalf("全员在途时应等待回执唤醒，实得 %+v", busyDec)
	}

	// 验证自适应缩短：若首个账号仅耗时 2s 即返回，EMA 立即贴合 2s，波距自动收缩。
	fastStart := now
	fastSched := newStaggerScheduler(makeTestCandidates(4), 2*time.Second, "live", []string{"G4-Blackwell-96GB"}, fastStart, 3*time.Minute, 0, 0, 0)
	d1 := fastSched.nextWave(fastStart, func(string) bool { return true })
	fastSched.noteTargetStart(d1.picked[0].id, fastStart)
	if !fastSched.noteTargetDone(d1.picked[0].id, fastStart.Add(2*time.Second), true) {
		t.Fatal("单路返回后账号应转为空闲")
	}
	if fastSched.ema != 2*time.Second {
		t.Fatalf("首次实测 2s 后 EMA 应立即贴合 2s，实得 %v", fastSched.ema)
	}
	if step := fastSched.stepFor(4); step != time.Second {
		t.Fatalf("(2s+2s)/4=1s，实得波距 %v", step)
	}
}

// 验证 6 账号 30 秒谷歌队列下真正零空窗流水线错峰发车：
// 1. 前 4 波按 ~9 秒间隔依次错峰发车，最大相邻发车空窗远低于 30 秒；
// 2. 第 1 波账号 30 秒返空并等待 5 秒间隔后，无需等第 4 波结束即在第 35~37 秒无缝重发；
// 3. 任何单个账号绝不同时重叠两波，且最终抢到达标卡成功入池。
func TestS57StaggerZeroVacuumPipelining(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		e := newRacerTestEnv(t, a, nil)
		e.svc.staggerPipelineWindow = 3 * time.Minute
		seedStaggerCLIAccounts(t, e, "acc-s1", "acc-s2", "acc-s3", "acc-s4", "acc-s5", "acc-s6")

		type callEvent struct {
			accID   string
			attempt int
			at      time.Duration
		}
		origin := time.Now()
		var (
			mu            sync.Mutex
			events        []callEvent
			inFlightByAcc = map[string]int{}
			maxPerAcc     = map[string]int{}
			totalCalls    int
		)
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			mu.Lock()
			totalCalls++
			callNo := totalCalls
			inFlightByAcc[r.AccountID]++
			if inFlightByAcc[r.AccountID] > maxPerAcc[r.AccountID] {
				maxPerAcc[r.AccountID] = inFlightByAcc[r.AccountID]
			}
			events = append(events, callEvent{accID: r.AccountID, attempt: r.AttemptIndex, at: time.Since(origin)})
			mu.Unlock()

			defer func() {
				mu.Lock()
				inFlightByAcc[r.AccountID]--
				mu.Unlock()
			}()

			// 在第 9 次请求（必然位于第二轮滚动错峰波次）胜出，校验全流程连续覆盖超过 40 秒。
			if callNo == 9 {
				select {
				case <-time.After(1 * time.Second):
					return &AllocateResult{
						ManagedCLI:     true,
						AccountID:      r.AccountID,
						GPUType:        "G4-Blackwell-96GB",
						VRAMTotalGB:    96,
						VerifiedVRAMGB: 96,
						ColabEndpoint:  "ep-g4-win",
						CLISessionName: "nexus-g4-win",
						Mode:           "live",
					}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}

			// 模拟谷歌 G4 持有约 30 秒后返 503 无货。
			select {
			case <-time.After(30 * time.Second):
				return nil, colab.ErrNoCapacity
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:            "错峰流水线压测",
			GPUPriority:     []string{"G4-Blackwell-96GB"},
			MaxAttempts:     0,
			IntervalSeconds: 5,
			StaggerAccounts: boolPtr(true),
		}, "test")
		if err != nil {
			t.Fatalf("启动错峰抢卡失败: %v", err)
		}

		time.Sleep(90 * time.Second)
		synctest.Wait()
		e.svc.tasksWG.Wait()

		got, err := e.svc.GetTask(t.Context(), task.ID)
		if err != nil {
			t.Fatalf("查询任务失败: %v", err)
		}
		if got.Status != "succeeded" {
			t.Fatalf("期望任务胜出，实得 status=%s", got.Status)
		}
		if !got.StaggerAccounts {
			t.Fatal("RacerTaskOut.StaggerAccounts 应回显为 true")
		}

		mu.Lock()
		copied := slices.Clone(events)
		perAccMax := make(map[string]int, len(maxPerAcc))
		for k, v := range maxPerAcc {
			perAccMax[k] = v
		}
		mu.Unlock()

		for acc, peak := range perAccMax {
			if peak > 1 {
				t.Errorf("账号 %s 出现并发重叠发波（单号峰值=%d）", acc, peak)
			}
		}

		// 按 attempt 聚合各波发车时刻，核验相邻波次空窗 <= 12 秒，且存在波次在第 1 波结束前就开始（真正交叠流水线）。
		waveStartByAttempt := map[int]time.Duration{}
		for _, ev := range copied {
			if prev, ok := waveStartByAttempt[ev.attempt]; !ok || ev.at < prev {
				waveStartByAttempt[ev.attempt] = ev.at
			}
		}
		attempts := make([]int, 0, len(waveStartByAttempt))
		for k := range waveStartByAttempt {
			attempts = append(attempts, k)
		}
		slices.Sort(attempts)
		if len(attempts) < 5 {
			t.Fatalf("期望至少发出 5 个错峰波次，实得 %d 波：%v", len(attempts), waveStartByAttempt)
		}
		maxGap := time.Duration(0)
		for i := 1; i < len(attempts); i++ {
			gap := waveStartByAttempt[attempts[i]] - waveStartByAttempt[attempts[i-1]]
			if gap > maxGap {
				maxGap = gap
			}
		}
		if maxGap > 12*time.Second {
			t.Fatalf("错峰相邻波次空窗过大：%v（各波时刻：%v）", maxGap, waveStartByAttempt)
		}
		// 第 5 波（首波账号重发）应在 45 秒内发出，而不是等待第 4 波在 57 秒结束后再起跑。
		if wave5 := waveStartByAttempt[attempts[4]]; wave5 >= 45*time.Second {
			t.Fatalf("第 5 波发车过晚（%v），疑似退化为整轮同步栅栏而非流水线错峰", wave5)
		}

		hasStartTag := false
		hasWaveLog := false
		for _, entry := range got.Logs {
			if entry.Type == "task_started" && strings.Contains(entry.Message, "多账号错峰：开启") {
				hasStartTag = true
			}
			if entry.Type == "probe" && strings.Contains(entry.Message, "错峰第") {
				hasWaveLog = true
			}
		}
		if !hasStartTag || !hasWaveLog {
			t.Fatalf("缺少错峰日志标识：hasStartTag=%t hasWaveLog=%t", hasStartTag, hasWaveLog)
		}
	})
}

// 验证跨波次首胜即时取消与迟到重复卡双查释放：
// 第 1 波（acc-w1）在途持有期间，第 2 波（acc-w2）率先胜出：
// - 第 3/4 波绝不启动；
// - 第 1 波立即收到取消信号，且其迟到返回的重复卡自动被双查释放；
// - 任务由第 2 波胜出入池。
func TestS57StaggerFirstWinCancelsAllWavesAndReleasesDuplicate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		e := newRacerTestEnv(t, a, nil)
		seedStaggerCLIAccounts(t, e, "acc-w1", "acc-w2", "acc-w3", "acc-w4")

		var (
			mu          sync.Mutex
			startedAccs []string
			releasedEPs []string
			w1Canceled  atomic.Bool
		)
		a.stop = func(req ReleaseRequest) (bool, error) {
			mu.Lock()
			releasedEPs = append(releasedEPs, req.ColabEndpoint)
			mu.Unlock()
			return true, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			mu.Lock()
			startedAccs = append(startedAccs, r.AccountID)
			mu.Unlock()

			switch r.AccountID {
			case "acc-w1":
				<-ctx.Done()
				w1Canceled.Store(true)
				// 模拟第 1 波在取消瞬间已从谷歌拿到一张迟到重复卡。
				return &AllocateResult{
					ManagedCLI:     true,
					AccountID:      "acc-w1",
					GPUType:        "G4-Blackwell-96GB",
					VRAMTotalGB:    96,
					VerifiedVRAMGB: 96,
					ColabEndpoint:  "ep-w1-dup",
					CLISessionName: "nexus-w1-dup",
					Mode:           "live",
				}, nil
			case "acc-w2":
				select {
				case <-time.After(500 * time.Millisecond):
					return &AllocateResult{
						ManagedCLI:     true,
						AccountID:      "acc-w2",
						GPUType:        "G4-Blackwell-96GB",
						VRAMTotalGB:    96,
						VerifiedVRAMGB: 96,
						ColabEndpoint:  "ep-w2-win",
						CLISessionName: "nexus-w2-win",
						Mode:           "live",
					}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			default:
				return nil, colab.ErrNoCapacity
			}
		}

		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:            "错峰首胜与退重卡测试",
			GPUPriority:     []string{"G4-Blackwell-96GB"},
			MaxAttempts:     0,
			IntervalSeconds: 2,
			StaggerAccounts: boolPtr(true),
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(20 * time.Second)
		synctest.Wait()
		e.svc.tasksWG.Wait()

		got, err := e.svc.GetTask(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "succeeded" || got.WinnerAccountID == nil || *got.WinnerAccountID != "acc-w2" {
			t.Fatalf("期望 acc-w2 胜出，实得 status=%s winner=%v", got.Status, got.WinnerAccountID)
		}
		if !w1Canceled.Load() {
			t.Fatal("第 2 波胜出后，第 1 波在途协程应立即收到取消信号")
		}
		mu.Lock()
		started := slices.Clone(startedAccs)
		released := slices.Clone(releasedEPs)
		mu.Unlock()
		if slices.Contains(started, "acc-w3") || slices.Contains(started, "acc-w4") {
			t.Fatalf("第 2 波已胜出，第 3/4 波不得再起飞，实际启动=%v", started)
		}
		if !slices.Contains(released, "ep-w1-dup") {
			t.Fatalf("第 1 波迟到重复卡 ep-w1-dup 未被自动双查释放，实际释放=%v", released)
		}
		if got.ReleasedDuplicatesCount < 1 {
			t.Fatalf("期望释放重复卡计数 >= 1，实得 %d", got.ReleasedDuplicatesCount)
		}
	})
}

// 验证降级卡异步释放未完成前，同一账号绝不提前进入下一波（防止与仍在退卡中的旧实例撞车），
// 同时同伴账号继续错峰探测不受阻断。
func TestS57StaggerDowngradeWaitsForAsyncReleaseBeforeReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		e := newRacerTestEnv(t, a, nil)
		seedStaggerCLIAccounts(t, e, "acc-d1", "acc-d2")

		var (
			mu              sync.Mutex
			d1SecondStart   time.Time
			d1ReleaseFinish time.Time
			d1Calls         int
			d2Calls         int
		)
		a.stop = func(req ReleaseRequest) (bool, error) {
			time.Sleep(6 * time.Second)
			mu.Lock()
			d1ReleaseFinish = time.Now()
			mu.Unlock()
			return true, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			mu.Lock()
			if r.AccountID == "acc-d1" {
				d1Calls++
				n := d1Calls
				if n == 2 {
					d1SecondStart = time.Now()
				}
				mu.Unlock()
				if n == 1 {
					// 首次返回显存不达标 T4，触发异步 reap 释放。
					return &AllocateResult{
						ManagedCLI:     true,
						AccountID:      "acc-d1",
						GPUType:        "T4-16GB",
						VRAMTotalGB:    16,
						VerifiedVRAMGB: 16,
						ColabEndpoint:  "ep-d1-t4",
						CLISessionName: "nexus-d1-t4",
						Mode:           "live",
					}, nil
				}
				return &AllocateResult{
					ManagedCLI:     true,
					AccountID:      "acc-d1",
					GPUType:        "G4-Blackwell-96GB",
					VRAMTotalGB:    96,
					VerifiedVRAMGB: 96,
					ColabEndpoint:  "ep-d1-g4",
					CLISessionName: "nexus-d1-g4",
					Mode:           "live",
				}, nil
			}
			d2Calls++
			mu.Unlock()
			select {
			case <-time.After(2 * time.Second):
				return nil, colab.ErrNoCapacity
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:            "错峰降级退卡互斥测试",
			GPUPriority:     []string{"G4-Blackwell-96GB"},
			MinVRAMGB:       80,
			MaxAttempts:     0,
			IntervalSeconds: 2,
			StaggerAccounts: boolPtr(true),
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(30 * time.Second)
		synctest.Wait()
		e.svc.tasksWG.Wait()

		got, err := e.svc.GetTask(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "succeeded" {
			t.Fatalf("期望任务最终胜出，实得 status=%s", got.Status)
		}
		mu.Lock()
		secondStart := d1SecondStart
		relDone := d1ReleaseFinish
		gotD2 := d2Calls
		mu.Unlock()

		if relDone.IsZero() || secondStart.IsZero() {
			t.Fatalf("未观测到完整退卡与二次派发：relDone=%v secondStart=%v", relDone, secondStart)
		}
		if secondStart.Before(relDone.Add(2 * time.Second)) {
			t.Fatalf("acc-d1 在异步退卡完成+轮询间隔前就提前二次发车：relDone=%v secondStart=%v", relDone, secondStart)
		}
		if gotD2 == 0 {
			t.Fatal("acc-d1 退卡期间，同伴 acc-d2 仍应正常错峰探测")
		}
	})
}

// 验证运行中用户手动停止能立即拦截后续所有未发波次、平滑排空在途波次并落盘终态，不泄露协程。
func TestS57StaggerStopDrainsCleanlyWithoutLaunchingRemainingWaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		e := newRacerTestEnv(t, a, nil)
		seedStaggerCLIAccounts(t, e, "acc-p1", "acc-p2", "acc-p3", "acc-p4", "acc-p5", "acc-p6")

		var launched atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			launched.Add(1)
			select {
			case <-time.After(30 * time.Second):
				return nil, colab.ErrNoCapacity
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:            "错峰停止排空测试",
			GPUPriority:     []string{"G4-Blackwell-96GB"},
			MaxAttempts:     0,
			IntervalSeconds: 5,
			StaggerAccounts: boolPtr(true),
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		// 等待第 1 波起飞（2 个账号），在第 2 波（9.25s）前下达停止指令。
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if _, err := e.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
			t.Fatalf("停止任务失败: %v", err)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		e.svc.tasksWG.Wait()

		got, err := e.svc.GetTask(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "cancelled" || got.FinishedAt == nil {
			t.Fatalf("期望已停止并写入终态时间，实得 status=%s finished_at=%v", got.Status, got.FinishedAt)
		}
		if n := launched.Load(); n != 2 {
			t.Fatalf("停止前仅应发出第 1 波 2 个账号，实际发出 %d 次", n)
		}
	})
}

// 验证错峰流水线中单号触发 429 冷却或未确认隔离时，受影响账号立刻移出后续波次，健康账号继续错峰并胜出。
func TestS57StaggerIsolatedAndRateLimitedAccountSkippedWhileOthersContinue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		e := newRacerTestEnv(t, a, nil)
		seedStaggerCLIAccounts(t, e, "acc-i1", "acc-i2", "acc-i3", "acc-i4")

		var (
			mu     sync.Mutex
			counts = map[string]int{}
		)
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			mu.Lock()
			counts[r.AccountID]++
			n := counts[r.AccountID]
			mu.Unlock()

			switch r.AccountID {
			case "acc-i1":
				return nil, &RateLimitError{StatusCode: 429, CooldownSeconds: 90, Message: "测试限流"}
			case "acc-i2":
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-i2-iso", Accelerator: "G4"}); err != nil {
					return nil, err
				}
				return nil, errors.Join(colab.ErrRuntimeCleanupUnconfirmed, errors.New("测试隔离"))
			case "acc-i4":
				if n >= 2 {
					return &AllocateResult{
						ManagedCLI:     true,
						AccountID:      "acc-i4",
						GPUType:        "G4-Blackwell-96GB",
						VRAMTotalGB:    96,
						VerifiedVRAMGB: 96,
						ColabEndpoint:  "ep-i4-win",
						CLISessionName: "nexus-i4-win",
						Mode:           "live",
					}, nil
				}
				select {
				case <-time.After(2 * time.Second):
					return nil, colab.ErrNoCapacity
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			default:
				select {
				case <-time.After(2 * time.Second):
					return nil, colab.ErrNoCapacity
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		}

		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:            "错峰隔离容错测试",
			GPUPriority:     []string{"G4-Blackwell-96GB"},
			MaxAttempts:     0,
			IntervalSeconds: 2,
			StaggerAccounts: boolPtr(true),
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(45 * time.Second)
		synctest.Wait()
		e.svc.tasksWG.Wait()

		got, err := e.svc.GetTask(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "succeeded" || got.WinnerAccountID == nil || *got.WinnerAccountID != "acc-i4" {
			t.Fatalf("期望健康账号 acc-i4 胜出，实得 status=%s winner=%v", got.Status, got.WinnerAccountID)
		}
		mu.Lock()
		c1, c2, c3, c4 := counts["acc-i1"], counts["acc-i2"], counts["acc-i3"], counts["acc-i4"]
		mu.Unlock()
		if c1 != 1 || c2 != 1 {
			t.Fatalf("冷却/隔离账号不得再次派发：acc-i1=%d acc-i2=%d", c1, c2)
		}
		if c3 < 1 || c4 < 2 {
			t.Fatalf("健康账号应继续错峰直至胜出：acc-i3=%d acc-i4=%d", c3, c4)
		}
	})
}

// 验证 StaggerAccounts 跨查询、重试与检查点恢复一致持久化，且绝不误触发 PendingWinnerSQL / PendingReviewClaimsSQL。
func TestS57StaggerPersistenceAcrossGetRetryAndResume(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
	a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		return autoCard(r.AccountID, "ep-stagger-persist"), nil
	}
	e := newRacerTestEnv(t, a, nil)
	seedStaggerCLIAccounts(t, e, "acc-r1", "acc-r2")

	task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
		Name:            "错峰持久化校验",
		GPUPriority:     []string{"T4"},
		MaxAttempts:     0,
		IntervalSeconds: 1,
		StaggerAccounts: boolPtr(true),
		ExecuteSync:     true,
	}, "test")
	if err != nil {
		t.Fatalf("启动任务失败: %v", err)
	}
	if !task.StaggerAccounts {
		t.Fatal("StartTask 返回的 RacerTaskOut.StaggerAccounts 应为 true")
	}
	listed, err := e.svc.ListTasks(t.Context(), 10)
	if err != nil || len(listed) == 0 || !listed[0].StaggerAccounts {
		t.Fatalf("ListTasks 未保留 StaggerAccounts：err=%v items=%+v", err, listed)
	}

	// previousRequest（供 RetryTask 与 resumeTask 共用）必须继承 StaggerAccounts=true。
	rebuilt := previousRequest(task)
	if rebuilt.StaggerAccounts == nil || !*rebuilt.StaggerAccounts {
		t.Fatalf("previousRequest 未保留 StaggerAccounts：%v", rebuilt.StaggerAccounts)
	}

	// 检查点克隆与反序列化不丢失 StaggerAccounts，且空线索时不会误命中 PendingWinnerSQL 或 PendingReviewClaimsSQL。
	cp := reviewCheckpoint{StaggerAccounts: true}
	cloned := cloneReviewCheckpoint(cp)
	if !cloned.StaggerAccounts {
		t.Fatal("cloneReviewCheckpoint 丢失了 StaggerAccounts")
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	if hasOpenReviewState(string(raw)) {
		t.Fatalf("仅含 StaggerAccounts 的检查点不应被识别为未闭合核对状态：%s", string(raw))
	}
	var sqlHit int
	if err := e.store.Reader().QueryRowContext(t.Context(),
		`SELECT COUNT(1) FROM racer_tasks WHERE id=? AND (`+PendingWinnerSQL+` OR `+PendingReviewClaimsSQL+`)`, task.ID).Scan(&sqlHit); err != nil {
		t.Fatal(err)
	}
	if sqlHit != 0 {
		t.Fatalf("StaggerAccounts 标记绝不应误命中 PendingWinnerSQL/PendingReviewClaimsSQL，实得命中=%d", sqlHit)
	}
}

// 验证默认未开启、有限轮数、单账号场景完全走原同步逻辑，绝不激活错峰分波。
func TestS57StaggerBypassForDefaultBoundedAndSingleAccount(t *testing.T) {
	cases := []struct {
		name     string
		accounts []string
		req      StartRacerRequest
	}{
		{
			name:     "默认缺省不开启",
			accounts: []string{"acc-b1", "acc-b2"},
			req:      StartRacerRequest{GPUPriority: []string{"T4"}, MaxAttempts: 0, IntervalSeconds: 1, ExecuteSync: true},
		},
		{
			name:     "有限轮数不开启",
			accounts: []string{"acc-b1", "acc-b2"},
			req:      StartRacerRequest{GPUPriority: []string{"T4"}, MaxAttempts: 2, IntervalSeconds: 1, StaggerAccounts: boolPtr(true), ExecuteSync: true},
		},
		{
			name:     "单账号不开启",
			accounts: []string{"acc-b1"},
			req:      StartRacerRequest{GPUPriority: []string{"T4"}, MaxAttempts: 0, IntervalSeconds: 1, StaggerAccounts: boolPtr(true), ExecuteSync: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				return autoCard(r.AccountID, "ep-bypass-"+r.AccountID), nil
			}
			e := newRacerTestEnv(t, a, nil)
			seedStaggerCLIAccounts(t, e, tc.accounts...)

			got, err := e.svc.StartTask(t.Context(), tc.req, "test")
			if err != nil {
				t.Fatalf("启动任务失败: %v", err)
			}
			if got.Status != "succeeded" {
				t.Fatalf("期望胜出，实得 %s", got.Status)
			}
			for _, entry := range got.Logs {
				if entry.Type == "probe" && strings.Contains(entry.Message, "错峰第") {
					t.Fatalf("场景「%s」不应触发错峰波次日志：%s", tc.name, entry.Message)
				}
			}
		})
	}
}

// 验证多区域并发（单号 2 路 + ConcurrentCLI=true）下的分段平滑排空、EMA/游标跨段继承与代理热切备胎协作。
func TestS57StaggerSoftDrainMultiRegionAndCursorCarryover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		reg := &fakeMultiRegionProvider{
			slots: []RegionExitSlot{
				{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{
					{NodeID: "us-1", NodeName: "美国主线", RegionCode: "US"},
					{NodeID: "us-2", NodeName: "美国备胎", RegionCode: "US"},
				}},
				{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{
					{NodeID: "jp-1", NodeName: "日本主线", RegionCode: "JP"},
				}},
				{RegionCode: "SG", RegionLabel: "新加坡", Candidates: []RegionCandidate{
					{NodeID: "sg-1", NodeName: "新加坡主线", RegionCode: "SG"},
				}},
				{RegionCode: "KR", RegionLabel: "韩国", Candidates: []RegionCandidate{
					{NodeID: "kr-1", NodeName: "韩国主线", RegionCode: "KR"},
				}},
			},
		}
		e := newRacerTestEnv(t, a, reg)
		e.svc.staggerPipelineWindow = 18 * time.Second
		seedStaggerCLIAccounts(t, e, "acc-m1", "acc-m2", "acc-m3", "acc-m4")

		var (
			mu               sync.Mutex
			concurrentSeen   int
			failoverSeen     bool
			usPrimaryTripped bool
			callsByAttempt   = map[int]int{}
			totalCalls       int
		)
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			mu.Lock()
			totalCalls++
			callNo := totalCalls
			callsByAttempt[r.AttemptIndex]++
			if r.ConcurrentCLI {
				concurrentSeen++
			}
			firstUSFail := !usPrimaryTripped && r.CandidateID == "us-1"
			if firstUSFail {
				usPrimaryTripped = true
			}
			if r.CandidateID == "us-2" {
				failoverSeen = true
			}
			mu.Unlock()

			if firstUSFail {
				return nil, &ProxyRouteError{Message: "模拟主节点断流"}
			}
			// 第 15 次调用（必然跨越首段 18s 排空并进入第二段流水线）胜出。
			if callNo >= 15 {
				return &AllocateResult{
					ManagedCLI:     true,
					AccountID:      r.AccountID,
					GPUType:        "G4-Blackwell-96GB",
					VRAMTotalGB:    96,
					VerifiedVRAMGB: 96,
					ColabEndpoint:  "ep-m-win",
					CLISessionName: "nexus-m-win",
					Mode:           "live",
				}, nil
			}
			select {
			case <-time.After(3 * time.Second):
				return nil, colab.ErrNoCapacity
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		includeDirect := false
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:                   "多区域错峰排空与备胎测试",
			GPUPriority:            []string{"G4-Blackwell-96GB"},
			MaxAttempts:            0,
			IntervalSeconds:        2,
			MultiRegionEnabled:     true,
			RegionCodes:            []string{"US", "JP", "SG", "KR"},
			IncludeDirectRegion:    &includeDirect,
			RegionProbeConcurrency: 2,
			StaggerAccounts:        boolPtr(true),
		}, "test")
		if err != nil {
			t.Fatal(err)
		}

		time.Sleep(60 * time.Second)
		synctest.Wait()
		e.svc.tasksWG.Wait()

		got, err := e.svc.GetTask(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "succeeded" {
			t.Fatalf("期望跨段错峰最终胜出，实得 status=%s", got.Status)
		}
		mu.Lock()
		gotConcurrent := concurrentSeen
		gotFailover := failoverSeen
		gotWaves := len(callsByAttempt)
		mu.Unlock()
		if gotConcurrent == 0 {
			t.Fatal("多区域单号 2 路并发应传递 ConcurrentCLI=true")
		}
		if !gotFailover {
			t.Fatal("美国主线断流后应立即在同一波内热切美国备胎 us-2")
		}
		if gotWaves < 6 {
			t.Fatalf("期望跨过首段排空并持续推进至少 6 波，实得 %d 波", gotWaves)
		}
	})
}
