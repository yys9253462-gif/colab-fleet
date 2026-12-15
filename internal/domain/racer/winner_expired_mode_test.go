package racer

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestR43CorruptWinnerLogCanSettle(t *testing.T) {
	for _, method := range []string{"人工放弃", "自动超时"} {
		t.Run(method, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, e, id := stoppedCheckpoint(t)
				if _, err := e.store.SQL.Exec(`UPDATE racer_tasks SET logs_json='not-json',logs_tail_json='[{"type":"task_started","message":"保留日志"}]' WHERE id=?`, id); err != nil {
					t.Fatal(err)
				}
				if method == "人工放弃" {
					res := e.doJSON(t, "POST", "/api/racer/tasks/"+id+"/abandon-winner", nil, true)
					if res.Code != 200 {
						t.Errorf("坏日志阻止放弃，HTTP %d", res.Code)
					}
					got, err := e.svc.GetTask(t.Context(), id)
					if err != nil || !hasDrainEvent(got.Logs, "task_started") {
						t.Error("可读的日志尾部应继续保留")
					}
				} else {
					a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{}, errors.New("暂时不可用") }
					next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
					defer next.Shutdown()
					if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					time.Sleep(winnerRecoveryLimit - 15*time.Second)
					synctest.Wait()
					// 让已有的正常日志检查点先写完，再模拟历史记录损坏。
					if _, err := e.store.SQL.Exec("UPDATE racer_tasks SET logs_json='not-json',logs_tail_json='not-json' WHERE id=?", id); err != nil {
						t.Fatal(err)
					}
					time.Sleep(25 * time.Second)
					synctest.Wait()
				}
				assertRecoveryDone(t, e, id, a, true)
			})
		})
	}
}

func TestR43ExpiredWinnerInOtherMode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id := stoppedCheckpoint(t)
		if _, err := e.store.SQL.Exec(`INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
			t.Fatal(err)
		}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) {
			t.Error("跨模式触发云端读取")
			return ReviewSnapshot{}, errors.New("不得读取")
		}
		a.fn = func(context.Context, AllocateRequest) (*AllocateResult, error) {
			t.Error("跨模式触发云端派发")
			return nil, errors.New("不得派发")
		}
		next := NewService(e.store, e.svc.vault, e.memBus, "simulation", a, nil)
		defer next.Shutdown()
		if res := e.doJSON(t, "POST", "/api/racer/tasks/"+id+"/abandon-winner", nil, true); res.Code != 409 {
			t.Errorf("仍应拒绝跨模式放弃，HTTP %d", res.Code)
		}
		scan := func() {
			if n, err := next.resumeAvailable(t.Context(), false); err != nil || n != 0 {
				t.Fatalf("跨模式不应接管任务，接管 %d，错误 %v", n, err)
			}
			synctest.Wait()
		}
		pending := func() {
			got, err := next.GetTask(t.Context(), id)
			if err != nil || !got.PendingWinner || got.FinishedAt != nil {
				t.Fatal("提前结清待登记任务")
			}
		}
		time.Sleep(winnerRecoveryLimit - time.Minute)
		scan()
		pending()
		var owner, beat string
		var lease int64
		if err := e.store.Reader().QueryRow("SELECT owner_id,owner_heartbeat_at,suspend_requested FROM racer_tasks WHERE id=?", id).Scan(&owner, &beat, &lease); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute + time.Second)
		if _, err := e.store.SQL.Exec("UPDATE racer_tasks SET owner_heartbeat_at=? WHERE id=?", time.Now().UTC().Format(time.RFC3339Nano), id); err != nil {
			t.Fatal(err)
		}
		if _, err := next.resumeTask(t.Context(), id, owner, beat, lease); err != nil {
			t.Fatal(err)
		}
		scan()
		pending()
		time.Sleep(staleOwnerLimit + time.Second)
		scan()
		scan()
		assertRecoveryDone(t, e, id, a, true)
		var n int
		if err := e.store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource=? AND metadata_json LIKE '%"mode":"live"%'`, id).Scan(&n); err != nil || n != 1 {
			t.Fatalf("原模式告警 %d，错误 %v", n, err)
		}
	})
}
