package racer

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// 无名 CLI 卡释放同样要走 StopAdopted 的多次 CLI 调用，必须获得 CLI 时限而非网页的 15 秒。
func TestP1R09UnnamedCLIReleaseGetsCLIBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var expired, finished atomic.Bool
		alloc := &guardedReleaseAllocator{work: 17 * time.Second, expired: &expired, finished: &finished}
		alloc.fn = func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			return &AllocateResult{AccountID: req.AccountID, RuntimeID: "rt", ColabEndpoint: "unnamed-ep", ManagedCLI: true, Mode: "live", GPUType: "L4-24GB", VerifiedVRAMGB: 22, VRAMTotalGB: 22}, nil
		}
		env := newRacerTestEnv(t, alloc, nil)
		_, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1, IntervalSeconds: 0.05, ExecuteSync: true}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if expired.Load() || !finished.Load() {
			t.Fatalf("17 秒的 CLI 停卡被提前取消：expired=%v finished=%v", expired.Load(), finished.Load())
		}
	})
}

type guardedReleaseAllocator struct {
	scriptedAllocator
	work              time.Duration
	expired, finished *atomic.Bool
}

func (a *guardedReleaseAllocator) Release(ctx context.Context, req ReleaseRequest) (bool, error) {
	_, _ = a.scriptedAllocator.Release(ctx, req)
	select {
	case <-ctx.Done():
		a.expired.Store(true)
		return false, ctx.Err()
	case <-time.After(a.work):
		a.finished.Store(true)
		return true, nil
	}
}
