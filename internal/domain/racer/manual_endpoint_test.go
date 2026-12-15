package racer

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// 运行中补登记超时后原端点转人工。端点被显卡池纳管，或管理员关闭对应提示后，
// 原账号必须按三次稳定读数恢复抢卡，不能因卡仍在云端运行就永久隔离。
func TestManualEndpointReleasesIsolation(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark func(t *testing.T, e *racerTestEnv, id string)
		reg  bool
	}{
		{name: "显卡池已纳管", reg: true, mark: func(*testing.T, *racerTestEnv, string) {}},
		{name: "管理员已关闭提示", mark: func(t *testing.T, e *racerTestEnv, id string) {
			if _, err := e.store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,detail,created_at)
				SELECT 'wack-' || id,'admin','pool.winner_reviewed',id,'ok','',created_at FROM audit_logs
				WHERE action='racer.winner_unlocated' AND resource=?`, id); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, e, id := stoppedCheckpoint(t)
				if _, err := e.store.SQL.Exec(`UPDATE racer_tasks SET status='running' WHERE id=?`, id); err != nil {
					t.Fatal(err)
				}
				var resolved atomic.Bool
				a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
					if !resolved.Load() {
						return ReviewSnapshot{}, errors.New("上游长时间失联")
					}
					snap := ReviewSnapshot{Kind: "cli", Owner: "account-fingerprint", Endpoints: []string{"winner-endpoint"}}
					if tc.reg {
						snap.Registered = []string{"winner-endpoint"}
					}
					if q.Baseline != nil {
						snap.Owner = q.Baseline.Owner
					}
					return snap, nil
				}
				var starts atomic.Int32
				a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
					starts.Add(1)
					return autoCard(r.AccountID, "next"), nil
				}
				next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
				defer func() { _, _ = next.StopTask(t.Context(), id, "test"); next.Shutdown() }()
				if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
					t.Fatal(err)
				}
				time.Sleep(31 * time.Minute)
				synctest.Wait()
				if starts.Load() != 0 {
					t.Fatalf("原胜卡转人工前不应向该账号申请，实际 %d 次", starts.Load())
				}
				tc.mark(t, e, id)
				resolved.Store(true)
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				got, err := next.GetTask(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				if starts.Load() == 0 || got.Status != "succeeded" {
					t.Errorf("原端点有结论后账号应恢复抢卡，申请 %d 次，状态 %s", starts.Load(), got.Status)
				}
			})
		})
	}
}
