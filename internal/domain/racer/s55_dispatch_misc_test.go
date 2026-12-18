package racer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS55M0103PeriodicRegionSlotRefreshPreservesHealthyPoolOnError 验证 S55-P2-02（M01-03）：
//  1. 不限轮多区域任务 60 秒周期刷新槽位遇 ResolveRegionSlots 读库报错时，
//     必须保留现有槽位与活跃拨号器池不变，严禁坠落 PickRegionDialer 回退或调用 dPool.closeAll() 销毁健康连接；
//  2. 同地区相同一组健康候选节点仅因 latency_ms 排名微幅互换时，regionSlotsSignature 不得变化引发无谓重建。
func TestS55M0103PeriodicRegionSlotRefreshPreservesHealthyPoolOnError(t *testing.T) {
	t.Run("同国候选节点仅延迟顺序互换时槽位指纹保持不变", func(t *testing.T) {
		slotA := []RegionExitSlot{{
			RegionCode: "US",
			Candidates: []RegionCandidate{
				{NodeID: "us-1", NodeName: "美国1", RegionCode: "US"},
				{NodeID: "us-2", NodeName: "美国2", RegionCode: "US"},
			},
		}}
		slotB := []RegionExitSlot{{
			RegionCode: "US",
			Candidates: []RegionCandidate{
				{NodeID: "us-2", NodeName: "美国2", RegionCode: "US"},
				{NodeID: "us-1", NodeName: "美国1", RegionCode: "US"},
			},
		}}
		if regionSlotsSignature(slotA) != regionSlotsSignature(slotB) {
			t.Fatalf("M01-03 复现：同国健康节点仅延迟排序互换导致槽位指纹变化：%q != %q",
				regionSlotsSignature(slotA), regionSlotsSignature(slotB))
		}
	})

	t.Run("60秒周期刷新遇读库错误保留现有槽位与健康拨号池且不回落PickRegionDialer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var closeCount atomic.Int32
			var round atomic.Int32
			var sawRefreshedError atomic.Bool
			dummyDial := func(context.Context, string, string) (net.Conn, error) { return nil, nil }

			prov := &countingMultiRegionProvider{
				resolveFn: func(_ context.Context, _ []string, _ bool) ([]RegionExitSlot, error) {
					if round.Load() >= 1 {
						sawRefreshedError.Store(true)
						return nil, errors.New("database is locked")
					}
					return []RegionExitSlot{{
						RegionCode:  "US",
						RegionLabel: "美国",
						Candidates: []RegionCandidate{
							{
								NodeID: "us-1", NodeName: "美国1", RegionCode: "US",
								OpenDialer: func(context.Context) (DialFunc, func() error, error) {
									return dummyDial, func() error {
										closeCount.Add(1)
										return nil
									}, nil
								},
							},
							{
								NodeID: "us-2", NodeName: "美国2", RegionCode: "US",
								OpenDialer: func(context.Context) (DialFunc, func() error, error) {
									return dummyDial, func() error {
										closeCount.Add(1)
										return nil
									}, nil
								},
							},
						},
					}}, nil
				},
				pickFn: func(_ context.Context, _ string) (DialFunc, *RegionCandidate, error) {
					return dummyDial, &RegionCandidate{NodeID: "us-fallback-only", RegionCode: "US"}, nil
				},
			}

			var closedBeforeWin int32
			alloc := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			alloc.read = func(ReviewRequest) (ReviewSnapshot, error) {
				return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
			}
			alloc.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				n := round.Add(1)
				if n == 1 {
					// 第 1 轮返回无货，间隔 65 秒让第 2 轮触发 60 秒周期刷新（遇读库错）。
					return nil, colab.ErrNoCapacity
				}
				// 第 2 轮在周期刷新报错后执行：记录此刻健康拨号器是否被误关闭，且应继续走原 us-1 而非回退节点。
				closedBeforeWin = closeCount.Load()
				if r.CandidateID != "us-1" {
					t.Errorf("M01-03 复现：周期刷新报错后未保留原健康槽位 us-1，实际退化为 %q", r.CandidateID)
				}
				win := autoCard("acc-r1", "ep-m0103-win")
				win.ManagedCLI = true
				win.CLISessionName = "win-m0103"
				return win, nil
			}

			e := newRacerTestEnv(t, alloc, prov)
			registerTestCLIAccount(t, e, "acc-r1")
			direct := false
			task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				Name:                "周期刷新容错",
				AccountIDs:          []string{"acc-r1"},
				GPUPriority:         []string{"T4-16GB"},
				MultiRegionEnabled:  true,
				RegionCodes:         []string{"US"},
				IncludeDirectRegion: &direct,
				MaxAttempts:         0,
				IntervalSeconds:     65,
				ExecuteSync:         true,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if task.Status != "succeeded" {
				t.Fatalf("预期第 2 轮胜出，status=%s", task.Status)
			}
			if !sawRefreshedError.Load() {
				t.Fatal("测试未触发 60 秒周期槽位刷新报错")
			}
			if prov.pickCalls.Load() != 0 {
				t.Fatalf("M01-03 复现：周期刷新报错后坠落调用 PickRegionDialer=%d 次", prov.pickCalls.Load())
			}
			if closedBeforeWin != 0 {
				t.Fatalf("M01-03 复现：周期刷新单次读库报错即销毁健康拨号器池，胜出前关闭次数=%d", closedBeforeWin)
			}
		})
	})
}

