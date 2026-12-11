package ledger

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOnboardingConcurrentPatchesPreserveUnrelatedFields(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "首次写入"
		if existing {
			name = "已有进度"
		}
		t.Run(name, func(t *testing.T) {
			e := newLedgerTestEnv(t)
			ctx := t.Context()
			if existing {
				if _, err := e.store.SQL.Exec(`INSERT INTO system_settings(key,value_json,updated_at) VALUES
					('onboarding_state','{"current_step":2,"completed_steps":["old"]}','2026-01-01T00:00:00Z')`); err != nil {
					t.Fatal(err)
				}
			}
			second := NewService(e.store, e.vault, e.svc.settings)
			entered, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			var clocks atomic.Int32
			e.svc.SetNowFunc(func() time.Time {
				// 旧实现第二次取时间时已读完进度，尚未提交刚读到的整份清单。
				if clocks.Add(1) == 2 {
					close(entered)
					<-release
				}
				return time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
			})
			done := make(chan error, 1)
			hide := true
			go func() {
				_, err := e.svc.UpdateOnboarding(ctx, UpdateOnboardingRequest{Dismissed: &hide}, "tab-a")
				done <- err
			}()
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("第一个操作未到达重叠点：%v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("第一个操作未到达重叠点")
			}
			step, steps := 4, []string{"new", "new", " "}
			timeout, cancel := context.WithTimeout(ctx, time.Second)
			_, err := second.UpdateOnboarding(timeout, UpdateOnboardingRequest{CurrentStep: &step, CompletedSteps: &steps}, "tab-b")
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			resume()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			current, err := second.GetOnboarding(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !current.Dismissed || current.CurrentStep != step || !slices.Equal(current.CompletedSteps, []string{"new"}) {
				t.Errorf("跨页面保存后，关闭=%t、步骤=%d、勾选=%v；期望 true/4/[new]", current.Dismissed, current.CurrentStep, current.CompletedSteps)
			}
		})
	}
}
