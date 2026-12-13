package pool

import (
	"testing"
	"time"
)

func TestStopIgnoresOtherWindowsAndSplitsUnassignedCharge(t *testing.T) {
	e := newPoolTestEnv(t)
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	at := start.Format(time.RFC3339)
	seedAccountAndColabNode(t, e.store, "a", "n1", 100, 10, at, "")
	if _, err := e.store.SQL.Exec("INSERT INTO pool_nodes(id,name,account_id,source_type,status,mode,cu_per_hour,gpu_type,created_at,updated_at,last_heartbeat_at) VALUES('n2','n','a','colab','running','live',10,'T4',?,?,?)", at, at, at); err != nil {
		t.Fatal(err)
	}
	for i, delta := range []time.Duration{-time.Minute, time.Minute, 61 * time.Minute} {
		if _, err := e.store.SQL.Exec("INSERT INTO ledger_records(id,account_id,gpu_type,cu_consumed,mode,note,created_at) VALUES(?,'a','',4,'live',?,?)", i, LiveBalanceSyncLedgerNotePrefix, start.Add(delta).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := e.store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, id := range []string{"n1", "n2"} {
		plan, err := ComputeStopSettlement(t.Context(), tx, "a", id, "live", 10, at, start.Add(time.Hour))
		if err != nil || plan.AlreadySyncedCU != 2 {
			t.Errorf("同笔账号流水重复抵扣或时间越界 %s %g %v", id, plan.AlreadySyncedCU, err)
		}
	}
}