type testUnproxiedPrepareErr struct {
	err error
}

func (e testUnproxiedPrepareErr) Error() string          { return e.err.Error() }
func (e testUnproxiedPrepareErr) Unwrap() error          { return e.err }
func (e testUnproxiedPrepareErr) UnproxiedPrepare() bool { return true }

// TestS55M0104UnproxiedPrepareDeduplicatesAndProtectsBreaker 验证 S55-P2-03（M01-04）：
// 单账号多区域 K 路并发在 Allocate 内部命中未拨号代理的账号准备阶段限流/鉴权错误（UnproxiedPrepare()==true）时：
// 1. 必须纳入 prepareHandled 每账号每轮去重，cooldown_skips 与 rate_limited 事件均只计 1 次，不得放大 K 倍；
// 2. 严禁对未拨号区域代理调用 breaker.recordHealthy 洗白历史故障计数。
func TestS55M0104UnproxiedPrepareDeduplicatesAndProtectsBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dummyDial := func(context.Context, string, string) (net.Conn, error) { return nil, nil }
		prov := &countingMultiRegionProvider{
			resolveFn: func(_ context.Context, _ []string, _ bool) ([]RegionExitSlot, error) {
				return []RegionExitSlot{
					{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "us-1", NodeName: "美国1", RegionCode: "US", Dial: dummyDial}}},
					{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "jp-1", NodeName: "日本1", RegionCode: "JP", Dial: dummyDial}}},
					{RegionCode: "SG", RegionLabel: "新加坡", Candidates: []RegionCandidate{{NodeID: "sg-1", NodeName: "新加坡1", RegionCode: "SG", Dial: dummyDial}}},
				}, nil
			},
		}
		alloc := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		alloc.read = func(ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
		}
		alloc.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			return nil, testUnproxiedPrepareErr{err: &RateLimitError{StatusCode: 429, CooldownSeconds: 10}}
		}
		e := newRacerTestEnv(t, alloc, prov)
		registerTestCLIAccount(t, e, "acc-r1")
		direct := false
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:                   "未拨号准备错去重",
			AccountIDs:             []string{"acc-r1"},
			GPUPriority:            []string{"T4-16GB"},
			MultiRegionEnabled:     true,
			RegionCodes:            []string{"US", "JP", "SG"},
			RegionProbeConcurrency: 3,
			IncludeDirectRegion:    &direct,
			MaxAttempts:            1,
			ExecuteSync:            true,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if task.CooldownSkips != 1 {
			t.Fatalf("M01-04 复现：3 路并发未拨号准备阶段 429 限流未去重，cooldown_skips=%d（期望 1）", task.CooldownSkips)
		}
		rlLogs := 0
		for _, ev := range task.Logs {
			if ev.Type == "rate_limited" {
				rlLogs++
			}
		}
		if rlLogs != 1 {
			t.Fatalf("M01-04 复现：3 路并发未拨号准备阶段 429 限流重复输出 rate_limited=%d 次（期望 1）", rlLogs)
		}

		// 第二段验证：已处于熔断历史 1 阶故障的代理，经历一次 UnproxiedPrepare 限流后再遇代理失败，
		// 其熔断计数不得被洗白重置（再次失败应直接升至 2 阶即 >= 4 分钟，而非退回 1 阶 1 分钟）。
		var callN atomic.Int32
		alloc2 := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		alloc2.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			switch callN.Add(1) {
			case 1:
				// 第 1 轮：真实代理失败，us-1 熔断 1 阶（60 秒冷却）。
				return nil, &ProxyRouteError{Message: "proxy eof"}
			case 2:
				// 第 2 轮（冷却到期后）：账号准备阶段未拨号返回 UnproxiedPrepare 429 限流，严禁洗白 us-1。
				return nil, testUnproxiedPrepareErr{err: &RateLimitError{StatusCode: 429, CooldownSeconds: 10}}
			default:
				// 第 3 轮：再次代理失败，若未被洗白，us-1 升阶熔断（4 分钟）；若被洗白则仅熔断 1 分钟。
				return nil, &ProxyRouteError{Message: "proxy eof again"}
			}
		}
		prov2 := &countingMultiRegionProvider{
			resolveFn: func(_ context.Context, _ []string, _ bool) ([]RegionExitSlot, error) {
				return []RegionExitSlot{
					{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "us-1", NodeName: "美国1", RegionCode: "US", Dial: dummyDial}}},
				}, nil
			},
		}
		e2 := newRacerTestEnv(t, alloc2, prov2)
		registerTestCLIAccount(t, e2, "acc-r1")
		// 跑 4 轮（间隔 120s，大于 1 阶 90s 且小于 2 阶 180s）：
		// 第 1 轮代理失败 1 阶熔断(90s) -> 120s 后第 2 轮未拨号 429(冷却 10s，严禁洗白 us-1) -> 120s 后第 3 轮再失败升至 2 阶熔断(180s) -> 120s 后第 4 轮被 2 阶熔断拦下！
		t2, err := e2.svc.StartTask(t.Context(), StartRacerRequest{
			Name:                "未拨号准备错不洗白代理",
			AccountIDs:          []string{"acc-r1"},
			GPUPriority:         []string{"T4-16GB"},
			MultiRegionEnabled:  true,
			RegionCodes:         []string{"US"},
			IncludeDirectRegion: &direct,
			MaxAttempts:         4,
			IntervalSeconds:     120,
			ExecuteSync:         true,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if callN.Load() != 3 {
			t.Fatalf("M01-04 复现：未拨号准备阶段 429 洗白了 us-1 的历史熔断计数，导致第 3 轮后仅冷却 30s 就派出了第 %d 轮（期望第 4 轮因 60s 升阶熔断被拦下），logs=%+v", callN.Load(), t2.Logs)
		}
	})
}

