package racer

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func logTypes(t *testing.T, e *racerTestEnv, id string) []RacerLogEntry {
	t.Helper()
	got, err := e.svc.GetTask(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got.Logs
}

// 代理中断后库内已连续三次核对清单与用量都无新增，不应再当作「待核对回执」隔离告警、让用户手动核对。
// 账号只在后台复查一轮，复查干净后自动恢复。
func TestAutoVerifyProxyIdleIsNotUnconfirmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		var calls atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if calls.Add(1) == 1 {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-proxy-idle", Accelerator: "T4"}); err != nil {
					return nil, err
				}
				return nil, errors.Join(colab.ErrRuntimeCleanupUnconfirmed, colab.ErrCLIProxyIdle)
			}
			return nil, colab.ErrNoCapacity
		}
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = e.svc.StopTask(t.Context(), task.ID, "test"); e.svc.tasksWG.Wait() }()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		resumed := false
		for _, l := range logTypes(t, e, task.ID) {
			switch l.Type {
			case "release_unconfirmed", "review_alert":
				t.Errorf("三次核对干净的代理中断不应要求人工核对：%s %s", l.Type, l.Message)
			case "account_resumed":
				resumed = true
			}
		}
		if !resumed {
			t.Error("后台复查干净后账号应自动恢复")
		}
		if calls.Load() < 2 {
			t.Errorf("账号恢复后应继续申请，实际只申请 %d 次", calls.Load())
		}
	})
}

// 用户停止任务时，仍待核对的账号要立即再自动核对一次。核对干净就关闭提示，不留给用户手动处理。
func TestAutoVerifyOnStopClosesCleanReviews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		var calls atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if calls.Add(1) == 1 {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-unknown", Accelerator: "T4"}); err != nil {
					return nil, err
				}
				return nil, errors.Join(colab.ErrRuntimeCleanupUnconfirmed, errors.New("测试：回执不明"))
			}
			return nil, colab.ErrNoCapacity
		}
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		// 在后台三次复查（至少 90 秒）完成之前停止。
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if _, err := e.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
			t.Fatal(err)
		}
		e.svc.tasksWG.Wait()
		logs := logTypes(t, e, task.ID)
		var unconfirmedAt, resumedAt = -1, -1
		var final string
		for i, l := range logs {
			switch l.Type {
			case "release_unconfirmed":
				unconfirmedAt = i
			case "account_resumed":
				resumedAt = i
			case "task_cancelled":
				final = l.Message
			}
		}
		if unconfirmedAt < 0 {
			t.Fatal("测试前提：应先出现一条待核对回执")
		}
		if resumedAt < unconfirmedAt {
			t.Errorf("停止时应自动核对并关闭提示，待核对位于 %d，恢复位于 %d", unconfirmedAt, resumedAt)
		}
		if strings.Contains(final, "需要核对") {
			t.Errorf("自动核对干净后停止提示不应再要求人工核对：%s", final)
		}
	})
}

// 停止时自动核对仍读不清（例如读取失败）的账号，必须保留提示，不能当作已核清。
func TestAutoVerifyOnStopKeepsUnknownReviews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var readFail atomic.Bool
		a.read = func(ReviewRequest) (ReviewSnapshot, error) {
			if readFail.Load() {
				return ReviewSnapshot{}, errors.New("测试：读取失败")
			}
			return ReviewSnapshot{Kind: "cli"}, nil
		}
		var calls atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if calls.Add(1) == 1 {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-unknown", Accelerator: "T4"}); err != nil {
					return nil, err
				}
				readFail.Store(true)
				return nil, errors.Join(colab.ErrRuntimeCleanupUnconfirmed, errors.New("测试：回执不明"))
			}
			return nil, colab.ErrNoCapacity
		}
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if _, err := e.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
			t.Fatal(err)
		}
		e.svc.tasksWG.Wait()
		for _, l := range logTypes(t, e, task.ID) {
			if l.Type == "account_resumed" {
				t.Fatalf("读不清的账号不能被当作已核清：%s", l.Message)
			}
		}
	})
}
