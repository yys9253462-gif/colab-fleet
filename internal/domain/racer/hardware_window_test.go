package racer

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestR42UnknownRotatesBeforeBlockingAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, twoNodeUSProvider{})
		var attempts atomic.Int32
		var first time.Time
		a.fn = func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
			card := autoCard(r.AccountID, r.CandidateID)
			switch attempts.Add(1) {
			case 1:
				first = time.Now()
				if r.CandidateID != "pn-us-1" {
					t.Error("没有优先使用主出口")
				}
				card.GPUType = ""
			case 2:
				if d := time.Since(first); r.CandidateID != "pn-us-2" || d >= 30*time.Second {
					t.Errorf("单一出口失败不应阻挡同地区备用出口，间隔 %s，出口 %s", d, r.CandidateID)
				}
				if len(a.releasedSnapshot()) != 1 {
					t.Error("上次显卡未确认退回")
				}
			}
			return card, nil
		}
		direct := false
		got := autoRun(t, e, StartRacerRequest{MultiRegionEnabled: true, RegionCodes: []string{"US"}, IncludeDirectRegion: &direct, RegionProbeConcurrency: 1})
		if got.Status != "succeeded" || attempts.Load() != 2 {
			t.Fatalf("未能安全切换出口 %s", got.Status)
		}
	})
}

func TestR42HardwareStrikesExpireAfterSixHours(t *testing.T) {
	b := newProxyCircuitBreaker()
	now := time.Now()
	b.penalizeHardware("jp", nil, 1, now)
	b.penalizeHardware("jp", nil, 2, now.Add(6*time.Hour))
	if got := b.hardware["jp"].until.Sub(now.Add(6 * time.Hour)); got != 30*time.Second {
		t.Errorf("出口六小时后仍累加冷却 %s", got)
	}
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var shift atomic.Int64
		e.svc.nowFunc = func() time.Time { return time.Now().Add(time.Duration(shift.Load())) }
		var attempts atomic.Int32
		var second time.Time
		a.fn = func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
			n := attempts.Add(1)
			card := autoCard(r.AccountID, string(rune('a'+n)))
			if n <= 2 {
				card.GPUType = ""
			}
			if n == 2 {
				shift.Store(int64(6 * time.Hour))
				second = time.Now()
			}
			if n == 3 {
				if d := time.Since(second); d < 30*time.Second || d > 32*time.Second {
					t.Errorf("六小时后应从基础冷却恢复，实际 %s", d)
				}
			}
			return card, nil
		}
		if got := autoRun(t, e, StartRacerRequest{}); got.Status != "succeeded" || attempts.Load() != 3 {
			t.Errorf("未恢复 %s", got.Status)
		}
	})
}

func TestR42ReviewCountsEachCardOnlyOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var calls, checks atomic.Int32
		a.fn = func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
			if calls.Add(1) > 1 {
				return autoCard(r.AccountID, "winner"), nil
			}
			if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "mine", Accelerator: "A100", Endpoint: "unknown"}); err != nil {
				return nil, err
			}
			return nil, colab.ErrRuntimeCleanupUnconfirmed
		}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			snap := ReviewSnapshot{Kind: "cli"}
			if len(q.Claims) > 0 && checks.Add(1) <= 2 {
				card := autoCard(q.AccountID, "unknown")
				card.GPUType = "A100"
				card.VerifiedVRAMGB = 0
				snap.Owned = []*AllocateResult{card}
				snap.Endpoints = []string{"unknown"}
			}
			return snap, nil
		}
		got := autoRun(t, e, StartRacerRequest{})
		if got.Status != "succeeded" || calls.Load() != 2 || len(a.releasedSnapshot()) != 1 {
			t.Fatalf("未按预期先释放、再新建，状态 %s", got.Status)
		}
		var notices int
		for _, ev := range got.Logs {
			if ev.Type == "account_cooldown_skip" && strings.Contains(ev.Message, "未测得") {
				notices++
			}
		}
		if notices != 1 {
			t.Errorf("同一张卡复核重复处罚 %d 次", notices)
		}
	})
}

