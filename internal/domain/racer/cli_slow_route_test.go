package racer

import (
	"context"
	"slices"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestConfirmedTimeoutContinuesOnSameCountryBackup(t *testing.T) {
	regions, req := cliRegionFixture()
	req.MaxAttempts = 2
	req.GPUPriority = []string{"G4-Blackwell-96GB"}
	req.IntervalSeconds = 0.1
	regions.slots[0].Candidates = append(regions.slots[0].Candidates, RegionCandidate{NodeID: "backup", RegionCode: "US"})
	var used []string
	env := newRacerTestEnv(t, &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		step := AllocationAttempt{Accelerator: "G4", Position: 1, Total: 1, Outcome: "no_capacity", HTTPStatus: 503}
		if r.RegionCode == "US" {
			used = append(used, r.CandidateID)
			if r.AttemptIndex == 1 {
				step.HTTPStatus = 0
				step.SlowRoute = true
				r.OnAttempt(step)
				return nil, colab.ErrCLITimeoutNoAllocation
			}
		}
		r.OnAttempt(step)
		return nil, colab.ErrNoCapacity
	}}, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	task, err := env.svc.StartTask(t.Context(), req, "test")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(used, []string{"US", "backup"}) {
		t.Errorf("首轮超时复核无新增，预期次轮美国备选节点，实际 %v", used)
	}
	for _, entry := range task.Logs {
		if entry.Type == "release_unconfirmed" || entry.Type == "region_failover" {
			t.Fatalf("已确认无卡时不应停任务或立即热切，实际 %s", entry.Type)
		}
	}
}

func TestNoCapacityRPCWithoutHTTP503CountsTowardHint(t *testing.T) {
	env := newRacerTestEnv(t, &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		r.OnAttempt(AllocationAttempt{Accelerator: "G4", Position: 1, Total: 1, Outcome: "no_capacity"})
		return nil, colab.ErrNoCapacity
	}}, nil)
	task, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"G4-Blackwell-96GB"}, MaxAttempts: 3, IntervalSeconds: 0.05, ExecuteSync: true}, "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range task.Logs {
		if ev.Type == "no_capacity_hint" {
			return
		}
	}
	t.Fatal("RPC 库存不足未计入连续无卡提示")
}
