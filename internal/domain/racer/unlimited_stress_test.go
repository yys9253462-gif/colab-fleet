package racer

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// 精确注入两次 SQLite 读取忙，其他读写仍使用真实测试库。
type intermittentBusy struct {
	base driver.Driver
	dsn  string
	left atomic.Int32
}

func (b *intermittentBusy) Driver() driver.Driver { return b.base }
func (b *intermittentBusy) Connect(context.Context) (driver.Conn, error) {
	c, err := b.base.Open(b.dsn)
	if err != nil {
		return nil, err
	}
	return &busyReadConn{c, b}, nil
}

type busyReadConn struct {
	driver.Conn
	b *intermittentBusy
}

func (c *busyReadConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if (strings.Contains(query, "SELECT status") && strings.Contains(query, "FROM racer_tasks WHERE id=") && c.b.left.CompareAndSwap(2, 1)) ||
		(strings.Contains(query, "FROM accounts ORDER BY") && c.b.left.CompareAndSwap(1, 0)) {
		return nil, errors.New("database is locked (SQLITE_BUSY)")
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}
func TestUnlimitedFaultSequenceAcrossRestart(t *testing.T) {
	t.Run("手动停止后立即重启", TestR42StoppedWinnerSurvivesImmediateRestart)
	t.Run("停机四十分钟后重启，卡仍在", TestR44StoppedWinnerAfterLongShutdown)
	t.Run("手动停止后重启，停机期间同账号新开会话", func(t *testing.T) { runStoppedRecovery(t, "新开会话") })
	t.Run("手动停止后账号被删除", func(t *testing.T) { runStoppedRecovery(t, "账号删除") })
	t.Run("胜卡入池时挂起", TestR41WinnerSurvivesSuspendOrStop)
	t.Run("持卡重启", stressRestartWithPoolCard)
	t.Run("旧线索后用户新开同型卡", stressManualAfterStable)
	t.Run("连续无法核对A100", stressUnknownA100Backoff)
	synctest.Test(t, func(t *testing.T) {
		var seq, charged, peak, checks atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		slots := &fakeMultiRegionProvider{slots: []RegionExitSlot{{RegionCode: "JP", Candidates: []RegionCandidate{{NodeID: "jp", RegionCode: "JP"}}}}}
		env := newRacerTestEnv(t, a, slots)
		original := env.store.ReadSQL
		injector := &intermittentBusy{base: original.Driver(), dsn: env.store.DSN}
		reader := sql.OpenDB(injector)
		defer reader.Close()
		env.store.ReadSQL = reader
		defer func() { env.store.ReadSQL = original }()
		exec := func(query string) {
			if _, err := env.store.SQL.Exec(query); err != nil {
				t.Error(err)
			}
		}
		exec("CREATE TABLE observed_states(s TEXT); CREATE TRIGGER trace_race AFTER UPDATE OF status ON racer_tasks BEGIN INSERT INTO observed_states VALUES(NEW.status); END")
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			// 已闭合的线索不能带入重启后的第一次基线读取。
			checks.Add(1)
			return ReviewSnapshot{Kind: "cli"}, nil
		}
		charge := func() {
			n := charged.Add(1)
			if n > peak.Load() {
				peak.Store(n)
			}
		}
		a.stop = func(q ReleaseRequest) (bool, error) {
			if !q.EnforceDoubleCheck || charged.Add(-1) != 0 {
				t.Error("未双重核对或账上仍有卡")
			}
			if q.ColabEndpoint == "card-5" {
				exec("DROP TRIGGER deny_insert")
			}
			return true, nil
		}
		a.fn = func(ctx context.Context, q AllocateRequest) (*AllocateResult, error) {
			i := seq.Add(1)
			card := autoCard(q.AccountID, fmt.Sprintf("card-%d", i))
			switch i {
			case 1:
				if q.OnReviewClaim != nil {
					if err := q.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "timeout", Accelerator: "T4"}); err != nil {
						return nil, err
					}
				}
				return nil, colab.ErrRuntimeCleanupUnconfirmed
			case 2:
				return nil, colab.ErrNoCapacity
			case 3:
				injector.left.Store(2)
				return nil, &ProxyRouteError{Message: "熔断测试"}
			case 4:
				charge()
				card.GPUType = ""
				return card, nil
			case 5:
				charge()
				exec("CREATE TRIGGER deny_insert BEFORE INSERT ON pool_nodes BEGIN SELECT RAISE(ABORT,'fixture');END")
				return card, nil
			case 6:
				return nil, colab.ErrAuth
			case 7:
				charge()
				return card, nil
			default:
				return nil, errors.New("多余申请")
			}
		}
		direct := false
		row, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, MultiRegionEnabled: true, RegionCodes: []string{"JP"}, IncludeDirectRegion: &direct, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 400 && seq.Load() < 6; i++ {
			time.Sleep(time.Second)
			synctest.Wait()
			got, err := env.svc.GetTask(t.Context(), row.ID)
			if err != nil || got.FinishedAt != nil || !isActiveTaskStatus(got.Status) {
				t.Fatalf("第 %d 次申请后提前结束 %s，err=%v", seq.Load(), got.Status, err)
			}
		}
		if seq.Load() != 6 || injector.left.Load() != 0 {
			t.Fatalf("故障未全部注入 %d", seq.Load())
		}
		env.svc.Shutdown()
		next := NewService(env.store, env.svc.vault, env.memBus, core.ModeLive, a, slots)
		defer next.Shutdown()
		before := checks.Load()
		if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 120 && seq.Load() < 7; i++ {
			time.Sleep(10 * time.Second)
			synctest.Wait()
		}
		got, err := next.GetTask(t.Context(), row.ID)
		if err != nil || got.Status != "succeeded" || seq.Load() != 7 || peak.Load() != 1 || charged.Load() != 1 || checks.Load() != before+1 {
			t.Fatalf("重启后状态 %s，申请 %d，最大计费卡 %d，当前 %d，复核 %d，错误 %v", got.Status, seq.Load(), peak.Load(), charged.Load(), checks.Load()-before, err)
		}
		for _, event := range []string{"release_unconfirmed", "round_waiting", "winner_retry", "task_resumed", "winner_locked"} {
			if !hasDrainEvent(got.Logs, event) {
				t.Errorf("缺少事件 %s", event)
			}
		}
		if got.Logs[len(got.Logs)-1].Attempt != 7 {
			t.Errorf("原任务未接续至第7轮，得到 %d", got.Logs[len(got.Logs)-1].Attempt)
		}
		var bad int
		if err := env.store.Reader().QueryRow("SELECT COUNT(*) FROM observed_states WHERE s NOT IN ('pending','running','queued','succeeded')").Scan(&bad); err != nil || bad != 0 {
			t.Fatalf("发现异常终态 %d %v", bad, err)
		}
	})
}
