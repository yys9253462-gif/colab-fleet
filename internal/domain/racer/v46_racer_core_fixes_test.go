package racer

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestV46P1RecheckDelayedClearsWinnerClaimAndAlertsPartialOrUncertain 验证 P1-11（#1650 #5）：
// 1. 胜卡入池提交后同步清理内存中该胜卡的旧线索，recheckDelayed 不再把已入池胜卡送查；
// 2. 同账号多路中断（2 路）仅查回 1 张卡，或单路查回但 Uncertain=true 时，既双查释放已查回卡，又必须触发 review_alert 告警。
func TestV46P1RecheckDelayedClearsWinnerClaimAndAlertsPartialOrUncertain(t *testing.T) {
	for _, scenario := range []string{"多路仅查回一张", "查回但结果不确定"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				var interruptedReady atomic.Int32
				allReady := make(chan struct{})
				var sawWinnerClaim atomic.Bool
				wantInterrupted := int32(2)
				if scenario == "查回但结果不确定" {
					wantInterrupted = 1
				}
				a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
					if len(q.Claims) == 0 {
						return ReviewSnapshot{Kind: "legacy"}, nil
					}
					for _, cl := range q.Claims {
						if cl.Endpoint == "won-ep" {
							sawWinnerClaim.Store(true)
						}
					}
					late := autoCard(q.AccountID, "late-1")
					snap := ReviewSnapshot{
						Kind:      "legacy",
						Endpoints: []string{"late-1"},
						Owned:     []*AllocateResult{late},
						Uncertain: scenario == "查回但结果不确定",
					}
					return snap, nil
				}
				a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
					if r.RegionCode == "US" {
						<-allReady
						if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", Endpoint: "won-ep", NotebookHash: "win-h", PostIntent: true}); err != nil {
							return nil, err
						}
						return autoCard(r.AccountID, "won-ep"), nil
					}
					if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", NotebookHash: "peer-" + r.RegionCode, PostIntent: true}); err != nil {
						t.Error(err)
					}
					if interruptedReady.Add(1) == wantInterrupted {
						close(allReady)
					}
					<-ctx.Done()
					r.WebRound.Recheck(r.AccountID)
					return nil, ctx.Err()
				}
				slots := []RegionExitSlot{
					{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "jp", NodeName: "JP"}}},
					{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "us", NodeName: "US"}}},
				}
				regionCodes := []string{"JP", "US"}
				conc := 2
				if scenario == "多路仅查回一张" {
					slots = append(slots, RegionExitSlot{RegionCode: "SG", RegionLabel: "新加坡", Candidates: []RegionCandidate{{NodeID: "sg", NodeName: "SG"}}})
					regionCodes = []string{"JP", "SG", "US"}
					conc = 3
				}
				env := newRacerTestEnv(t, a, &fakeMultiRegionProvider{slots: slots})
				direct := false
				got := autoRun(t, env, StartRacerRequest{
					MultiRegionEnabled:     true,
					IncludeDirectRegion:    &direct,
					RegionCodes:            regionCodes,
					RegionProbeConcurrency: conc,
				})
				if sawWinnerClaim.Load() {
					t.Errorf("场景[%s] 胜卡提交后未清理内存 Claims，recheckDelayed 仍携带已入池胜卡线索送查", scenario)
				}
				released := a.releasedSnapshot()
				if len(released) != 1 || released[0].ColabEndpoint != "late-1" {
					t.Errorf("场景[%s] 已查回的 late-1 必须双查释放，实际释放=%+v", scenario, released)
				}
				if !hasDrainEvent(got.Logs, "review_alert") {
					t.Errorf("场景[%s] 存在未覆盖的多路中断或不确定结果，必须触发 review_alert，实际无告警", scenario)
				}
			})
		})
	}
}

