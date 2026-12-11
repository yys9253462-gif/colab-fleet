package racer

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"
)

func historyFixture(t *testing.T) *racerTestEnv {
	t.Helper()
	env := newRacerTestEnv(t, nil, nil)
	mode := env.svc.effectiveMode(t.Context())
	for _, status := range []string{"running", "pending", "queued", "succeeded"} {
		if _, err := env.store.SQL.Exec("INSERT INTO racer_tasks (id,name,status,mode,created_at) VALUES (?,?,?,?,?)", status, status, status, mode, time.Now().UTC().Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}
	env.svc.publishEvent(t.Context(), RacerLogEntry{TaskID: "running", Type: "probe", Message: "清理前"})
	return env
}

// 让同一 SQLite 连接像发生查询错误时一样拒绝读取数量，其他 SQL 仍由真实驱动执行。
type historyFaultConnection struct{ driver.Conn }

func (c historyFaultConnection) Prepare(query string) (driver.Stmt, error) {
	if normalized := strings.ToLower(query); strings.Contains(normalized, "count(") && strings.Contains(normalized, "racer_tasks") {
		return nil, errors.New("无法读取保留任务数")
	}
	return c.Conn.Prepare(query)
}

type historyCountConnector struct {
	base driver.Driver
	dsn  string
}

func (c historyCountConnector) Driver() driver.Driver { return c.base }
func (c historyCountConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return historyFaultConnection{conn}, nil
}

func TestClearHistoryRollsBackDatabaseAndReplayOnError(t *testing.T) {
	for _, failure := range []string{"删除失败", "读取保留数失败"} {
		t.Run(failure, func(t *testing.T) {
			env := historyFixture(t)
			if failure == "删除失败" {
				if _, err := env.store.SQL.Exec(`CREATE TRIGGER reject_clear BEFORE DELETE ON racer_tasks BEGIN SELECT RAISE(FAIL,'无法删除历史任务'); END`); err != nil {
					t.Fatal(err)
				}
			} else {
				base := env.store.SQL
				fault := sql.OpenDB(historyCountConnector{base.Driver(), env.store.DSN})
				env.store.SQL = fault
				t.Cleanup(func() { env.store.SQL = base; fault.Close() })
			}
			ctx := t.Context()
			res, err := env.svc.ClearHistory(ctx, ClearRacerHistoryRequest{}, "test")
			if err == nil || res.OK {
				t.Errorf("数据库出错却报告清理成功：ok=%t，错误=%v", res.OK, err)
			}
			var count int
			if err := env.store.Reader().QueryRow("SELECT COUNT(*) FROM racer_tasks").Scan(&count); err != nil || count != 4 {
				t.Errorf("失败后任务剩 %d 条，期望 4 条，错误 %v", count, err)
			}
			if events := env.svc.RecentEvents(10); len(events) != 1 || events[0].Message != "清理前" {
				t.Errorf("失败后回放数 %d，期望保留原事件", len(events))
			}
		})
	}
}

func TestClearHistoryPreservesEventsArrivingDuringDelete(t *testing.T) {
	for _, arrivals := range []int{1, DefaultReplayBufferSize} {
		label := "清理期间新增一条"
		if arrivals == DefaultReplayBufferSize {
			label = "新增填满回放缓冲"
		}
		t.Run(label, func(t *testing.T) {
			env := historyFixture(t)
			ctx := t.Context()
			tx, err := env.store.SQL.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			before := env.store.SQL.Stats().WaitCount
			type outcome struct {
				res ClearRacerHistoryResult
				err error
			}
			done := make(chan outcome, 1)
			go func() {
				res, err := env.svc.ClearHistory(ctx, ClearRacerHistoryRequest{}, "test")
				done <- outcome{res, err}
			}()
			deadline := time.Now().Add(time.Second)
			for env.store.SQL.Stats().WaitCount == before && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if env.store.SQL.Stats().WaitCount == before {
				t.Fatal("清理没有进入数据库连接等待")
			}
			published := make(chan int, 1)
			go func() {
				old := len(env.svc.RecentEvents(10))
				for range arrivals {
					env.svc.publishEvent(ctx, RacerLogEntry{TaskID: "running", Type: "probe", Message: "清理期间新增"})
				}
				published <- old
			}()
			select {
			case old := <-published:
				if old != 1 {
					t.Errorf("删除尚未提交，旧回放剩 %d 条，期望 1 条", old)
				}
			case <-time.After(time.Second):
				t.Fatal("等待数据库期间阻塞了回放或新事件")
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			got := <-done
			cleared := 1
			if arrivals == DefaultReplayBufferSize {
				cleared = 0
			}
			if got.err != nil || !got.res.OK || got.res.ClearedEvents != cleared {
				t.Errorf("已经覆盖的旧条目不能算本次清除，清除数=%d，预期=%d，错误=%v", got.res.ClearedEvents, cleared, got.err)
			}
			events := env.svc.RecentEvents(DefaultReplayBufferSize)
			if len(events) != arrivals {
				t.Fatalf("新事件剩 %d 条，期望 %d 条", len(events), arrivals)
			}
			for _, ev := range events {
				if ev.Message != "清理期间新增" {
					t.Fatal("旧回放混入清理后的事件")
				}
			}
		})
	}
}

func TestHistoryDeletionProtectsQueuedTasks(t *testing.T) {
	for _, kind := range []string{"只清任务", "只清事件", "两项同清", "删除单条"} {
		t.Run(kind, func(t *testing.T) {
			env := historyFixture(t)
			ctx := t.Context()
			if kind == "删除单条" {
				if err := env.svc.DeleteTask(ctx, "queued", "test"); !errors.Is(err, ErrTaskConflict) {
					t.Errorf("删除排队任务应报状态冲突，实际 %v", err)
				}
			} else {
				tasks, events := kind != "只清事件", kind != "只清任务"
				res, err := env.svc.ClearHistory(ctx, ClearRacerHistoryRequest{ClearFinishedTasks: tasks, ClearEvents: events}, "test")
				if err != nil || !res.OK {
					t.Fatal(err)
				}
				if tasks && (res.DeletedTasks != 1 || res.KeptRunningTasks != 3) {
					t.Errorf("删除 %d 条、保留 %d 条运行中任务，期望 1/3", res.DeletedTasks, res.KeptRunningTasks)
				}
				if (len(env.svc.RecentEvents(10)) == 0) != events {
					t.Error("事件回放未按请求范围清理")
				}
			}
			if _, err := env.svc.GetTask(ctx, "queued"); err != nil {
				t.Errorf("已排队任务未保留：%v", err)
			}
		})
	}
}

func TestDeleteTaskPreservesTaskQueuedBeforeDelete(t *testing.T) {
	env := historyFixture(t)
	tx, err := env.store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE racer_tasks SET status='queued' WHERE id='succeeded'"); err != nil {
		t.Fatal(err)
	}
	before := env.store.SQL.Stats().WaitCount
	result := make(chan error, 1)
	go func() { result <- env.svc.DeleteTask(t.Context(), "succeeded", "test") }()
	deadline := time.Now().Add(time.Second)
	for env.store.SQL.Stats().WaitCount == before && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if env.store.SQL.Stats().WaitCount == before {
		t.Fatal("删除操作尚未完成预读")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, ErrTaskConflict) {
		t.Errorf("删除前状态已改为排队，应报告冲突，实际 %v", err)
	}
	got, err := env.svc.GetTask(t.Context(), "succeeded")
	if err != nil || got.Status != "queued" {
		t.Errorf("排队任务未保留：%v", err)
	}
}
