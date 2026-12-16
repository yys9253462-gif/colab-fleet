package racer

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// 首胜后延迟补查期间 succeeded 行保持 finished_at 为空。执行协程退出而终态落盘失败时，
// 单机巡检必须补写结束时间，否则这一行会一直拦住面板与安装器升级。
func TestSettleOrphanedSucceededRow(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	e := newRacerTestEnv(t, a, nil)
	if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,created_at,max_attempts,owner_id,owner_heartbeat_at,review_json)
		VALUES ('stuck-win','stuck','succeeded','live','2026-01-01T00:00:00Z',0,?,'2026-01-01T00:00:00Z','{}')`, e.svc.eventSource); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.settleOrphanedStops(t.Context()); err != nil {
		t.Fatal(err)
	}
	var unsettled int
	if err := e.store.Reader().QueryRow("SELECT COUNT(*) FROM racer_tasks WHERE id='stuck-win' AND (" + UnsettledTaskSQL + ")").Scan(&unsettled); err != nil {
		t.Fatal(err)
	}
	if unsettled != 0 {
		t.Error("执行者已退出的 succeeded 行仍算未结清，会一直拦住升级")
	}
}

// 胜卡已被显卡池纳管、但任务多次合并登记失败时，必须转人工核对并清掉 Owned，
// 不能直接返回留下未结束的 Owned 行（单机巡检会每 10 秒恢复、再次失败，升级被永久拦截）。
func TestInPoolWinnerRejectGoesManual(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		if _, err := e.store.SQL.Exec(`CREATE TRIGGER block_winner_insert BEFORE INSERT ON pool_nodes BEGIN SELECT RAISE(ABORT,'blocked'); END`); err != nil {
			t.Fatal(err)
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			return autoCard(r.AccountID, "pooled"), nil
		}
		a.stop = func(r ReleaseRequest) (bool, error) { return false, fmt.Errorf("释放拦截 %w", ErrInPool) }
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}}, "test")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = e.svc.StopTask(t.Context(), task.ID, "test"); e.svc.tasksWG.Wait() }()
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		var raw string
		var audits int
		if err := e.store.Reader().QueryRow("SELECT review_json FROM racer_tasks WHERE id=?", task.ID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := e.store.Reader().QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource=?", task.ID).Scan(&audits); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(raw, `"Owned":{`) || audits < 1 || audits > 3 {
			t.Errorf("已纳管胜卡多次登记失败后应转人工核对并退避：Owned 残留=%v，人工核对记录 %d 条（10 分钟内应为 1–3）", strings.Contains(raw, `"Owned":{`), audits)
		}
		got, err := e.svc.GetTask(t.Context(), task.ID)
		if err != nil || got.Status != "running" {
			t.Errorf("不限轮数任务应继续等待，状态 %v，错误 %v", got.Status, err)
		}
	})
}
