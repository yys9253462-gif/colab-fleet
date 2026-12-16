package racer

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func setGPUDenials(t *testing.T, e *racerTestEnv, id string, deny []string, status string, age time.Duration) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"ineligible_gpus": deny, "hardware_status": status, "hardware_checked_at": time.Now().UTC().Add(-age).Format(time.RFC3339Nano)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.store.SQL.Exec("UPDATE accounts SET colab_entitlements=? WHERE id=?", string(data), id); err != nil {
		t.Fatal(err)
	}
}

func TestR46GPUDispatchPerAccount(t *testing.T) {
	for _, selected := range []bool{false, true} {
		scope := "全池"
		if selected {
			scope = "显式多选"
		}
		t.Run(scope, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				slots := &fakeMultiRegionProvider{slots: []RegionExitSlot{
					{RegionCode: "JP", Candidates: []RegionCandidate{{NodeID: "jp"}}},
					{RegionCode: "US", Candidates: []RegionCandidate{{NodeID: "us"}}},
				}}
				var mu sync.Mutex
				received := map[string][]string{}
				alloc := &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
					mu.Lock()
					received[r.AccountID] = append(received[r.AccountID], strings.Join(r.GPUPriority, ","))
					mu.Unlock()
					cards := AcceleratorPriority(r.GPUPriority)
					for i, card := range cards {
						r.OnAttempt(AllocationAttempt{Outcome: "no_capacity", HTTPStatus: 503, Accelerator: card, Position: i + 1, Total: len(cards)})
					}
					return nil, colab.ErrNoCapacity
				}}
				e := newRacerTestEnv(t, alloc, slots)
				for _, id := range []string{"acc-r1", "acc-r2", "acc-r3"} {
					registerTestCLIAccount(t, e, id)
				}
				setGPUDenials(t, e, "acc-r1", []string{"H100"}, "ok", 0)
				setGPUDenials(t, e, "acc-r2", []string{"G4", "A100"}, "ok", 0)
				setGPUDenials(t, e, "acc-r3", []string{"H100", "G4", "A100"}, "ok", 0)
				requested := []string{"H100-80GB", "G4-Blackwell-96GB", "A100-80GB", "A100-40GB"}
				off := false
				req := StartRacerRequest{GPUPriority: slices.Clone(requested), MultiRegionEnabled: true, RegionCodes: []string{"JP", "US"}, RegionProbeConcurrency: 2, IncludeDirectRegion: &off, IntervalSeconds: 1, MaxAttempts: 3, ExecuteSync: true}
				if selected {
					req.AccountIDs = []string{"acc-r1", "acc-r2", "acc-r3"}
				}
				task, err := e.svc.StartTask(t.Context(), req, "test")
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(req.GPUPriority, requested) || !slices.Equal(task.GPUPriority, requested) {
					t.Fatal("任务原始档位被修改")
				}
				if len(received["acc-r3"]) != 0 {
					t.Errorf("无权限账号收到 %d 次申请", len(received["acc-r3"]))
				}
				for id, want := range map[string]string{"acc-r1": strings.Join(requested[1:], ","), "acc-r2": requested[0]} {
					if len(received[id]) != 6 || slices.ContainsFunc(received[id], func(v string) bool { return v != want }) {
						t.Errorf("账号 %s 预期两路三轮仅申请 %s，实际 %v", id, want, received[id])
					}
				}
				var hints, denied int
				for _, l := range task.Logs {
					if l.Type == "no_capacity_hint" {
						hints++
						if l.AccountID == "acc-r1" && strings.Contains(l.Message, "H100") {
							t.Error("无库存提示仍使用被过滤的首档")
						}
					}
					if l.Type == "gpu_skipped" && l.AccountID == "acc-r3" && strings.Contains(l.Message, "权限") {
						denied++
					}
					if l.Type == "probe" && strings.Contains(l.Message, "acc-r3") {
						t.Error("派发日志包含未派发账号")
					}
				}
				if hints != 2 || denied == 0 {
					t.Errorf("无库存统计或跳过说明不匹配，提示 %d，权限说明 %d", hints, denied)
				}
			})
		})
	}
}

