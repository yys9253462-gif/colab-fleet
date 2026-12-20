package racer

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpgradeLeaseWaitsForApproval(t *testing.T) {
	var calls atomic.Int32
	alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	env := newRacerTestEnv(t, alloc, nil)
	env.svc.mode = "simulation"
	if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,max_attempts,created_at,suspend_requested)
 VALUES('pending-validation','test','queued','simulation',0,'2026-01-01',?)`, time.Now().Add(5*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	n, err := env.svc.RecoverInterruptedTasks(t.Context())
	var status string
	if scan := env.store.Reader().QueryRow("SELECT status FROM racer_tasks WHERE id='pending-validation'").Scan(&status); scan != nil {
		t.Fatal(scan)
	}
	if err != nil || n != 0 || status != "queued" || calls.Load() != 0 {
		t.Fatalf("升级验证期不应续跑，接管数=%d 状态=%s 派发=%d 错误=%v", n, status, calls.Load(), err)
	}
	if _, err := env.store.SQL.Exec("UPDATE racer_tasks SET suspend_requested=-1 WHERE id='pending-validation'"); err != nil {
		t.Fatal(err)
	}
	if n, err = env.svc.resumeAvailable(t.Context(), false); err != nil || n != 1 {
		t.Fatalf("健康和就绪确认后未恢复 %d %v", n, err)
	}
	if _, err := env.svc.StopTask(t.Context(), "pending-validation", "隔离测试"); err != nil {
		t.Fatal(err)
	}
	env.svc.tasksWG.Wait()
}

func TestSixHourIsolationRetainsReasonAndLimitsWrites(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	const id = "long-wait"
	_, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,owner_id,created_at) VALUES('long-wait','test','running','live',?,'2026-01-01');
 CREATE TABLE write_counts(n INTEGER);
 CREATE TRIGGER count_wait_writes AFTER UPDATE OF logs_json ON racer_tasks BEGIN INSERT INTO write_counts VALUES(1);END`, env.svc.eventSource)
	if err != nil {
		t.Fatal(err)
	}
	env.svc.mu.Lock()
	env.svc.activeLogs[id] = &activeTaskLog{mode: "live"}
	env.svc.mu.Unlock()
	defer env.svc.unregisterActiveTask(id)
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	env.svc.nowFunc = func() time.Time { return now }
	emit := func(kind, account, msg string) {
		env.svc.publishEvent(t.Context(), RacerLogEntry{TaskID: id, Mode: "live", Type: kind, AccountID: account, Message: msg})
	}
	emit("task_started", "", "开始")
	emit("task_resumed", "", "从原任务恢复")
	emit("account_isolated", "a", "第一次隔离原因")
	emit("account_isolated", "b", "另一账号第一次隔离")
	emit("racer_wait_alert", "", "需等待")
	for i := 0; i < 720; i++ {
		now = now.Add(30 * time.Second)
		emit("account_isolated", "a", "等待核对：等待一致读数")
		emit("round_waiting", "", fmt.Sprintf("等待核对，%d 秒后复查。", 30+(i%2)*15))
		if i%120 == 0 {
			emit("review_alert", "a", "提醒核对")
		}
		env.svc.flushRunningLog(t.Context(), id)
	}
	records, err := env.svc.readTaskLogs(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	var writes int
	if err = env.store.Reader().QueryRow("SELECT count(*) FROM write_counts").Scan(&writes); err != nil {
		t.Fatal(err)
	}
	t.Logf("六小时历史条数 %d，SQLite 日志写入 %d 次", len(records.Logs), writes)
	if len(records.Logs) > 16 || writes > 90 {
		t.Errorf("六小时重复等待应合并并限制落库频率，日志=%d 落库=%d", len(records.Logs), writes)
	}
	seen := map[string]bool{}
	for _, e := range records.Logs {
		seen[e.Type] = true
		seen[e.Message] = true
		if e.Type == "round_waiting" || e.Message == "等待核对：等待一致读数" {
			raw, _ := json.Marshal(e)
			var info struct {
				Count int    `json:"repeat_count"`
				Last  string `json:"last_timestamp"`
			}
			if err = json.Unmarshal(raw, &info); err != nil {
				t.Fatal(err)
			}
			stamp, err := time.Parse(time.RFC3339Nano, info.Last)
			if info.Count != 720 || err != nil || !stamp.Equal(now) {
				t.Errorf("合并计数或最后时间错误：%d %q", info.Count, info.Last)
				break
			}
		}
	}
	for _, k := range []string{"task_started", "task_resumed", "第一次隔离原因", "另一账号第一次隔离", "racer_wait_alert", "review_alert", "round_waiting"} {
		if !seen[k] {
			t.Errorf("丢失 %s", k)
		}
	}
	// 第一条隔离原因稍后再次出现，尽管其聚合行移动到了末尾，保护的仍应是最早原因。
	emit("account_isolated", "a", "第一次隔离原因")
	emit("account_isolated", "a", "第三种原因")
	for i := 0; i < 520; i++ {
		emit("probe", "", "新探测")
	}
	after, err := env.svc.readTaskLogs(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	seen = map[string]bool{}
	for _, e := range after.Logs {
		seen[e.Type] = true
		seen[e.Message] = true
	}
	for _, k := range []string{"task_started", "task_resumed", "第一次隔离原因", "另一账号第一次隔离", "racer_wait_alert", "review_alert"} {
		if !seen[k] {
			t.Errorf("日志满后丢失 %s", k)
		}
	}
	if !after.Truncated {
		t.Error("保留启动事件后不能谎报日志完整")
	}
}
