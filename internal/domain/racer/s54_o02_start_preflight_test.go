package racer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func setupHeldCLIAccountForO02(t *testing.T) (*racerTestEnv, *atomic.Int32) {
	t.Helper()
	var reviewCalls atomic.Int32
	alloc := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	owner := core.HashToken("r1@example.test")
	alloc.read = func(ReviewRequest) (ReviewSnapshot, error) {
		reviewCalls.Add(1)
		return ReviewSnapshot{Kind: "cli", Owner: owner, Registered: []string{"ep-held"}}, nil
	}
	alloc.fn = func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		return autoCard(r.AccountID, "new-ep"), nil
	}
	env := newRacerTestEnv(t, alloc, nil)
	registerTestCLIAccount(t, env, "acc-r1")
	if _, err := env.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec(
		"UPDATE pool_nodes SET colab_endpoint='ep-held',account_owner_hash=?,created_at='2025-01-01',last_heartbeat_at='2025-01-01' WHERE id='held-gpu'",
		owner,
	); err != nil {
		t.Fatal(err)
	}
	return env, &reviewCalls
}

// TestS54O02ConflictRequestsSkipExternalCLIVacancyCheck 验证 O-02：
// 满载并发上限、3 秒防双击、同账号短窗防重与在途账号/全池冲突请求，
// 必须在锁外持卡 CLI 联网空置预检之前快速返回 409，做到 0 次外部 ReviewAllocation 查询。
func TestS54O02ConflictRequestsSkipExternalCLIVacancyCheck(t *testing.T) {
	t.Run("达到并发上限跳过外部空置查询", func(t *testing.T) {
		env, calls := setupHeldCLIAccountForO02(t)
		now := core.UTCNowISO()
		for i := 0; i < maxConcurrentRacerTasks; i++ {
			id := fmt.Sprintf("busy-task-%d", i)
			accJSON := fmt.Sprintf(`["other-acc-%d"]`, i)
			if _, err := env.store.SQL.Exec(
				`INSERT INTO racer_tasks(id,name,status,mode,account_ids_json,created_at,owner_heartbeat_at) VALUES(?,?, 'running','live',?,?,?)`,
				id, id, accJSON, now, now,
			); err != nil {
				t.Fatal(err)
			}
		}
		_, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 0,
		}, "test")
		if !errors.Is(err, ErrTaskConflict) || !strings.Contains(err.Error(), "并发上限") {
			t.Fatalf("期望返回并发上限 409，实际 err=%v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("满载冲突请求不应触发外部空置预检，实际调用 ReviewAllocation %d 次", calls.Load())
		}
	})

	t.Run("3秒内相同参数防双击跳过外部空置查询", func(t *testing.T) {
		env, calls := setupHeldCLIAccountForO02(t)
		req := StartRacerRequest{
			Name:        "防双击测试",
			AccountIDs:  []string{"acc-r1"},
			GPUPriority: []string{"T4-16GB"},
			MaxAttempts: 0,
		}
		normReq := req
		normReq.GPUPriority = acceptableGPUChoices(req.GPUPriority, req.MinVRAMGB)
		normReq.RegionProbeConcurrency = 3
		fp := buildRacerStartFingerprint("live", normReq, []string{}, 1)
		env.svc.mu.Lock()
		env.svc.recentStarts[fp] = time.Now()
		env.svc.mu.Unlock()

		_, err := env.svc.StartTask(t.Context(), req, "test")
		if !errors.Is(err, ErrTaskConflict) || !strings.Contains(err.Error(), "重复提交") {
			t.Fatalf("期望返回防双击 409，实际 err=%v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("3 秒内防双击请求不应触发外部空置预检，实际调用 ReviewAllocation %d 次", calls.Load())
		}
	})

	t.Run("3秒内同账号不同任务名短窗重复触发跳过外部空置查询", func(t *testing.T) {
		env, calls := setupHeldCLIAccountForO02(t)
		env.svc.mu.Lock()
		env.svc.recentAccountStarts["live|acc-r1"] = time.Now()
		env.svc.mu.Unlock()

		_, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name:        "换个名字重复点",
			AccountIDs:  []string{"acc-r1"},
			GPUPriority: []string{"T4-16GB"},
			MaxAttempts: 0,
		}, "test")
		if !errors.Is(err, ErrTaskConflict) || !strings.Contains(err.Error(), "重复触发") {
			t.Fatalf("期望返回同账号短窗防重 409，实际 err=%v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("同账号短窗重复触发不应调用外部空置预检，实际调用 ReviewAllocation %d 次", calls.Load())
		}
	})

	t.Run("同账号已有在途任务跳过外部空置查询", func(t *testing.T) {
		env, calls := setupHeldCLIAccountForO02(t)
		now := core.UTCNowISO()
		if _, err := env.store.SQL.Exec(
			`INSERT INTO racer_tasks(id,name,status,mode,account_ids_json,created_at,owner_heartbeat_at) VALUES('running-acc','在途','running','live','["acc-r1"]',?,?)`,
			now, now,
		); err != nil {
			t.Fatal(err)
		}
		_, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 0,
		}, "test")
		if !errors.Is(err, ErrTaskConflict) || !strings.Contains(err.Error(), "正在执行中") {
			t.Fatalf("期望返回在途账号冲突 409，实际 err=%v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("同账号在途冲突不应触发外部空置预检，实际调用 ReviewAllocation %d 次", calls.Load())
		}
	})

	t.Run("全池已有在途任务跳过外部空置查询", func(t *testing.T) {
		env, calls := setupHeldCLIAccountForO02(t)
		now := core.UTCNowISO()
		if _, err := env.store.SQL.Exec(
			`INSERT INTO racer_tasks(id,name,status,mode,account_ids_json,created_at,owner_heartbeat_at) VALUES('running-pool','全池在途','running','live','[]',?,?)`,
			now, now,
		); err != nil {
			t.Fatal(err)
		}
		_, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 0,
		}, "test")
		if !errors.Is(err, ErrTaskConflict) || !strings.Contains(err.Error(), "正在执行中") {
			t.Fatalf("期望返回全池在途冲突 409，实际 err=%v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("全池在途冲突不应触发外部空置预检，实际调用 ReviewAllocation %d 次", calls.Load())
		}
	})

	t.Run("无冲突时仍正常执行持卡CLI空置预检", func(t *testing.T) {
		env, calls := setupHeldCLIAccountForO02(t)
		got, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 0, ExecuteSync: true,
		}, "test")
		if err != nil || got.Status != "succeeded" {
			t.Fatalf("无冲突持卡 CLI 任务应正常完成，err=%v status=%s", err, got.Status)
		}
		if calls.Load() == 0 {
			t.Fatal("无冲突持卡 CLI 任务应正常执行空置预检")
		}
	})
}