// TestV46P1StartedAttemptDoesNotMaskProxyTimeoutOrWhitewash 验证 P1-12（#1650 #6）：
// 分配器在发请求前上报 Outcome="started", HTTPStatus=0 后发生代理超时（context.DeadlineExceeded），
// 绝不能误判为「代理通道正常」，必须熔断主节点并热切备胎节点。
func TestV46P1StartedAttemptDoesNotMaskProxyTimeoutOrWhitewash(t *testing.T) {
	var mu sync.Mutex
	var candidates []string
	alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
		mu.Lock()
		candidates = append(candidates, req.CandidateID)
		mu.Unlock()
		if req.OnAttempt != nil {
			req.OnAttempt(AllocationAttempt{Accelerator: "L4", Position: 1, Total: 1, Outcome: "started", HTTPStatus: 0})
		}
		if req.CandidateID == "us-primary" {
			return nil, context.DeadlineExceeded
		}
		return &AllocateResult{
			AccountID: req.AccountID, Mode: "simulation", ColabEndpoint: "ep-backup",
			GPUType: "L4-24GB", VRAMTotalGB: 24, VerifiedVRAMGB: 24,
		}, nil
	}}
	regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{{
		RegionCode: "US", RegionLabel: "美国",
		Candidates: []RegionCandidate{
			{NodeID: "us-primary", NodeName: "美国主节点"},
			{NodeID: "us-backup", NodeName: "美国备胎节点"},
		},
	}}}
	env := newRacerTestEnv(t, alloc, regions)
	if _, err := env.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','')`); err != nil {
		t.Fatal(err)
	}
	direct := false
	got, err := env.svc.StartTask(t.Context(), StartRacerRequest{
		Name: "区分启动前日志与真实上游回执", AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"L4-24GB"},
		MultiRegionEnabled: true, RegionCodes: []string{"US"}, IncludeDirectRegion: &direct,
		RegionProbeConcurrency: 1, MaxAttempts: 1, IntervalSeconds: 0.05, ExecuteSync: true,
	}, "tester")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "succeeded" || !slices.Equal(candidates, []string{"us-primary", "us-backup"}) {
		t.Fatalf("仅上报 started 后超时应熔断主节点并热切备胎，实际状态=%s 候选轨迹=%v", got.Status, candidates)
	}
}