// TestS55M0105LaunchTargetGuardBlocksFailoverOnPeerRecheck 验证 S55-P2-04（M01-05）：
// 同账号不限轮双区域并发时，若同伴出口已通过 webRound.Incomplete 标记本轮回执不完整（或写入 roundRecheckBlocked）
// 但尚未在主循环落盘 continuous.isolate，此时另一出口代理失败绝不得经 launchTarget 触发冗余备胎热切与额外拨号。
func TestS55M0105LaunchTargetGuardBlocksFailoverOnPeerRecheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dummyDial := func(context.Context, string, string) (net.Conn, error) { return nil, nil }
		var backupDialed atomic.Int32
		jpMarkedIncomplete := make(chan struct{})
		usProxyFailed := make(chan struct{})

		prov := &countingMultiRegionProvider{
			resolveFn: func(_ context.Context, _ []string, _ bool) ([]RegionExitSlot, error) {
				return []RegionExitSlot{
					{
						RegionCode:  "US",
						RegionLabel: "美国",
						Candidates: []RegionCandidate{
							{NodeID: "us-1", NodeName: "美国主", RegionCode: "US", Dial: dummyDial},
							{
								NodeID: "us-2", NodeName: "美国备胎", RegionCode: "US",
								OpenDialer: func(context.Context) (DialFunc, func() error, error) {
									backupDialed.Add(1)
									return dummyDial, nil, nil
								},
							},
						},
					},
					{
						RegionCode:  "JP",
						RegionLabel: "日本",
						Candidates:  []RegionCandidate{{NodeID: "jp-1", NodeName: "日本主", RegionCode: "JP", Dial: dummyDial}},
					},
				}, nil
			},
		}

		alloc := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		alloc.read = func(ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
		}
		alloc.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			switch r.CandidateID {
			case "jp-1":
				if r.OnReviewClaim != nil {
					_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "peer-m0105"})
				}
				// 标记 webRound.Incomplete 后稍候，模拟 jp-1 结果仍在通道排队、尚未在主循环调 continuous.isolate。
				if r.WebRound != nil {
					r.WebRound.Incomplete(r.AccountID)
				}
				close(jpMarkedIncomplete)
				<-usProxyFailed
				time.Sleep(100 * time.Millisecond)
				return nil, colab.ErrRuntimeCleanupUnconfirmed
			case "us-1":
				<-jpMarkedIncomplete
				close(usProxyFailed)
				return nil, &ProxyRouteError{Message: "us-1 代理断流"}
			default:
				return nil, ErrAccountRechecking
			}
		}

		e := newRacerTestEnv(t, alloc, prov)
		registerTestCLIAccount(t, e, "acc-r1")
		direct := false
		done := make(chan struct{})
		go func() {
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				_, _ = e.svc.StopTask(t.Context(), "", "test")
			}
		}()
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:                   "热切守卫拦备胎",
			AccountIDs:             []string{"acc-r1"},
			GPUPriority:            []string{"T4-16GB"},
			MultiRegionEnabled:     true,
			RegionCodes:            []string{"US", "JP"},
			RegionProbeConcurrency: 2,
			IncludeDirectRegion:    &direct,
			MaxAttempts:            0,
			IntervalSeconds:        1,
			ExecuteSync:            true,
		}, "test")
		close(done)
		if err != nil {
			t.Fatal(err)
		}
		if backupDialed.Load() != 0 {
			t.Fatalf("M01-05 复现：同伴已标记 webRound.Incomplete 后，us-1 失败仍触发备胎 us-2 冗余拨号=%d 次", backupDialed.Load())
		}
		for _, ev := range task.Logs {
			if ev.Type == "region_failover" {
				t.Fatalf("M01-05 复现：同伴已标记不完整回执，不应发出矛盾的 region_failover：%s", ev.Message)
			}
		}
	})
}

