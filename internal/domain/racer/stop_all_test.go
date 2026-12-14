package racer

import (
	"context"
	"errors"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestStopAllOnlyCancelsCurrentMode(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := context.Background()
	now := core.UTCNowISO()
	if _, err := env.store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,created_at,finished_at) VALUES
		('sim-active','演练任务','running','simulation',?,NULL),
		('live-pending','实机任务','pending','live',?,NULL),
		('sim-done','结束任务','succeeded','simulation',?,?)`, now, now, now, now); err != nil {
		t.Fatal(err)
	}
	sim, cancelSim := context.WithCancel(ctx)
	live, cancelLive := context.WithCancel(ctx)
	defer cancelSim()
	defer cancelLive()
	env.svc.RegisterActiveCancelForTest("sim-active", cancelSim)
	env.svc.RegisterActiveCancelForTest("live-pending", cancelLive)
	var broadcast []string
	env.svc.SetOnTasksStopped(func(ids []string) { broadcast = append(broadcast, ids...) })

	counts, err := env.svc.CountTasksSummary(ctx)
	if err != nil || counts.RunningCount != 1 {
		t.Fatalf("面板应显示一个待停止的演练任务：%+v，%v", counts, err)
	}
	result, err := env.svc.StopTask(ctx, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if result.StoppedCount != counts.RunningCount || len(result.StoppedIDs) != 1 || result.StoppedIDs[0] != "sim-active" {
		t.Errorf("批量停止超出面板显示范围：%+v", result)
	}
	if sim.Err() == nil || live.Err() != nil || len(broadcast) != 1 || broadcast[0] != "sim-active" {
		t.Errorf("取消通知范围错误：演练=%v，实机=%v，广播=%v", sim.Err(), live.Err(), broadcast)
	}
	for id, wantStatus := range map[string]string{"sim-active": "cancelled", "live-pending": "pending", "sim-done": "succeeded"} {
		task, err := env.svc.GetTask(ctx, id)
		if err != nil || task.Status != wantStatus {
			t.Errorf("任务 %s 应为 %s，实际为 %s，%v", id, wantStatus, task.Status, err)
		}
	}
	// 跨运行模式按 ID 停止另一模式任务必须返回状态冲突，严防跨标签页误停生产实机任务。
	if _, err := env.svc.StopTask(ctx, "live-pending", "test"); !errors.Is(err, ErrTaskConflict) || live.Err() != nil {
		t.Errorf("跨模式按 ID 停止原实机任务应被拒绝且不得取消，实际 err=%v liveErr=%v", err, live.Err())
	}
	// 切回 live 模式后，再按 ID 停止该实机任务应精确送达。
	if _, err := env.store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"live"',?)`, now); err != nil {
		t.Fatal(err)
	}
	if result, err := env.svc.StopTask(ctx, "live-pending", "test"); err != nil || result.StoppedCount != 1 || live.Err() == nil {
		t.Errorf("切回实机模式后按 ID 停止原实机任务失败：%+v，%v", result, err)
	}
}
