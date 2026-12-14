package training

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"
	"time"
)

func TestPreparationRejectedAfterShutdown(t *testing.T) {
	svc, _, _, _ := setupV27TrainingFixture(t, newV27NodeStub())
	svc.Shutdown()
	_, err := svc.Create(t.Context(), CreateInput{Name: "停机", NodeID: "node-v27", AudioB64: base64.StdEncoding.EncodeToString(makeTestWAV(62, 16000))})
	if !errors.Is(err, ErrConflict) {
		t.Errorf("已停机服务仍接受准备：%v", err)
	}
}

func TestFreshLegacyPreparationNotReaped(t *testing.T) {
	svc, _, _, _ := setupV27TrainingFixture(t, newV27NodeStub())
	seedClaim(t, svc, StatusPreparing, "")
	svc.RecoverStaleJobs(t.Context())
	if j, err := svc.Get(t.Context(), testClaimID); err != nil || j.Status != StatusPreparing {
		t.Fatalf("误回收旧版本正在准备的任务：%s %v", j.Status, err)
	}
}

func TestPreparingCancellationRequiresRemoteReceipt(t *testing.T) {
	node := &cancelCheckNode{v27NodeStub: newV27NodeStub()}
	svc, _, _, _ := setupV27TrainingFixture(t, node)
	seedClaim(t, svc, StatusPreparing, "A")
	if err := svc.Cancel(t.Context(), testClaimID); err == nil {
		t.Error("未确认远端停止就释放了准备任务")
	}
	if busy, err := svc.HasActiveTrainingOnNode(t.Context(), "node-v27"); !busy || err != nil {
		t.Fatalf("远端状态未知仍应阻止训练：busy=%v err=%v", busy, err)
	}
}

type cancelCheckNode struct{ *v27NodeStub }

func (n *cancelCheckNode) ExecNodeCommand(context.Context, string, string, time.Duration) (string, string, int, error) {
	return "", "", 1, errors.New("无回执")
}

func TestPersistentHeartbeatFailuresCancelOldWorker(t *testing.T) {
	svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
	seedClaim(t, svc, StatusTraining, "A")
	if _, err := store.SQL.Exec("CREATE TRIGGER block_renew BEFORE UPDATE OF owner_heartbeat_at ON training_jobs BEGIN SELECT RAISE(FAIL,'模拟数据库中断'); END"); err != nil {
		t.Fatal(err)
	}
	oldInterval, oldTimeout := ownerHeartbeatInterval, staleOwnerTimeout
	ownerHeartbeatInterval, staleOwnerTimeout = 10*time.Millisecond, 100*time.Millisecond
	defer func() { ownerHeartbeatInterval, staleOwnerTimeout = oldInterval, oldTimeout }()
	done := make(chan struct{})
	stop := svc.runOwnerHeartbeat(ownerLease{owner: "A"}.bind(t.Context()), testClaimID, []string{StatusTraining}, func() { close(done) })
	defer stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("无法续租的工作协程没有退出")
	}
}
