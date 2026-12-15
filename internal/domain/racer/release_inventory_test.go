package racer

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestR44PostReleaseInventoryGrace(t *testing.T) {
	for _, tc := range []string{"计数", "费率", "已发未决"} {
		t.Run(tc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
				e := newRacerTestEnv(t, a, nil)
				var creates, retired, conflicts atomic.Int32
				a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
					n := creates.Add(1)
					if n == 1 {
						card := autoCard(r.AccountID, "fell-back")
						card.GPUType = "L4-24GB"
						return card, nil
					}
					if n == 2 && tc == "已发未决" {
						if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "pending"}); err != nil {
							t.Error(err)
						}
						return nil, colab.ErrRuntimeCleanupUnconfirmed
					}
					t.Error("计费仍有冲突却重复申请")
					return autoCard(r.AccountID, "unexpected"), nil
				}
				a.stop = func(r ReleaseRequest) (bool, error) { retired.Add(1); return true, nil }
				a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
					snap := ReviewSnapshot{Kind: "cli"}
					if retired.Load() > 0 && (tc != "已发未决" || len(q.Claims) > 0) {
						conflicts.Add(1)
						snap.Uncertain = true
						if tc == "计数" {
							snap.BillingConflict = colab.ErrUnlocatedCount
						} else {
							snap.Rate = 2
						}
					}
					return snap, nil
				}
				task, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _, _ = e.svc.StopTask(t.Context(), task.ID, "test"); e.svc.tasksWG.Wait() }()
				check := func(want int) {
					t.Helper()
					got, err := e.svc.GetTask(t.Context(), task.ID)
					if err != nil {
						t.Fatal(err)
					}
					var alerts, isolations int
					for _, line := range got.Logs {
						if !strings.Contains(line.Message, unlocatedAction) {
							continue
						}
						switch line.Type {
						case "review_alert":
							alerts++
						case "account_isolated":
							isolations += max(1, line.RepeatCount)
						}
					}
					if alerts != want || isolations != want || retired.Load() != 1 {
						t.Errorf("确认退卡 %d 次，冲突读数 %d 次，未定位告警 %d 次，隔离事件 %d 次，期望各 %d 次", retired.Load(), conflicts.Load(), alerts, isolations, want)
					}
				}
				time.Sleep(178 * time.Second)
				synctest.Wait()
				check(0)
				if conflicts.Load() < 5 {
					t.Errorf("宽限期不应提前退避，仅复查 %d 次", conflicts.Load())
				}
				time.Sleep(54 * time.Second)
				synctest.Wait()
				check(0)
				time.Sleep(11 * time.Minute)
				synctest.Wait()
				check(1)
			})
		})
	}
}

func TestR44AccountIsolatedHourly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		a.fn = func(context.Context, AllocateRequest) (*AllocateResult, error) { return nil, colab.ErrAuth }
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = e.svc.StopTask(t.Context(), task.ID, "test"); e.svc.tasksWG.Wait() }()
		for want := 1; want <= 2; want++ {
			if want == 1 {
				time.Sleep(59 * time.Minute)
			} else {
				time.Sleep(5 * time.Minute)
			}
			synctest.Wait()
			got, err := e.svc.GetTask(t.Context(), task.ID)
			if err != nil {
				t.Fatal(err)
			}
			total := 0
			for _, line := range got.Logs {
				if line.Type == "account_isolated" {
					total += max(1, line.RepeatCount)
				}
			}
			if total != want {
				t.Errorf("同账号同原因隔离事件 %d 次，期望 %d 次", total, want)
			}
		}
	})
}
