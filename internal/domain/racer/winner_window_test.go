package racer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestR44StoppedWinnerAfterLongShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id, starts, checks := stopWithWinner(t)
		e.svc.shutdownBaseWait = 150 * time.Millisecond
		e.svc.Shutdown()
		e.svc.tasksWG.Wait()
		if _, err := e.store.SQL.Exec("DROP TRIGGER block_winner"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(40 * time.Minute)
		n := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		defer n.Shutdown()
		if _, err := n.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if checks.Load() == 0 {
			t.Error("停机时长被误计为补登记耗时，未重新查询胜卡")
		}
		verifyStoppedWinner(t, e, id, a, starts)
	})
}

func TestR44A100AfterLongShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var creates, checks atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if creates.Add(1) > 1 {
				return nil, colab.ErrNoCapacity
			}
			if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "a100", Endpoint: "original", Accelerator: "A100"}); err != nil {
				t.Error(err)
			}
			return nil, colab.ErrRuntimeCleanupUnconfirmed
		}
		a.read = func(r ReviewRequest) (ReviewSnapshot, error) {
			snap := ReviewSnapshot{Kind: "cli", Owner: "same"}
			if len(r.Claims) == 0 {
				return snap, nil
			}
			card := autoCard(r.AccountID, "original")
			card.GPUType = "A100"
			card.VerifiedVRAMGB = 0
			if checks.Add(1) < 3 {
				card.MeasurementDeferred = true
			} else {
				card.GPUType = "A100-80GB"
				card.VerifiedVRAMGB = 79.1
			}
			snap.Endpoints = []string{"original"}
			snap.Owned = []*AllocateResult{card}
			return snap, nil
		}
		row, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"A100-80GB"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(33 * time.Second)
		synctest.Wait()
		if checks.Load() != 1 {
			t.Fatalf("未在第一次延期后停机 %d", checks.Load())
		}
		e.svc.Shutdown()
		e.svc.tasksWG.Wait()
		time.Sleep(15 * time.Minute)
		next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		defer next.Shutdown()
		if _, err = next.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(80 * time.Second)
		synctest.Wait()
		got, err := next.GetTask(t.Context(), row.ID)
		if err != nil || got.Status != "succeeded" || checks.Load() < 3 || len(a.releasedSnapshot()) != 0 || creates.Load() != 1 {
			t.Errorf("应重测原卡而未重测，状态 %s，复核 %d，退卡 %d，申请 %d，错误 %v", got.Status, checks.Load(), len(a.releasedSnapshot()), creates.Load(), err)
		}
		var restored int
		if err := e.store.Reader().QueryRow("SELECT count(*) FROM pool_nodes WHERE colab_endpoint='original' AND status='running' AND gpu_type='A100-80GB' AND vram_total_gb=79.1").Scan(&restored); err != nil || restored != 1 {
			t.Error("未保留实测通过的原显卡")
		}
		_, _ = next.StopTask(t.Context(), row.ID, "test")
	})
}

// 保险箱配置错误不会自愈。退卡后必须暂停派发，不能反复抢到、退掉；配置恢复后自动继续。
func TestR44DeterministicConfigurationFailureReturnsWinner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		e.svc.encryptTokenFn = func(string) (string, error) { return "", errors.New("测试保险箱配置缺失") }
		var starts atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			n := starts.Add(1)
			if len(a.releasedSnapshot()) != int(n-1) {
				t.Error("重复申请早于确认退卡")
			}
			v := autoCard(r.AccountID, fmt.Sprintf("card-%d", n))
			v.ProxyToken = "placeholder"
			return v, nil
		}
		row, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = e.svc.StopTask(t.Context(), row.ID, "test"); e.svc.tasksWG.Wait() }()
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		released := a.releasedSnapshot()
		if starts.Load() != 1 || len(released) != 1 || !released[0].EnforceDoubleCheck || released[0].ColabEndpoint != "card-1" {
			t.Fatalf("保险箱故障期间应只申请 1 次并双查退卡，实际申请 %d 次、退卡 %d 次", starts.Load(), len(released))
		}
		got, err := e.svc.GetTask(t.Context(), row.ID)
		if err != nil {
			t.Fatal(err)
		}
		waiting := false
		for _, l := range got.Logs {
			if l.Type == "racer_wait_alert" && strings.Contains(l.Message, "保险箱") {
				waiting = true
			}
		}
		if !waiting || got.Status != "running" {
			t.Errorf("应以运行中等待人工处理并告警，状态 %s，告警 %v", got.Status, waiting)
		}
		e.svc.mu.Lock()
		e.svc.encryptTokenFn = func(p string) (string, error) { return "enc:" + p, nil }
		e.svc.mu.Unlock()
		time.Sleep(6 * time.Minute)
		synctest.Wait()
		got, err = e.svc.GetTask(t.Context(), row.ID)
		if err != nil || got.Status != "succeeded" || starts.Load() != 2 {
			t.Errorf("配置恢复后应自动继续并成功，状态 %s，申请 %d，错误 %v", got.Status, starts.Load(), err)
		}
	})
}

