package app

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS55M0702AttemptObserverMarksPeerPreflightSkipped 验证 S55-P2-18（M07-02/M11-04）：
// 同账号多区域并发抢卡时，批组非首路未拨号同伴命中 colab.ErrAllocationPeerPreflightSkipped 时，
// 尝试观测器必须输出 outcome="skipped" 与中文未拨号跳过说明，绝不落入 !receipt.Started 误报红色 gpu_error。
func TestS55M0702AttemptObserverMarksPeerPreflightSkipped(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"原始同批预检跳过哨兵", colab.ErrAllocationPeerPreflightSkipped},
		{"包装后的同批预检跳过错误", fmt.Errorf("外层包装：%w", colab.ErrAllocationPeerPreflightSkipped)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observed []racer.AllocationAttempt
			attempt := cardAttempt{
				emit:    func(e racer.AllocationAttempt) { observed = append(observed, e) },
				cards:   []string{"G4", "L4", "T4"},
				index:   0,
				receipt: colab.AllocationReceipt{Started: false},
			}
			attempt.failed(tc.err, false)
			if len(observed) != 1 {
				t.Fatalf("期望上报 1 条观测事件，实际 %d 条", len(observed))
			}
			ev := observed[0]
			if ev.Outcome != "skipped" {
				t.Fatalf("命中 %s 期望 outcome=skipped，实际 outcome=%q detail=%q", tc.name, ev.Outcome, ev.Detail)
			}
			if !strings.Contains(ev.Detail, "未拨号跳过") {
				t.Fatalf("跳过说明应明确提示未拨号跳过，实际 detail=%q", ev.Detail)
			}
			if !reflect.DeepEqual(ev.Remaining, []string{"L4", "T4"}) {
				t.Fatalf("跳过后应保留剩余卡型列表 [L4 T4]，实际 %v", ev.Remaining)
			}
		})
	}
}