// TestV46P1SameRoundPeer503DoesNotUnblockTrippedProxy 验证 P1-13（#1650 #7）：
// 多账号同轮共享同一代理节点 jp-1，账号 A 报错熔断 jp-1 后，同轮旧代账号 B 返回 503，
// 绝不得立刻清除 jp-1 的冷却退避，下一轮（冷却期内）必须使用备胎节点 jp-2 而非重打坏节点 jp-1。
func TestV46P1SameRoundPeer503DoesNotUnblockTrippedProxy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		round2Nodes := make([]string, 0)
		tripped := make(chan struct{})
		alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			if req.AttemptIndex == 1 {
				if req.AccountID == "acc-r1" && req.CandidateID == "jp-1" {
					defer close(tripped)
					return nil, &ProxyRouteError{Message: "代理连接异常"}
				}
				if req.AccountID == "acc-r2" && req.CandidateID == "jp-1" {
					<-tripped
					// 略等主循环先处理 acc-r1 的 trip，再返回同轮同代 503。
					time.Sleep(50 * time.Millisecond)
					return nil, colab.ErrNoCapacity
				}
				return nil, colab.ErrNoCapacity
			}
			mu.Lock()
			round2Nodes = append(round2Nodes, req.CandidateID)
			mu.Unlock()
			return nil, colab.ErrNoCapacity
		}}
		regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{{
			RegionCode: "JP", RegionLabel: "日本",
			Candidates: []RegionCandidate{
				{NodeID: "jp-1", NodeName: "日本唯一节点"},
			},
		}}}
		env := newRacerTestEnv(t, alloc, regions)
		registerTestCLIAccount(t, env, "acc-r2")
		if _, err := env.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','')`); err != nil {
			t.Fatal(err)
		}
		direct := false
		_, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name: "同轮旧代回执不得解封刚熔断代理", AccountIDs: []string{"acc-r1", "acc-r2"}, GPUPriority: []string{"T4-16GB"},
			MultiRegionEnabled: true, RegionCodes: []string{"JP"}, IncludeDirectRegion: &direct,
			RegionProbeConcurrency: 1, MaxAttempts: 2, IntervalSeconds: 1, ExecuteSync: true,
		}, "tester")
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(round2Nodes, "jp-1") {
			t.Fatalf("同轮旧代 503 误解封了刚熔断的 jp-1，冷却期内第 2 轮竟再次调度 jp-1：%v", round2Nodes)
		}
	})

	t.Run("recordHealthy轮次与代际边界校验", func(t *testing.T) {
		b := newProxyCircuitBreaker()
		slot := &RegionExitSlot{
			RegionCode: "JP",
			Candidates: []RegionCandidate{{NodeID: "jp-1"}, {NodeID: "jp-2"}},
		}
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if cd, newly := b.trip("jp-1", slot, 1, 1, t0); !newly || cd != proxyTripBaseCooldown {
			t.Fatalf("首次熔断异常：newly=%v cd=%v", newly, cd)
		}
		b.recordHealthy("jp-1", 1, 1, t0.Add(10*time.Millisecond))
		if !b.isTripped("jp-1", t0.Add(10*time.Second)) {
			t.Fatal("冷却期内不得解封代理")
		}
		after := t0.Add(proxyTripBaseCooldown + 10*time.Second)
		b.recordHealthy("jp-1", 1, 2, after)
		if _, ok := b.entries["jp-1"]; !ok {
			t.Fatal("旧轮次回执不得清除退避计数")
		}
		b.recordHealthy("jp-1", 3, 1, after)
		if _, ok := b.entries["jp-1"]; !ok {
			t.Fatal("旧代际回执不得清除退避计数")
		}
		// 升级后需连续健康 proxyHealthyDecayStreak（3 轮）才递减并清除 1 次熔断记录，防单次 503 洗白。
		for r := 3; r < 3+proxyHealthyDecayStreak; r++ {
			b.recordHealthy("jp-1", r, 2, after)
		}
		if _, ok := b.entries["jp-1"]; ok {
			t.Fatal("冷却满、跨过跳过轮数且连续健康达标后应允许重置熔断记录")
		}
	})
}

