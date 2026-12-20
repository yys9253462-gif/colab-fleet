package racer

import (
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"
)

func TestStoppedRaceOwnerStaysLiveThroughDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env, id, finish := blockedRace(t)
		peer := &Service{store: env.store, mode: env.svc.mode}
		if _, err := env.svc.StopTask(t.Context(), id, "test"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		env.svc.publishEvent(t.Context(), RacerLogEntry{TaskID: id, Type: "drain_probe", Message: "仍在等待回执"})
		time.Sleep(3 * time.Second)
		synctest.Wait()
		got, err := peer.readTaskLogs(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if !hasDrainEvent(got.Logs, "drain_probe") {
			t.Error("已取消但未收尾的任务缺少 2 秒日志检查点")
		}
		time.Sleep(staleOwnerLimit + time.Minute)
		synctest.Wait()
		if err := peer.recoverStaleOwners(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		task, err := peer.GetTask(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if task.FinishedAt != nil {
			t.Error("停止后超过 5 分钟仍在等待回执，其他实例却已回收")
		}
		finish()
		waitRaceDrain(t, env.svc, id)
		env.svc.tasksWG.Wait()
		task, err = peer.GetTask(t.Context(), id)
		if err != nil || task.FinishedAt == nil || !hasDrainEvent(task.Logs, "release_unconfirmed") {
			t.Fatalf("收尾后缺少终态或待核对告警 %v", err)
		}
		if n, err := env.svc.touchOwnerHeartbeat(t.Context(), id); err != nil || n != 0 {
			t.Fatalf("已结束的任务不应继续续期，%d %v", n, err)
		}
	})
}

func TestRacerPageCountsAndReadsDrainingLogs(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	const id = "draining"
	inFlight := 1
	entries := make([]RacerLogEntry, 18)
	for i := range entries {
		entries[i] = RacerLogEntry{Type: "probe", TaskID: id, Seq: int64(20000 + i), InFlight: &inFlight}
	}
	entries[len(entries)-1].Type = "release_unconfirmed"
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,created_at,owner_heartbeat_at,logs_json,logs_tail_json,finished_at)
 VALUES ('first','最新历史','failed','live','2026-03-02',NULL,'[]','','2026-03-03'),
 ('draining','收尾','cancelled','live','2026-03-01','2026-03-02',?,'[{"type":"task_started"}]',NULL),
 ('past','已停止','cancelled','live','2026-02-26','2026-03-02',?,'[{"type":"task_cancelled","in_flight":1}]','2026-03-03')`, string(raw), string(raw))
	if err != nil {
		t.Fatal(err)
	}
	items, counts, err := env.svc.taskPage(ctx, 3)
	if err != nil || len(items) != 3 {
		t.Fatalf("列表读取失败 %v", err)
	}
	if counts.RunningCount != 1 || counts.Total != 3 {
		t.Errorf("收尾任务未计入运行中，得到 %+v", counts)
	}
	pending, past := items[0], items[2]
	if pending.ID != id || pending.Status != "cancelled" || pending.FinishedAt != nil || pending.Truncated || len(pending.Logs) != len(entries) || !hasDrainEvent(pending.Logs, "release_unconfirmed") {
		t.Errorf("收尾任务应读最近的 18 条日志及告警，实际 %d 条", len(pending.Logs))
	}
	if pending.InFlight == nil || *pending.InFlight != 1 {
		t.Error("收尾中仍有 1 个在途回执，不能强制归零")
	}
	if len(past.Logs) != 1 || past.Logs[0].Type != "task_cancelled" || past.InFlight == nil || *past.InFlight != 0 {
		t.Error("已停止任务应读取尾部摘要并归零")
	}
	if _, err := env.store.SQL.Exec("UPDATE racer_tasks SET finished_at='2026-03-04' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	counts, err = env.svc.CountTasksSummary(ctx)
	if err != nil || counts.RunningCount != 0 {
		t.Fatalf("完成收尾后仍占用运行计数，%+v %v", counts, err)
	}
}

func TestShutdownFinalWriteSkipsIntermediateCheckpoint(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	const id = "drain-timeout"
	_, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,owner_id,created_at,owner_heartbeat_at)
 VALUES('drain-timeout','超时','running','live',?,'2026-03-01','2026-03-02');
 CREATE TABLE write_steps(intermediate INTEGER);
 CREATE TRIGGER trace_final AFTER UPDATE OF logs_json ON racer_tasks BEGIN
  INSERT INTO write_steps VALUES(NEW.finished_at IS NULL);
 END;`, env.svc.eventSource)
	if err != nil {
		t.Fatal(err)
	}
	env.svc.mu.Lock()
	env.svc.activeLogs[id] = &activeTaskLog{mode: "live"}
	env.svc.mu.Unlock()
	defer env.svc.unregisterActiveTask(id)
	env.svc.finalizeTimedOutTasksOnShutdown([]string{id})
	var total, extra int
	if err := env.store.Reader().QueryRow("SELECT COUNT(*),COALESCE(SUM(intermediate),0) FROM write_steps").Scan(&total, &extra); err != nil {
		t.Fatal(err)
	}
	if total != 1 || extra != 0 {
		t.Errorf("停机最终写入共 %d 次，其中 %d 次中间检查点消耗了终态写入的时间预算", total, extra)
	}
	task, err := env.svc.GetTask(t.Context(), id)
	if err != nil || task.FinishedAt == nil || task.Status != "cancelled" || !hasDrainEvent(task.Logs, "release_unconfirmed") || !hasDrainEvent(env.svc.RecentEventsForMode("live", 10), "release_unconfirmed") {
		t.Fatalf("终态或广播缺失 %v", err)
	}
}