func TestR42DeferredA100RecheckedBeforeRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var calls, checks atomic.Int32
		a.fn = func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
			if calls.Add(1) > 1 {
				return autoCard(r.AccountID, "unexpected"), nil
			}
			if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "mine", Accelerator: "A100", Endpoint: "deferred"}); err != nil {
				return nil, err
			}
			return nil, colab.ErrRuntimeCleanupUnconfirmed
		}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			snap := ReviewSnapshot{Kind: "cli"}
			if len(q.Claims) == 0 {
				return snap, nil
			}
			card := autoCard(q.AccountID, "deferred")
			card.GPUType = "A100"
			card.VerifiedVRAMGB = 0
			switch checks.Add(1) {
			case 1:
				// 首次测量遇到瞬时失败，保留候选。
			case 2:
				// 本次排在其他显卡之后，没轮到实测。
				card.MeasurementDeferred = true
			default:
				if checks.Load() == 3 && !slices.Equal(q.MeasureFirst, []string{"deferred"}) {
					t.Error("延期端点没有优先实测")
				}
				card.GPUType = "A100-80GB"
				card.VerifiedVRAMGB = 79.16
			}
			snap.Owned = []*AllocateResult{card}
			snap.Endpoints = []string{"deferred"}
			return snap, nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		got, err := e.svc.StartTask(ctx, StartRacerRequest{GPUPriority: []string{"A100-80GB", "T4"}, ExecuteSync: true, IntervalSeconds: 1}, "test")
		if err != nil || got.Status != "succeeded" || calls.Load() != 1 || checks.Load() < 3 || len(a.releasedSnapshot()) != 0 {
			t.Errorf("未实测即退卡，复核 %d 次，释放 %d 次，状态 %s，错误 %v", checks.Load(), len(a.releasedSnapshot()), got.Status, err)
		}
	})
}

// 模拟同一端点的迟到回执补记，和复核测量状态持久化必须互斥。
func TestR42ReviewMeasurementCheckpointRace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var checks atomic.Int32
		var claim func(ReviewClaim) error
		x := ReviewClaim{Kind: "cli", Name: "mine", Accelerator: "A100", Endpoint: "same"}
		a.fn = func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
			claim = r.OnReviewClaim
			if err := claim(x); err != nil {
				return nil, err
			}
			return nil, colab.ErrRuntimeCleanupUnconfirmed
		}
		done := make(chan struct{})
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			snap := ReviewSnapshot{Kind: "cli"}
			if len(q.Claims) == 0 {
				return snap, nil
			}
			card := autoCard(q.AccountID, "same")
			if checks.Add(1) == 1 {
				card.GPUType = "A100"
				card.VerifiedVRAMGB = 0
				go func() {
					defer close(done)
					for i := 0; i < 10; i++ {
						if err := claim(x); err != nil {
							t.Error(err)
							return
						}
					}
				}()
			} else {
				<-done
				card.GPUType = "A100-80GB"
				card.VerifiedVRAMGB = 79.16
			}
			snap.Owned = []*AllocateResult{card}
			snap.Endpoints = []string{"same"}
			return snap, nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		got, err := e.svc.StartTask(ctx, StartRacerRequest{GPUPriority: []string{"A100-80GB"}, ExecuteSync: true, IntervalSeconds: 1}, "test")
		if err != nil || got.Status != "succeeded" || checks.Load() < 2 || len(a.releasedSnapshot()) != 0 {
			t.Errorf("复核状态与回执未正确合并 %d %s %v", checks.Load(), got.Status, err)
		}
	})
}

func TestR42HardwarePenaltyRestoreAndDecay(t *testing.T) {
	e, c := reviewFixture(t, nil)
	now := time.Now()
	e.svc.nowFunc = func() time.Time { return now }
	b := newProxyCircuitBreaker()
	const id = "acc-r1"
	slots := []RegionExitSlot{{Candidates: []RegionCandidate{{NodeID: "us"}, {NodeID: "jp"}}}}
	fail := func(node, ep string, round int) hardwarePenaltyResult {
		target := &DispatchTarget{Candidate: &RegionCandidate{NodeID: node}}
		return c.coolUnknown(autoCard(id, ep), target, b, slots, false, round)
	}
	if p := fail("us", "one", 1); p.account || c.blocked(id) {
		t.Error("首个出口不应计入账号处罚")
	}
	if p := fail("jp", "two", 1); !p.account || p.count != 1 || !c.blocked(id) {
		t.Error("两个出口失败后应启动账号退避")
	}
	if p := fail("jp", "two", 2); p.delay != 0 || c.record(id).Unknown != 1 {
		t.Error("同一端点不应重复计数")
	}
	resume := func() {
		c = newContinuousRun(t.Context(), e.svc, "window", "live", e.svc.eventSource)
		t.Cleanup(c.close)
		if err := c.restore(StartRacerRequest{ResumeFrom: &RacerTaskOut{ID: "window"}}); err != nil {
			t.Fatal(err)
		}
		b = newProxyCircuitBreaker()
		b.restoreHardware(c, now)
	}
	resume()
	if !b.isTripped("us", now) || !b.isTripped("jp", now) || !c.blocked(id) {
		t.Error("重启丢失短期出口和账号冷却")
	}
	now = now.Add(6 * time.Hour)
	resume()
	if c.blocked(id) || len(b.hardware) > 0 || c.record(id).Unknown != 0 {
		t.Error("过期处罚不应跨重启恢复")
	}
	if p := fail("jp", "three", 3); p.account || p.delay != 30*time.Second {
		t.Error("六小时后未重新按单出口计数")
	}
}

