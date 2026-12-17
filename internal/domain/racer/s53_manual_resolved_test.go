package racer

import (
	"context"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
)

type s53StopFixture struct {
	pool.ColabRuntimeOperator
	list []pool.RemoteAssignment
}

func (f *s53StopFixture) ScanRemoteAssignments(context.Context, string) ([]pool.RemoteAssignment, error) {
	return f.list, nil
}

func (f *s53StopFixture) ReleaseRuntime(context.Context, pool.ReleaseRuntimeRequest) (bool, error) {
	return true, nil
}

// P1-25：未定位胜卡经游离扫描纳管、用完确认停机后，不限轮数任务的人工核对判定应视为已解决。
func TestS53ManualResolvedAfterAdoptedWinnerStopped(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	stamp := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	if _, err := env.store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
 VALUES('aud-s53-r','racer','racer.winner_unlocated','task-s53','warning','','{"account_id":"acc-r1","endpoint":"ep-s53","mode":"live"}',?)`, stamp); err != nil {
		t.Fatal(err)
	}
	op := &s53StopFixture{list: []pool.RemoteAssignment{{ColabEndpoint: "ep-s53", GPUType: "T4-16GB", CUPerHour: 2}}}
	cards := pool.NewService(env.store, nil, env.memBus, env.memBus, core.ModeLive, op)
	if out, err := cards.ScanAccountsForUntracked(t.Context(), []string{"acc-r1"}, "test"); err != nil || out.OrphansFound != 1 {
		t.Fatalf("纳管失败 %v %+v", err, out)
	}
	var id string
	if err := env.store.SQL.QueryRow(`SELECT id FROM pool_nodes WHERE colab_endpoint='ep-s53'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := cards.StopNode(t.Context(), id, pool.StopNodeRequest{Force: true}, "admin"); err != nil {
		t.Fatal(err)
	}
	c := &continuousRun{svc: env.svc, id: "task-s53"}
	if !c.manualResolved(t.Context(), "acc-r1", "ep-s53", ReviewSnapshot{}) {
		t.Fatal("原胜卡已纳管并确认停机，人工核对仍判定未解决，账号会一直隔离")
	}
}
