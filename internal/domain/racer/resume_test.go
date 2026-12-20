package racer

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestUnlimitedRaceRecoveryRetainsIdentity(t *testing.T) {
	for _, cluster := range []bool{false, true} {
		name := "单机重启"
		if cluster {
			name = "集群接管"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				issued := make(chan AllocateRequest, 1)
				alloc := &scriptedAllocator{fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
					select {
					case issued <- req:
					case <-ctx.Done():
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}}
				env := newRacerTestEnv(t, alloc, nil)
				env.svc.mode = "simulation"
				ctx := t.Context()
				_, err := env.store.SQL.Exec(`INSERT INTO racer_tasks (id,name,status,mode,max_attempts,zero_cu_t4,owner_heartbeat_at,created_at,account_ids_json,gpu_priority_json,min_vram_gb,logs_json)
 VALUES('resume','恢复测试','running','simulation',0,0,'2026-01-01','2026-01-01','["acc-r1"]','["L4-24GB"]',22,'[{"message":"之前记录","type":"before_restart"}]'),
 ('manual','手动停止','cancelled','simulation',0,0,'2026-01-01','2026-01-01','[]','[]',0,'[]'),
 ('zero','零余额','running','simulation',0,1,'2026-01-01','2026-01-01','[]','[]',0,'[]'),
 ('limited','有上限','running','simulation',1,0,'2026-01-01','2026-01-01','[]','[]',0,'[]')`)
				if err != nil {
					t.Fatal(err)
				}
				if cluster {
					err = env.svc.recoverStaleOwners(ctx, time.Now())
				} else {
					_, err = env.svc.RecoverInterruptedTasks(ctx)
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, id := range []string{"manual", "zero", "limited"} {
					got, err := env.svc.GetTask(ctx, id)
					if err != nil || got.Status != "cancelled" || got.FinishedAt == nil {
						t.Fatalf("不应恢复 %s，状态 %s，错误 %v", id, got.Status, err)
					}
				}
				got, err := env.svc.GetTask(ctx, "resume")
				if err != nil || !isActiveTaskStatus(got.Status) {
					t.Fatalf("不限轮数任务被终止，状态 %s 错误 %v", got.Status, err)
				}
				select {
				case req := <-issued:
					if req.AccountID != "acc-r1" || req.MinVRAMGB != 22 || len(req.GPUPriority) != 1 || req.GPUPriority[0] != "L4-24GB" {
						t.Fatal("未按原参数续跑")
					}
				case <-time.After(2 * time.Minute):
					t.Fatal("未恢复派发")
				}
				if _, err := env.svc.StopTask(ctx, "resume", "test"); err != nil {
					t.Fatal(err)
				}
				waitRaceDrain(t, env.svc, "resume")
				if _, err := env.svc.RecoverInterruptedTasks(ctx); err != nil {
					t.Fatal(err)
				}
				final, err := env.svc.GetTask(ctx, "resume")
				if err != nil || final.Status != "cancelled" || !hasDrainEvent(final.Logs, "before_restart") {
					t.Fatalf("手动停止后重启状态错误或历史缺失 %s %v", final.Status, err)
				}
			})
		})
	}
}