func TestR42MeasurementQueuePrioritizesLongestWait(t *testing.T) {
	_, c := reviewFixture(t, nil)
	const id = "acc-r1"
	queue := func(endpoints ...string) {
		var cards []*AllocateResult
		for _, ep := range endpoints {
			cards = append(cards, &AllocateResult{AccountID: id, ColabEndpoint: ep, MeasurementDeferred: true})
		}
		c.queueMeasurements(id, cards)
	}
	queue("c", "d", "e")
	queue("a", "b", "e")
	if order := c.request(id).MeasureFirst; !slices.Equal(order, []string{"e", "a", "b"}) {
		t.Fatalf("后排卡可能一直测不到 %v", order)
	}
	c.released(id, "e")
	if order := c.request(id).MeasureFirst; !slices.Equal(order, []string{"a", "b"}) {
		t.Fatalf("已退卡仍占用实测顺序 %v", order)
	}
}

// 在同一次复核里，排队的 A100 可以出现在达标卡之前。最后一次清单失联也必须处置已核实的重复卡。
func TestR42WinnerDrainsEarlierMeasurementCandidates(t *testing.T) {
	for _, tc := range []struct {
		name              string
		deferred, offline bool
	}{
		{"延期并且收尾失联", true, true},
		{"首次测量失败并且收尾失联", false, true},
		{"收尾再次列出同一端点", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				e := newRacerTestEnv(t, a, nil)
				var calls, checks atomic.Int32
				a.fn = func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
					calls.Add(1)
					for _, name := range []string{"a", "b"} {
						if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: name, Accelerator: "A100"}); err != nil {
							return nil, err
						}
					}
					return nil, colab.ErrRuntimeCleanupUnconfirmed
				}
				a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
					snap := ReviewSnapshot{Kind: "cli"}
					if len(q.Claims) == 0 {
						return snap, nil
					}
					if checks.Add(1) > 1 && tc.offline {
						return snap, context.DeadlineExceeded
					}
					for _, c := range q.Claims {
						c.Endpoint = "ep-" + c.Name
						card := autoCard(q.AccountID, c.Endpoint)
						card.ManagedCLI = true
						card.CLISessionName = c.Name
						card.GPUType = "A100-80GB"
						card.VerifiedVRAMGB = 79.16
						if c.Name == "a" {
							card.MeasurementDeferred = tc.deferred
							card.GPUType = "A100"
							card.VerifiedVRAMGB = 0
						}
						snap.Owned = append(snap.Owned, card)
						snap.BoundClaims = append(snap.BoundClaims, c)
						snap.Endpoints = append(snap.Endpoints, c.Endpoint)
					}
					return snap, nil
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
				defer cancel()
				got, err := e.svc.StartTask(ctx, StartRacerRequest{GPUPriority: []string{"A100-80GB"}, ExecuteSync: true, IntervalSeconds: 1}, "test")
				rel := a.releasedSnapshot()
				if err != nil || got.Status != "succeeded" || calls.Load() != 1 || checks.Load() < 2 || got.ReleasedDuplicatesCount != 1 || len(rel) != 1 || rel[0].ColabEndpoint != "ep-a" || !rel[0].Reviewed || !rel[0].EnforceDoubleCheck {
					t.Fatalf("收尾应且仅应双查退回 A，状态 %s，复核 %d，释放 %d，重复卡核销 %d，错误 %v", got.Status, checks.Load(), len(rel), got.ReleasedDuplicatesCount, err)
				}
			})
		})
	}
}