// TestV46P1PrepareFailureDeduplicatesPerAccountAndNoProxyWhitewash 验证 P1-14（#1650 #8）：
// 单账号多路并发共享 continuous.prepare 失败结果时，每账号每轮只执行一次限流/待核对计数，
// 绝不因 N 路广播将 cooldownSkips/unconfirmed 放大 N 倍，也绝不对未拨号代理调用 recordHealthy。
func TestV46P1PrepareFailureDeduplicatesPerAccountAndNoProxyWhitewash(t *testing.T) {
	t.Run("prepare返回429不放大cooldownSkips", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			var readCalls atomic.Int32
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if readCalls.Add(1) == 1 {
					return ReviewSnapshot{}, &colab.APIError{StatusCode: 429, Message: "too many requests"}
				}
				return ReviewSnapshot{Kind: "legacy"}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				return autoCard(r.AccountID, "win-after-429"), nil
			}
			slots := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{RegionCode: "JP", Candidates: []RegionCandidate{{NodeID: "jp", NodeName: "JP"}}},
				{RegionCode: "US", Candidates: []RegionCandidate{{NodeID: "us", NodeName: "US"}}},
				{RegionCode: "SG", Candidates: []RegionCandidate{{NodeID: "sg", NodeName: "SG"}}},
			}}
			e := newRacerTestEnv(t, a, slots)
			direct := false
			got := autoRun(t, e, StartRacerRequest{
				MultiRegionEnabled:     true,
				IncludeDirectRegion:    &direct,
				RegionCodes:            []string{"JP", "US", "SG"},
				RegionProbeConcurrency: 3,
			})
			if got.Status != "succeeded" {
				t.Fatalf("预期冷却后恢复胜出，实际=%s", got.Status)
			}
			rlLogs := 0
			for _, ev := range got.Logs {
				if ev.Type == "rate_limited" {
					rlLogs++
				}
			}
			if rlLogs != 1 {
				t.Fatalf("单轮 prepare 返回 429 在 3 路并发下虚增为 %d 次限流事件（预期 1 次），cooldownSkips=%d", rlLogs, got.CooldownSkips)
			}
		})
	})

	t.Run("prepare返回待核对不刷出N条重复告警", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			var reads atomic.Int32
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				n := reads.Add(1)
				if n == 1 {
					// 第 1 轮预检通过。
					return ReviewSnapshot{Kind: "legacy"}, nil
				}
				if n == 2 {
					// 第 2 轮带未闭合 claim 做 prepare 时报错，触发 ErrRuntimeCleanupUnconfirmed。
					return ReviewSnapshot{}, errors.New("上游临时不可用")
				}
				return ReviewSnapshot{Kind: "legacy"}, nil
			}
			var allocRound atomic.Int32
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AttemptIndex == 1 {
					if allocRound.Add(1) == 1 {
						// 第 1 轮留下一条未闭合线索但未调用 Recheck/Incomplete，令第 2 轮进入 prepare(len(Claims)>0)。
						_ = r.OnReviewClaim(ReviewClaim{Kind: "legacy", NotebookHash: "pending-h", PostIntent: true})
					}
					return nil, colab.ErrNoCapacity
				}
				return autoCard(r.AccountID, "final-win"), nil
			}
			slots := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{RegionCode: "JP", Candidates: []RegionCandidate{{NodeID: "jp", NodeName: "JP"}}},
				{RegionCode: "US", Candidates: []RegionCandidate{{NodeID: "us", NodeName: "US"}}},
				{RegionCode: "SG", Candidates: []RegionCandidate{{NodeID: "sg", NodeName: "SG"}}},
			}}
			e := newRacerTestEnv(t, a, slots)
			direct := false
			task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				MultiRegionEnabled:     true,
				IncludeDirectRegion:    &direct,
				RegionCodes:            []string{"JP", "US", "SG"},
				RegionProbeConcurrency: 3,
				IntervalSeconds:        1,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = e.svc.StopTask(t.Context(), task.ID, "test"); e.svc.tasksWG.Wait() }()
			// 推进 5 秒覆盖第 1 轮与第 2 轮 prepare 失败。
			time.Sleep(5 * time.Second)
			synctest.Wait()
			got, err := e.svc.GetTask(t.Context(), task.ID)
			if err != nil {
				t.Fatal(err)
			}
			unconf := 0
			for _, ev := range got.Logs {
				if ev.Type == "release_unconfirmed" {
					unconf++
				}
			}
			if unconf != 1 {
				t.Fatalf("第 2 轮 prepare 返回待核对在 3 路并发下应仅记录 1 次 release_unconfirmed，实际=%d", unconf)
			}
		})
	})
}

