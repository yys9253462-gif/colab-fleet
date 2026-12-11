package racer

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestCapacitySummariesRespectObservedAllocationReceipts(t *testing.T) {
	for _, tc := range []struct {
		name                                               string
		preflightCard                                      string
		legacy                                             bool
		wantSummary, wantHint, wantPreflight, wantCapacity int
	}{
		{name: "末档仅预检", preflightCard: "L4", wantPreflight: 6, wantCapacity: 6},
		{name: "首档仅预检", preflightCard: "G4", wantPreflight: 6, wantCapacity: 6},
		{name: "全部仅预检", preflightCard: "both", wantPreflight: 12},
		{name: "逐卡全部确认缺货", wantHint: 1, wantCapacity: 12},
		{name: "旧分配器兼容汇总", legacy: true, wantSummary: 6, wantHint: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{RegionCode: "SG", Candidates: []RegionCandidate{{NodeID: "sg"}}},
				{RegionCode: "KR", Candidates: []RegionCandidate{{NodeID: "kr"}}},
			}}
			var visited []string
			alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
				visited = append(visited, req.RegionCode)
				if !tc.legacy {
					for i, card := range req.GPUPriority {
						step := AllocationAttempt{Accelerator: card, Position: i + 1, Total: 2, Outcome: "started"}
						req.OnAttempt(step)
						if tc.preflightCard == "both" || tc.preflightCard == card {
							step.Outcome, step.Detail = "error", "准备申请时官方接口返回 HTTP 503，未发出创建请求"
						} else {
							step.Outcome, step.HTTPStatus = "no_capacity", 503
						}
						if i == 0 {
							step.NextAccelerator = req.GPUPriority[1]
						}
						req.OnAttempt(step)
					}
				}
				return nil, colab.ErrNoCapacity
			}}
			env := newRacerTestEnv(t, alloc, regions)
			registerTestCLIAccount(t, env, "acc-r1")
			off := false
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"G4", "L4"}, MultiRegionEnabled: true, RegionCodes: []string{"SG", "KR"}, RegionProbeConcurrency: 2, IncludeDirectRegion: &off, MaxAttempts: 3, IntervalSeconds: 1, ExecuteSync: true}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(visited, ","); got != "SG,KR,SG,KR,SG,KR" {
				t.Fatalf("调度出口发生变化：%s", got)
			}
			var summary, hints, preflight, capacity int
			for _, log := range task.Logs {
				switch log.Type {
				case "probe_error":
					summary++
				case "gpu_no_capacity":
					capacity++
				case "no_capacity_hint":
					hints++
				case "gpu_error":
					if strings.Contains(log.Message, "未发出创建请求") && strings.Contains(log.Message, "HTTP 503") {
						preflight++
					}
				}
			}
			if summary != tc.wantSummary || hints != tc.wantHint || preflight != tc.wantPreflight || capacity != tc.wantCapacity {
				t.Errorf("出口缺货汇总 %d/%d，连续缺货提示 %d/%d，GET 预检失败 %d/%d，逐卡缺货 %d/%d", summary, tc.wantSummary, hints, tc.wantHint, preflight, tc.wantPreflight, capacity, tc.wantCapacity)
			}
		})
	}
}
