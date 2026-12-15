package racer

import (
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestR44ReviewObservesAccountCooldown(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  int
		cause error
		delay time.Duration
	}{
		{"限流", 429, colab.ErrRateLimit, 90 * time.Second},
		{"实例上限", 412, colab.ErrTooManyAssignments, 90 * time.Second},
		{"登录过期", 401, colab.ErrAuth, 10 * time.Minute},
		{"账单限制", 403, colab.ErrBillingRestricted, 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
					calls.Add(1)
					return ReviewSnapshot{Kind: "legacy"}, &colab.APIError{StatusCode: tc.code, Err: tc.cause}
				}}
				_, c := reviewFixture(t, a)
				c.records["acc-r1"] = &reviewRecord{Isolated: true, Baseline: &ReviewSnapshot{Kind: "legacy"}, Claims: []ReviewClaim{{Kind: "legacy", NotebookHash: "test"}}}
				c.startReviews()
				time.Sleep(30*time.Second + tc.delay - time.Millisecond)
				synctest.Wait()
				if calls.Load() != 1 {
					t.Errorf("冷却期内读取%d次，应只读一次", calls.Load())
				}
				time.Sleep(time.Second)
				synctest.Wait()
				if calls.Load() != 2 {
					t.Errorf("冷却结束后读取%d次", calls.Load())
				}
			})
		})
	}
}
