package training

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// lostTransportNode 模拟训练启动后状态查询持续断线（远端实际仍可能在跑）。
type lostTransportNode struct {
	*v27NodeStub
	statusCalls atomic.Int64
}

func (n *lostTransportNode) ExecNodeCommand(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
	if strings.Contains(cmd, "voice_train.py status ") {
		n.statusCalls.Add(1)
		return "", "", -1, errors.New("dial tcp: i/o timeout")
	}
	return n.v27NodeStub.ExecNodeCommand(ctx, nodeID, cmd, timeout)
}

// TestP1T02LostTransportKeepsNodeReservedUntilStopConfirmed 验证连续查不到训练状态时不释放节点占用，
// 任务标为失联待核并继续退避巡检；节点在显卡池确认停机后才结束任务、释放占用。
func TestP1T02LostTransportKeepsNodeReservedUntilStopConfirmed(t *testing.T) {
	origPoll := pollInterval
	pollInterval = time.Millisecond
	t.Cleanup(func() { pollInterval = origPoll })

	node := &lostTransportNode{v27NodeStub: newV27NodeStub()}
	svc, _, store, _ := setupV27TrainingFixture(t, node)
	seedClaim(t, svc, StatusTraining, "")
	if _, err := store.SQL.Exec("UPDATE training_jobs SET owner_token='released', started_at=? WHERE id=?", time.Now().UTC().Format(time.RFC3339Nano), testClaimID); err != nil {
		t.Fatal(err)
	}
	svc.RecoverStaleJobs(t.Context())

	deadline := time.Now().Add(5 * time.Second)
	for node.statusCalls.Load() < 15 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	j, err := svc.Get(t.Context(), testClaimID)
	if err != nil {
		t.Fatal(err)
	}
	busy, err := svc.HasActiveTrainingOnNode(t.Context(), "node-v27")
	if err != nil {
		t.Fatal(err)
	}
	if calls := node.statusCalls.Load(); calls < 15 || j.Status != StatusTraining || j.FinishedAt != "" || !busy {
		t.Fatalf("连续失联后释放了节点占用：statusCalls=%d status=%s finished=%q busy=%v error=%q", calls, j.Status, j.FinishedAt, busy, j.Error)
	}
	if !strings.Contains(j.Message, "失联待核") {
		t.Fatalf("失联任务未标为失联待核：message=%q", j.Message)
	}

	// 人工在显卡池确认节点已停机后，巡检才结束任务并释放占用。
	if _, err := store.SQL.Exec("UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='node-v27'"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if busy, _ = svc.HasActiveTrainingOnNode(t.Context(), "node-v27"); !busy {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if busy {
		t.Fatal("节点已确认停机后仍未释放训练占用")
	}
	j, _ = svc.Get(t.Context(), testClaimID)
	if j.Status != StatusFailed || j.FinishedAt == "" {
		t.Fatalf("确认停机后任务应结束为 failed：status=%s finished=%q", j.Status, j.FinishedAt)
	}
	svc.Shutdown()
}
