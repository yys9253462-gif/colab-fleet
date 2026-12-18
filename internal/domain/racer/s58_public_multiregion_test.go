package racer

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS58PublicMultiRegionLongAsyncAllocationNotKilledByTimeout 验证在虚拟时钟下：
//  1. 公开授权账号与普通账号可混选并开启多区域代理并发，均拿到各自区域的 DialContext；
//  2. 公开异步分配耗时 65 秒（远超旧 30 秒同步截断线与 45 秒单请求窗口）不被抢卡引擎误超时砍断，
//     并顺利胜出入池；
//  3. 首胜产生的瞬间，其余仍在等待 80 秒长耗时异步分配的同伴出口立即收到上下文取消信号。
func TestS58PublicMultiRegionLongAsyncAllocationNotKilledByTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu              sync.Mutex
			seenRegions     = make(map[string]map[string]bool)
			peerCancelDelay = make(chan time.Duration, 8)
			winAt           atomic.Int64
		)

		makeRegionDial := func(tag string) DialFunc {
			return func(_ context.Context, _, _ string) (net.Conn, error) { return nil, nil }
		}
		regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
			{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "n-jp", NodeName: "日本节点", RegionCode: "JP", Dial: makeRegionDial("JP")}}},
			{RegionCode: "KR", RegionLabel: "韩国", Candidates: []RegionCandidate{{NodeID: "n-kr", NodeName: "韩国节点", RegionCode: "KR", Dial: makeRegionDial("KR")}}},
			{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "n-us", NodeName: "美国节点", RegionCode: "US", Dial: makeRegionDial("US")}}},
		}}

		alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.DialContext == nil {
				t.Errorf("账号 %s 区域 %s 未注入区域拨号器", r.AccountID, r.RegionCode)
			}
			mu.Lock()
			if seenRegions[r.AccountID] == nil {
				seenRegions[r.AccountID] = make(map[string]bool)
			}
			seenRegions[r.AccountID][r.RegionCode] = true
			mu.Unlock()

			// 公开账号走日本节点模拟 65 秒真实异步 G4 开机并胜出，其余出口模拟 80 秒慢开机等待。
			if r.AccountID == "acc-pub" && r.RegionCode == "JP" {
				timer := time.NewTimer(65 * time.Second)
				defer timer.Stop()
				select {
				case <-timer.C:
					winAt.Store(time.Now().UnixNano())
					return &AllocateResult{
						RuntimeID:           "node-s58-pub-jp",
						AccountID:           r.AccountID,
						Mode:                "live",
						PublicV1Beta:        true,
						GPUType:             "G4-Blackwell-96GB",
						VRAMTotalGB:         96,
						VerifiedVRAMGB:      96,
						DiskTotalGB:         195,
						CUPerHour:           12.35,
						ColabEndpoint:       "nexus-s58-g4-jp",
						EndpointURL:         "https://runtime.example.invalid",
						ProxyURL:            "https://runtime.example.invalid",
						ProxyToken:          "FAKE-S58-TOKEN-TEST-ONLY",
						ProxyTokenExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
						AllocatedRegion:     r.RegionLabel,
					}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}

			timer := time.NewTimer(80 * time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
				return nil, colab.ErrNoCapacity
			case <-ctx.Done():
				if w := winAt.Load(); w > 0 {
					peerCancelDelay <- time.Duration(time.Now().UnixNano() - w)
				}
				return nil, ctx.Err()
			}
		}}

		env := newRacerTestEnv(t, alloc, regions)
		// 新增一个公开授权账号，并与已有账号 acc-r1 混选并发。
		if _, err := env.store.SQL.Exec(`
			INSERT INTO accounts(id, alias, email, tier, role, status, cu_balance, created_at, updated_at)
			VALUES ('acc-pub', '公开异步号', 's58-pub@example.invalid', 'pro_plus', 'compute', 'active', 0, '2026-01-01', '2026-01-01');
			INSERT INTO google_account_bindings(account_id, mode, email_key) VALUES ('acc-pub', 'live', 's58-pub@example.invalid');
		`); err != nil {
			t.Fatal(err)
		}

		noDirect := false
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name:                   "S58 公开异步多区域长耗时并发",
			AccountIDs:             []string{"acc-pub", "acc-r1"},
			GPUPriority:            []string{"G4-Blackwell-96GB"},
			MaxAttempts:            1,
			MultiRegionEnabled:     true,
			RegionCodes:            []string{"JP", "KR", "US"},
			RegionProbeConcurrency: 3,
			IncludeDirectRegion:    &noDirect,
			ExecuteSync:            true,
		}, "test")
		if err != nil {
			t.Fatalf("公开授权与普通账号混选多区域启动失败：%v", err)
		}
		if task.Status != "succeeded" {
			t.Fatalf("65 秒异步分配应顺利胜出，实际状态=%s 日志=%+v", task.Status, task.Logs)
		}
		if task.WinnerAccountID == nil || *task.WinnerAccountID != "acc-pub" {
			t.Fatalf("胜出账号期望 acc-pub，实际 %v", task.WinnerAccountID)
		}
		if task.CancelledPeersCount == 0 {
			t.Fatal("首胜时应记录向其余在途异步出口发出的取消数")
		}

		mu.Lock()
		pubRegions := len(seenRegions["acc-pub"])
		normRegions := len(seenRegions["acc-r1"])
		mu.Unlock()
		if pubRegions < 2 || normRegions < 2 {
			t.Fatalf("期望两个账号均并发多区域探测（>=2 区域），实际 acc-pub=%d acc-r1=%d", pubRegions, normRegions)
		}

		close(peerCancelDelay)
		checked := 0
		for d := range peerCancelDelay {
			checked++
			if d > 10*time.Millisecond {
				t.Fatalf("首胜取消其余长耗时异步出口响应过慢：%v", d)
			}
		}
		if checked == 0 {
			t.Fatal("未观测到同伴长耗时异步出口被首胜取消")
		}
	})
}