// TestV46P1WebRoundExplainsCountLagCapacityCoverage 验证 P1-15（#1650 #9）：
// 同账号本轮有 >=2 个非基线已知端点时，即使计数与清单只滞后 1 个，ExplainsCountLag 也必须返回 true；
// 同时严格保持单方向校验、禁止双向抵扣及超容量解释。
func TestV46P1WebRoundExplainsCountLagCapacityCoverage(t *testing.T) {
	w := &WebRound{}
	base := &ReviewSnapshot{Kind: "legacy"}
	w.Assigned("acc-1", "ep-1")
	w.Assigned("acc-1", "ep-2")

	// 两者均未列出，但计数仅多了 1 个（avail=2 >= need=1）。
	if !w.ExplainsCountLag("acc-1", base, map[string]bool{}, 1) {
		t.Fatal("2 个未列出已知端点应可覆盖 delta=+1 的计数滞后")
	}
	// 两者均已列出，但计数仅少了 1 个（avail=2 >= need=1）。
	if !w.ExplainsCountLag("acc-1", base, map[string]bool{"ep-1": true, "ep-2": true}, 1) {
		t.Fatal("2 个已列出已知端点应可覆盖 delta=-1 的计数滞后")
	}
	// 超过已知端点容量（delta=+3 > avail=2），必须返回 false。
	if w.ExplainsCountLag("acc-1", base, map[string]bool{}, 3) {
		t.Fatal("超出已知端点容量的计数差绝不得放行")
	}
	// 单方向保护：若只有 ep-1 已知且已列出，count=2 (delta=+1) 时未列出已知端点数为 0，绝不得返回 true。
	wSingle := &WebRound{}
	wSingle.Assigned("acc-1", "ep-1")
	if wSingle.ExplainsCountLag("acc-1", base, map[string]bool{"ep-1": true}, 2) {
		t.Fatal("已列出端点绝不得反向抵扣 delta=+1")
	}
}

// TestV46P1VacantCLIRuntimeBackoffAndOwnerIsolation 验证 P1-16a（#1650 #10a）：
// 持卡原生 CLI 账号运行期空置核对未通过时：
// 1. 仍占用未空置必须走 continuous.cooldown 退避（>=30s），绝不每秒全速打爆上游；
// 2. 已发生身份换绑必须直接隔离/长暂停并告警，不再重复请求上游。
func TestV46P1VacantCLIRuntimeBackoffAndOwnerIsolation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		changedOwner bool
	}{
		{name: "云端仍占用走冷却退避", changedOwner: false},
		{name: "身份换绑直接隔离暂停", changedOwner: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				e := newRacerTestEnv(t, a, nil)
				registerTestCLIAccount(t, e, "acc-r1")
				if _, err := e.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
					t.Fatal(err)
				}
				owner := core.HashToken("r1@example.test")
				stale := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
				if _, err := e.store.SQL.Exec(`UPDATE pool_nodes SET colab_endpoint='gone',account_owner_hash=?,created_at=?,last_heartbeat_at=?`, owner, stale, stale); err != nil {
					t.Fatal(err)
				}
				var reads atomic.Int32
				a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
					n := reads.Add(1)
					if n == 1 {
						// 启动前准入检查通过。
						return ReviewSnapshot{Kind: "cli", Owner: owner, Registered: []string{"gone"}}, nil
					}
					if tc.changedOwner {
						return ReviewSnapshot{Kind: "cli", Owner: core.HashToken("other@example.test"), Registered: []string{"gone"}}, nil
					}
					// 运行期云端仍存在已纳管实例（不空置）。
					return ReviewSnapshot{Kind: "cli", Owner: owner, Endpoints: []string{"gone"}, Registered: []string{"gone"}, Rate: 1.96}, nil
				}
				a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
					t.Error("空置校验未通过绝不得发起创建申请")
					return nil, errors.New("不应到达")
				}
				task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
					AccountIDs:      []string{"acc-r1"},
					GPUPriority:     []string{"T4"},
					IntervalSeconds: 1,
				}, "test")
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _, _ = e.svc.StopTask(t.Context(), task.ID, "test"); e.svc.tasksWG.Wait() }()

				// 推进 20 秒：修复前每 1 秒打爆上游（reads >= 18）；修复后第 2 次查完即退避 >=30s，总读取次数必须 <= 2。
				time.Sleep(20 * time.Second)
				synctest.Wait()
				if reads.Load() > 2 {
					t.Fatalf("场景[%s] 空置核对未通过后缺少冷却退避，20 秒内狂刷上游 %d 次", tc.name, reads.Load())
				}
				if tc.changedOwner {
					got, err := e.svc.GetTask(t.Context(), task.ID)
					if err != nil {
						t.Fatal(err)
					}
					if !hasDrainEvent(got.Logs, "account_isolated") {
						t.Fatalf("身份换绑场景应记录 account_isolated，日志=%+v", got.Logs)
					}
				}
			})
		})
	}
}

