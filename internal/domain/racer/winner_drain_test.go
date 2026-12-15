package racer

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// 每个断点只使用独立 SQLite 和内存分配器。不会创建或释放云端实例。
func TestR41WinnerSurvivesSuspendOrStop(t *testing.T) {
	for _, kind := range []string{"入池重试期间挂起", "入池重试期间手停", "已发申请在挂起后返回", "已发申请在手停后返回", "核对入池时读库异常且手停"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				late := strings.HasPrefix(kind, "已发")
				probe := strings.HasPrefix(kind, "核对")
				gate := make(chan struct{})
				var calls atomic.Int32
				alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
					calls.Add(1)
					if late {
						<-gate
					}
					return autoCard(req.AccountID, "winner"), nil
				}}
				env := newRacerTestEnv(t, alloc, nil)
				if !late {
					if _, err := env.store.SQL.Exec("CREATE TRIGGER defer_winner BEFORE INSERT ON pool_nodes BEGIN SELECT RAISE(ABORT,'winner fixture'); END"); err != nil {
						t.Fatal(err)
					}
				}
				var outage *r41ReadOutage
				if probe {
					outage = r41InstallReadOutage(t, env, "COALESCE(winner_node_id")
					outage.active.Store(true)
				}
				task, err := env.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}}, "test")
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if probe {
					time.Sleep(3200 * time.Millisecond)
					synctest.Wait()
					if outage.failures.Load() == 0 {
						t.Fatal("未到达核对胜卡状态窗口")
					}
				}
				if strings.Contains(kind, "挂起") {
					if _, err := env.store.SQL.Exec("UPDATE racer_tasks SET suspend_requested=? WHERE id=?", time.Now().Add(5*time.Minute).Unix(), task.ID); err != nil {
						t.Fatal(err)
					}
				} else {
					if _, err := env.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
						t.Fatal(err)
					}
				}
				if probe {
					outage.active.Store(false)
				}
				if !late {
					if kind == "入池重试期间挂起" {
						time.Sleep(2200 * time.Millisecond)
						synctest.Wait()
					}
					if _, err := env.store.SQL.Exec("DROP TRIGGER defer_winner"); err != nil {
						t.Fatal(err)
					}
				}
				if late {
					time.Sleep(3 * time.Second)
					synctest.Wait()
					close(gate)
				}
				time.Sleep(10 * time.Second)
				synctest.Wait()
				got, err := env.svc.GetTask(t.Context(), task.ID)
				if err != nil {
					t.Fatal(err)
				}
				var count int
				if err := env.store.Reader().QueryRow("SELECT count(*) FROM pool_nodes WHERE status='running' AND colab_endpoint='winner'").Scan(&count); err != nil {
					t.Fatal(err)
				}
				released := len(alloc.releasedSnapshot())
				if got.Status != "succeeded" || got.WinnerNodeID == nil || got.FinishedAt == nil || count != 1 || released != 0 || calls.Load() != 1 {
					t.Fatalf("达标卡应且只应入池一次，状态 %s，申请 %d，入池 %d，释放 %d", got.Status, calls.Load(), count, released)
				}
			})
		})
	}
}

// 旧控制面怀疑失联时应立刻停止派发，但在途申请仍须持续续租。
func TestR41ClusterRenewsWhileDrainingLateWinner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		gate := make(chan struct{})
		alloc := &scriptedAllocator{fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
			calls.Add(1)
			<-ctx.Done()
			<-gate
			return autoCard(req.AccountID, "late"), nil
		}}
		env := newRacerTestEnv(t, alloc, nil)
		env.svc.clustered = true
		peer := NewService(env.store, nil, env.memBus, "live", nil, nil)
		peer.clustered = true
		defer peer.Shutdown()
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if _, err := env.store.SQL.Exec("CREATE TRIGGER temporary_outage BEFORE UPDATE OF owner_heartbeat_at ON racer_tasks BEGIN SELECT RAISE(ABORT,'temporary failure'); END"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3*time.Minute + 10*time.Second)
		synctest.Wait()
		if _, err := env.store.SQL.Exec("DROP TRIGGER temporary_outage"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if err := peer.recoverStaleOwners(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		var owner string
		if err := env.store.Reader().QueryRow("SELECT owner_id FROM racer_tasks WHERE id=?", task.ID).Scan(&owner); err != nil {
			t.Fatal(err)
		}
		if owner != env.svc.eventSource {
			t.Error("仍在等待在途回执，另一实例错误接管")
		}
		close(gate)
		synctest.Wait()
		got, err := env.svc.GetTask(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "succeeded" || len(alloc.releasedSnapshot()) != 0 || calls.Load() != 1 {
			t.Errorf("旧实例不应释放已确认的卡，状态 %s，申请 %d，释放 %d", got.Status, calls.Load(), len(alloc.releasedSnapshot()))
		}
	})
}

