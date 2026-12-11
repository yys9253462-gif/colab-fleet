package racer

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestBulkHistoryAndStopRequireReadableMode(t *testing.T) {
	for _, action := range []string{"清历史", "停止全部"} {
		t.Run(action, func(t *testing.T) {
			env := newRacerTestEnv(t, nil, nil)
			ctx := t.Context()
			seedListReadTasks(t, env)
			if _, err := env.store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,mode,created_at) VALUES('live-busy','测试','running','live',?)", core.UTCNowISO()); err != nil {
				t.Fatal(err)
			}
			env.svc.publishEvent(ctx, RacerLogEntry{TaskID: "sim-new", Message: "保留消息"})
			if mode := env.svc.effectiveMode(ctx); mode != core.ModeSimulation {
				t.Fatalf("夹具当前应为演练模式，实际 %v", mode)
			}
			if _, err := env.store.SQL.Exec("ALTER TABLE system_settings RENAME TO unavailable_settings"); err != nil {
				t.Fatal(err)
			}
			var err error
			if action == "清历史" {
				_, err = env.svc.ClearHistory(ctx, ClearRacerHistoryRequest{}, "test")
			} else {
				_, err = env.svc.StopTask(ctx, "", "test")
			}
			var kept int
			if qerr := env.store.Reader().QueryRow("SELECT COUNT(*) FROM racer_tasks WHERE id='live-old' OR (id='live-busy' AND status='running')").Scan(&kept); qerr != nil {
				t.Fatal(qerr)
			}
			if err == nil || kept != 2 || len(env.svc.RecentEvents(8)) != 1 {
				t.Fatalf("模式读取失败后仍执行%s，返回错误=%v，另一模式保留=%d，剩余回放=%d", action, err, kept, len(env.svc.RecentEvents(8)))
			}
		})
	}
}