type blockingReadConnector struct {
	blockCh chan struct{}
}

func (c *blockingReadConnector) Connect(context.Context) (driver.Conn, error) {
	return &blockingReadConn{blockCh: c.blockCh}, nil
}
func (c *blockingReadConnector) Driver() driver.Driver { return nil }

type blockingReadConn struct {
	blockCh chan struct{}
}

func (c *blockingReadConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unsupported")
}
func (c *blockingReadConn) Close() error              { return nil }
func (c *blockingReadConn) Begin() (driver.Tx, error) { return nil, errors.New("unsupported") }
func (c *blockingReadConn) QueryContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.blockCh:
		return nil, errors.New("unblocked")
	}
}

// TestV46P1WatchOwnerReadTimeoutPreservesHeartbeatAndYield 验证 P1-16b（#1650 #10b）：
// 当只读库查询永久挂起时，watchOwner 必须通过独立 4 秒读库超时脱身，继续按时执行 30s 续租心跳，
// 绝不会因只读库卡死导致整个 watchOwner 协程瘫痪。
func TestV46P1WatchOwnerReadTimeoutPreservesHeartbeatAndYield(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		env.svc.clustered = true
		if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,max_attempts,owner_id,owner_heartbeat_at,created_at)
			VALUES('watch-ro-hang','只读库挂起','running','live',0,?,'initial','2026-01-01')`, env.svc.eventSource); err != nil {
			t.Fatal(err)
		}
		blockCh := make(chan struct{})
		defer close(blockCh)
		origRead := env.store.ReadSQL
		env.store.ReadSQL = sql.OpenDB(&blockingReadConnector{blockCh: blockCh})
		defer func() {
			_ = env.store.ReadSQL.Close()
			env.store.ReadSQL = origRead
		}()

		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go env.svc.watchOwner(ctx, "watch-ro-hang", func() {})
		synctest.Wait()

		// 推进 70 秒（两个续租周期）：即使只读库永久卡住，watchOwner 应在 4 秒读超时后继续处理 30 秒心跳续租。
		// 只推进 40 秒时，首个续租点可能恰好落在 2 秒检查点的读超时窗口里而顺延，测试会偶发失败。
		time.Sleep(70 * time.Second)
		synctest.Wait()

		var hb string
		if err := env.store.SQL.QueryRow(`SELECT owner_heartbeat_at FROM racer_tasks WHERE id='watch-ro-hang'`).Scan(&hb); err != nil {
			t.Fatal(err)
		}
		if hb == "initial" {
			t.Fatal("只读库挂起阻塞了 watchOwner，导致 30 秒续租心跳完全停摆")
		}
	})
}

// TestV46P1StartTaskVacancyProbeDoesNotHoldStartMu 验证 P1-16c（#1650 #10c）：
// 账号 A 的外部 ReviewAllocation 空置预检阻塞期间，绝不能持全局 s.startMu 阻塞无关账号 B 的 StartTask。
func TestV46P1StartTaskVacancyProbeDoesNotHoldStartMu(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	e := newRacerTestEnv(t, a, nil)
	registerTestCLIAccount(t, e, "acc-r1")
	registerTestCLIAccount(t, e, "acc-r2")
	if _, err := e.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
		t.Fatal(err)
	}
	owner := core.HashToken("r1@example.test")
	stale := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	if _, err := e.store.SQL.Exec(`UPDATE pool_nodes SET colab_endpoint='old-ep',account_owner_hash=?,created_at=?,last_heartbeat_at=?`, owner, stale, stale); err != nil {
		t.Fatal(err)
	}

	probeEntered := make(chan struct{})
	probeRelease := make(chan struct{})
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(probeRelease) }) }
	defer releaseProbe()
	a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
		if q.AccountID == "acc-r1" {
			select {
			case <-probeEntered:
			default:
				close(probeEntered)
			}
			<-probeRelease
			return ReviewSnapshot{Kind: "cli", Owner: owner, Registered: []string{"old-ep"}}, nil
		}
		return ReviewSnapshot{Kind: "cli", Owner: core.HashToken("r2@example.test")}, nil
	}
	a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		return autoCard(r.AccountID, "win-"+r.AccountID), nil
	}

	startADone := make(chan error, 1)
	go func() {
		_, err := e.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}}, "test")
		startADone <- err
	}()

	<-probeEntered

	startBDone := make(chan error, 1)
	go func() {
		taskB, err := e.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r2"}, GPUPriority: []string{"T4"}, MaxAttempts: 1}, "test")
		if err == nil {
			_, _ = e.svc.StopTask(t.Context(), taskB.ID, "test")
		}
		startBDone <- err
	}()

	select {
	case err := <-startBDone:
		if err != nil {
			t.Fatalf("无关账号 B 启动失败：%v", err)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("账号 A 的外部空置网络探测持有全局 startMu，阻塞了无关账号 B 的 StartTask")
	}
	e.svc.Shutdown()
	releaseProbe()
	<-startADone
}

// TestV46P2DialerPoolDetachWaiterEvictsZombieInflight 验证 P2-20（#1650 #11）：
// detachWaiter 取消最后一个等待者后必须立即从 p.inflight 移除僵尸建连，
// 后续紧跟的新请求应启动全新 OpenDialer 并成功获取租约，绝不挂靠已取消建连收到 context.Canceled。
func TestV46P2DialerPoolDetachWaiterEvictsZombieInflight(t *testing.T) {
	p := newDialerPool()
	defer p.closeAll()

	firstStarted := make(chan struct{})
	firstUnblock := make(chan struct{})
	defer close(firstUnblock)
	var opens atomic.Int32
	cand := &RegionCandidate{
		NodeID: "slow-node",
		OpenDialer: func(ctx context.Context) (DialFunc, func() error, error) {
			n := opens.Add(1)
			if n == 1 {
				close(firstStarted)
				<-ctx.Done()
				// 模拟旧建连退出较慢，未立刻清 p.inflight。
				<-firstUnblock
				return nil, nil, ctx.Err()
			}
			dummy := func(context.Context, string, string) (net.Conn, error) { return nil, nil }
			return dummy, func() error { return nil }, nil
		},
	}

	ctx1, cancel1 := context.WithCancel(t.Context())
	errCh1 := make(chan error, 1)
	go func() {
		_, err := p.acquireLease(ctx1, cand)
		errCh1 <- err
	}()
	<-firstStarted
	cancel1()
	if err := <-errCh1; !errors.Is(err, context.Canceled) {
		t.Fatalf("首个已取消请求应返回 context.Canceled，实际=%v", err)
	}

	// 旧 OpenDialer 尚未退出，此时发起第 2 个请求必须立即新建连接成功，绝不挂靠僵尸 call。
	ctx2, cancel2 := context.WithTimeout(t.Context(), time.Second)
	defer cancel2()
	lease, err := p.acquireLease(ctx2, cand)
	if err != nil || lease == nil {
		t.Fatalf("新请求挂靠了已取消的僵尸 inflightDial：lease=%v err=%v opens=%d", lease, err, opens.Load())
	}
	lease.release()
}

// TestV46P2FiniteRound429BlocksFailoverAndCancelledPeersAccumulates 验证 P2-21（#1650 #12）：
// 1. 有限轮任务账号触发 429 后，同轮另一区域代理报错触发热切备胎时必须拦截已冷却账号；
// 2. cancelledPeers 在重启续跑或重抢再次胜出时累加历史统计，绝不覆盖清零。
func TestV46P2FiniteRound429BlocksFailoverAndCancelledPeersAccumulates(t *testing.T) {
	t.Run("有限轮429同轮热切拦截已冷却账号", func(t *testing.T) {
		var mu sync.Mutex
		var seen []string
		rateLimitedApplied := make(chan struct{})
		alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			mu.Lock()
			seen = append(seen, req.CandidateID)
			mu.Unlock()
			switch req.CandidateID {
			case "jp-1":
				return nil, &RateLimitError{StatusCode: 429, CooldownSeconds: 60}
			case "us-1":
				select {
				case <-rateLimitedApplied:
				case <-time.After(3 * time.Second):
				}
				return nil, &ProxyRouteError{Message: "代理连接断开"}
			case "us-backup":
				t.Errorf("账号已在同轮触发 429 冷却，热切备胎 us-backup 绝不该继续向该账号派发")
				return nil, colab.ErrNoCapacity
			default:
				return nil, colab.ErrNoCapacity
			}
		}}
		regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
			{RegionCode: "JP", Candidates: []RegionCandidate{{NodeID: "jp-1", NodeName: "JP1"}}},
			{RegionCode: "US", Candidates: []RegionCandidate{{NodeID: "us-1", NodeName: "US1"}, {NodeID: "us-backup", NodeName: "US备胎"}}},
		}}
		env := newRacerTestEnv(t, alloc, regions)
		evCh, unsub := env.memBus.Subscribe(t.Context(), TopicRacerEvents)
		defer unsub()
		go func() {
			for ev := range evCh {
				if strings.Contains(string(ev.Payload), `"type":"rate_limited"`) {
					select {
					case <-rateLimitedApplied:
					default:
						close(rateLimitedApplied)
					}
					return
				}
			}
		}()
		if _, err := env.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','')`); err != nil {
			t.Fatal(err)
		}
		direct := false
		_, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name: "有限轮429同轮拦截", AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"},
			MultiRegionEnabled: true, RegionCodes: []string{"JP", "US"}, IncludeDirectRegion: &direct,
			RegionProbeConcurrency: 2, MaxAttempts: 1, IntervalSeconds: 0.05, ExecuteSync: true,
		}, "tester")
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(seen, "us-backup") {
			t.Fatalf("有限轮 429 后同轮热切穿透派发了备胎：%v", seen)
		}
	})

	t.Run("cancelledPeers重启续跑累加不覆盖历史值", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			peerStarted := make(chan struct{})
			alloc := &scriptedAllocator{fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
				if req.RegionCode == "JP" {
					close(peerStarted)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				<-peerStarted
				return autoCard(req.AccountID, "win-resumed"), nil
			}}
			regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{RegionCode: "JP", Candidates: []RegionCandidate{{NodeID: "jp-1", NodeName: "JP"}}},
				{RegionCode: "US", Candidates: []RegionCandidate{{NodeID: "us-1", NodeName: "US"}}},
			}}
			env := newRacerTestEnv(t, alloc, regions)
			ctx := t.Context()
			if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,max_attempts,zero_cu_t4,account_ids_json,gpu_priority_json,multi_region_enabled,region_codes_json,region_probe_concurrency,include_direct_region,cancelled_peers_count,owner_id,owner_heartbeat_at,suspend_requested,review_json,created_at)
				VALUES('accum-peers','累计取消测试','queued','live',0,0,'["acc-r1"]','["T4-16GB"]',1,'["JP","US"]',2,0,5,'',NULL,-1,'{}','2026-01-01T00:00:00Z')`); err != nil {
				t.Fatal(err)
			}
			if _, err := env.svc.RecoverInterruptedTasks(ctx); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			env.svc.tasksWG.Wait()
			got, err := env.svc.GetTask(ctx, "accum-peers")
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != "succeeded" || got.CancelledPeersCount != 6 {
				t.Fatalf("重启续跑后 cancelledPeers 应累加原值 5 + 本轮 1 = 6，实际状态=%s cancelledPeers=%d", got.Status, got.CancelledPeersCount)
			}
		})
	})
}