func TestR41LostOwnerNeverReleasesPeerWinner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			<-ctx.Done()
			<-gate
			return autoCard(r.AccountID, "peer-winner"), nil
		}}
		env := newRacerTestEnv(t, alloc, nil)
		env.svc.clustered = true
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if _, err := env.store.SQL.Exec("UPDATE racer_tasks SET owner_id='replacement',status='succeeded',winner_node_id='peer-node',finished_at='2026-01-01T00:00:00Z' WHERE id=?", task.ID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		close(gate)
		synctest.Wait()
		got, err := env.svc.GetTask(t.Context(), task.ID)
		if err != nil || got.WinnerNodeID == nil || *got.WinnerNodeID != "peer-node" || len(alloc.releasedSnapshot()) != 0 {
			t.Fatalf("接管后的原执行者不应处置胜卡，释放 %d 次，错误 %v", len(alloc.releasedSnapshot()), err)
		}
	})
}

func TestR41RemoteStopInterruptsFiveMinuteWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var env *racerTestEnv
		alloc := &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
			_, err := env.store.SQL.Exec("UPDATE accounts SET status='paused' WHERE id=?", r.AccountID)
			return nil, err
		}}
		env = newRacerTestEnv(t, alloc, nil)
		env.svc.clustered = true
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(9 * time.Minute)
		synctest.Wait()
		peer := &Service{store: env.store, mode: env.svc.mode}
		if _, err := peer.StopTask(t.Context(), task.ID, "peer"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		got, err := env.svc.GetTask(t.Context(), task.ID)
		if err != nil || got.FinishedAt == nil || got.Status != "cancelled" {
			t.Fatalf("跨副本停止 2.5 秒后仍未结束，状态 %s，错误 %v", got.Status, err)
		}
	})
}

type r41ReadOutage struct {
	base       driver.Driver
	dsn, match string
	active     atomic.Bool
	failures   atomic.Int32
}
type r41ReadConn struct {
	driver.Conn
	fault *r41ReadOutage
}

func (f *r41ReadOutage) Driver() driver.Driver { return f.base }
func (f *r41ReadOutage) Connect(context.Context) (driver.Conn, error) {
	c, err := f.base.Open(f.dsn)
	if err != nil {
		return nil, err
	}
	return r41ReadConn{c, f}, nil
}
func (c r41ReadConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if c.fault.active.Load() && strings.Contains(q, c.fault.match) {
		c.fault.failures.Add(1)
		return nil, errors.New("database is locked (SQLITE_BUSY)")
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}
func r41InstallReadOutage(t *testing.T, env *racerTestEnv, match string) *r41ReadOutage {
	original := env.store.ReadSQL
	f := &r41ReadOutage{base: original.Driver(), dsn: env.store.DSN, match: match}
	reader := sql.OpenDB(f)
	env.store.ReadSQL = reader
	t.Cleanup(func() { env.svc.Shutdown(); env.store.ReadSQL = original; _ = reader.Close() })
	return f
}

func TestR41StoppedTaskSettlesThroughReadOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		env := newRacerTestEnv(t, alloc, nil)
		f := r41InstallReadOutage(t, env, "SELECT status,owner_id,suspend_requested")
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		f.active.Store(true)
		if _, err := env.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		got, err := env.svc.GetTask(t.Context(), task.ID)
		if err != nil || f.failures.Load() < 2 || got.Status != "cancelled" || got.FinishedAt == nil {
			t.Fatalf("取消确认读库失败 %d 次，未结束=%t，错误 %v", f.failures.Load(), got.FinishedAt == nil, err)
		}
	})
}

func TestR41StoppedOrphanSettlesAfterDatabaseReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,created_at,owner_id,owner_heartbeat_at) VALUES
  ('abandoned','待落盘','cancelled','live','before',?,'before'),
  ('draining','等待回执','cancelled','live','before',?,'before'),
  ('foreign','另一个副本','cancelled','live','before','other','before'),
  ('paused','升级挂起','queued','live','before',?,'before');
  CREATE TRIGGER readonly_window BEFORE UPDATE OF finished_at ON racer_tasks
   BEGIN SELECT RAISE(ABORT,'offline'); END;`, env.svc.eventSource, env.svc.eventSource, env.svc.eventSource); err != nil {
			t.Fatal(err)
		}
		env.svc.mu.Lock()
		env.svc.activeLogs["draining"] = &activeTaskLog{mode: "live"}
		env.svc.activeCancels["paused"] = func() {}
		env.svc.mu.Unlock()
		defer env.svc.unregisterActiveTask("draining")
		defer env.svc.unregisterActiveTask("paused")
		go env.svc.RunSuspendedRecovery(ctx)
		synctest.Wait()
		if _, err := env.store.SQL.Exec("DROP TRIGGER readonly_window"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(11 * time.Second)
		synctest.Wait()
		var finished, others int
		if err := env.store.Reader().QueryRow(`SELECT
      (SELECT count(*) FROM racer_tasks WHERE id='abandoned' AND finished_at IS NOT NULL),
      (SELECT count(*) FROM racer_tasks WHERE id<>'abandoned' AND finished_at IS NOT NULL)`).Scan(&finished, &others); err != nil {
			t.Fatal(err)
		}
		if finished != 1 || others != 0 {
			t.Fatalf("数据库恢复后应只清本机已退出的取消行，实际完成 %d，其余误改 %d", finished, others)
		}
	})
}
