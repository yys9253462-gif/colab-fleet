package racer

import (
	"context"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestS56ProxyBreakerMinSkipRoundsAndGradualDecay(t *testing.T) {
	b := newProxyCircuitBreaker()
	krSlot := RegionExitSlot{
		RegionCode: "KR",
		Candidates: []RegionCandidate{{NodeID: "kr-1", NodeName: "韩国-首尔②", RegionCode: "KR"}},
	}
	usSlot := RegionExitSlot{
		RegionCode: "US",
		Candidates: []RegionCandidate{{NodeID: "us-1", NodeName: "美国-哥伦布", RegionCode: "US"}},
	}
	t0 := time.Date(2026, 12, 18, 3, 0, 0, 0, time.UTC)

	cd1, newly := b.trip("kr-1", &krSlot, 1, 1, t0)
	if !newly || cd1 != 90*time.Second {
		t.Fatalf("首次熔断应为 90s，实际 newly=%v cd=%v", newly, cd1)
	}
	// 即使过了 120s（模拟长轮次或隔离耗过时间冷却），第 2、3 轮仍必须因最少跳过 2 轮（resumeRound=4）而被跳过。
	afterTime := t0.Add(120 * time.Second)
	if !b.isTrippedForRound("kr-1", 2, afterTime) || !b.isTrippedForRound("kr-1", 3, afterTime) {
		t.Fatalf("第 2、3 轮在时间冷却已满时仍应受最少跳过 2 轮约束被跳过")
	}
	// 第 4 轮时间与轮数双门槛均满足，恢复放行。
	if b.isTrippedForRound("kr-1", 4, afterTime) {
		t.Fatalf("第 4 轮时间与轮数均已达标，不应继续拦截")
	}
	// 单次成功不能洗白故障计数（同轮多号成功也只计一次）。
	b.recordHealthy("kr-1", 4, 2, afterTime)
	b.recordHealthy("kr-1", 4, 2, afterTime)
	if _, ok := b.entries["kr-1"]; !ok {
		t.Fatalf("单轮健康回执不应直接清零熔断历史")
	}
	// 若此时再度断流，惩罚应升级至 2 罚（180s + 跳过 4 轮）。
	cd2, newly2 := b.trip("kr-1", &krSlot, 5, 2, afterTime.Add(time.Second))
	if !newly2 || cd2 != 180*time.Second || b.skipRoundsFor("kr-1") != 4 {
		t.Fatalf("二次断流未按阶梯翻倍：newly=%v cd=%v skip=%d", newly2, cd2, b.skipRoundsFor("kr-1"))
	}

	// 连续 3 轮健康递减 1 次惩罚（从 2 降到 1），再连续 3 轮归零删除。
	t3 := afterTime.Add(200 * time.Second)
	for r := 10; r <= 12; r++ {
		b.recordHealthy("kr-1", r, 3, t3)
	}
	if e, ok := b.entries["kr-1"]; !ok || e.strikes != 1 {
		t.Fatalf("连续 3 轮健康后 strikes 应从 2 降至 1，实际 ok=%v entry=%+v", ok, e)
	}
	for r := 13; r <= 15; r++ {
		b.recordHealthy("kr-1", r, 3, t3)
	}
	if _, ok := b.entries["kr-1"]; ok {
		t.Fatalf("再连续 3 轮健康后 strikes 归零应移除熔断项")
	}

	// 单区域禁直连退化场景：时间冷却已满但轮次未前进时不得死锁返回空目标。
	b2 := newProxyCircuitBreaker()
	b2.trip("kr-1", &krSlot, 1, 1, t0)
	acc := []candidateAccount{{id: "acc-1", alias: "A6"}}
	targets, _ := planRegionDispatchWithBreakerForRound(acc, []RegionExitSlot{krSlot}, 2, 0, b2, 2, t0.Add(120*time.Second))
	if len(targets) != 1 || targets[0].Candidate.NodeID != "kr-1" {
		t.Fatalf("单区域禁直连时间已满时应退回放行防死锁，实际=%+v", targets)
	}
	// 多区域场景：有健康 US 出口时，第 2 轮严格跳过 KR。
	targetsMulti, _ := planRegionDispatchWithBreakerForRound(acc, []RegionExitSlot{krSlot, usSlot}, 2, 0, b2, 2, t0.Add(120*time.Second))
	if len(targetsMulti) != 1 || targetsMulti[0].Candidate.NodeID != "us-1" {
		t.Fatalf("多区域第 2 轮应严格跳过 KR 只派 US，实际=%+v", targetsMulti)
	}
}

func TestS56SelfLoopSlotDedupWhenDirectEnabled(t *testing.T) {
	seLoop := RegionExitSlot{
		RegionCode:  "SE",
		RegionLabel: "瑞典",
		RegionFlag:  "🇸🇪",
		Candidates:  []RegionCandidate{{NodeID: "se-1", NodeName: "瑞典自环", RegionCode: "SE", SelfLoop: true}},
	}
	usOK := RegionExitSlot{
		RegionCode:  "US",
		RegionLabel: "美国",
		RegionFlag:  "🇺🇸",
		Candidates:  []RegionCandidate{{NodeID: "us-1", NodeName: "美国节点", RegionCode: "US", SelfLoop: false}},
	}
	direct := RegionExitSlot{
		RegionCode:  "DIRECT",
		RegionLabel: "本机直连",
		RegionFlag:  "🏠",
		IsDirect:    true,
		Candidates:  []RegionCandidate{{NodeID: "direct", NodeName: "本机直连", RegionCode: "DIRECT", IsDirect: true}},
	}

	gotWithDirect, skipped, _ := filterSelfLoopSlots([]RegionExitSlot{seLoop, usOK, direct}, true)
	if len(gotWithDirect) != 2 || len(skipped) != 1 || !strings.Contains(skipped[0], "瑞典") {
		t.Fatalf("开启直连时应自动去重瑞典自环槽位：got=%d skipped=%v", len(gotWithDirect), skipped)
	}
	gotNoDirect, skipped2, _ := filterSelfLoopSlots([]RegionExitSlot{seLoop, usOK}, false)
	if len(gotNoDirect) != 2 || len(skipped2) != 0 {
		t.Fatalf("关闭直连时应保留瑞典节点：got=%d skipped=%v", len(gotNoDirect), skipped2)
	}
}

func TestS56ErrCLIProxyIdlePlanBNoSecondaryIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		noopDial := func(context.Context, string, string) (net.Conn, error) { return nil, nil }
		regions := &fakeMultiRegionProvider{
			slots: []RegionExitSlot{
				{
					RegionCode: "KR", RegionLabel: "韩国", RegionFlag: "🇰🇷",
					Candidates: []RegionCandidate{{NodeID: "kr-1", NodeName: "韩国-首尔②", RegionCode: "KR", LatencyMs: 1673, Dial: noopDial}},
				},
				{
					RegionCode: "US", RegionLabel: "美国", RegionFlag: "🇺🇸",
					Candidates: []RegionCandidate{{NodeID: "us-1", NodeName: "美国-哥伦布", RegionCode: "US", LatencyMs: 668, Dial: noopDial}},
				},
			},
		}
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		var krCalls, usCalls atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.RegionCode == "KR" {
				krCalls.Add(1)
				// 模拟真实应用层（方案 B）：登记线索并在三次核清后立即闭合线索，返回 ErrCLIProxyIdle。
				if r.OnReviewClaim != nil {
					_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-kr-1", Accelerator: "G4"})
					_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-kr-1", Accelerator: "G4", Resolved: true})
				}
				return nil, colab.ErrCLIProxyIdle
			}
			n := usCalls.Add(1)
			if n == 1 {
				return nil, colab.ErrNoCapacity
			}
			// 第 2 轮直接在 US 胜出：若触发了 94 秒二次隔离，15 秒内绝不可能进入第 2 轮。
			win := autoCard(r.AccountID, "win-us-g4")
			win.GPUType = "G4-Blackwell-96GB"
			win.VRAMTotalGB = 96
			win.VerifiedVRAMGB = 96
			win.ManagedCLI = true
			win.CLISessionName = "nexus-win-us"
			return win, nil
		}

		env := newRacerTestEnv(t, a, regions)
		registerTestCLIAccount(t, env, "acc-r1")
		incDirect := false
		started := time.Now()
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name:                   "方案B代理核清不冻结验证",
			AccountIDs:             []string{"acc-r1"},
			GPUPriority:            []string{"G4-Blackwell-96GB"},
			MaxAttempts:            0,
			IntervalSeconds:        1,
			MultiRegionEnabled:     true,
			RegionCodes:            []string{"KR", "US"},
			IncludeDirectRegion:    &incDirect,
			RegionProbeConcurrency: 2,
			ExecuteSync:            true,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		elapsed := time.Since(started)
		if task.Status != "succeeded" {
			t.Fatalf("期望第 2 轮秒速在 US 胜出，实际状态=%s 耗时=%v", task.Status, elapsed)
		}
		if elapsed >= 30*time.Second {
			t.Fatalf("方案 B 失效：疑似仍触发了二次隔离等待，实际耗时=%v", elapsed)
		}
		if krCalls.Load() != 1 {
			t.Fatalf("第 2 轮应跳过已熔断的 KR 节点，实际 KR 调用次数=%d", krCalls.Load())
		}
		if slices.ContainsFunc(task.Logs, func(e RacerLogEntry) bool { return e.Type == "account_isolated" }) {
			t.Fatalf("方案 B 下已核清且无线索残留时不应发出 account_isolated 事件")
		}
		if !slices.ContainsFunc(task.Logs, func(e RacerLogEntry) bool {
			return e.Type == "region_node_tripped" && strings.Contains(e.Message, "不冻结")
		}) {
			t.Fatalf("缺少坏代理熔断且账号不冻结日志：%v", task.Logs)
		}
	})
}
