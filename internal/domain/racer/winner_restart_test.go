package racer

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// 每条路径都用真实的任务启动、停止、写库和停机入口，云端只让同一个端点计费。
func TestR42StoppedWinnerSurvivesImmediateRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id, starts, reviews := stopWithWinner(t)
		e.svc.shutdownBaseWait = 150 * time.Millisecond
		e.svc.Shutdown()
		e.svc.tasksWG.Wait()
		var raw string
		var pending bool
		if err := e.store.Reader().QueryRow("SELECT review_json,finished_at IS NULL FROM racer_tasks WHERE id=?", id).Scan(&raw, &pending); err != nil {
			t.Fatal(err)
		}
		if !pending || !strings.Contains(raw, "\"Owned\":{") || !strings.Contains(raw, "winner-endpoint") || strings.Contains(raw, "private-marker") {
			t.Errorf("停机抢先结清或丢失胜卡，未结清=%v，有归属标记=%v", pending, strings.Contains(raw, "\"Owned\":{"))
		}
		if _, err := e.store.SQL.Exec("DROP TRIGGER block_winner"); err != nil {
			t.Fatal(err)
		}
		next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		defer next.Shutdown()
		if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(5 * time.Second)
		synctest.Wait()
		verifyStoppedWinner(t, e, id, a, starts)
		if reviews.Load() == 0 {
			t.Error("重启未复核该胜卡")
		}
		if n, err := next.RecoverInterruptedTasks(t.Context()); err != nil || n != 0 {
			t.Errorf("重复恢复任务 %d %v", n, err)
		}
	})
}

func TestR42StoppedWinnerRechecksBeforeRelease(t *testing.T) {
	for _, recoverable := range []bool{true, false} {
		name := "无法入池时双查并告警"
		if recoverable {
			name = "暂时失败保留胜卡"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, e, id, starts, reviews := stopWithWinner(t)
				time.Sleep(3500 * time.Millisecond)
				synctest.Wait()
				if len(a.releasedSnapshot()) != 0 {
					t.Error("手动停止时首次三次入池失败后直接释放了胜卡")
				}
				if recoverable {
					if _, err := e.store.SQL.Exec("DROP TRIGGER block_winner"); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(80 * time.Second)
				synctest.Wait()
				if reviews.Load() == 0 {
					t.Error("未按确切端点重新核对")
				}
				if recoverable {
					verifyStoppedWinner(t, e, id, a, starts)
				} else {
					got, err := e.svc.GetTask(t.Context(), id)
					if err != nil {
						t.Fatal(err)
					}
					released := a.releasedSnapshot()
					if got.Status != "cancelled" || got.FinishedAt == nil || starts.Load() != 1 || len(released) != 1 || !released[0].EnforceDoubleCheck || !released[0].Reviewed || !slices.ContainsFunc(got.Logs, func(l RacerLogEntry) bool { return l.Type == "review_alert" && l.AccountID == "acc-r1" }) {
						t.Errorf("不应重复申请，确认无法登记时应核验退回并告警，状态 %s，释放 %d，申请 %d", got.Status, len(released), starts.Load())
					}
				}
			})
		})
	}
}

func stopWithWinner(t *testing.T) (*autoAllocator, *racerTestEnv, string, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	return stopWithWinnerHook(t, nil)
}

func stopWithWinnerHook(t *testing.T, release func(ReleaseRequest) (bool, error)) (*autoAllocator, *racerTestEnv, string, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, stop: release}
	e := newRacerTestEnv(t, a, nil)
	var starts, reviews atomic.Int32
	card := func() *AllocateResult {
		c := autoCard("acc-r1", "winner-endpoint")
		c.ManagedCLI = true
		c.CLISessionName = "winner-session"
		c.ProxyToken = "private-marker"
		c.EndpointURL = "https://private-marker.invalid"
		return c
	}
	a.fn = func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		starts.Add(1)
		if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "winner-session", Endpoint: "winner-endpoint", Accelerator: "T4"}); err != nil {
			return nil, err
		}
		return card(), nil
	}
	a.read = func(r ReviewRequest) (ReviewSnapshot, error) {
		snap := ReviewSnapshot{Kind: "cli", Owner: "account-fingerprint"}
		if starts.Load() > 0 {
			if r.Baseline == nil || r.Baseline.Owner != snap.Owner || len(r.Claims) != 1 || r.Claims[0].Endpoint != "winner-endpoint" {
				t.Error("未按原基线和精确端点复核")
			}
			reviews.Add(1)
			snap.Owned = []*AllocateResult{card()}
			snap.Endpoints = []string{"winner-endpoint"}
		}
		return snap, nil
	}
	if _, err := e.store.SQL.Exec("CREATE TRIGGER block_winner BEFORE INSERT ON pool_nodes BEGIN SELECT RAISE(ABORT,'winner blocked');END"); err != nil {
		t.Fatal(err)
	}
	row, err := e.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	if starts.Load() != 1 {
		t.Fatal("未在入池窗口停止")
	}
	if _, err := e.svc.StopTask(t.Context(), row.ID, "test"); err != nil {
		t.Fatal(err)
	}
	return a, e, row.ID, &starts, &reviews
}

