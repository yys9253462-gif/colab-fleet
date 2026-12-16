package racer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// 所选档位标称显存都达不到下限时必须拒绝启动，不能发出必被验收拒绝的申请。
func TestP1R01RejectsTiersBelowMinVRAM(t *testing.T) {
	for _, tc := range []struct {
		name     string
		priority []string
		min      float64
		attempts int
	}{
		{"只选 T4 下限 40 不限轮数", []string{"T4-16GB"}, 40, 0},
		{"L4 加 A100-40 下限 48", []string{"L4-24GB", "A100-40GB"}, 48, 2},
		{"只选 NONE", []string{"NONE"}, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
				calls.Add(1)
				return &AllocateResult{AccountID: req.AccountID, RuntimeID: "rt", ColabEndpoint: "ep", CLISessionName: "s", Mode: "live", GPUType: "T4-16GB", VerifiedVRAMGB: 15, VRAMTotalGB: 15}, nil
			}}
			env := newRacerTestEnv(t, alloc, nil)
			task, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: tc.priority, MinVRAMGB: tc.min, MaxAttempts: tc.attempts, IntervalSeconds: 0.05, ExecuteSync: tc.attempts > 0}, "test")
			if tc.attempts == 0 && err == nil {
				_, _ = env.svc.StopTask(t.Context(), task.ID, "test")
			}
			if !errors.Is(err, ErrInvalidRacerInput) || !strings.Contains(err.Error(), "显存") && !strings.Contains(err.Error(), "档位") {
				t.Fatalf("应拒绝启动：err=%v status=%s calls=%d releases=%d", err, task.Status, calls.Load(), len(alloc.releasedSnapshot()))
			}
			if calls.Load() != 0 {
				t.Fatalf("拒绝启动前已发出 %d 次申请", calls.Load())
			}
		})
	}
}

// 历史档位 V100 派发时改发 T4，验收必须按同一份映射接受 T4，不能抢到再释放。
func TestP1R01DispatchAndAcceptanceShareMapping(t *testing.T) {
	var sent atomic.Value
	alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
		sent.Store(strings.Join(req.GPUPriority, ","))
		return &AllocateResult{AccountID: req.AccountID, RuntimeID: "rt", ColabEndpoint: "ep", CLISessionName: "s", Mode: "live", GPUType: "T4-16GB", VerifiedVRAMGB: 15, VRAMTotalGB: 15}, nil
	}}
	env := newRacerTestEnv(t, alloc, nil)
	task, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"V100-32GB"}, MaxAttempts: 2, IntervalSeconds: 0.05, ExecuteSync: true}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != "succeeded" || len(alloc.releasedSnapshot()) != 0 {
		t.Fatalf("sent=%v status=%s releases=%d", sent.Load(), task.Status, len(alloc.releasedSnapshot()))
	}
}

// 恢复的不限轮数任务档位全部无效时不能以失败结束：不发申请，进入等待并告警，直到用户手动停止。
func TestP1R01ResumedUnlimitedImpossibleTiersWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			calls.Add(1)
			return nil, errors.New("不应发出申请")
		}}
		env := newRacerTestEnv(t, alloc, nil)
		ctx := t.Context()
		if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks (id,name,status,mode,max_attempts,zero_cu_t4,owner_heartbeat_at,created_at,account_ids_json,gpu_priority_json,min_vram_gb,logs_json)
 VALUES('impossible','旧任务','running','live',0,0,'2026-01-01','2026-01-01','["acc-r1"]','["T4-16GB"]',40,'[]')`); err != nil {
			t.Fatal(err)
		}
		if _, err := env.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Minute)
		got, err := env.svc.GetTask(ctx, "impossible")
		if err != nil {
			t.Fatal(err)
		}
		alerted := slices.ContainsFunc(got.Logs, func(l RacerLogEntry) bool {
			return l.Type == "racer_wait_alert" && strings.Contains(l.Message, "所选显卡档位都达不到显存下限")
		})
		if !isActiveTaskStatus(got.Status) || calls.Load() != 0 || !alerted {
			t.Fatalf("status=%s calls=%d alerted=%v", got.Status, calls.Load(), alerted)
		}
		if _, err := env.svc.StopTask(ctx, "impossible", "test"); err != nil {
			t.Fatal(err)
		}
		waitRaceDrain(t, env.svc, "impossible")
	})
}
