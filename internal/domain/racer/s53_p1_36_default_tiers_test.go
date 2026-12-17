package racer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// TestS53DefaultTiersFollowMinVRAM 验证 P1-36：未指定档位时，默认档位按显存下限补上大显存卡，
// 不能被 R01 过滤成空集直接报错；下限在 40 GB 以内时仍沿用原来的三档默认。
func TestS53DefaultTiersFollowMinVRAM(t *testing.T) {
	for _, tc := range []struct {
		name string
		min  float64
		want []string
	}{
		{"下限 80", 80, []string{"A100-80GB", "H100-80GB", "G4-Blackwell-96GB"}},
		{"下限 48", 48, []string{"A100-80GB", "H100-80GB", "G4-Blackwell-96GB"}},
		{"下限 96", 96, []string{"G4-Blackwell-96GB"}},
		{"下限 16 沿用旧默认", 16, []string{"A100-40GB", "L4-24GB", "T4-16GB"}},
		{"下限 24 去掉 T4", 24, []string{"A100-40GB", "L4-24GB"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent atomic.Value
			alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
				sent.Store(slices.Clone(req.GPUPriority))
				return nil, errors.New("暂无可用显卡")
			}}
			env := newRacerTestEnv(t, alloc, nil)
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{MinVRAMGB: tc.min, MaxAttempts: 1, IntervalSeconds: 0.05, ExecuteSync: true}, "test")
			if err != nil {
				t.Fatalf("未指定档位不应拒绝启动：%v", err)
			}
			if !slices.Equal(task.GPUPriority, tc.want) {
				t.Fatalf("默认档位 %v，期望 %v（实际发出 %v）", task.GPUPriority, tc.want, sent.Load())
			}
		})
	}
}

// TestS53DefaultTiersAboveLargestRejected 验证下限超过最大显卡显存时给出明确提示，且不发出申请。
func TestS53DefaultTiersAboveLargestRejected(t *testing.T) {
	var calls atomic.Int32
	alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		return nil, errors.New("不应发出申请")
	}}
	env := newRacerTestEnv(t, alloc, nil)
	_, err := env.svc.StartTask(t.Context(), StartRacerRequest{MinVRAMGB: 120, MaxAttempts: 1, IntervalSeconds: 0.05, ExecuteSync: true}, "test")
	if !errors.Is(err, ErrInvalidRacerInput) || !strings.Contains(err.Error(), "96") || calls.Load() != 0 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
}
