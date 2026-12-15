package racer

import (
	"context"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestR43BoundedA100Deferral(t *testing.T) {
	for _, tc := range []struct {
		name         string
		slow, pooled bool
	}{
		{"五次延期", false, false}, {"首次发现超过十分钟", true, false}, {"超限前已被显卡池接管", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				e := newRacerTestEnv(t, a, nil)
				var checks, creates, retired atomic.Int32
				a.fn = func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
					if creates.Add(1) != 1 {
						if retired.Load() != 1 {
							t.Error("尚未确认释放就再次派发")
						}
						return autoCard(r.AccountID, "fresh"), nil
					}
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "mine", Endpoint: "waiting", Accelerator: "A100"}); err != nil {
						return nil, err
					}
					return nil, colab.ErrRuntimeCleanupUnconfirmed
				}
				a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
					snap := ReviewSnapshot{Kind: "cli"}
					if len(q.Claims) == 0 || retired.Load() > 0 {
						return snap, nil
					}
					n := checks.Add(1)
					if tc.slow && n > 1 && n < 21 {
						return snap, errors.New("清单临时失联")
					}
					if tc.pooled && n == 5 {
						if _, err := e.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
							t.Error(err)
						}
						if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET colab_endpoint='waiting' WHERE id='held-gpu'"); err != nil {
							t.Error(err)
						}
					}
					card := autoCard(q.AccountID, "waiting")
					card.GPUType = "A100"
					card.VerifiedVRAMGB = 0
					card.MeasurementDeferred = true
					snap.Owned = []*AllocateResult{card}
					snap.Endpoints = []string{"waiting"}
					return snap, nil
				}
				a.stop = func(r ReleaseRequest) (bool, error) {
					if !r.Reviewed || !r.EnforceDoubleCheck || r.ColabEndpoint != "waiting" {
						t.Error("未核实归属和双查释放")
					}
					if !tc.slow && checks.Load() != 5 || tc.slow && checks.Load() != 21 {
						t.Errorf("释放时复核次数 %d", checks.Load())
					}
					retired.Add(1)
					return true, nil
				}
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
				defer cancel()
				got, err := e.svc.StartTask(ctx, StartRacerRequest{ExecuteSync: true, IntervalSeconds: 1, GPUPriority: []string{"A100-80GB", "T4"}}, "test")
				if tc.pooled {
					if retired.Load() != 0 || creates.Load() != 1 {
						t.Errorf("纳管后误退卡或重复派发 %d/%d", retired.Load(), creates.Load())
					}
					return
				}
				if err != nil || got.Status != "succeeded" || creates.Load() != 2 || retired.Load() != 1 || !hasDrainEvent(got.Logs, "account_cooldown_skip") || !hasDrainEvent(got.Logs, "racer_wait_alert") {
					t.Fatalf("延期仍未安全收尾，状态 %s，申请 %d，复核 %d，双查退卡 %d，错误 %v", got.Status, creates.Load(), checks.Load(), retired.Load(), err)
				}
			})
		})
	}
}

func TestR43MeasurementWaitSurvivesRestart(t *testing.T) {
	e, c := reviewFixture(t, nil)
	now := time.Now()
	e.svc.nowFunc = func() time.Time { return now }
	const id = "acc-r1"
	r := c.record(id)
	r.Claims = []ReviewClaim{{Kind: "cli", Name: "mine", Endpoint: "mine"}, {Kind: "cli", Name: "second", Endpoint: "second"}}
	first := &AllocateResult{AccountID: id, ColabEndpoint: "mine", GPUType: "A100", MeasurementDeferred: true}
	second := &AllocateResult{AccountID: id, ColabEndpoint: "second", GPUType: "A100", MeasurementDeferred: true}
	for range 4 {
		if expired := c.queueMeasurements(id, []*AllocateResult{first, first}); len(expired) != 0 {
			t.Fatal("一份清单同端点重复被计数")
		}
		now = now.Add(30 * time.Second)
	}
	c.queueMeasurements(id, []*AllocateResult{second})
	resume := func() {
		c = newContinuousRun(t.Context(), e.svc, "window", "live", e.svc.eventSource)
		t.Cleanup(c.close)
		if err := c.restore(StartRacerRequest{ResumeFrom: &RacerTaskOut{ID: "window"}}); err != nil {
			t.Fatal(err)
		}
	}
	resume()
	if expired := c.queueMeasurements(id, []*AllocateResult{first, second}); !expired["mine"] || expired["second"] {
		t.Fatalf("重启丢失或混用单卡计数 %v", expired)
	}
	c.released(id, "mine")
	now = now.Add(10 * time.Minute)
	resume()
	if expired := c.queueMeasurements(id, []*AllocateResult{second}); !expired["second"] {
		t.Fatal("重启重置首次发现时间")
	}
	if _, ok := c.record(id).A100Wait["mine"]; ok {
		t.Fatal("已退卡的延期历史未清理")
	}
}
