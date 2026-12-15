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

func TestR43OutstandingBillingReviewBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var reads, issued atomic.Int32
		var settled atomic.Bool
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if len(q.Claims) == 0 {
				return ReviewSnapshot{Kind: "legacy"}, nil
			}
			reads.Add(1)
			if !settled.Load() {
				return ReviewSnapshot{Kind: "legacy", Uncertain: true, Rate: 2.1}, nil
			}
			return ReviewSnapshot{Kind: "legacy"}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if issued.Add(1) == 1 {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "legacy", NotebookHash: "receipt", PostIntent: true}); err != nil {
					t.Error(err)
				}
				return nil, colab.ErrRuntimeCleanupUnconfirmed
			}
			return autoCard(r.AccountID, "winner"), nil
		}
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(45 * time.Minute)
		synctest.Wait()
		got, err := e.svc.GetTask(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		var manual, alerts int
		for _, ev := range got.Logs {
			if ev.Type == "round_waiting" && strings.Contains(ev.Message, "等待人工处理未定位实例") {
				manual++
			}
			if ev.Type == "review_alert" && strings.Contains(ev.Message, "云端存在未列出的计费实例") {
				alerts++
			}
		}
		if reads.Load() > 12 || issued.Load() != 1 || manual == 0 || alerts != 1 {
			t.Errorf("未决申请后出现隐藏消费，读取 %d，创建 %d，人工提示 %d，重要提醒 %d", reads.Load(), issued.Load(), manual, alerts)
		}
		settled.Store(true)
		time.Sleep(13 * time.Minute)
		synctest.Wait()
		got, err = e.svc.GetTask(t.Context(), task.ID)
		if err != nil || got.Status != "succeeded" || issued.Load() != 2 {
			t.Errorf("解除隔离后未恢复 %s %v", got.Status, err)
		}
	})
}
