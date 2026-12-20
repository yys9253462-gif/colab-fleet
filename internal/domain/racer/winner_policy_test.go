package racer

import (
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"strings"
	"testing"
)

func TestR44WinnerRespectsTaskAndManualKeepAlive(t *testing.T) {
	for _, manual := range []bool{false, true} {
		e := newRacerTestEnv(t, nil, nil)
		if _, err := e.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET colab_endpoint='ep',keep_alive_enabled=1,keep_alive_interval_seconds=300"); err != nil {
			t.Fatal(err)
		}
		if manual {
			ps := pool.NewService(e.store, e.svc.vault, e.memBus, e.memBus, core.ModeLive, nil)
			n := 600
			if _, err := ps.ToggleKeepAlive(t.Context(), "held-gpu", pool.KeepAliveToggleRequest{Enabled: true, IntervalSeconds: &n}, "admin"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e.store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,mode,owner_id,created_at,auto_keep_alive)VALUES('w','w','running','live',?,'2026-01-01',0)", e.svc.eventSource); err != nil {
			t.Fatal(err)
		}
		w := winnerEntry{account: candidateAccount{id: "acc-r1"}, res: autoCard("acc-r1", "ep")}
		off := false
		id, err := e.svc.persistWinnerNode(t.Context(), "w", &w, StartRacerRequest{AutoKeepAlive: &off}, false, 300, core.UTCNowISO())
		if err != nil || id != "held-gpu" {
			t.Fatal("合并失败", err)
		}
		var enabled bool
		var interval int
		if err = e.store.Reader().QueryRow("SELECT keep_alive_enabled,keep_alive_interval_seconds FROM pool_nodes WHERE id=?", id).Scan(&enabled, &interval); err != nil || enabled != manual || manual && interval != 600 {
			t.Errorf("手动改过=%t，合并结果 %t / %d", manual, enabled, interval)
		}
	}
}
func TestR44WebWinnerRecordsIdentity(t *testing.T) {
	for _, public := range []bool{true, false} {
		e := newRacerTestEnv(t, nil, nil)
		if _, err := e.store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,mode,owner_id,created_at)VALUES('w','w','running','live',?,'2026-01-01')", e.svc.eventSource); err != nil {
			t.Fatal(err)
		}
		card := autoCard("acc-r1", "web")
		card.PublicV1Beta = public
		w := winnerEntry{account: candidateAccount{id: "acc-r1"}, res: card}
		id, err := e.svc.persistWinnerNode(t.Context(), "w", &w, StartRacerRequest{}, true, 300, core.UTCNowISO())
		if err != nil {
			t.Fatal(err)
		}
		var hash string
		if err = e.store.Reader().QueryRow("SELECT account_owner_hash FROM pool_nodes WHERE id=?", id).Scan(&hash); err != nil || hash != core.HashToken("r1@example.test") {
			t.Errorf("网页通道未记录原始身份，公开接口=%t", public)
		}
	}
}
func TestR44ManualKeepAliveStopMessage(t *testing.T) {
	e, _ := reviewFixture(t, nil)
	if _, err := e.store.SQL.Exec(`UPDATE racer_tasks SET owner_heartbeat_at='2026-01-01',max_attempts=0,auto_keep_alive=0,review_json='{"Owned":{"AccountID":"acc-r1","Claim":{"Endpoint":"winner"}}}' WHERE id='window'`); err != nil {
		t.Fatal(err)
	}
	out, err := e.svc.StopTask(t.Context(), "window", "test")
	if err != nil || !strings.Contains(out.Message, "手动") || strings.Contains(out.Message, "保活仍保持关闭") {
		t.Errorf("回执未体现手动设置优先，%s", out.Message)
	}
}