func TestR46GPURejectBeforeCreate(t *testing.T) {
	for _, zero := range []bool{false, true} {
		var count atomic.Int32
		e := newRacerTestEnv(t, &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
			count.Add(1)
			return nil, colab.ErrNoCapacity
		}}, nil)
		if zero {
			setZeroCUT4Fixture(t, e)
		}
		setGPUDenials(t, e, "acc-r1", []string{"T4"}, "ok", 0)
		_, err := e.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, ZeroCUT4: zero, ExecuteSync: true, MaxAttempts: 1}, "test")
		var n int
		if e.store.Reader().QueryRow("SELECT COUNT(*) FROM racer_tasks").Scan(&n) != nil || !errors.Is(err, ErrInvalidRacerInput) || !strings.Contains(err.Error(), "权限") || !strings.Contains(err.Error(), "T4") || n != 0 || count.Load() != 0 {
			t.Errorf("无权限不应创建任务，零余额=%v，创建 %d，派发 %d，错误 %v", zero, n, count.Load(), err)
		}
	}
}

func TestR46GPURetryReloadsGrants(t *testing.T) {
	var starts atomic.Int32
	e := newRacerTestEnv(t, &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		starts.Add(1)
		if !slices.Equal(r.GPUPriority, []string{"A100"}) {
			t.Errorf("混合档位未拆分 %v", r.GPUPriority)
		}
		return nil, colab.ErrNoCapacity
	}}, nil)
	setGPUDenials(t, e, "acc-r1", []string{"H100"}, "ok", 0)
	task, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"A100/H100"}, MaxAttempts: 1, ExecuteSync: true}, "test")
	if err != nil {
		t.Fatal(err)
	}
	setGPUDenials(t, e, "acc-r1", []string{"A100", "H100"}, "ok", 0)
	if _, err = e.svc.RetryTask(t.Context(), task.ID, "test"); !errors.Is(err, ErrInvalidRacerInput) || starts.Load() != 1 {
		t.Fatalf("重试没有按最新权限重新校验 %v", err)
	}
}

func TestR46GPUUnlimitedWaitAndRecover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var starts atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if starts.Add(1) == 1 {
				return nil, colab.ErrNoCapacity
			}
			return autoCard(r.AccountID, "new"), nil
		}
		e := newRacerTestEnv(t, a, nil)
		setGPUDenials(t, e, "acc-r1", nil, "ok", 0)
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4-16GB"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		setGPUDenials(t, e, "acc-r1", []string{"T4"}, "ok", 0)
		checkWait := func(s *Service) {
			t.Helper()
			time.Sleep(8 * time.Second)
			synctest.Wait()
			row, err := s.GetTask(t.Context(), task.ID)
			if err != nil || row.FinishedAt != nil || !isActiveTaskStatus(row.Status) || starts.Load() != 1 || !slices.ContainsFunc(row.Logs, func(l RacerLogEntry) bool {
				return l.Type == "round_waiting" && strings.Contains(l.Message, "等待账号权限更新")
			}) {
				t.Errorf("无权限应等待，状态 %s，派发 %d 次，错误 %v", row.Status, starts.Load(), err)
			}
		}
		checkWait(e.svc)
		e.svc.Shutdown()
		next := NewService(e.store, e.svc.vault, e.memBus, core.ModeLive, a, nil)
		defer next.Shutdown()
		if _, err = next.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		checkWait(next)
		setGPUDenials(t, e, "acc-r1", nil, "ok", 0)
		time.Sleep(time.Minute)
		synctest.Wait()
		row, err := next.GetTask(t.Context(), task.ID)
		if err != nil || row.Status != "succeeded" || starts.Load() != 2 {
			t.Errorf("权限恢复后没能继续，状态 %s，派发 %d 次", row.Status, starts.Load())
		}
	})
}

