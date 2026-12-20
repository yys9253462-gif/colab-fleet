package racer

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 保持在途请求不返回，模拟已发送的申请需要在停止后核实。
func blockedRace(t *testing.T) (*racerTestEnv, string, func()) {
	t.Helper()
	issued, finish := make(chan struct{}), make(chan struct{})
	var once sync.Once
	env := newRacerTestEnv(t, &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		once.Do(func() { close(issued) })
		<-finish
		return nil, colab.ErrRuntimeCleanupUnconfirmed
	}}, nil)
	done := sync.OnceFunc(func() { close(finish) })
	t.Cleanup(done)
	task, err := env.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, MaxAttempts: 1}, "test")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-issued:
	case <-time.After(3 * time.Second):
		t.Fatal("未进入分配")
	}
	return env, task.ID, done
}

func waitRaceDrain(t *testing.T, s *Service, id string) {
	t.Helper()
	end := time.Now().Add(5 * time.Second)
	for time.Now().Before(end) {
		s.mu.RLock()
		active := s.activeCancels[id] != nil || s.activeLogs[id] != nil
		s.mu.RUnlock()
		if !active {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("等待收尾超时")
}

func TestStoppedRaceKeepsAdmissionUntilDrain(t *testing.T) {
	for _, limit := range []bool{false, true} {
		t.Run(fmt.Sprintf("并发上限=%t", limit), func(t *testing.T) {
			env, id, finish := blockedRace(t)
			if _, err := env.svc.StopTask(t.Context(), id, "test"); err != nil {
				t.Fatal(err)
			}
			env.svc.mu.RLock()
			_, kept := env.svc.recentAccountStarts["live|acc-r1"]
			env.svc.mu.RUnlock()
			if !kept {
				t.Error("停止时丢失账号防重复提交窗口")
			}
			if limit {
				registerTestCLIAccount(t, env, "new")
				for i := 1; i < maxConcurrentRacerTasks; i++ {
					if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,created_at,account_ids_json) VALUES(?, '他处申请','running','live','',?)`, fmt.Sprint(i), fmt.Sprintf(`["other-%d"]`, i)); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := env.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"new"}, MaxAttempts: 1}, "test"); !errors.Is(err, ErrTaskConflict) {
					t.Errorf("四个运行任务和一个待回执任务占满名额后仍可启动，错误 %v", err)
				}
			} else {
				if _, err := env.svc.RetryTask(t.Context(), id, "test"); !errors.Is(err, ErrTaskConflict) {
					t.Errorf("停止后仍在等回执时允许同账号重试，错误 %v", err)
				}
				finish()
				waitRaceDrain(t, env.svc, id)
				if _, err := env.svc.RetryTask(t.Context(), id, "test"); err != nil {
					t.Errorf("收尾后重试受阻 %v", err)
				}
			}
		})
	}
}

func TestStoppedRaceHistoryProtectedUntilDrain(t *testing.T) {
	for _, clearAll := range []bool{true, false} {
		t.Run(fmt.Sprintf("清空=%t", clearAll), func(t *testing.T) {
			env, id, finish := blockedRace(t)
			if _, err := env.svc.StopTask(t.Context(), id, "test"); err != nil {
				t.Fatal(err)
			}
			if clearAll {
				got, err := env.svc.ClearHistory(t.Context(), ClearRacerHistoryRequest{ClearFinishedTasks: true}, "test")
				if err != nil || got.DeletedTasks != 0 || got.KeptRunningTasks != 1 {
					t.Errorf("清空 %d，保留 %d，错误 %v", got.DeletedTasks, got.KeptRunningTasks, err)
				}
			} else if err := env.svc.DeleteTask(t.Context(), id, "test"); !errors.Is(err, ErrTaskConflict) {
				t.Errorf("删除收尾中的任务未拒绝，错误 %v", err)
			}
			finish()
			waitRaceDrain(t, env.svc, id)
			task, err := env.svc.GetTask(t.Context(), id)
			if err != nil || task.Status != "cancelled" || task.FinishedAt == nil || len(task.Logs) < 2 || task.Logs[len(task.Logs)-1].Type != "task_cancelled" || !hasDrainEvent(task.Logs, "release_unconfirmed") {
				t.Fatalf("收尾后未保留终态和待核对提示，状态 %s，错误 %v", task.Status, err)
			}
			if err := env.svc.DeleteTask(t.Context(), id, "test"); err != nil {
				t.Errorf("收尾后不能删除 %v", err)
			}
		})
	}
}

func TestMissingRacePersistenceIsReported(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	var buf bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(previous)
	_ = e.svc.persistTaskState(t.Context(), "missing-record", "failed", nil, nil, 0, 0, 0, 0, "2026-12-15T00:00:00Z")
	if !strings.Contains(buf.String(), "missing-record") {
		t.Fatal("零行更新被静默丢弃")
	}
}

func hasDrainEvent(logs []RacerLogEntry, kind string) bool {
	for _, e := range logs {
		if e.Type == kind {
			return true
		}
	}
	return false
}

func TestRunningRaceLogCheckpoints(t *testing.T) {
	env, id, finish := blockedRace(t)
	// 从独立控制面读取真实持久化记录，不读取执行者内存。
	peer := &Service{store: env.store, mode: env.svc.mode}
	read := func(kind string) bool {
		got, err := peer.readTaskLogs(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return hasDrainEvent(got.Logs, kind)
	}
	end := time.Now().Add(5 * time.Second)
	for !read("probe") && time.Now().Before(end) {
		time.Sleep(20 * time.Millisecond)
	}
	if !read("probe") {
		t.Error("其他控制面等了5秒仍看不到正在执行的探测")
	}
	for _, kind := range []string{"winner_pending", "release_unconfirmed"} {
		env.svc.publishEvent(t.Context(), RacerLogEntry{Type: kind, TaskID: id})
		if !read(kind) {
			t.Errorf("关键事件 %s 未立即落库", kind)
		}
	}
	finish()
	waitRaceDrain(t, env.svc, id)
	if !read("task_failed") {
		t.Error("定时写入覆盖终态")
	}
}

func TestRaceCriticalLogsSurviveSkipBurst(t *testing.T) {
	env, id, finish := blockedRace(t)
	for _, kind := range []string{"winner_pending", "release_unconfirmed"} {
		env.svc.publishEvent(t.Context(), RacerLogEntry{Type: kind, TaskID: id})
	}
	for i := 0; i < MaxTaskLogEntries+10; i++ {
		env.svc.publishEvent(t.Context(), RacerLogEntry{Type: "gpu_skipped", TaskID: id})
	}
	snapshot, err := env.svc.readTaskLogs(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"winner_pending", "release_unconfirmed"} {
		if len(snapshot.Logs) != MaxTaskLogEntries || !hasDrainEvent(snapshot.Logs, kind) || !hasDrainEvent(taskLogTail(snapshot.Logs, 12), kind) {
			t.Errorf("连续跳过出口后关键事件 %s 被挤出", kind)
		}
	}
	finish()
	waitRaceDrain(t, env.svc, id)
}

func TestUnknownLateCardIsDuplicate(t *testing.T) {
	regions, req := cliRegionFixture()
	req.RegionProbeConcurrency = 2
	req.GPUPriority = []string{"T4-16GB"}
	ready := make(chan struct{})
	alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		if r.RegionCode == "US" {
			select {
			case <-ready:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return cliReceipt(r, "winner"), nil
		}
		close(ready)
		<-ctx.Done()
		card := cliReceipt(r, "late")
		card.GPUType = ""
		card.VerifiedVRAMGB = 0
		return card, nil
	}}
	env := newRacerTestEnv(t, alloc, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	task, err := env.svc.StartTask(ctx, req, "test")
	if err != nil {
		t.Fatal(err)
	}
	rel := alloc.releasedSnapshot()
	if task.Status != "succeeded" || task.DowngradeRejections != 0 || task.ReleasedDuplicatesCount != 1 || len(rel) != 1 || rel[0].ColabEndpoint != "late" || !hasDrainEvent(task.Logs, "duplicate_released") {
		t.Errorf("迟到未知卡被记为降级 %d，重复卡 %d，释放 %d", task.DowngradeRejections, task.ReleasedDuplicatesCount, len(rel))
	}
}

func TestRaceTerminalFailureReasons(t *testing.T) {
	for _, kind := range []string{"读取申请任务状态失败", "加载候选算力账号异常", "冷却"} {
		t.Run(kind, func(t *testing.T) {
			env := newRacerTestEnv(t, nil, nil)
			if kind != "读取申请任务状态失败" {
				if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,owner_id,created_at) VALUES('r','测','running','live',?,'')`, env.svc.eventSource); err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "加载候选算力账号异常":
				if _, err := env.store.SQL.Exec("ALTER TABLE accounts RENAME TO offline_accounts"); err != nil {
					t.Fatal(err)
				}
			case "冷却":
				if _, err := env.store.SQL.Exec("UPDATE accounts SET cooldown_until='2099-12-15T11:00:00Z'"); err != nil {
					t.Fatal(err)
				}
			}
			env.svc.executeTask(t.Context(), "r", StartRacerRequest{MaxAttempts: 1}, nil, "test", "live")
			var messages []string
			for _, ev := range env.svc.RecentEventsForMode("live", 20) {
				if ev.Type == "task_failed" {
					messages = append(messages, ev.Message)
				}
			}
			if len(messages) != 1 || !strings.Contains(messages[0], kind) {
				t.Errorf("错误终态 %v", messages)
			}
		})
	}
}

// 在 SQLite 读驱动收到候选查询时取消，精确覆盖状态检查之后的取消窗口。
type cancelAccountQuery struct {
	base   driver.Driver
	dsn    string
	cancel context.CancelFunc
}

func (c cancelAccountQuery) Driver() driver.Driver { return c.base }
func (c cancelAccountQuery) Connect(context.Context) (driver.Conn, error) {
	raw, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return accountReadConn{raw, c.cancel}, nil
}

type accountReadConn struct {
	driver.Conn
	cancel context.CancelFunc
}

func (c accountReadConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FROM accounts ORDER BY") {
		c.cancel()
		return nil, ctx.Err()
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func TestRaceCancelledWhileLoadingAccounts(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,owner_id,created_at) VALUES('r','测','running','live',?,'')`, env.svc.eventSource); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	original := env.store.ReadSQL
	observed := sql.OpenDB(cancelAccountQuery{original.Driver(), env.store.DSN, cancel})
	defer observed.Close()
	env.store.ReadSQL = observed
	defer func() { env.store.ReadSQL = original }()
	env.svc.executeTask(ctx, "r", StartRacerRequest{MaxAttempts: 1}, nil, "test", "live")
	task, err := env.svc.GetTask(t.Context(), "r")
	if err != nil || ctx.Err() == nil || task.Status != "cancelled" || hasDrainEvent(task.Logs, "task_failed") || !hasDrainEvent(task.Logs, "task_cancelled") {
		t.Errorf("加载中取消应返回 cancelled，得到 %s，错误 %v", task.Status, err)
	}
}

func TestStoppedRaceProtectedAcrossInstances(t *testing.T) {
	env, id, finish := blockedRace(t)
	peer := &Service{store: env.store, mode: env.svc.mode}
	if _, err := env.svc.StopTask(t.Context(), id, "test"); err != nil {
		t.Fatal(err)
	}
	if sets, err := peer.runningAccountSets(t.Context(), "live"); err != nil || len(sets) != 1 {
		t.Errorf("另一控制面丢失了仍被占用的名额 %d，错误 %v", len(sets), err)
	}
	if err := peer.DeleteTask(t.Context(), id, "test"); !errors.Is(err, ErrTaskConflict) {
		t.Errorf("另一控制面可删除正在核对的记录 %v", err)
	}
	if res, err := peer.ClearHistory(t.Context(), ClearRacerHistoryRequest{ClearFinishedTasks: true}, "test"); err != nil || res.KeptRunningTasks != 1 {
		t.Errorf("另一控制面未保留正在核对的记录 %v，错误 %v", res, err)
	}
	finish()
	waitRaceDrain(t, env.svc, id)
	if sets, err := peer.runningAccountSets(t.Context(), "live"); err != nil || len(sets) != 0 {
		t.Errorf("跨实例收尾后名额未释放 %d，错误 %v", len(sets), err)
	}
}

func TestStoppedRaceOrphanRecovery(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	for _, single := range []bool{false, true} {
		id := fmt.Sprint(single)
		if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,created_at,owner_heartbeat_at,logs_json)
    VALUES(?,'已终止','cancelled','live','','2026-01-01T00:00:00Z','[{"type":"release_unconfirmed"}]')`, id); err != nil {
			t.Fatal(err)
		}
		if single {
			if _, err := env.svc.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}
		} else if err := env.svc.recoverStaleOwners(t.Context(), time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
		task, err := env.svc.GetTask(t.Context(), id)
		if err != nil || task.FinishedAt == nil || !hasDrainEvent(task.Logs, "release_unconfirmed") {
			t.Errorf("执行者退出后未完成核对状态恢复或丢失日志，单机=%t，错误 %v", single, err)
		}
	}
}
