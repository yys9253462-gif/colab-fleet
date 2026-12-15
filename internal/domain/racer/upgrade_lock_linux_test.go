package racer

import (
	"golang.org/x/sys/unix"
	"os"
	"testing"
)

func TestLinuxUpgradeLockBlocksLateRecoveryAndNewTasks(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	if _, err := env.store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,mode,max_attempts,created_at,suspend_requested) VALUES('late','test','queued','live',0,'2026-01-01',-1)"); err != nil {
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
	if n, err := env.svc.RecoverInterruptedTasks(ctx); err != nil || n != 0 {
		t.Fatalf("验证锁期间不应恢复，实际 %d %v", n, err)
	}
	if _, err := env.svc.StartTask(ctx, StartRacerRequest{MaxAttempts: 1}, "test"); err == nil {
		t.Fatal("未就绪时允许新申请")
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if validatingUpgrade() {
		t.Fatal("解除验证锁后仍然禁止恢复")
	}
}