func TestR46GPUUnknownAndSimulationDoNotBlock(t *testing.T) {
	for _, kind := range []string{"已过期", "未获取", "演练模式"} {
		t.Run(kind, func(t *testing.T) {
			var count atomic.Int32
			e := newRacerTestEnv(t, &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
				count.Add(1)
				return nil, colab.ErrNoCapacity
			}}, nil)
			status, age := "ok", time.Duration(0)
			switch kind {
			case "已过期":
				age = 25 * time.Hour
			case "未获取":
				status = "unavailable"
			case "演练模式":
				if _, err := e.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','2026-12-11')`); err != nil {
					t.Fatal(err)
				}
			}
			setGPUDenials(t, e, "acc-r1", []string{"G4"}, status, age)
			_, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"G4-Blackwell-96GB"}, MaxAttempts: 1, ExecuteSync: true}, "test")
			if err != nil || count.Load() != 1 {
				t.Fatalf("未知权限或演练模式被错误拦截 %v", err)
			}
		})
	}
}

func TestR46GPUCapacityHintResetsAfterPriorityChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &scriptedAllocator{}
		e := newRacerTestEnv(t, a, nil)
		setGPUDenials(t, e, "acc-r1", []string{"T4"}, "ok", 0)
		a.fn = func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			want := "H100"
			if req.AttemptIndex > 2 {
				want = "T4"
			}
			if !slices.Equal(req.GPUPriority, []string{want}) {
				t.Errorf("第%d轮实发档位不正确 %v", req.AttemptIndex, req.GPUPriority)
			}
			if req.AttemptIndex == 2 {
				data, _ := json.Marshal(map[string]any{"hardware_status": "ok", "hardware_checked_at": time.Now().UTC().Format(time.RFC3339Nano), "ineligible_gpus": []string{"H100"}})
				if _, err := e.store.SQL.Exec("UPDATE accounts SET colab_entitlements=? WHERE id='acc-r1'", string(data)); err != nil {
					t.Error(err)
				}
			}
			return nil, colab.ErrNoCapacity
		}
		got, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"H100", "T4"}, IntervalSeconds: 1, MaxAttempts: 5, ExecuteSync: true}, "test")
		if err != nil {
			t.Fatal(err)
		}
		var hints int
		for _, ev := range got.Logs {
			if ev.Type == "no_capacity_hint" {
				hints++
				if ev.Attempt != 5 || !strings.Contains(ev.Message, "T4") {
					t.Errorf("不同档位被累计为同一档位无库存，第 %d 轮过早提示", ev.Attempt)
				}
			}
		}
		if hints != 1 {
			t.Errorf("应只有一条容量提示，实际 %d", hints)
		}
	})
}

func TestR46GPUDispatchDoesNotRetireInFlightWinner(t *testing.T) {
	a := &scriptedAllocator{}
	e := newRacerTestEnv(t, a, nil)
	setGPUDenials(t, e, "acc-r1", []string{"H100"}, "ok", 0)
	a.fn = func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		if !slices.Equal(r.GPUPriority, []string{"T4"}) {
			t.Error("未按派发时的权限过滤")
		}
		data, _ := json.Marshal(map[string]any{"hardware_status": "ok", "hardware_checked_at": time.Now().UTC().Format(time.RFC3339Nano), "ineligible_gpus": []string{"T4"}})
		if _, err := e.store.SQL.Exec("UPDATE accounts SET colab_entitlements=? WHERE id='acc-r1'", string(data)); err != nil {
			t.Error(err)
		}
		return autoCard(r.AccountID, "belongs-to-task"), nil
	}
	got, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"H100", "T4"}, ExecuteSync: true, MaxAttempts: 1}, "test")
	if err != nil || got.Status != "succeeded" || len(a.releasedSnapshot()) > 0 {
		t.Fatalf("已达标的在途申请不应因权限更新被退回，状态 %s，错误 %v", got.Status, err)
	}
}

func TestR46GPUFilterLegacyFallback(t *testing.T) {
	a := &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		t.Errorf("无权旧档位被错误派发 %v", r.GPUPriority)
		return nil, colab.ErrNoCapacity
	}}
	e := newRacerTestEnv(t, a, nil)
	setGPUDenials(t, e, "acc-r1", []string{"G4", "T4", "H100"}, "ok", 0)
	for _, choice := range [][]string{{"NONE"}, {"UNKNOWN"}, {"", "H100"}} {
		if _, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: choice, ExecuteSync: true, MaxAttempts: 1}, "test"); !errors.Is(err, ErrInvalidRacerInput) {
			t.Errorf("无权回退档位应被拦截 %v", choice)
		}
	}
}
