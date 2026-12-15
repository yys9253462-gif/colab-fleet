package racer

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestR42PreflightReadFailureRebasesBeforeCreate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		reads, creates := 0, 0
		a.read = func(ReviewRequest) (ReviewSnapshot, error) {
			reads++
			if reads == 1 {
				return ReviewSnapshot{}, errors.New("读取清单超时")
			}
			return ReviewSnapshot{Kind: "cli", Owner: "same", Endpoints: []string{"U"}, Rate: 1.5}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			creates++
			if r.ReviewBaseline == nil || len(r.ReviewBaseline.Endpoints) != 1 || r.ReviewBaseline.Endpoints[0] != "U" {
				t.Error("没有使用重读后的清单")
			}
			return autoCard(r.AccountID, "fresh"), nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		got, err := e.svc.StartTask(ctx, StartRacerRequest{GPUPriority: []string{"T4"}, ExecuteSync: true}, "test")
		if err != nil || got.Status != "succeeded" || creates != 1 || hasDrainEvent(got.Logs, "release_unconfirmed") {
			t.Fatalf("清单失败后状态 %s，申请 %d，读取 %d，错误 %v", got.Status, creates, reads, err)
		}
	})
}
