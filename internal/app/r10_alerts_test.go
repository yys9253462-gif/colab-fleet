package app

import "testing"

func TestR10AlertMapping(t *testing.T) {
	if j, ok := racerAlert([]byte(`{"type":"winner_locked","task_id":"t1","message":"拿到 A100"}`)); !ok || j.event != AlertRacerWon {
		t.Fatalf("抢卡成功应触发告警: %+v %v", j, ok)
	}
	if j, ok := racerAlert([]byte(`{"type":"task_failed","task_id":"t1","message":"超时"}`)); !ok || j.event != AlertRacerFailed {
		t.Fatalf("抢卡失败应触发告警: %+v %v", j, ok)
	}
	if _, ok := racerAlert([]byte(`{"type":"probe","message":"x"}`)); ok {
		t.Fatal("普通探测事件不应触发告警")
	}
	if j, ok := poolAlert([]byte(`{"type":"keep_alive_session_gone","message":"回收"}`)); !ok || j.event != AlertNodeSessionGone {
		t.Fatalf("节点回收应触发告警: %+v %v", j, ok)
	}
}