// TestS55M0208ResumeTaskStartedParsesSpaceTimestamp 验证 S55-P2-08（M02-08/M06-03）：
// 任务恢复初始化 taskStarted 必须使用 core.ParseUTCTimestamp 兼容 PostgreSQL/历史库空格分隔时间戳
// （如 "2026-04-12 08:00:00+00"），防止解析失败退化为当前时刻导致重启后首轮前释放迟到卡时
// reconcileReleasedPeer 漏清重启前刚同步入池的同任务副本。
func TestS55M0208ResumeTaskStartedParsesSpaceTimestamp(t *testing.T) {
	var e *racerTestEnv
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
		if q.AccountID == "acc-r1" {
			return ReviewSnapshot{Kind: "cli", Owner: "owner-changed"}, nil
		}
		late := autoCard("acc-r2", "ep-m0208-late")
		late.ManagedCLI = true
		late.CLISessionName = "peer-m0208"
		return ReviewSnapshot{
			Kind:        "cli",
			Owner:       "owner-r2",
			Endpoints:   []string{"ep-m0208-late"},
			Owned:       []*AllocateResult{late},
			BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-m0208", Endpoint: "ep-m0208-late"}},
		}, nil
	}
	a.stop = func(req ReleaseRequest) (bool, error) {
		if req.ColabEndpoint == "ep-m0208-late" {
			// 在已通过 registered 检查、执行云端释卡的并发窗口内，模拟重启前同步把该副本写进了 pool_nodes
			// （created_at 晚于任务原空格格式 created_at "2026-04-12 08:00:00+00"，但早于恢复当前时刻）。
			_, _ = e.store.SQL.Exec(`INSERT INTO pool_nodes(
				id, name, source_type, account_id, gpu_type, status, mode, colab_endpoint, cli_session_name,
				last_heartbeat_at, created_at, updated_at
			) VALUES ('node-colab-m0208-dup', '重启前同步副本', 'colab', 'acc-r2', 'T4-16GB', 'running', 'live', 'ep-m0208-late', 'peer-m0208',
				'2026-04-12T08:01:00Z', '2026-04-12T08:01:00Z', '2026-04-12T08:01:00Z')`)
		}
		return true, nil
	}
	e = newRacerTestEnv(t, a, nil)
	registerTestCLIAccount(t, e, "acc-r1")
	registerTestCLIAccount(t, e, "acc-r2")

	now := time.Now().UTC()
	cp, _ := json.Marshal(reviewCheckpoint{
		Owned: &pendingWinner{
			WonAt:     now,
			AccountID: "acc-r1",
			Claim:     ReviewClaim{Kind: "cli", Endpoint: "ep-win-m0208", Name: "win-m0208"},
			GPUType:   "T4-16GB",
		},
		Accounts: map[string]*reviewRecord{
			"acc-r1": {
				Baseline: &ReviewSnapshot{Kind: "cli", Owner: "owner-r1"},
				Claims:   []ReviewClaim{{Kind: "cli", Endpoint: "ep-win-m0208", Name: "win-m0208"}},
				Isolated: true,
			},
			"acc-r2": {
				Baseline: &ReviewSnapshot{Kind: "cli", Owner: "owner-r2"},
				Claims:   []ReviewClaim{{Kind: "cli", Name: "peer-m0208"}},
				Isolated: true,
			},
		},
	})
	if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
		id, name, status, mode, max_attempts, zero_cu_t4,
		account_ids_json, gpu_priority_json, region_codes_json,
		owner_id, owner_heartbeat_at, suspend_requested, review_json, created_at
	) VALUES ('s55-m0208-ts', '空格时间戳恢复', 'cancelled', 'live', 0, 0,
		'["acc-r1","acc-r2"]', '["T4-16GB"]', '[]', '', NULL, -1, ?, '2026-04-12 08:00:00+00')`,
		string(cp)); err != nil {
		t.Fatal(err)
	}

	next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
	defer next.Shutdown()
	if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	next.tasksWG.Wait()

	var remaining int
	if err := e.store.Reader().QueryRow(`SELECT COUNT(*) FROM pool_nodes WHERE id='node-colab-m0208-dup'`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("M02-08 复现：空格格式 created_at 未被 core.ParseUTCTimestamp 解析导致 taskStarted 退化为当前时刻，漏清重启前同步副本，remaining=%d", remaining)
	}
}

// TestS55M0307NoDeadHelpersAndPrepareCallsVacancyHelper 验证 S55-P2-11（M03-07/M06-01）：
// 1. unlimited.go 不得残留零调用死函数 hasClaim / isIsolated；
// 2. continuousRun.prepare 必须直接调用单一权威函数 vacancyPrepareIdentityError，消除双份内联分叉。
func TestS55M0307NoDeadHelpersAndPrepareCallsVacancyHelper(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "unlimited.go", nil, 0)
	if err != nil {
		t.Fatalf("解析 unlimited.go 失败：%v", err)
	}
	prepareCallsHelper := false
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name == nil {
			continue
		}
		if fn.Name.Name == "hasClaim" || fn.Name.Name == "isIsolated" {
			t.Errorf("M03-07 复现：unlimited.go 仍残留零调用死函数 %s", fn.Name.Name)
		}
		if fn.Name.Name == "prepare" && fn.Body != nil {
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "vacancyPrepareIdentityError" {
					prepareCallsHelper = true
				}
				return true
			})
		}
	}
	if !prepareCallsHelper {
		t.Fatal("M03-07/M06-01 复现：continuousRun.prepare 未直接调用 vacancyPrepareIdentityError，存在手写重复实现分叉风险")
	}

	// 运行时验证 prepare 遇 ErrCLIIdentityMismatch 返回 errVacancyChangedOwner。
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
		return ReviewSnapshot{}, colab.ErrCLIIdentityMismatch
	}}
	e := newRacerTestEnv(t, a, nil)
	c := newContinuousRun(t.Context(), e.svc, "s55-m0307", "live", e.svc.eventSource)
	defer c.close()
	if got := c.prepare(t.Context(), "acc-r1"); !errors.Is(got, errVacancyChangedOwner) {
		t.Fatalf("prepare 收到 ErrCLIIdentityMismatch 应返回 errVacancyChangedOwner，实际=%v", got)
	}
}

// TestS55M0501PersistSucceededLogsOwnerAndShutdownTimeoutGuard 验证 S55-P2-15（M05-01）：
//  1. persistSucceededLogs 必须带执行权归属守卫（owner_id=? OR (owner_id=” AND suspend_requested=0)），
//     失权旧副本绝不得覆写新副本经 recoverStaleOpenClaims 写入的 review_alert 日志；
//  2. 停机排水超时并发窗口下，较早拍摄、不含“服务停机排水超时”的旧日志快照后调 persistSucceededLogs，
//     绝不得抹掉已落盘的停机超时留痕。
func TestS55M0501PersistSucceededLogsOwnerAndShutdownTimeoutGuard(t *testing.T) {
	t.Run("集群失权副本调用persistSucceededLogs不得覆写新副本告警日志", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		newLogs, _ := json.Marshal([]RacerLogEntry{
			{Type: "winner_locked", Message: "胜出"},
			{Type: "review_alert", Message: "新副本补查写入的告警日志"},
		})
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, logs_json, logs_tail_json, created_at
		) VALUES ('s55-m0501-owner', '失权守卫', 'succeeded', 'live', 'other-active-owner', ?, 0, ?, ?, ?)`,
			now, string(newLogs), string(newLogs), now); err != nil {
			t.Fatal(err)
		}

		// 本副本 eventSource != 'other-active-owner'，尝试用陈旧日志调用 persistSucceededLogs。
		staleLogs := []RacerLogEntry{{Type: "winner_locked", Message: "旧副本陈旧快照"}}
		if err := e.svc.persistSucceededLogs(ctx, "s55-m0501-owner", staleLogs); err != nil {
			t.Fatal(err)
		}
		var saved string
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT logs_json FROM racer_tasks WHERE id='s55-m0501-owner'`).Scan(&saved); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(saved, "新副本补查写入的告警日志") {
			t.Fatalf("M05-01 复现：失权副本调用 persistSucceededLogs 覆写抹掉了新副本日志，实际=%s", saved)
		}
	})

	t.Run("停机排水超时并发窗口旧快照后到不得抹掉停机超时留痕", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		oldSnap := []RacerLogEntry{{Type: "winner_locked", Message: "停机超时前旧快照"}}
		timeoutLogs := []RacerLogEntry{
			{Type: "winner_locked", Message: "停机超时前旧快照"},
			{Type: "release_unconfirmed", Message: "服务停机排水超时，运行时 ep-late 释放尚未确认"},
		}
		timeoutRaw, _ := json.Marshal(timeoutLogs)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, logs_json, logs_tail_json, created_at
		) VALUES ('s55-m0501-race', '停机并发覆写', 'succeeded', 'live', ?, ?, 0, ?, ?, ?)`,
			e.svc.eventSource, now, string(timeoutRaw), string(timeoutRaw), now); err != nil {
			t.Fatal(err)
		}

		// 模拟 executeTask 较早拍下 oldSnap，而在 finalizeTimedOutTasksOnShutdown 落盘 timeoutLogs 之后才写回。
		if err := e.svc.persistSucceededLogs(ctx, "s55-m0501-race", oldSnap); err != nil {
			t.Fatal(err)
		}
		var saved string
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT logs_json FROM racer_tasks WHERE id='s55-m0501-race'`).Scan(&saved); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(saved, "服务停机排水超时") {
			t.Fatalf("M05-01 复现：旧快照后调用 persistSucceededLogs 覆写抹掉了停机超时留痕，实际=%s", saved)
		}
	})
}

// TestS55M0602AnonymousCLIA100WithMeasurementDeferredReleasesImmediately 验证 S55-P2-16（M06-02）：
// 当上游或测试返回带 MeasurementDeferred=true 的无会话名官方命令行 A100（anonymousCLICard(card)==true）时，
// 引擎侧延期保留分支必须对称拒绝保留，直接双查释放，绝不得压入 measurementPeers 无限拖延。
func TestS55M0602AnonymousCLIA100WithMeasurementDeferredReleasesImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var readN atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.OnReviewClaim != nil {
				_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "peer-m0602"})
			}
			return nil, colab.ErrRuntimeCleanupUnconfirmed
		}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			n := readN.Add(1)
			if n == 1 {
				return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
			}
			if n == 2 {
				anon := autoCard("acc-r1", "ep-anon-a100-m0602")
				anon.GPUType = "A100"
				anon.VRAMTotalGB = 0
				anon.VerifiedVRAMGB = 0
				anon.ManagedCLI = true
				anon.CLISessionName = ""
				anon.MeasurementDeferred = true
				return ReviewSnapshot{
					Kind:        "cli",
					Owner:       "owner-r1",
					Endpoints:   []string{"ep-anon-a100-m0602"},
					Owned:       []*AllocateResult{anon},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-m0602", Endpoint: "ep-anon-a100-m0602"}},
				}, nil
			}
			return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
		}
		e := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "acc-r1")

		var releasedBeforeStop bool
		done := make(chan struct{})
		go func() {
			select {
			case <-done:
			case <-time.After(35 * time.Second):
				// 30s 首次复核后在 35s 停止前检查是否已于运行期立即释放该无名 A100。
				for _, rel := range a.releasedSnapshot() {
					if rel.ColabEndpoint == "ep-anon-a100-m0602" && rel.EnforceDoubleCheck {
						releasedBeforeStop = true
					}
				}
				_, _ = e.svc.StopTask(t.Context(), "", "test")
			}
		}()
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:            "无名A100不延期直释",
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
		if !releasedBeforeStop {
			t.Fatalf("M06-02 复现：带 MeasurementDeferred=true 的无名官方命令行 A100 未在运行期立即双查释放，logs=%+v", task.Logs)
		}
		for _, ev := range task.Logs {
			if ev.Type == "round_waiting" && strings.Contains(ev.Message, "本轮实测时间不足，已保留该实例") {
				t.Fatalf("M06-02 复现：无名官方命令行 A100 竟进入延期保留分支：%s", ev.Message)
			}
		}
	})
}

// TestS55M0702PeerPreflightSkippedDoesNotDuplicateSkipLog 验证 S55-P2-18（M07-02/M11-04 配合）：
// 同批非首路返回 ErrAllocationPeerPreflightSkipped 时：
// 1. 若观测器已通过 OnAttempt 上报过 skipped（out.reportedAttempts==true），引擎不得再补发第二条重复 gpu_skipped；
// 2. 若未上报过（out.reportedAttempts==false），仍补发 1 条兜底 gpu_skipped。
func TestS55M0702PeerPreflightSkippedDoesNotDuplicateSkipLog(t *testing.T) {
	t.Run("已通过OnAttempt上报skipped时引擎不再补发重复gpu_skipped", func(t *testing.T) {
		alloc := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		alloc.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.OnAttempt != nil {
				r.OnAttempt(AllocationAttempt{
					Outcome:     "skipped",
					Accelerator: "T4",
					Position:    1,
					Total:       1,
					Detail:      "同批首个出口预检未通过，本出口未拨号跳过。",
				})
			}
			return nil, colab.ErrAllocationPeerPreflightSkipped
		}
		e := newRacerTestEnv(t, alloc, nil)
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:        "不重复发跳过日志",
			AccountIDs:  []string{"acc-r1"},
			GPUPriority: []string{"T4-16GB"},
			MaxAttempts: 1,
			ExecuteSync: true,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		skips := 0
		for _, ev := range task.Logs {
			if ev.Type == "gpu_skipped" {
				skips++
			}
		}
		if skips != 1 {
			t.Fatalf("M07-02 复现：OnAttempt 已报 skipped 后引擎又补发重复 gpu_skipped，总计=%d（期望 1）", skips)
		}
	})

	t.Run("未通过OnAttempt上报时仍补发1条兜底gpu_skipped", func(t *testing.T) {
		alloc := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		alloc.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			return nil, colab.ErrAllocationPeerPreflightSkipped
		}
		e := newRacerTestEnv(t, alloc, nil)
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:        "未上报时兜底补发跳过",
			AccountIDs:  []string{"acc-r1"},
			GPUPriority: []string{"T4-16GB"},
			MaxAttempts: 1,
			ExecuteSync: true,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		skips := 0
		for _, ev := range task.Logs {
			if ev.Type == "gpu_skipped" {
				skips++
			}
		}
		if skips != 1 {
			t.Fatalf("未调用 OnAttempt 时应补发 1 条 gpu_skipped，实际=%d", skips)
		}
	})
}

type fakeDuckPeerPreflightOnly struct{}

func (fakeDuckPeerPreflightOnly) Error() string              { return "仅匿名鸭子方法未包装导出哨兵" }
func (fakeDuckPeerPreflightOnly) PeerPreflightSkipped() bool { return true }

// TestS55X305IsPeerPreflightSkippedUsesExportedSentinel 验证 S55-P2-79（X3-05 配合）：
// engine.go 的 isPeerPreflightSkipped 必须直接基于导出哨兵 errors.Is(err, colab.ErrAllocationPeerPreflightSkipped)，
// 消除跨包匿名鸭子接口绕行。
func TestS55X305IsPeerPreflightSkippedUsesExportedSentinel(t *testing.T) {
	if !isPeerPreflightSkipped(colab.ErrAllocationPeerPreflightSkipped) {
		t.Fatal("导出哨兵 colab.ErrAllocationPeerPreflightSkipped 应被识别")
	}
	if isPeerPreflightSkipped(fakeDuckPeerPreflightOnly{}) {
		t.Fatal("X3-05 复现：isPeerPreflightSkipped 仍走匿名鸭子接口 PeerPreflightSkipped() bool，未收敛为 errors.Is(err, colab.ErrAllocationPeerPreflightSkipped)")
	}
}

// TestS55X502QueryActiveConcurrencyLinearizedNoPeakDrop 验证 S55-P2-80（X5-02）：
// 任务收尾按“先 persistTaskState 提交终态，后 unregisterActiveTask 删除 activeLogs”顺序执行时，
// GetTask / ListTasks / taskPage 必须先预拍 activeLogs 快照再读库，杜绝先读旧库行后见空 activeLogs
// 导致的 peak_concurrency 瞬态回退归零竞态。
func TestS55X502QueryActiveConcurrencyLinearizedNoPeakDrop(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	now := time.Now().UTC().Format(time.RFC3339)

	initLogs, _ := json.Marshal([]RacerLogEntry{{Type: "task_started", Message: "开始", Timestamp: now}})
	inFlightLive := 2
	finalInFlight := 0
	liveLatest := RacerLogEntry{Seq: 100, Type: "concurrency", InFlight: &inFlightLive, PeakConcurrency: 4, Timestamp: now}
	finalLogs := []RacerLogEntry{
		{Seq: 1, Type: "task_started", Message: "开始", Timestamp: now},
		{Seq: 200, Type: "concurrency", InFlight: &finalInFlight, PeakConcurrency: 4, Timestamp: now},
		{Seq: 201, Type: "task_cancelled", InFlight: &finalInFlight, PeakConcurrency: 4, Message: "结束", Timestamp: now},
	}

	var dropErr atomic.Value
	stopReaders := make(chan struct{})
	var readerWG sync.WaitGroup
	var currentID atomic.Value
	currentID.Store("")

	for r := 0; r < 4; r++ {
		readerWG.Add(1)
		go func(idx int) {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				id, _ := currentID.Load().(string)
				if id == "" {
					continue
				}
				switch idx % 3 {
				case 0:
					got, err := e.svc.GetTask(ctx, id)
					if err == nil && got.PeakConcurrency < 4 {
						dropErr.CompareAndSwap(nil, fmt.Sprintf("GetTask(%s) 发生 peak_concurrency 瞬态回退归零：status=%s peak=%d", id, got.Status, got.PeakConcurrency))
						return
					}
				case 1:
					items, err := e.svc.ListTasks(ctx, 20)
					if err == nil {
						for _, it := range items {
							if it.ID == id && it.PeakConcurrency < 4 {
								dropErr.CompareAndSwap(nil, fmt.Sprintf("ListTasks(%s) 发生 peak_concurrency 瞬态回退归零：status=%s peak=%d", id, it.Status, it.PeakConcurrency))
								return
							}
						}
					}
				case 2:
					items, _, err := e.svc.taskPage(ctx, 20)
					if err == nil {
						for _, it := range items {
							if it.ID == id && it.PeakConcurrency < 4 {
								dropErr.CompareAndSwap(nil, fmt.Sprintf("taskPage(%s) 发生 peak_concurrency 瞬态回退归零：status=%s peak=%d", id, it.Status, it.PeakConcurrency))
								return
							}
						}
					}
				}
			}
		}(r)
	}

	for i := 0; i < 120; i++ {
		if dropErr.Load() != nil {
			break
		}
		id := fmt.Sprintf("s55-x502-%03d", i)
		e.svc.mu.Lock()
		e.svc.activeLogs[id] = &activeTaskLog{mode: "live", latest: liveLatest}
		e.svc.mu.Unlock()
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, max_attempts, logs_json, logs_tail_json, created_at
		) VALUES (?, 'TOCTOU测试', 'running', 'live', ?, 1, ?, ?, ?)`,
			id, e.svc.eventSource, string(initLogs), string(initLogs), now); err != nil {
			t.Fatal(err)
		}
		currentID.Store(id)
		time.Sleep(150 * time.Microsecond)
		if err := e.svc.persistTaskState(ctx, id, "cancelled", finalLogs, nil, 0, 0, 0, 0, now); err != nil {
			t.Fatal(err)
		}
		e.svc.unregisterActiveTask(id)
	}
	close(stopReaders)
	readerWG.Wait()

	if msg := dropErr.Load(); msg != nil {
		t.Fatalf("X5-02 复现：%v", msg)
	}
}
