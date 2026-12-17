package app

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P276PanelUpdateGuardBlocksUnfinishedSucceededRace 验证 P2-76：
// 不限轮非零余额抢卡任务在首胜入池后进入延迟补查阶段（status='succeeded' 且 finished_at IS NULL）时，
// 面板自更新空闲门禁必须拦截更新，待延迟补查完成写入 finished_at 后再放行。
func TestS54P276PanelUpdateGuardBlocksUnfinishedSucceededRace(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	ctx := t.Context()
	now := core.UTCNowISO()
	if _, err := a.Store.SQL.ExecContext(ctx,
		`INSERT INTO racer_tasks(id, name, status, max_attempts, zero_cu_t4, created_at, owner_heartbeat_at, owner_id)
		 VALUES('s54-delayed-peer', '首胜延迟补查任务', 'succeeded', 0, 0, ?, ?, 'owner-1')`,
		now, now); err != nil {
		t.Fatal(err)
	}
	if err := panelUpdateTasksIdle(ctx, a.Store); err == nil {
		t.Fatal("首胜后延迟补查中（status='succeeded' 且 finished_at IS NULL）的不限轮任务被面板自更新门禁漏拦放行")
	}
	if _, err := a.Store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET finished_at=? WHERE id='s54-delayed-peer'`, core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	if err := panelUpdateTasksIdle(ctx, a.Store); err != nil {
		t.Fatalf("延迟补查结束写入 finished_at 后门禁应放行，实际报错：%v", err)
	}
}