func TestStandaloneOwnerHeartbeatOutageDoesNotCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,max_attempts,owner_id,owner_heartbeat_at,created_at) VALUES('outage','test','running','live',0,?,'initial','2026-01-01');
 CREATE TRIGGER block_heartbeat BEFORE UPDATE OF owner_heartbeat_at ON racer_tasks BEGIN SELECT RAISE(FAIL,'busy fixture'); END;`, env.svc.eventSource); err != nil {
			t.Fatal(err)
		}
		var cancelled atomic.Bool
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go env.svc.watchOwner(ctx, "outage", func() { cancelled.Store(true) })
		synctest.Wait()
		time.Sleep(staleOwnerLimit)
		synctest.Wait()
		if cancelled.Load() {
			t.Error("单机心跳写库故障超过半个回收窗口，任务被错误取消")
		}
		if _, err := env.store.SQL.Exec("DROP TRIGGER block_heartbeat"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(ownerHeartbeatInterval + time.Second)
		synctest.Wait()
		var beat string
		if err := env.store.Reader().QueryRow("SELECT owner_heartbeat_at FROM racer_tasks WHERE id='outage'").Scan(&beat); err != nil || beat == "initial" {
			t.Errorf("数据库恢复后未续租 %v", err)
		}
	})
}

func TestUpgradeSuspendsAfterDrainAndRestoresOriginalID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		finish := make(chan struct{})
		alloc := &scriptedAllocator{fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
			n := calls.Add(1)
			<-ctx.Done()
			if n == 1 {
				<-finish
			}
			return nil, ctx.Err()
		}}
		env := newRacerTestEnv(t, alloc, nil)
		env.svc.mode = "simulation"
		ctx := t.Context()
		task, err := env.svc.StartTask(ctx, StartRacerRequest{Name: "升级测试", AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, AutoLockHolder: "tester", MultiRegionEnabled: true, RegionCodes: []string{"US"}, RegionProbeConcurrency: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if calls.Load() != 1 {
			t.Fatal("首个申请未派发")
		}
		until := time.Now().Add(5 * time.Minute).Unix()
		if _, err := env.store.SQL.Exec("UPDATE racer_tasks SET suspend_requested=? WHERE id=?", until, task.ID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(4 * time.Second)
		synctest.Wait()
		var owner string
		if err := env.store.Reader().QueryRow("SELECT owner_id FROM racer_tasks WHERE id=?", task.ID).Scan(&owner); err != nil || owner == "" {
			t.Fatalf("收尾前交出了所有权 %v", err)
		}
		close(finish)
		synctest.Wait()
		env.svc.tasksWG.Wait()
		status, err := env.svc.GetTask(ctx, task.ID)
		if err != nil || status.Status != "queued" || status.FinishedAt != nil || !hasDrainEvent(status.Logs, "task_suspended") {
			t.Fatalf("未确认挂起 %v %s", err, status.Status)
		}
		peer := NewService(env.store, nil, env.memBus, "simulation", alloc, nil)
		defer peer.Shutdown()
		if n, err := peer.resumeAvailable(ctx, false); err != nil || n != 0 {
			t.Fatalf("升级中被接管 %d %v", n, err)
		}
		if _, err := env.svc.StartTask(ctx, StartRacerRequest{Name: "禁止插队", MaxAttempts: 1}, "test"); err == nil {
			t.Fatal("升级前允许插入新任务")
		}
		if n, err := peer.RecoverInterruptedTasks(ctx); err != nil || n != 0 {
			t.Fatalf("新版验证完成前提前恢复 %d %v", n, err)
		}
		if _, err := env.store.SQL.Exec("UPDATE racer_tasks SET suspend_requested=-1 WHERE id=?", task.ID); err != nil {
			t.Fatal(err)
		}
		if n, err := peer.RecoverInterruptedTasks(ctx); err != nil || n != 1 {
			t.Fatalf("升级重启没有恢复 %d %v", n, err)
		}
		synctest.Wait()
		time.Sleep(65 * time.Second)
		synctest.Wait()
		if calls.Load() != 2 {
			t.Fatalf("应继续原申请，实际次数 %d", calls.Load())
		}
		peer.Shutdown()
		next, err := env.svc.GetTask(ctx, task.ID)
		if err != nil || next.Status != "queued" || next.FinishedAt != nil {
			t.Fatalf("服务重启遗失进行中任务 %v %s", err, next.Status)
		}
		if _, err := env.svc.StopTask(ctx, task.ID, "test"); err != nil {
			t.Fatal(err)
		}
		if n, err := env.svc.RecoverInterruptedTasks(ctx); err != nil || n != 0 {
			t.Fatalf("已手动停止仍被恢复 %d %v", n, err)
		}
		stopped, err := env.svc.GetTask(ctx, task.ID)
		if err != nil || stopped.Status != "cancelled" || stopped.FinishedAt == nil {
			t.Fatalf("停止挂起任务没有写入终态 %v", err)
		}
	})
}

func TestExpiredUpgradeAndStaleOwnershipCannotDoubleDispatch(t *testing.T) {
	var calls atomic.Int32
	alloc := &scriptedAllocator{fn: func(ctx context.Context, _ AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	env := newRacerTestEnv(t, alloc, nil)
	env.svc.mode = "simulation"
	peer := NewService(env.store, nil, env.memBus, "simulation", alloc, nil)
	defer peer.Shutdown()
	ctx := t.Context()
	const id = "expired"
	until := time.Now().Add(-time.Minute).Unix()
	if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,max_attempts,created_at,suspend_requested,auto_lock_holder) VALUES('expired','test','queued','simulation',0,'2026-01-01',?,'original')`, until); err != nil {
		t.Fatal(err)
	}
	if n, err := env.svc.resumeAvailable(ctx, false); n != 1 || err != nil {
		t.Fatalf("更新失败后未自动恢复 %d, %v", n, err)
	}
	if ok, err := peer.resumeTask(ctx, id, "", "", until); err != nil || ok {
		t.Fatalf("旧快照重复接管 %t %v", ok, err)
	}
	if n, err := peer.touchOwnerHeartbeat(ctx, id); n != 0 || err != nil {
		t.Fatal("旧执行者继续续租")
	}
	var owner string
	if err := env.store.Reader().QueryRow("SELECT owner_id FROM racer_tasks WHERE id=?", id).Scan(&owner); err != nil || owner != env.svc.eventSource {
		t.Fatalf("执行者不符 %v", err)
	}
	if _, err := env.svc.StopTask(ctx, id, "test"); err != nil {
		t.Fatal(err)
	}
	waitRaceDrain(t, env.svc, id)
	if calls.Load() > 1 {
		t.Error("失效执行者重新派发")
	}
}

func TestClusterHeartbeatFailureStillYieldsToPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		env.svc.clustered = true
		if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,max_attempts,owner_id,owner_heartbeat_at,created_at) VALUES('cluster','test','running','live',0,'other','initial','2026-01-01');
  CREATE TRIGGER busy BEFORE UPDATE OF owner_heartbeat_at ON racer_tasks BEGIN SELECT RAISE(FAIL,'busy fixture'); END;`); err != nil {
			t.Fatal(err)
		}
		if n, err := env.svc.resumeAvailable(t.Context(), false); err != nil || n != 0 {
			t.Fatalf("活跃任务误接管 %v %d", err, n)
		}
		if _, err := env.store.SQL.Exec("UPDATE racer_tasks SET owner_id=? WHERE id='cluster'", env.svc.eventSource); err != nil {
			t.Fatal(err)
		}
		var cancelled atomic.Bool
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go env.svc.watchOwner(ctx, "cluster", func() { cancelled.Store(true) })
		synctest.Wait()
		time.Sleep(staleOwnerLimit)
		synctest.Wait()
		if !cancelled.Load() {
			t.Error("多实例连续写失败未及时交出执行权")
		}
	})
}
