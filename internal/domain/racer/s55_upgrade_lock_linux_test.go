//go:build linux

package racer

import (
	"encoding/json"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestS55M0405LinuxUpgradeLockBlocksStaleOwnerRecovery 验证 S55-P2-13（M04-05）：
// 面板升级候选新版持有 /proc/self/exe 排他验证锁期间（validatingUpgrade()==true），
// 集群失联回收 recoverStaleOwners 与 recoverStaleOpenClaims 必须拦截，不得提前抢占任务、写死终态或接触云端。
func TestS55M0405LinuxUpgradeLockBlocksStaleOwnerRecovery(t *testing.T) {
	var reads atomic.Int32
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
		reads.Add(1)
		return ReviewSnapshot{Kind: "cli"}, nil
	}}
	e := newRacerTestEnv(t, a, nil)
	ctx := t.Context()
	oldBeat := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)

	cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
		"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-upgrade"}}},
	}})
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
	) VALUES
		('s55-m0405-open', '失联未闭合任务', 'succeeded', 'live', 'dead-owner', ?, 0, 0, ?, ?),
		('s55-m0405-plain', '失联普通任务', 'running', 'live', 'dead-owner', ?, 1, 0, '{}', ?)`,
		oldBeat, string(cp), oldBeat, oldBeat, oldBeat); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }()

	if err := e.svc.recoverStaleOwners(ctx, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 0 {
		t.Fatalf("M04-05 复现：升级验证锁期间 recoverStaleOwners 提前接触云端，reads=%d", reads.Load())
	}

	// 直接调用 recoverStaleOpenClaims 也必须被门禁拦截。
	settled, err := e.svc.recoverStaleOpenClaims(ctx, "s55-m0405-open", "succeeded", "live", "dead-owner", oldBeat, oldBeat, string(cp), time.Now().UTC(), time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	if settled || reads.Load() != 0 {
		t.Fatalf("M04-05 复现：升级验证锁期间 recoverStaleOpenClaims 提前抢占接触云端，settled=%v reads=%d", settled, reads.Load())
	}

	// 验证普通失联任务与未闭合任务均保持原 owner_id 与 finished_at IS NULL，未被提前写死终态。
	for _, id := range []string{"s55-m0405-open", "s55-m0405-plain"} {
		var owner string
		var finNull bool
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT owner_id, finished_at IS NULL FROM racer_tasks WHERE id=?`, id).Scan(&owner, &finNull); err != nil {
			t.Fatal(err)
		}
		if owner != "dead-owner" || !finNull {
			t.Fatalf("M04-05 复现：升级验证锁期间任务 %s 被提前改写，owner=%q finNull=%v", id, owner, finNull)
		}
	}

	// 放锁后应正常完成失联回收与云端核对。
	if err := unix.Flock(int(f.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.recoverStaleOwners(ctx, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if reads.Load() == 0 {
		t.Fatal("解除验证锁后应正常执行失联未闭合任务核对")
	}
}