// TestS58StopTaskCancelsLongAsyncAllocationImmediately 验证用户在长耗时异步分配途中手动停止任务时，
// 正在等待 90 秒异步开机的 Allocate 上下文能立即收到取消信号而绝不挂等到超时。
func TestS58StopTaskCancelsLongAsyncAllocationImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{}, 1)
		canceledAt := make(chan time.Time, 1)

		alloc := &scriptedAllocator{fn: func(ctx context.Context, _ AllocateRequest) (*AllocateResult, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			timer := time.NewTimer(90 * time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
				return nil, colab.ErrNoCapacity
			case <-ctx.Done():
				canceledAt <- time.Now()
				return nil, ctx.Err()
			}
		}}
		env := newRacerTestEnv(t, alloc, nil)
		if _, err := env.store.SQL.Exec(`INSERT INTO google_account_bindings(account_id, mode, email_key) VALUES ('acc-r1', 'live', 's58-stop@example.invalid')`); err != nil {
			t.Fatal(err)
		}

		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name:        "S58 异步长耗时手动停止响应",
			AccountIDs:  []string{"acc-r1"},
			GPUPriority: []string{"G4-Blackwell-96GB"},
			MaxAttempts: 1,
		}, "test")
		if err != nil {
			t.Fatalf("启动任务失败：%v", err)
		}
		<-entered

		time.Sleep(5 * time.Second)
		stopTime := time.Now()
		if _, err := env.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
			t.Fatalf("停止任务失败：%v", err)
		}

		gotCancel := <-canceledAt
		if delay := gotCancel.Sub(stopTime); delay > 10*time.Millisecond {
			t.Fatalf("停止任务后长耗时异步分配未立即取消，延迟=%v", delay)
		}
		env.svc.tasksWG.Wait()
	})
}