func verifyStoppedWinner(t *testing.T, e *racerTestEnv, id string, a *autoAllocator, starts *atomic.Int32) {
	t.Helper()
	got, err := e.svc.GetTask(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err = e.store.Reader().QueryRow("SELECT count(*) FROM pool_nodes WHERE status='running' AND colab_endpoint='winner-endpoint' AND keep_alive_enabled=1").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if got.Status != "succeeded" || got.FinishedAt == nil || got.WinnerNodeID == nil || count != 1 || len(a.releasedSnapshot()) != 0 || starts.Load() != 1 {
		t.Errorf("胜卡未成功保存，状态 %s，入池 %d，释放 %d，申请 %d", got.Status, count, len(a.releasedSnapshot()), starts.Load())
	}
}

func TestR42StoppedPendingWinnerClusterTransfer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id, starts, _ := stopWithWinner(t)
		e.svc.shutdownBaseWait = 150 * time.Millisecond
		e.svc.Shutdown()
		e.svc.tasksWG.Wait()
		if _, err := e.store.SQL.Exec("DROP TRIGGER block_winner"); err != nil {
			t.Fatal(err)
		}
		peer := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		peer.clustered = true
		defer peer.Shutdown()
		old := a.read
		var reads atomic.Int32
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if reads.Add(1) == 1 {
				return ReviewSnapshot{Owner: "account-fingerprint", Kind: "cli", Endpoints: []string{"unrelated"}, Owned: []*AllocateResult{autoCard("acc-r1", "unrelated")}}, nil
			}
			return old(q)
		}
		if err := peer.recoverStaleOwners(t.Context(), time.Now().Add(6*time.Minute)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		got, err := peer.GetTask(t.Context(), id)
		if err != nil || got.Status != "cancelled" || got.FinishedAt != nil || len(a.releasedSnapshot()) != 0 {
			t.Error("集群接管时不应认领其他卡或放弃原线索")
		}
		time.Sleep(35 * time.Second)
		synctest.Wait()
		verifyStoppedWinner(t, e, id, a, starts)
	})
}

func TestR42StoppedWinnerWaitsForActualAbsence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id, starts, _ := stopWithWinner(t)
		e.svc.shutdownBaseWait = 150 * time.Millisecond
		e.svc.Shutdown()
		e.svc.tasksWG.Wait()
		next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		defer next.Shutdown()
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{Kind: "cli", Owner: "account-fingerprint"}, nil
		}
		if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(89 * time.Second)
		synctest.Wait()
		got, err := next.GetTask(t.Context(), id)
		if err != nil || got.FinishedAt != nil {
			t.Error("胜卡消失未稳定90秒就已结清")
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		got, err = next.GetTask(t.Context(), id)
		if err != nil || got.FinishedAt == nil || got.Status != "cancelled" || len(a.releasedSnapshot()) != 0 || starts.Load() != 1 {
			t.Error("胜卡消失三次复核后没有保持手停")
		}
	})
}

func TestR42StoppedWinnerResistsBusyAfterRecheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id, starts, _ := stopWithWinner(t)
		if _, err := e.store.SQL.Exec("DROP TRIGGER block_winner;CREATE TRIGGER block_winner BEFORE INSERT ON pool_nodes BEGIN SELECT RAISE(ABORT,'SQLITE_BUSY');END"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(80 * time.Second)
		synctest.Wait()
		if _, err := e.store.SQL.Exec("DROP TRIGGER block_winner"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		verifyStoppedWinner(t, e, id, a, starts)
	})
}

func TestR42WinnerCheckpointBeforeInsert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var starts atomic.Int32
		a := &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
			starts.Add(1)
			return autoCard(r.AccountID, "confirmed"), nil
		}}
		e := newRacerTestEnv(t, a, nil)
		if _, err := e.store.SQL.Exec(`CREATE TRIGGER pause_claim BEFORE UPDATE OF review_json ON racer_tasks WHEN NEW.review_json LIKE '%"Owned":{%' BEGIN SELECT RAISE(ABORT,'paused');END;
         CREATE TABLE checkpoints(saved INTEGER);
         CREATE TRIGGER trace_winner AFTER INSERT ON pool_nodes BEGIN INSERT INTO checkpoints SELECT review_json LIKE '%"Owned":{%' FROM racer_tasks;END`); err != nil {
			t.Fatal(err)
		}
		row, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if _, err = e.store.SQL.Exec("DROP TRIGGER pause_claim"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Second)
		synctest.Wait()
		var count int
		if err = e.store.Reader().QueryRow("SELECT COUNT(*) FROM checkpoints WHERE saved=1").Scan(&count); err != nil {
			t.Fatal(err)
		}
		got, err := e.svc.GetTask(t.Context(), row.ID)
		if err != nil || got.Status != "succeeded" || got.WinnerNodeID == nil || count != 1 || len(a.releasedSnapshot()) != 0 || starts.Load() != 1 {
			t.Fatalf("入池前的胜卡登记未落盘，已有登记 %d，最终状态 %s", count, got.Status)
		}
	})
}
