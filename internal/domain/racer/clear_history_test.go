package racer

import (
	"context"
	"testing"
	"time"
)

func TestClearHistoryProtectsRunningAndClearsReplayBuffer(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := context.Background()
	now := time.Now().UTC().Format(time.RFC3339)

	activeMode := string(env.svc.effectiveMode(ctx))
	otherMode := "simulation"
	if activeMode == "simulation" {
		otherMode = "live"
	}

	// 插入当前模式的运行中、排队中、已胜出、已失败、已取消与另一运行模式的任务。
	rows := [][3]string{
		{"race-run-1", "running", activeMode},
		{"race-pend-1", "pending", activeMode},
		{"race-ok-1", "succeeded", activeMode},
		{"race-fail-1", "failed", activeMode},
		{"race-cancel-1", "cancelled", activeMode},
		{"race-other-1", "failed", otherMode},
	}
	for _, r := range rows {
		if _, err := env.store.SQL.ExecContext(ctx,
			`INSERT INTO racer_tasks(id, name, status, mode, created_at) VALUES(?, ?, ?, ?, ?)`,
			r[0], r[0], r[1], r[2], now,
		); err != nil {
			t.Fatal(err)
		}
	}

	// 写入 2 条实时事件回放缓冲。
	ev1 := env.svc.publishEvent(ctx, RacerLogEntry{Type: "probe", TaskID: "race-ok-1", Message: "第 1 轮探测"})
	ev2 := env.svc.publishEvent(ctx, RacerLogEntry{Type: "winner_locked", TaskID: "race-ok-1", Message: "抢卡胜出"})
	if len(env.svc.RecentEvents(10)) != 2 {
		t.Fatalf("预期缓冲有 2 条事件，实际: %d", len(env.svc.RecentEvents(10)))
	}

	// 1. 仅清空实时事件流，不得删除任何历史任务。
	onlyEv, err := env.svc.ClearHistory(ctx, ClearRacerHistoryRequest{ClearEvents: true, ClearFinishedTasks: false}, "admin")
	if err != nil {
		t.Fatalf("仅清事件流失败: %v", err)
	}
	if !onlyEv.OK || onlyEv.ClearedEvents != 2 || onlyEv.DeletedTasks != 0 {
		t.Fatalf("仅清事件流回执异常: %+v", onlyEv)
	}
	if len(env.svc.RecentEvents(10)) != 0 {
		t.Fatal("清空后服务端回放缓冲应为空")
	}
	// 清空后新事件的 seq 仍应单调递增不撞号。
	ev3 := env.svc.publishEvent(ctx, RacerLogEntry{Type: "probe", TaskID: "race-run-1", Message: "新一轮探测"})
	if ev3.Seq <= ev2.Seq || ev2.Seq <= ev1.Seq {
		t.Fatalf("事件序号未保持单调递增: %d -> %d -> %d", ev1.Seq, ev2.Seq, ev3.Seq)
	}

	// 2. 清空已结束历史任务与事件流：仅删当前模式（simulation）已结束的 3 条，必须保留 running/pending 的 2 条与 live 模式的 1 条。
	both, err := env.svc.ClearHistory(ctx, ClearRacerHistoryRequest{ClearEvents: true, ClearFinishedTasks: true}, "admin")
	if err != nil {
		t.Fatalf("双清失败: %v", err)
	}
	if !both.OK || both.DeletedTasks != 3 || both.KeptRunningTasks != 2 || both.ClearedEvents != 1 {
		t.Fatalf("双清回执异常: %+v", both)
	}
	if len(env.svc.RecentEvents(10)) != 0 {
		t.Fatal("双清后服务端回放缓冲应为空")
	}

	remaining, err := env.svc.ListTasks(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 2 {
		t.Fatalf("当前模式应保留 2 条运行/排队中任务，实际: %d", len(remaining))
	}
	for _, item := range remaining {
		if item.Status != "running" && item.Status != "pending" {
			t.Fatalf("已结束任务未被清除: %+v", item)
		}
	}

	var otherCount int
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM racer_tasks WHERE mode=?`, otherMode).Scan(&otherCount); err != nil || otherCount != 1 {
		t.Fatalf("跨模式历史任务不应被误删: otherCount=%d err=%v", otherCount, err)
	}
}
