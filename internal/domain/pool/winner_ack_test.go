package pool

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func putWinnerNotice(t *testing.T, e *poolTestEnv, id, mode, ep string, at time.Time) {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"account_id": "deleted", "endpoint": ep, "mode": mode})
	if _, err := e.store.SQL.Exec("INSERT INTO audit_logs(id,action,resource,status,metadata_json,created_at) VALUES(?,'racer.winner_unlocated',?,'warning',?,?)", id, "task-"+id, string(raw), at.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
}
func TestR44AdminCanCloseUnlocatedWinner(t *testing.T) {
	e := newPoolTestEnv(t)
	now := time.Now().UTC()
	putWinnerNotice(t, e, "current", "live", "ep", now)
	putWinnerNotice(t, e, "duplicate", "live", "ep", now.Add(-time.Hour))
	putWinnerNotice(t, e, "other", "simulation", "ep", now)
	putWinnerNotice(t, e, "expired", "live", "old", now.Add(-8*24*time.Hour))
	list := func() []UnlocatedWinner {
		res := e.doJSON(t, "GET", "/api/pool/nodes", nil, true)
		var out struct {
			Items []UnlocatedWinner `json:"unlocated_winners"`
		}
		if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &out) != nil {
			t.Fatal("读取失败")
		}
		return out.Items
	}
	if n := len(list()); n != 1 {
		t.Errorf("过期或其他模式的提示泄漏，共 %d 条", n)
	}
	for _, tc := range []struct {
		id     string
		auth   bool
		status int
	}{{"current", false, 401}, {"other", true, 404}, {"current", true, 200}, {"current", true, 404}} {
		if got := e.doJSON(t, "POST", "/api/pool/unlocated-winners/"+tc.id+"/acknowledge", nil, tc.auth).Code; got != tc.status {
			t.Errorf("确认接口返回 %d，期望 %d", got, tc.status)
		}
	}
	if got := len(list()); got != 0 {
		t.Errorf("提示仍显示 %d 条", got)
	}
	var n int
	if err := e.store.Reader().QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action='pool.winner_reviewed' AND actor='admin' AND resource='current'").Scan(&n); err != nil || n != 1 {
		t.Errorf("手动确认审计 %d，错误 %v", n, err)
	}
	putWinnerNotice(t, e, "again", "live", "ep", now.Add(time.Second))
	if n := len(list()); n != 1 {
		t.Errorf("不能抑制之后的新告警，得到 %d 条", n)
	}
}
func TestR44WinnerQueryBounded(t *testing.T) {
	e := newPoolTestEnv(t)
	now := time.Now().UTC()
	for i := 0; i < 115; i++ {
		id := fmt.Sprint(i)
		putWinnerNotice(t, e, id, "live", "ep"+id, now.Add(-time.Duration(i)*time.Second))
	}
	items, err := e.svc.unlocatedWinners(t.Context(), nil)
	if err != nil || len(items) != 100 || items[0].Endpoint != "ep0" {
		t.Fatalf("期望仅查询最新100条，得到%d，%v", len(items), err)
	}
}

func TestR44ScanRespectsManualKeepAliveOff(t *testing.T) {
	for _, status := range []string{"orphan", "stopped"} {
		t.Run(status, func(t *testing.T) {
			e := newPoolTestEnv(t)
			ctx := t.Context()
			stamp := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
			seedAccountAndColabNode(t, e.store, "held", "preexisting", 100, 3, stamp, "")
			if _, err := e.svc.ToggleKeepAlive(ctx, "preexisting", KeepAliveToggleRequest{Enabled: false}, "admin"); err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET status=?,colab_endpoint='old-ep',verified_stopped=0 WHERE id='preexisting'", status); err != nil {
				t.Fatal(err)
			}
			e.op.orphans["held"] = []RemoteAssignment{{ColabEndpoint: "old-ep", GPUType: "T4-16GB", VRAMTotalGB: 16, CUPerHour: 1.96}}
			if _, err := e.svc.ScanOrphans(ctx, "admin"); err != nil {
				t.Fatal(err)
			}
			n, err := e.svc.GetNode(ctx, "preexisting")
			if err != nil || n.Status != "running" || n.KeepAliveEnabled {
				t.Errorf("%s 重新纳管错误，状态=%s，手动关闭后保活=%t", status, n.Status, n.KeepAliveEnabled)
			}
		})
	}
}