// TestS58SharedDialerEvictGraceCoversLongAsyncAllocation 验证当同节点其他账号报错触发共享拨号器驱逐时，
// 放宽后的 150 秒宽限窗口能完整保护正在执行 105 秒长耗时异步分配的健康在途协程不被误切断底层连接。
func TestS58SharedDialerEvictGraceCoversLongAsyncAllocation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := newDialerPool()
		defer pool.closeAll()

		var closed atomic.Bool
		cand := &RegionCandidate{
			NodeID:     "node-shared-jp",
			RegionCode: "JP",
			OpenDialer: func(context.Context) (DialFunc, func() error, error) {
				return func(context.Context, string, string) (net.Conn, error) { return nil, nil },
					func() error {
						closed.Store(true)
						return nil
					}, nil
			},
		}

		leaseA, err := pool.acquireLease(t.Context(), cand)
		if err != nil {
			t.Fatalf("账号 A 借用共享拨号器失败：%v", err)
		}
		leaseB, err := pool.acquireLease(t.Context(), cand)
		if err != nil {
			t.Fatalf("账号 B 借用共享拨号器失败：%v", err)
		}

		// 10 秒后账号 B 报错释放租约并触发该节点拨号器驱逐；账号 A 仍处于 105 秒长耗时异步开机中。
		time.Sleep(10 * time.Second)
		leaseB.release()
		pool.evict(cand.NodeID, leaseB.gen)

		// 推进至总计 105 秒（已超过旧 90 秒上限），健康账号 A 的底层连接绝不能被强关。
		time.Sleep(95 * time.Second)
		if closed.Load() {
			t.Fatal("共享拨号器在 105 秒长耗时异步分配完成前被提前强关，误伤健康异步开机请求")
		}

		// 账号 A 完成分配归还租约后，已驱逐拨号器应立即关闭释放资源。
		leaseA.release()
		if !closed.Load() {
			t.Fatal("最后一个在途租约释放后，已驱逐拨号器未能及时关闭")
		}
	})
}

