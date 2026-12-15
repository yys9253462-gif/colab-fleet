package app

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestPanelUpdateWaitsForCancelledRaceDrain(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	ctx := t.Context()
	if _, err := a.Store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,created_at,owner_heartbeat_at) VALUES('drain','test','cancelled',?,?)", core.UTCNowISO(), core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	if panelUpdateTasksIdle(ctx, a.Store) == nil {
		t.Error("仍在收尾的任务不应允许更新")
	}
	if _, err := a.Store.SQL.Exec("UPDATE racer_tasks SET finished_at=? WHERE id='drain'", core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	if err := panelUpdateTasksIdle(ctx, a.Store); err != nil {
		t.Fatal(err)
	}
}

func TestPanelUpdateAdmitsOnlySuspendableRaces(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	ctx := t.Context()
	if _, err := a.Store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,max_attempts,created_at,owner_heartbeat_at,owner_id) VALUES('r','test','running',0,?,?,'test')", core.UTCNowISO(), core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	if err := panelUpdateTasksIdle(ctx, a.Store); err != nil {
		t.Errorf("可挂起的任务不应永久阻止面板提交升级 %v", err)
	}
	for _, update := range []string{"max_attempts=2", "max_attempts=0,zero_cu_t4=1", "zero_cu_t4=0,status='cancelled'"} {
		if _, err := a.Store.SQL.Exec("UPDATE racer_tasks SET " + update); err != nil {
			t.Fatal(err)
		}
		if panelUpdateTasksIdle(ctx, a.Store) == nil {
			t.Errorf("未阻止有上限、零余额或停止收尾任务 %s", update)
		}
	}
}

func TestDesktopUpgradeWaitsForSuspensionAcknowledgement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		ctx := t.Context()
		if _, err := a.Store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,max_attempts,created_at,owner_heartbeat_at,owner_id) VALUES('r','test','running',0,?,?,'test')", core.UTCNowISO(), core.UTCNowISO()); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			release, err := suspendPanelRaces(ctx, a.Store)
			if err != nil {
				t.Errorf("临时挂起异常 %v", err)
				return
			}
			release()
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("尚未收尾却开始交接")
		default:
		}
		if _, err := a.Store.SQL.Exec("UPDATE racer_tasks SET status='queued', owner_id='',owner_heartbeat_at=NULL WHERE suspend_requested>0"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("已完成收尾仍未交接")
		}
		var stamp int64
		if err := a.Store.Reader().QueryRow("SELECT suspend_requested FROM racer_tasks WHERE id='r'").Scan(&stamp); err != nil || stamp != -1 {
			t.Errorf("Windows 更新中断未归还任务 %v %d", err, stamp)
		}
	})
}
