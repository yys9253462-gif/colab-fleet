package app

import (
	"testing"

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