func TestR44ActiveRecoveryTimeoutKeepsOtherAccounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id := stoppedCheckpoint(t)
		registerTestCLIAccount(t, e, "acc-r2")
		if _, err := e.store.SQL.Exec(`UPDATE racer_tasks SET status='running',account_ids_json='["acc-r1","acc-r2"]' WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		var starts atomic.Int32
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if q.AccountID == "acc-r1" {
				return ReviewSnapshot{}, errors.New("上游长时间失联")
			}
			return ReviewSnapshot{Kind: "cli", Owner: "other"}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.AccountID != "acc-r2" {
				t.Error("未确认原胜卡已停止，不允许向原账号再次申请")
			}
			starts.Add(1)
			return autoCard(r.AccountID, "next"), nil
		}
		next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		defer next.Shutdown()
		if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(31 * time.Minute)
		synctest.Wait()
		got, err := next.GetTask(t.Context(), id)
		if err != nil || got.Status != "succeeded" || got.WinnerAccountID == nil || *got.WinnerAccountID != "acc-r2" || len(a.releasedSnapshot()) != 0 || starts.Load() != 1 {
			t.Errorf("补登记期限不能取消整个任务，状态 %s，新申请 %d，错误 %v", got.Status, starts.Load(), err)
		}
		var n int
		if err := e.store.Reader().QueryRow("SELECT count(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource=?", id).Scan(&n); err != nil || n != 1 {
			t.Error("应保留原胜卡人工核对记录")
		}
		_, _ = next.StopTask(t.Context(), id, "test")
	})
}

func TestR44ReleaseProtectionEndsWithOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		done := make(chan struct{})
		_, e, id, _, _ := stopWithWinnerHook(t, func(ReleaseRequest) (bool, error) { <-done; return false, errors.New("上游未回执") })
		time.Sleep(9 * time.Second)
		synctest.Wait()
		url := "/api/racer/tasks/" + id + "/abandon-winner"
		if res := e.doJSON(t, "POST", url, nil, true); res.Code != 409 {
			t.Errorf("退卡进行中必须阻止放弃，实际 %d", res.Code)
		}
		close(done)
		synctest.Wait()
		if res := e.doJSON(t, "POST", url, nil, true); res.Code != 200 {
			t.Errorf("退卡操作结束仍被固定时限拦截，HTTP %d", res.Code)
		}
	})
}

func TestR44AbandonPreservesSuspension(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, e, id := stoppedCheckpoint(t)
		if _, err := e.store.SQL.Exec("UPDATE racer_tasks SET suspend_requested=1923456789 WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
		if res := e.doJSON(t, "POST", "/api/racer/tasks/"+id+"/abandon-winner", nil, true); res.Code != 200 {
			t.Fatalf("放弃失败 HTTP %d", res.Code)
		}
		var lease int64
		var raw string
		if err := e.store.Reader().QueryRow("SELECT suspend_requested,review_json FROM racer_tasks WHERE id=?", id).Scan(&lease, &raw); err != nil || lease != 1923456789 || strings.Contains(raw, `"Owned":{`) {
			t.Errorf("手动放弃破坏原挂起请求，实际 %d，错误 %v", lease, err)
		}
	})
}

func TestR44LongReleaseExcludesManualAction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		done := make(chan struct{})
		a, e, id, _, _ := stopWithWinnerHook(t, func(ReleaseRequest) (bool, error) { <-done; return true, nil })
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		got := e.doJSON(t, "POST", "/api/racer/tasks/"+id+"/abandon-winner", nil, true)
		close(done)
		synctest.Wait()
		if got.Code != 409 || len(a.releasedSnapshot()) != 1 {
			t.Errorf("退卡尚未结束却已允许手动放弃，HTTP %d", got.Code)
		}
	})
}

func TestR44InterruptedReleaseReclaimsOwnership(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id := stoppedCheckpoint(t)
		if _, err := e.store.SQL.Exec(`UPDATE racer_tasks SET review_json=REPLACE(review_json,'"Owned":{','"Owned":{"Releasing":true,') WHERE id=?`, id); err != nil {
			t.Fatal(err)
		}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{}, errors.New("暂时无法联系上游")
		}
		next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		defer next.Shutdown()
		if n, err := next.RecoverInterruptedTasks(t.Context()); err != nil || n != 1 {
			t.Fatalf("接管数 %d 错误 %v", n, err)
		}
		synctest.Wait()
		if res := e.doJSON(t, "POST", "/api/racer/tasks/"+id+"/abandon-winner", nil, true); res.Code != 200 {
			t.Errorf("接管后旧退卡操作仍阻止人工核对，HTTP %d", res.Code)
		}
		assertRecoveryDone(t, e, id, a, true)
	})
}

func TestR44ExpiredWinnerQuarantineAcrossRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id := stoppedCheckpoint(t)
		if _, err := e.store.SQL.Exec("UPDATE racer_tasks SET status='running' WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
		var starts atomic.Int32
		var phase atomic.Int32
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			snap := ReviewSnapshot{Kind: "cli", Owner: "account-fingerprint"}
			if phase.Load() == 0 {
				return snap, errors.New("上游失联")
			}
			if phase.Load() == 1 {
				snap.Endpoints = []string{"winner-endpoint"}
				if len(q.Claims) > 0 {
					t.Error("不允许重新认领原胜卡")
				}
			}
			return snap, nil
		}
		a.fn = func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
			if phase.Load() != 2 {
				t.Error("超时后对仍在计费的账号重复申请")
			}
			starts.Add(1)
			return autoCard(r.AccountID, "new"), nil
		}
		restart := func() *Service {
			n := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
			if _, err := n.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			return n
		}
		n := restart()
		time.Sleep(31 * time.Minute)
		synctest.Wait()
		item, err := n.GetTask(t.Context(), id)
		if err != nil || !isActiveTaskStatus(item.Status) || item.FinishedAt != nil || item.PendingWinner {
			t.Errorf("超时应只结束胜卡而保留任务，实际 %s", item.Status)
		}
		n.Shutdown()
		n.tasksWG.Wait()
		phase.Store(1)
		n = restart()
		defer n.Shutdown()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if starts.Load() != 0 {
			t.Error("重启后误放行")
		}
		phase.Store(2)
		time.Sleep(80 * time.Second)
		synctest.Wait()
		if starts.Load() != 0 {
			t.Error("不足三轮就放行")
		}
		time.Sleep(50 * time.Second)
		synctest.Wait()
		got, err := n.GetTask(t.Context(), id)
		if err != nil || got.Status != "succeeded" || starts.Load() != 1 || len(a.releasedSnapshot()) != 0 {
			t.Errorf("复核通过后未恢复，状态 %s，申请 %d，退卡 %d", got.Status, starts.Load(), len(a.releasedSnapshot()))
		}
		_, _ = n.StopTask(t.Context(), id, "test")
	})
}

func TestR44InactiveModeRetainsActiveTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id := stoppedCheckpoint(t)
		if _, err := e.store.SQL.Exec("UPDATE racer_tasks SET status='running' WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) {
			t.Error("非当前模式不得接触云端")
			return ReviewSnapshot{}, nil
		}
		off := NewService(e.store, e.svc.vault, e.memBus, "simulation", a, nil)
		defer off.Shutdown()
		time.Sleep(40 * time.Minute)
		if _, err := off.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		got, err := off.GetTask(t.Context(), id)
		if err != nil || got.Status != "queued" || got.PendingWinner || got.FinishedAt != nil {
			t.Errorf("旧模式超时胜卡不应取消任务，实际 %s", got.Status)
		}
		var owner string
		if err := e.store.Reader().QueryRow("SELECT owner_id FROM racer_tasks WHERE id=?", id).Scan(&owner); err != nil || owner != "" {
			t.Error("未将旧模式任务移交给恢复流程")
		}
	})
}
