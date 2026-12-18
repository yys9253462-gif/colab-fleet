package racer

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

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

// 首轮故障按 1 阶熔断（90 秒 + 跳过 2 轮），第 4~6 轮连续核对无卡但慢出口不计健康；
// 正常无库存连续 3 轮衰减归零，第 7 轮再失败仅按 1 阶冷却（90 秒 + 跳 2 轮，第 10 轮恢复），
// 慢出口则升为 2 阶（180 秒 + 跳 4 轮），第 10 轮不会错误恢复。
func TestSlowRouteKeepsPriorBackoff(t *testing.T) {
	for _, slow := range []bool{true, false} {
		name := "慢出口"
		if !slow {
			name = "正常无库存回执"
		}
		t.Run(name, func(t *testing.T) {
			regions, req := cliRegionFixture()
			req.MaxAttempts = 10
			req.GPUPriority = []string{"G4-Blackwell-96GB"}
			req.IntervalSeconds = 0.05
			now := time.Now()
			var offset atomic.Int64
			var used []int
			env := newRacerTestEnv(t, &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
				i := r.AttemptIndex
				if r.RegionCode == "JP" && (i == 2 || i == 8) {
					offset.Add(95)
				}
				if r.RegionCode == "US" {
					used = append(used, i)
					if i == 1 || i == 7 {
						return nil, &ProxyRouteError{Message: "拨号异常"}
					}
					if i >= 4 && i <= 6 {
						r.OnAttempt(AllocationAttempt{Accelerator: "G4", Outcome: "no_capacity", Position: 1, Total: 1, SlowRoute: slow})
						if slow {
							return nil, colab.ErrCLITimeoutNoAllocation
						}
					}
				}
				return nil, colab.ErrNoCapacity
			}}, regions)
			registerTestCLIAccount(t, env, "acc-r1")
			env.svc.nowFunc = func() time.Time { return now.Add(time.Duration(offset.Load()) * time.Second) }
			_, err := env.svc.StartTask(t.Context(), req, "test")
			if err != nil {
				t.Fatal(err)
			}
			want := []int{1, 4, 5, 6, 7}
			if !slow {
				want = append(want, 10)
			}
			if !slices.Equal(used, want) {
				t.Fatalf("预期美国出口在 %v 轮使用，实际 %v", want, used)
			}
		})
	}
}
