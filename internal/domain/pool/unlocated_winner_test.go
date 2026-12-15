package pool

import (
	"encoding/json"
	"testing"
)

func TestR43UnlocatedWinnerSurvivesAccountRemoval(t *testing.T) {
	e := newPoolTestEnv(t)
	for _, mode := range []string{"live", "simulation"} {
		raw, _ := json.Marshal(map[string]string{"account_id": "deleted", "mode": mode, "endpoint": mode + "-ep"})
		if _, err := e.store.SQL.Exec("INSERT INTO audit_logs(id,action,resource,status,metadata_json,created_at) VALUES(?,'racer.winner_unlocated',?,'warning',?,?)", mode, "task-"+mode, string(raw), e.svc.nowISO()); err != nil {
			t.Fatal(err)
		}
	}
	res := e.doJSON(t, "GET", "/api/pool/nodes", nil, true)
	var got struct {
		Alerts []struct{ Endpoint string } `json:"unlocated_winners"`
	}
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &got) != nil || len(got.Alerts) != 1 || got.Alerts[0].Endpoint != "live-ep" {
		t.Fatalf("账号删除后未定位端点缺失或混入另一模式，HTTP %d，记录数 %d", res.Code, len(got.Alerts))
	}
}