// TestS58StaggerLongAsyncAllocationNoDeadlockAndAdaptiveEMA 验证在错峰发车模式下：
//  1. 1 号进入 55 秒异步开机等待期间，错峰调度顺畅把 2/3/4 号依次发出，绝不死锁或卡死；
//  2. 当异步长耗时（例如 75 秒）完成并反馈给调度器后，EMA 上限（120 秒）正确跟踪长耗时而不被旧 60 秒截断，
//     同时单波步长依然被 staggerMaxStep（20 秒）约束。
func TestS58StaggerLongAsyncAllocationNoDeadlockAndAdaptiveEMA(t *testing.T) {
	// 1. 直接验证错峰调度器自适应 EMA 接纳 75 秒长耗时，并保持波距上限 20 秒。
	base := time.Date(2026, 12, 18, 7, 0, 0, 0, time.UTC)
	sched := newStaggerScheduler(makeTestCandidates(4), 5*time.Second, "live", []string{"G4-Blackwell-96GB"}, base, 3*time.Minute, 0, 0, 0)
	d1 := sched.nextWave(base, func(string) bool { return true })
	if len(d1.picked) != 1 {
		t.Fatalf("4 账号首波期望派发 1 个账号，实得 %d", len(d1.picked))
	}
	sched.noteTargetStart(d1.picked[0].id, base)
	if !sched.noteTargetDone(d1.picked[0].id, base.Add(75*time.Second), true) {
		t.Fatal("账号完成后应转为空闲")
	}
	if sched.ema != 75*time.Second {
		t.Fatalf("异步 75 秒实测后 EMA 应跟踪至 75s（不被旧 60s 封顶截断），实得 %v", sched.ema)
	}
	if step := sched.stepFor(4); step != 20*time.Second {
		t.Fatalf("4 波步长 (75s+5s)/4 应为 20s，实得 %v", step)
	}
	if step2 := sched.stepFor(2); step2 != staggerMaxStep {
		t.Fatalf("2 波步长应受 staggerMaxStep(%v) 保护，实得 %v", staggerMaxStep, step2)
	}

	// 2. 端到端 synctest 验证：1 号卡在 55 秒异步开机，2/3/4 号在 55 秒内顺畅发车且第 4 号成功拿卡并立即取消 1 号。
	synctest.Test(t, func(t *testing.T) {
		var (
			mu          sync.Mutex
			startedAt   = make(map[string]time.Time)
			acc1Blocked = make(chan struct{}, 1)
			acc1Done    = make(chan error, 1)
		)

		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if q.AccountID == "acc-s1" {
				return ReviewSnapshot{Kind: "public"}, nil
			}
			return ReviewSnapshot{Kind: "cli"}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			mu.Lock()
			if _, ok := startedAt[r.AccountID]; !ok {
				startedAt[r.AccountID] = time.Now()
			}
			mu.Unlock()

			switch r.AccountID {
			case "acc-s1":
				select {
				case acc1Blocked <- struct{}{}:
				default:
				}
				timer := time.NewTimer(55 * time.Second)
				defer timer.Stop()
				select {
				case <-timer.C:
					acc1Done <- colab.ErrNoCapacity
					return nil, colab.ErrNoCapacity
				case <-ctx.Done():
					acc1Done <- ctx.Err()
					return nil, ctx.Err()
				}
			case "acc-s4":
				// 第 4 号发出后等待 4 秒胜出，此时 1 号仍处于 55 秒异步开机中途。
				timer := time.NewTimer(4 * time.Second)
				defer timer.Stop()
				select {
				case <-timer.C:
					return &AllocateResult{
						RuntimeID:       "node-s58-stagger-win",
						AccountID:       r.AccountID,
						Mode:            "live",
						ManagedCLI:      true,
						CLISessionName:  "nexus-s58-s4",
						GPUType:         "G4-Blackwell-96GB",
						VRAMTotalGB:     96,
						VerifiedVRAMGB:  96,
						DiskTotalGB:     195,
						CUPerHour:       12.35,
						ColabEndpoint:   "gpu-g4-s-s58-win",
						AllocatedRegion: r.RegionLabel,
					}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			default:
				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
				select {
				case <-timer.C:
					return nil, colab.ErrNoCapacity
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		}

		e := newRacerTestEnv(t, a, nil)
		seedStaggerCLIAccounts(t, e, "acc-s2", "acc-s3", "acc-s4")
		// acc-s1 作为公开授权账号排在最前面参与错峰发车。
		if _, err := e.store.SQL.Exec(`
			INSERT INTO accounts(id, alias, email, tier, role, status, cu_balance, created_at, updated_at)
			VALUES ('acc-s1', '公开1号', 's1@example.invalid', 'pro_plus', 'compute', 'active', 0, '2025-12-31', '2025-12-31');
			INSERT INTO google_account_bindings(account_id, mode, email_key) VALUES ('acc-s1', 'live', 's1@example.invalid');
		`); err != nil {
			t.Fatal(err)
		}

		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:            "S58 错峰发车与长耗时异步共存",
			AccountIDs:      []string{"acc-s1", "acc-s2", "acc-s3", "acc-s4"},
			GPUPriority:     []string{"G4-Blackwell-96GB"},
			MaxAttempts:     0,
			IntervalSeconds: 2,
			StaggerAccounts: boolPtr(true),
			ExecuteSync:     true,
		}, "test")
		if err != nil {
			t.Fatalf("启动错峰异步抢卡任务失败：%v", err)
		}
		if task.Status != "succeeded" {
			t.Fatalf("期望第 4 波在 1 号长耗时异步等待期间顺畅胜出，实际状态=%s 日志条数=%d", task.Status, len(task.Logs))
		}

		mu.Lock()
		t1, ok1 := startedAt["acc-s1"]
		t2, ok2 := startedAt["acc-s2"]
		t3, ok3 := startedAt["acc-s3"]
		t4, ok4 := startedAt["acc-s4"]
		mu.Unlock()
		if !ok1 || !ok2 || !ok3 || !ok4 {
			t.Fatalf("错峰发车未在 1 号等待期间依次发出其余账号：s1=%t s2=%t s3=%t s4=%t", ok1, ok2, ok3, ok4)
		}
		if t4.Sub(t1) >= 55*time.Second {
			t.Fatalf("第 4 号发车时刻 (%v) 不应被 1 号 55 秒异步开机阻塞", t4.Sub(t1))
		}
		if !(t2.After(t1) && t3.After(t2) && t4.After(t3)) {
			t.Fatalf("期望 4 个账号依次错峰发车，实际时刻：s1=%v s2=%v s3=%v s4=%v", t1, t2, t3, t4)
		}
		select {
		case err1 := <-acc1Done:
			if err1 != context.Canceled {
				t.Fatalf("第 4 号胜出后应立即取消仍在等待中的 1 号，实际 err=%v", err1)
			}
		default:
			t.Fatal("1 号协程未在首胜后及时退出")
		}
	})
}
