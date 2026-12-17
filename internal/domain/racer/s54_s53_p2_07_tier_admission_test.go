package racer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// TestS54S53P207TPUWithMinVRAMRejected 验证 S53-P2-07：
// 手工传入 TPU 档位（V5E1/V6E1 及其别名）配 min_vram_gb > 0 时，启动准入必须拒绝而非派发后循环退卡。
func TestS54S53P207TPUWithMinVRAMRejected(t *testing.T) {
	for _, tc := range []struct {
		name     string
		priority []string
		minGB    float64
	}{
		{"V5E1 配显存下限", []string{"V5E1"}, 16},
		{"V6E1 配显存下限", []string{"V6E1"}, 24},
		{"TPU-V5E1 别名配显存下限", []string{"TPU-V5E1"}, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
				calls.Add(1)
				return &AllocateResult{
					AccountID: req.AccountID, RuntimeID: "rt", ColabEndpoint: "ep",
					CLISessionName: "s", Mode: "live", GPUType: "V5E1",
				}, nil
			}}
			env := newRacerTestEnv(t, alloc, nil)
			_, err := env.svc.StartTask(t.Context(), StartRacerRequest{
				GPUPriority: tc.priority, MinVRAMGB: tc.minGB, MaxAttempts: 1, ExecuteSync: true,
			}, "test")
			if !errors.Is(err, ErrInvalidRacerInput) || calls.Load() != 0 {
				t.Fatalf("TPU 档位配显存下限 %g GB 应拒绝启动，实际 err=%v calls=%d", tc.minGB, err, calls.Load())
			}
		})
	}

	// 混合 GPU 与 TPU 时，配 min_vram_gb > 0 应只剔除 TPU、保留达标 GPU。
	got := acceptableGPUChoices([]string{"V5E1", "A100-40GB"}, 24)
	if !slices.Equal(got, []string{"A100-40GB"}) {
		t.Fatalf("混合 TPU 与 GPU 配 24GB 下限应剔除 TPU，实际 %v", got)
	}
}

// TestS54S53P207TPUAliasDispatchAndAcceptanceMatch 验证 S53-P2-07：
// min_vram_gb == 0 时手工传入 TPU-V5E1 / TPU-V6E1 别名，派发与验收按统一标准名 V5E1 / V6E1 对齐。
func TestS54S53P207TPUAliasDispatchAndAcceptanceMatch(t *testing.T) {
	for _, tc := range []struct {
		alias string
		want  string
	}{
		{"TPU-V5E1", "V5E1"},
		{"TPU-V6E1", "V6E1"},
	} {
		t.Run(tc.alias, func(t *testing.T) {
			var sent atomic.Value
			alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
				sent.Store(slices.Clone(req.GPUPriority))
				return &AllocateResult{
					AccountID: req.AccountID, RuntimeID: "rt", ColabEndpoint: "ep",
					CLISessionName: "s", Mode: "live", GPUType: tc.want,
				}, nil
			}}
			env := newRacerTestEnv(t, alloc, nil)
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
				GPUPriority: []string{tc.alias}, MinVRAMGB: 0, MaxAttempts: 1, ExecuteSync: true,
			}, "test")
			if err != nil {
				t.Fatalf("0 显存下限启动 TPU 别名失败：%v", err)
			}
			if task.Status != "succeeded" || len(alloc.releasedSnapshot()) != 0 {
				t.Fatalf("派发 %v 后返回 %s 却被退卡：status=%s releases=%d", sent.Load(), tc.want, task.Status, len(alloc.releasedSnapshot()))
			}
			if !slices.Equal(task.GPUPriority, []string{tc.want}) {
				t.Fatalf("TPU 别名未规范化为标准名 %s，实际 %v", tc.want, task.GPUPriority)
			}
			// 历史旧任务直接落库 TPU-V5E1 别名时，直接验收也应放行同型 TPU 并拒绝异型。
			if rej := allocationRejection([]string{tc.alias}, 0, &AllocateResult{GPUType: tc.want}); rej != "" {
				t.Fatalf("历史别名 %s 直接验收 %s 被误拒：%s", tc.alias, tc.want, rej)
			}
			if rej := allocationRejection([]string{tc.alias}, 0, &AllocateResult{GPUType: "T4-16GB", VerifiedVRAMGB: 16}); rej == "" {
				t.Fatalf("TPU 档位 %s 不应接受 T4", tc.alias)
			}
		})
	}
}

// TestS54S53P207MixedTierCapacityConsistency 验证 S53-P2-07：
// 带容量混合字符串（如 H100/A100-40GB、H100-80GB/A100-40GB、A100-40GB/H100）的准入、派发与验收完全一致。
func TestS54S53P207MixedTierCapacityConsistency(t *testing.T) {
	// 1. H100/A100-40GB 配 60GB 下限：应剔除达不到 60GB 的 A100-40GB，绝不向分配器派发 A100。
	for _, mixed := range []string{"H100/A100-40GB", "A100-40GB/H100", "H100-80GB/A100-40GB", "A100/H100-40GB"} {
		choices := acceptableGPUChoices([]string{mixed}, 60)
		accels := AcceleratorPriority(choices)
		if !slices.Equal(accels, []string{"H100"}) {
			t.Errorf("混合串 %q 配 60GB 下限应只派发 H100，实际 choices=%v accels=%v", mixed, choices, accels)
		}
		if slices.Contains(accels, "A100") {
			t.Errorf("混合串 %q 配 60GB 下限仍派发必被退回的 A100：%v", mixed, accels)
		}
	}

	// 2. H100-80GB/A100-40GB 直接验收时，80GB 仅修饰 H100，不得反向放行 A100-80GB 而误拒 A100-40GB。
	if rej := allocationRejection([]string{"H100-80GB/A100-40GB"}, 0, &AllocateResult{GPUType: "A100-40GB", VerifiedVRAMGB: 39.55}); rej != "" {
		t.Errorf("H100-80GB/A100-40GB 应接受 A100-40GB，实际被拒：%s", rej)
	}
	if rej := allocationRejection([]string{"H100-80GB/A100-40GB"}, 0, &AllocateResult{GPUType: "A100-80GB", VerifiedVRAMGB: 79.16}); rej == "" {
		t.Errorf("H100-80GB/A100-40GB 不应接受 A100-80GB")
	}

	// 3. A100-40GB/H100 无显存下限时应同时展开 A100 与 H100 派发，并按容量验收。
	if accels := AcceleratorPriority([]string{"A100-40GB/H100"}); !slices.Equal(accels, []string{"A100", "H100"}) {
		t.Errorf("A100-40GB/H100 应展开派发 [A100 H100]，实际 %v", accels)
	}

	// 4. 端到端验证：H100/A100-40GB + 60GB 下限启动时，分配器仅收到 H100。
	var gotPriority string
	alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
		gotPriority = strings.Join(AcceleratorPriority(req.GPUPriority), ",")
		return &AllocateResult{
			AccountID: req.AccountID, RuntimeID: "rt", ColabEndpoint: "ep",
			CLISessionName: "s", Mode: "live", GPUType: "H100-80GB", VerifiedVRAMGB: 80, VRAMTotalGB: 80,
		}, nil
	}}
	env := newRacerTestEnv(t, alloc, nil)
	task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
		GPUPriority: []string{"H100/A100-40GB"}, MinVRAMGB: 60, MaxAttempts: 1, ExecuteSync: true,
	}, "test")
	if err != nil || task.Status != "succeeded" || gotPriority != "H100" {
		t.Fatalf("端到端校验失败：err=%v status=%s sent=%q", err, task.Status, gotPriority)
	}
}
