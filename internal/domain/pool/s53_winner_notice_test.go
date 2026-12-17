package pool

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func s53SeedWinnerNotice(t *testing.T, e *poolTestEnv, id, account, endpoint string, at time.Time) {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"account_id": account, "endpoint": endpoint, "mode": "live"})
	if _, err := e.store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
 VALUES(?,'test','racer.winner_unlocated','race-s53','warning','',?,?)`, id, string(raw), at.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
}

func s53Acked(t *testing.T, e *poolTestEnv, id string) bool {
	t.Helper()
	var n int
	if err := e.store.SQL.QueryRow(`SELECT COUNT(1) FROM audit_logs WHERE id=?`, "wack-"+id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func s53Alerts(t *testing.T, e *poolTestEnv) int {
	t.Helper()
	res := e.doJSON(t, "GET", "/api/pool/nodes", nil, true)
	var got struct {
		Alerts []struct{ Endpoint string } `json:"unlocated_winners"`
	}
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &got) != nil {
		t.Fatalf("读取显卡池失败 HTTP %d", res.Code)
	}
	return len(got.Alerts)
}

// P1-25：未定位胜卡被游离扫描纳管、随后确认停机后，提示不能重新弹出。
func TestS53WinnerNoticeClosedAfterAdoptThenStop(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := context.Background()
	seedAccountAndColabNode(t, e.store, "acc-s53", "other", 100, 1, time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), "")
	s53SeedWinnerNotice(t, e, "aud-s53-adopt", "acc-s53", "ep-s53-winner", time.Now().Add(-time.Minute))
	e.op.orphans["acc-s53"] = []RemoteAssignment{{ColabEndpoint: "m-s-other", GPUType: "T4"}, {ColabEndpoint: "ep-s53-winner", GPUType: "T4"}}
	res, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-s53"}, "test")
	if err != nil || res.OrphansFound != 1 {
		t.Fatalf("扫描纳管失败 %v %+v", err, res)
	}
	var nodeID string
	if err := e.store.SQL.QueryRow(`SELECT id FROM pool_nodes WHERE colab_endpoint='ep-s53-winner'`).Scan(&nodeID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.StopNode(ctx, nodeID, StopNodeRequest{Force: true}, "admin"); err != nil {
		t.Fatal(err)
	}
	if n := s53Alerts(t, e); n != 0 || !s53Acked(t, e, "aud-s53-adopt") {
		t.Fatalf("纳管并确认停机后未定位提示仍在：提示数=%d 已写确认=%v", n, s53Acked(t, e, "aud-s53-adopt"))
	}
}

// P1-25：已在池的胜卡经释放确认停机时持久关闭同端点提示（不经扫描纳管的入池路径）。
func TestS53WinnerNoticeClosedOnVerifiedStop(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := context.Background()
	seedAccountAndColabNode(t, e.store, "acc-s53", "n1", 100, 1, time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), "")
	s53SeedWinnerNotice(t, e, "aud-s53-stop", "acc-s53", "m-s-n1", time.Now().Add(-time.Minute))
	if _, err := e.svc.StopNode(ctx, "n1", StopNodeRequest{Force: true}, "admin"); err != nil {
		t.Fatal(err)
	}
	if n := s53Alerts(t, e); n != 0 || !s53Acked(t, e, "aud-s53-stop") {
		t.Fatalf("确认停机后提示重新弹出：提示数=%d", n)
	}
}

// P1-25 / P1-08：游离扫描读到有完整官方用量背书的空清单时，与账号同步一样关闭不在官方清单里的提示。
func TestS53ScanClosesMissingWinnerNotice(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := context.Background()
	seedAccountAndColabNode(t, e.store, "acc-s53", "n1", 100, 1, time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), "")
	if _, err := e.store.SQL.Exec(`UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='n1'`); err != nil {
		t.Fatal(err)
	}
	s53SeedWinnerNotice(t, e, "aud-s53-scan", "acc-s53", "ep-gone", time.Now().Add(-time.Minute))
	e.svc.operator = &a45InventoryOperator{
		fakePoolOperator: e.op,
		onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
			return []RemoteAssignment{}, &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0}, nil
		},
	}
	if _, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-s53"}, "test"); err != nil {
		t.Fatal(err)
	}
	if !s53Acked(t, e, "aud-s53-scan") {
		t.Fatal("云端清单已为空且官方用量为零，扫描仍未关闭未定位提示")
	}
}
