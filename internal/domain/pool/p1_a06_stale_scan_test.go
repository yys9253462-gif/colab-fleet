package pool

import (
	"context"
	"testing"
	"time"
)

// 慢扫描：云端清单返回前，同端点已被另一轮扫描纳管并由用户释放、确认停机。
type p1A06SlowScanOperator struct {
	*fakePoolOperator
	beforeReturn func()
}

func (o *p1A06SlowScanOperator) ScanRemoteAssignments(ctx context.Context, accountID string) ([]RemoteAssignment, error) {
	o.beforeReturn()
	return o.fakePoolOperator.ScanRemoteAssignments(ctx, accountID)
}

func TestP1A06StaleScanDoesNotRecreateVerifiedStoppedNode(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	seedAccountAndColabNode(t, env.store, "acc-a06", "original-node", 100, 3, time.Now().UTC().Format(time.RFC3339), "")
	env.op.orphans["acc-a06"] = []RemoteAssignment{{ColabEndpoint: "ep-a06-released", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82}}
	env.svc.operator = &p1A06SlowScanOperator{fakePoolOperator: env.op, beforeReturn: func() {
		stopped := time.Now().UTC().Add(time.Second).Format("2006-01-02T15:04:05Z")
		if _, err := env.store.SQL.Exec(`INSERT INTO pool_nodes (id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,mode,stopped_at,last_heartbeat_at,created_at,updated_at)
			VALUES ('node-a06-other-scan','另一轮扫描纳管','colab','acc-a06','L4-24GB',24,4.82,'stopped',1,'ep-a06-released','live',?,?,?,?)`, stopped, stopped, stopped, stopped); err != nil {
			t.Fatal(err)
		}
	}}
	out, err := env.svc.ScanAccountsForUntracked(ctx, []string{"acc-a06"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	var running int
	if err := env.store.SQL.QueryRow(`SELECT COUNT(*) FROM pool_nodes WHERE colab_endpoint='ep-a06-released' AND status<>'stopped'`).Scan(&running); err != nil {
		t.Fatal(err)
	}
	if running != 0 || out.OrphansFound != 0 {
		t.Fatalf("旧扫描回执重新登记了已确认停止的节点：running=%d found=%d", running, out.OrphansFound)
	}
}
