package racer

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
)

type countingMultiRegionProvider struct {
	resolveCalls atomic.Int32
	pickCalls    atomic.Int32
	resolveFn    func(ctx context.Context, regionCodes []string, includeDirect bool) ([]RegionExitSlot, error)
	pickFn       func(ctx context.Context, regionCode string) (DialFunc, *RegionCandidate, error)
}

func (p *countingMultiRegionProvider) ResolveRegionSlots(ctx context.Context, regionCodes []string, includeDirect bool) ([]RegionExitSlot, error) {
	p.resolveCalls.Add(1)
	if p.resolveFn != nil {
		return p.resolveFn(ctx, regionCodes, includeDirect)
	}
	return []RegionExitSlot{}, nil
}

func (p *countingMultiRegionProvider) PickRegionDialer(ctx context.Context, regionCode string) (DialFunc, *RegionCandidate, error) {
	p.pickCalls.Add(1)
	if p.pickFn != nil {
		return p.pickFn(ctx, regionCode)
	}
	return nil, nil, nil
}

// TestS54O03ResolveRegionSlotsEmptyWithoutErrorSkipsPickFallback 验证 O-03：
// MultiSlotRegionProvider 返回空槽位且无错时应直接返回空切片，
// 绝不坠落对所选 K 个地区逐一调用 PickRegionDialer 重复扫描主写库；仅返回错误时才回退。
func TestS54O03ResolveRegionSlotsEmptyWithoutErrorSkipsPickFallback(t *testing.T) {
	regions := []string{"US", "JP", "SG", "KR", "DE", "GB"}

	t.Run("返回空槽位且无错直接返回不回落PickRegionDialer", func(t *testing.T) {
		prov := &countingMultiRegionProvider{
			resolveFn: func(_ context.Context, _ []string, _ bool) ([]RegionExitSlot, error) {
				return []RegionExitSlot{}, nil
			},
		}
		env := newRacerTestEnv(t, nil, prov)
		slots := env.svc.resolveRegionSlots(t.Context(), true, regions, false)
		if len(slots) != 0 {
			t.Fatalf("空槽位结果应为空，实际 %d", len(slots))
		}
		if prov.resolveCalls.Load() != 1 {
			t.Fatalf("ResolveRegionSlots 应调用 1 次，实际 %d", prov.resolveCalls.Load())
		}
		if prov.pickCalls.Load() != 0 {
			t.Fatalf("多槽位提供方已明确返回空集且无错，不应坠落调用 PickRegionDialer，实际调用 %d 次", prov.pickCalls.Load())
		}
	})

	t.Run("端到端禁用直连无代理任务零次调用PickRegionDialer", func(t *testing.T) {
		prov := &countingMultiRegionProvider{}
		alloc := &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
			t.Error("无可用代理且禁用直连不应发起分配")
			return nil, errors.New("不应执行")
		}}
		env := newRacerTestEnv(t, alloc, prov)
		direct := false
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			AccountIDs:          []string{"acc-r1"},
			MultiRegionEnabled:  true,
			RegionCodes:         regions,
			IncludeDirectRegion: &direct,
			MaxAttempts:         1,
			ExecuteSync:         true,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if task.Status != "failed" {
			t.Fatalf("期望任务因无可用代理失败，实际 %s", task.Status)
		}
		if prov.pickCalls.Load() != 0 {
			t.Fatalf("端到端空代理任务不应坠落调用 PickRegionDialer，实际 %d 次", prov.pickCalls.Load())
		}
	})

	t.Run("多槽位查询返回错误时仍正常回退PickRegionDialer", func(t *testing.T) {
		dummyDial := func(context.Context, string, string) (net.Conn, error) { return nil, nil }
		prov := &countingMultiRegionProvider{
			resolveFn: func(_ context.Context, _ []string, _ bool) ([]RegionExitSlot, error) {
				return nil, errors.New("临时查询失败")
			},
			pickFn: func(_ context.Context, code string) (DialFunc, *RegionCandidate, error) {
				if code == "US" {
					return dummyDial, &RegionCandidate{NodeID: "us-fallback", RegionCode: "US", RegionLabel: "美国"}, nil
				}
				return nil, nil, nil
			},
		}
		env := newRacerTestEnv(t, nil, prov)
		slots := env.svc.resolveRegionSlots(t.Context(), true, []string{"US", "JP"}, false)
		if prov.pickCalls.Load() != 2 || len(slots) != 1 || slots[0].RegionCode != "US" {
			t.Fatalf("查询报错后回退异常：pickCalls=%d slots=%+v", prov.pickCalls.Load(), slots)
		}
	})
}
