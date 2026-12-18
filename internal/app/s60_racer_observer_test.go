package app

import (
	"errors"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS60PreflightFailureObserverMessageAccurate 验证派发前预检失败与用量读取失败
// 不得落入兜底分支被误报为「申请准备失败，未取得创建回执」。
func TestS60PreflightFailureObserverMessageAccurate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		wantState string
		wantText  string
	}{
		{
			name:      "派发前预检失败",
			err:       colab.ErrAllocationPreflight,
			wantState: "skipped",
			wantText:  "申请前清单或用量校验未通过",
		},
		{
			name:      "用量读取失败",
			err:       errors.Join(colab.ErrAllocationPreflight, colab.ErrCLIUsageRead),
			wantState: "skipped",
			wantText:  "申请前清单或用量校验未通过",
		},
		{
			name:      "单独用量读取失败",
			err:       colab.ErrCLIUsageRead,
			wantState: "skipped",
			wantText:  "无法读取官方 CLI 用量",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got racer.AllocationAttempt
			a := cardAttempt{
				emit: func(ev racer.AllocationAttempt) { got = ev },
				cards: []string{
					"G4",
				},
				index: 0,
			}
			a.failed(tc.err, false)
			if got.Outcome != tc.wantState {
				t.Fatalf("状态错误：got=%q want=%q detail=%q", got.Outcome, tc.wantState, got.Detail)
			}
			if !strings.Contains(got.Detail, tc.wantText) || strings.Contains(got.Detail, "申请准备失败") {
				t.Fatalf("错误提示不准确或误导：detail=%q", got.Detail)
			}
		})
	}
}
