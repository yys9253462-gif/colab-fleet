package racer

import (
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func insertSucceededWithOpenClaim(t *testing.T, e *racerTestEnv) {
	t.Helper()
	cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer"}}}}}
	raw, _ := json.Marshal(cp)
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,owner_id,owner_heartbeat_at,max_attempts,review_json,created_at)
	    VALUES('crashed','test','succeeded','live','old-owner',?,0,?,?)`, now, string(raw), now); err != nil {
		t.Fatal(err)
	}
}

// 胜卡入池后、延迟补查前崩溃：重启只核对未闭合线索，查到就双查释放，不发新申请，完成后再写结束时间。
func TestP1R06RestartRechecksOpenClaimsAfterWin(t *testing.T) {
	var reads atomic.Int32
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
		reads.Add(1)
		return ReviewSnapshot{Kind: "cli", Owned: []*AllocateResult{autoCard("acc-r1", "late-ep")}}, nil
	}}
	e := newRacerTestEnv(t, a, nil)
	insertSucceededWithOpenClaim(t, e)
	if _, err := e.svc.RecoverInterruptedTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	var finished bool
	_ = e.store.SQL.QueryRow("SELECT finished_at IS NOT NULL FROM racer_tasks WHERE id='crashed'").Scan(&finished)
	released := slices.ContainsFunc(a.releasedSnapshot(), func(r ReleaseRequest) bool { return r.ColabEndpoint == "late-ep" })
	if reads.Load() == 0 || !released || !finished {
		t.Fatalf("reads=%d released=%v finished=%v", reads.Load(), released, finished)
	}
}

// 查不清时写持久告警，仍写结束时间。
func TestP1R06RestartWarnsWhenOpenClaimUnresolved(t *testing.T) {
	var reads atomic.Int32
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
		reads.Add(1)
		return ReviewSnapshot{}, errors.New("清单读取失败")
	}}
	e := newRacerTestEnv(t, a, nil)
	insertSucceededWithOpenClaim(t, e)
	if _, err := e.svc.RecoverInterruptedTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	var finished bool
	var warnings int
	_ = e.store.SQL.QueryRow("SELECT finished_at IS NOT NULL FROM racer_tasks WHERE id='crashed'").Scan(&finished)
	_ = e.store.SQL.QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='crashed'").Scan(&warnings)
	if reads.Load() == 0 || warnings != 1 || !finished {
		t.Fatalf("reads=%d warnings=%d finished=%v", reads.Load(), warnings, finished)
	}
}
