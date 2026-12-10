// 本文件对单账号 20 路并发抢卡实施竞态压测，强断言仅 1 路成功落库、其余 19 路全部被 409 拦截，并验证停机后立即可重开。
package racer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestR5SingleAccount20WayConcurrentStartTaskAtomicMutex(t *testing.T) {
	gate := make(chan struct{})
	alloc := &scriptedAllocator{
		fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-gate:
				return nil, errors.New("测试结束释放协程")
			}
		},
	}
	regProv := &fakeMultiRegionProvider{
		slots: []RegionExitSlot{
			{RegionCode: "US", RegionLabel: "美国", IsDirect: false},
		},
	}
	env := newRacerTestEnv(t, alloc, regProv)
	t.Cleanup(func() { close(gate) })

	// 20 路并发使用不同任务名同时针对同一账号 acc-r1 发起 StartTask（绕开普通同参防双击，直击临界区竞态）。
	const workers = 20
	startBarrier := make(chan struct{})
	var wg sync.WaitGroup
	var okCount atomic.Int32
	var conflictCount atomic.Int32
	var otherErrMu sync.Mutex
	var otherErrs []error
	var winnerTaskID string
	var winnerMu sync.Mutex

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startBarrier
			task, err := env.svc.StartTask(context.Background(), StartRacerRequest{
				Name:                   fmt.Sprintf("并发压测任务-%02d", idx),
				AccountIDs:             []string{"acc-r1"},
				GPUPriority:            []string{"T4"},
				RegionCodes:            []string{"US"},
				RegionProbeConcurrency: 1,
				MaxAttempts:            1,
				IntervalSeconds:        30,
			}, "stress-tester")
			if err == nil {
				okCount.Add(1)
				winnerMu.Lock()
				winnerTaskID = task.ID
				winnerMu.Unlock()
				return
			}
			if errors.Is(err, ErrTaskConflict) {
				conflictCount.Add(1)
				return
			}
			otherErrMu.Lock()
			otherErrs = append(otherErrs, err)
			otherErrMu.Unlock()
		}(i)
	}

	close(startBarrier)
	wg.Wait()

	if len(otherErrs) > 0 {
		t.Fatalf("并发发起抢卡出现非预期错误（共 %d 个）: %v", len(otherErrs), otherErrs[0])
	}
	if okCount.Load() != 1 || conflictCount.Load() != workers-1 {
		t.Fatalf("20 路同账号并发抢卡必须严格仅 1 路成功且 19 路返 ErrTaskConflict(409)，实际 成功=%d 冲突=%d", okCount.Load(), conflictCount.Load())
	}

	var totalRows int
	if err := env.store.SQL.QueryRowContext(context.Background(), `SELECT COUNT(1) FROM racer_tasks`).Scan(&totalRows); err != nil {
		t.Fatalf("查询 racer_tasks 行数失败: %v", err)
	}
	if totalRows != 1 {
		t.Fatalf("库中应仅落盘 1 条抢卡任务，实际发现 %d 条（存在并发竞态穿透）", totalRows)
	}

	// 停止唯一成功任务后，应立刻清理 recentAccountStarts 短窗记录，允许管理员马上重启同一账号。
	if _, err := env.svc.StopTask(context.Background(), winnerTaskID, "stress-tester"); err != nil {
		t.Fatalf("停止任务 %s 失败: %v", winnerTaskID, err)
	}
	time.Sleep(30 * time.Millisecond)

	restarted, err := env.svc.StartTask(context.Background(), StartRacerRequest{
		Name:                   "停机后立即重开任务",
		AccountIDs:             []string{"acc-r1"},
		GPUPriority:            []string{"T4"},
		RegionCodes:            []string{"US"},
		RegionProbeConcurrency: 1,
		MaxAttempts:            1,
		IntervalSeconds:        30,
	}, "stress-tester")
	if err != nil {
		t.Fatalf("手工停止任务后立即同账号重启不应被短窗误拦截，实际报错: %v", err)
	}
	_, _ = env.svc.StopTask(context.Background(), restarted.ID, "stress-tester")
}
