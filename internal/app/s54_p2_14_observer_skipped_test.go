package app

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54P214AttemptObserverMarksRecheckingAndSuspendedAsSkipped 验证 P2-14：
// 同伴出口换档命中 ErrAccountRechecking 或 ErrAllocationSuspended 时，观测器必须记录 outcome="skipped"，
// 绝不可落入 !receipt.Started 误报为红色 gpu_error。
func TestS54P214AttemptObserverMarksRecheckingAndSuspendedAsSkipped(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"账号核对中跳过", racer.ErrAccountRechecking},
		{"包装后的账号核对中跳过", fmt.Errorf("外层包装: %w", racer.ErrAccountRechecking)},
		{"任务挂起跳过", colab.ErrAllocationSuspended},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observed []racer.AllocationAttempt
			attempt := cardAttempt{
				emit:    func(e racer.AllocationAttempt) { observed = append(observed, e) },
				cards:   []string{"G4", "L4", "T4"},
				index:   1,
				receipt: colab.AllocationReceipt{Started: false},
			}
			attempt.failed(tc.err, false)
			if len(observed) != 1 {
				t.Fatalf("期望上报 1 条观测事件，实际 %d 条", len(observed))
			}
			ev := observed[0]
			if ev.Outcome != "skipped" {
				t.Fatalf("遇 %s 期望 outcome=skipped，实际 outcome=%q detail=%q", tc.name, ev.Outcome, ev.Detail)
			}
			if !reflect.DeepEqual(ev.Remaining, []string{"T4"}) {
				t.Fatalf("跳过后应保留剩余卡型列表 [T4]，实际 %v", ev.Remaining)
			}
		})
	}
}
