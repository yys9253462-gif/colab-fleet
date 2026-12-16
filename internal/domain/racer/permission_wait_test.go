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

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestR48GPUUnlimitedPermissionRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var creates, refreshes, slow atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "slow")
		setGPUDenials(t, e, "slow", []string{"T4"}, "ok", 0)
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.AccountID != "acc-r1" {
				t.Errorf("无权限账号被派发 %s", r.AccountID)
			}
			if creates.Add(1) == 1 {
				return nil, colab.ErrNoCapacity
			}
			return autoCard(r.AccountID, "restored"), nil
		}
		refresh := func(ctx context.Context, id string) error {
			switch id {
			case "slow":
				slow.Add(1)
				<-ctx.Done()
				return ctx.Err()
			case "acc-r1":
				if refreshes.Add(1) == 1 {
					return errors.New("临时同步故障")
				}
				_, err := e.store.SQL.ExecContext(ctx, "UPDATE accounts SET colab_entitlements='{}' WHERE id=?", id)
				return err
			default:
				t.Errorf("意外补查 %s", id)
				return nil
			}
		}
		e.svc.SetPermissionRefresh(refresh)
		row, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if slow.Load() != 0 {
			t.Error("有账号可派发时不应补查")
		}
		setGPUDenials(t, e, "acc-r1", []string{"T4"}, "ok", 0)
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		if creates.Load() != 1 || refreshes.Load() != 1 || slow.Load() != 1 {
			t.Errorf("进入等待应各补查一次，失败不能反复补查或放行。派发 %d，补查 %d、%d", creates.Load(), refreshes.Load(), slow.Load())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		task, err := e.svc.GetTask(t.Context(), row.ID)
		if err != nil || task.Status != "succeeded" || creates.Load() != 2 || refreshes.Load() != 2 {
			t.Errorf("等待 30 分钟补查恢复后应立即派发，不能被慢账号阻塞。状态 %s，派发 %d，补查 %d，错误 %v", task.Status, creates.Load(), refreshes.Load(), err)
		}
	})
}

func setMixedGPUBlocks(t *testing.T, e *racerTestEnv) {
	t.Helper()
	for _, id := range []string{"需授权号", "受限号", "冷却号"} {
		registerTestCLIAccount(t, e, id)
	}
	setGPUDenials(t, e, "受限号", []string{"H100"}, "ok", 0)
	if _, err := e.store.SQL.Exec(`UPDATE accounts SET cu_balance=0 WHERE id='acc-r1';
        UPDATE accounts SET status='expired' WHERE id='需授权号';
        UPDATE accounts SET cooldown_until='2099-01-01T00:00:00Z' WHERE id='冷却号'`); err != nil {
		t.Fatal(err)
	}
}

func checkMixedGPUReasons(t *testing.T, msg string) {
	t.Helper()
	for _, part := range []string{"「受限号」没有 H100 申请权限", "「需授权号」需重新授权", "「主力竞速号A」余额为 0 CU", "「冷却号」处于限流冷却"} {
		if !strings.Contains(msg, part) {
			t.Errorf("缺少账号原因 %q，实际 %s", part, msg)
		}
	}
	if strings.Contains(msg, "等待账号权限更新") || strings.Contains(msg, "均没有") || strings.Contains(msg, "example.") {
		t.Errorf("错误归因或暴露邮箱 %s", msg)
	}
}

func TestR48GPURejectedStartListsEachAccount(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	setMixedGPUBlocks(t, e)
	req := StartRacerRequest{GPUPriority: []string{"H100"}, ExecuteSync: true, MaxAttempts: 1}
	_, err := e.svc.StartTask(t.Context(), req, "test")
	if !errors.Is(err, ErrInvalidRacerInput) {
		t.Fatalf("应拒绝启动 %v", err)
	}
	checkMixedGPUReasons(t, err.Error())
	if _, err := e.store.SQL.Exec("DELETE FROM accounts WHERE id='冷却号'"); err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.StartTask(t.Context(), req, "test")
	if !errors.Is(err, ErrInvalidRacerInput) || !strings.Contains(err.Error(), "「需授权号」需重新授权") || !strings.Contains(err.Error(), "「主力竞速号A」余额为 0 CU") || !strings.Contains(err.Error(), "「受限号」没有 H100 申请权限") {
		t.Errorf("按账号解释权限、授权与余额 %v", err)
	}
}

func TestR48GPUWaitAndHourlyAlertListEachAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var calls atomic.Int32
		a.fn = func(context.Context, AllocateRequest) (*AllocateResult, error) {
			calls.Add(1)
			return nil, colab.ErrNoCapacity
		}
		row, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"H100"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		setMixedGPUBlocks(t, e)
		time.Sleep(66 * time.Minute)
		synctest.Wait()
		task, err := e.svc.GetTask(t.Context(), row.ID)
		if err != nil {
			t.Fatal(err)
		}
		var waits, alerts int
		for _, ev := range task.Logs {
			switch ev.Type {
			case "round_waiting":
				waits++
				checkMixedGPUReasons(t, ev.Message)
			case "racer_wait_alert":
				alerts++
				checkMixedGPUReasons(t, ev.Message)
			}
		}
		if waits == 0 || alerts != 2 || calls.Load() != 1 {
			t.Errorf("等待 %d，66 分钟共 %d 条告警，派发 %d 次", waits, alerts, calls.Load())
		}
	})
}

func TestR48GPUWaitKeepsRuntimeAuthReason(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "受限号")
		setGPUDenials(t, e, "受限号", []string{"H100"}, "ok", 0)
		a.fn = func(context.Context, AllocateRequest) (*AllocateResult, error) { return nil, colab.ErrAuth }
		row, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"H100"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		task, err := e.svc.GetTask(t.Context(), row.ID)
		if err != nil || !slices.ContainsFunc(task.Logs, func(ev RacerLogEntry) bool {
			return ev.Type == "round_waiting" && strings.Contains(ev.Message, "「受限号」没有 H100 申请权限") && strings.Contains(ev.Message, "「主力竞速号A」需重新授权")
		}) {
			t.Errorf("不能把需要重新授权的账号误报为普通冷却或无权限 %v", err)
		}
	})
}

func TestR48GPUStopCancelsRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var creates, refreshes atomic.Int32
		var canceled atomic.Bool
		a.fn = func(context.Context, AllocateRequest) (*AllocateResult, error) {
			creates.Add(1)
			return nil, colab.ErrNoCapacity
		}
		e.svc.SetPermissionRefresh(func(ctx context.Context, id string) error {
			refreshes.Add(1)
			<-ctx.Done()
			canceled.Store(errors.Is(ctx.Err(), context.Canceled))
			return ctx.Err()
		})
		row, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"H100"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		setGPUDenials(t, e, "acc-r1", []string{"H100"}, "ok", 0)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if _, err = e.svc.StopTask(t.Context(), row.ID, "test"); err != nil {
			t.Fatal(err)
		}
		e.svc.tasksWG.Wait()
		if !canceled.Load() || creates.Load() != 1 || refreshes.Load() != 1 {
			t.Fatalf("停止任务应取消补查并停止派发。补查 %d 次，取消 %v，派发 %d 次", refreshes.Load(), canceled.Load(), creates.Load())
		}
	})
}
