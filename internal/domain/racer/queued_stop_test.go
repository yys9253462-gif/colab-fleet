package racer

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestQueuedTaskStopsAndRecoversLikePending(t *testing.T) {
	for _, method := range []string{"停止一项", "停止本模式全部", "单机重启回收"} {
		t.Run(method, func(t *testing.T) {
			env := newRacerTestEnv(t, nil, nil)
			ctx := t.Context()
			mode := string(env.svc.effectiveMode(ctx))
			other := "simulation"
			if mode == other {
				other = "live"
			}
			for _, row := range [][3]string{{"target", "queued", mode}, {"another", "queued", other}, {"finished", "succeeded", mode}} {
				if _, err := env.store.SQL.ExecContext(ctx,
					"INSERT INTO racer_tasks(id,name,status,mode,created_at) VALUES(?, '本地记录', ?, ?, ?)",
					row[0], row[1], row[2], core.UTCNowISO()); err != nil {
					t.Fatal(err)
				}
			}
			switch method {
			case "单机重启回收":
				n, err := env.svc.RecoverInterruptedTasks(ctx)
				if err != nil || n != 2 {
					t.Fatalf("两个遗留队列项应已回收，实际 %d，错误 %v", n, err)
				}
			default:
				id := "target"
				if method == "停止本模式全部" {
					id = ""
				}
				got, err := env.svc.StopTask(ctx, id, "test")
				if err != nil || got.StoppedCount != 1 || len(got.StoppedIDs) != 1 || got.StoppedIDs[0] != "target" {
					t.Fatalf("应只停止本模式中的队列项，实际 %v，错误 %v", got.StoppedIDs, err)
				}
				again, err := env.svc.StopTask(ctx, id, "test")
				if err != nil || again.StoppedCount != 0 {
					t.Fatalf("重复停止未返回 0：%v，%v", again.StoppedCount, err)
				}
			}
			wantOther := "queued"
			if method == "单机重启回收" {
				wantOther = "cancelled"
			}
			for id, want := range map[string]string{"target": "cancelled", "another": wantOther, "finished": "succeeded"} {
				var status, finished string
				err := env.store.Reader().QueryRowContext(ctx, "SELECT status, COALESCE(finished_at,'') FROM racer_tasks WHERE id=?", id).Scan(&status, &finished)
				if err != nil || status != want || (want == "cancelled" && finished == "") {
					t.Errorf("任务 %s 状态 %s，期望 %s，结束时间 %q，错误 %v", id, status, want, finished, err)
				}
			}
		})
	}
}
