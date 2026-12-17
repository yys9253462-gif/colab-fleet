package training

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func s53StopNode(t *testing.T, svc *Service) {
	t.Helper()
	if _, err := svc.store.SQL.Exec("UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='node-v27'"); err != nil {
		t.Fatal(err)
	}
}

func s53WaitStatus(svc *Service, id string, want string, within time.Duration) Job {
	deadline := time.Now().Add(within)
	var j Job
	for time.Now().Before(deadline) {
		j, _ = svc.Get(context.Background(), id)
		if j.Status == want {
			return j
		}
		time.Sleep(5 * time.Millisecond)
	}
	return j
}

// s53SeedSaving 插入一个归档中的任务，并让本地监控卡在导出阶段（半开连接）。
func s53SeedSaving(t *testing.T) (*Service, string, chan struct{}, *atomic.Bool) {
	t.Helper()
	node := newV27NodeStub()
	svc, _, store, _ := setupV27TrainingFixture(t, node)
	now := core.UTCNowISO()
	jobID := "train-53a1b2c3d4e0"
	if _, err := store.SQL.Exec(`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, save_server, save_drive, created_at, updated_at)
 VALUES (?, 'voice', 'voxcpm2', 'zh', '停机归档', 'node-v27', 'saving', 1, 0, ?, ?)`, jobID, now, now); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(svc.jobDir(jobID), 0o700); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	released := &atomic.Bool{}
	node.onExport = func(execCtx context.Context) (string, error) {
		close(entered)
		<-execCtx.Done()
		released.Store(true)
		return "", errors.New("tunnel closed")
	}
	svc.Start(t.Context())
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("归档未进入导出阶段")
	}
	return svc, jobID, entered, released
}

// P1-33：归档中节点已确认停机，管理员可以立即停止任务，并打断本地挂起的导出。
func TestS53CancelSavingAfterNodeStopped(t *testing.T) {
	svc, jobID, _, released := s53SeedSaving(t)
	s53StopNode(t, svc)
	if err := svc.Cancel(t.Context(), jobID); err != nil {
		t.Fatalf("节点已确认停机，停止归档中的任务仍失败：%v", err)
	}
	j := s53WaitStatus(svc, jobID, StatusCancelled, time.Second)
	busy, _ := svc.HasActiveTrainingOnNode(t.Context(), "node-v27")
	deadline := time.Now().Add(time.Second)
	for !released.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if j.Status != StatusCancelled || busy || !released.Load() {
		t.Fatalf("停止后状态=%s 占用=%v 导出已打断=%v", j.Status, busy, released.Load())
	}
}

// P1-33：归档中节点已确认停机，后台巡检不再因本地监控挂起而跳过。
func TestS53RecoverSavingAfterNodeStopped(t *testing.T) {
	svc, jobID, _, released := s53SeedSaving(t)
	s53StopNode(t, svc)
	svc.RecoverStaleJobs(t.Context())
	j := s53WaitStatus(svc, jobID, StatusFailed, time.Second)
	if j.Status != StatusFailed || j.FinishedAt == "" {
		t.Fatalf("巡检未回收停机节点上的归档任务：status=%s", j.Status)
	}
	deadline := time.Now().Add(time.Second)
	for !released.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !released.Load() {
		t.Fatal("本地挂起的导出未被打断")
	}
}

// deadNode 模拟节点已停机时本地 requireLiveNode 拒绝所有命令。
type deadNode struct {
	*v27NodeStub
	calls atomic.Int64
}

func (n *deadNode) ExecNodeCommand(context.Context, string, string, time.Duration) (string, string, int, error) {
	n.calls.Add(1)
	return "", "", -1, errors.New("节点未在运行")
}

// P1-33：重启接管停机节点上的归档任务，首轮巡检直接结束，不误入待确认停止态。
func TestS53TakeoverSavingOnStoppedNode(t *testing.T) {
	node := &deadNode{v27NodeStub: newV27NodeStub()}
	svc, _, store, _ := setupV27TrainingFixture(t, node)
	now := core.UTCNowISO()
	jobID := "train-53b1b2c3d4e0"
	if _, err := store.SQL.Exec(`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, save_server, save_drive, created_at, updated_at)
 VALUES (?, 'voice', 'voxcpm2', 'zh', '停机归档', 'node-v27', 'saving', 1, 0, ?, ?)`, jobID, now, now); err != nil {
		t.Fatal(err)
	}
	s53StopNode(t, svc)
	svc.RecoverStaleJobs(t.Context())
	j := s53WaitStatus(svc, jobID, StatusFailed, time.Second)
	var token string
	_ = store.SQL.QueryRow("SELECT owner_token FROM training_jobs WHERE id=?", jobID).Scan(&token)
	if j.Status != StatusFailed || strings.HasPrefix(token, pendingExportFailPrefix) {
		t.Fatalf("首轮接管后状态=%s token=%q", j.Status, token)
	}
}

// P1-34：节点已确认停机时，训练状态查询第一次失败就结束任务，不再空转 9 轮。
func TestS53MonitorEndsSoonAfterNodeStopped(t *testing.T) {
	origPoll := pollInterval
	pollInterval = 200 * time.Millisecond
	t.Cleanup(func() { pollInterval = origPoll })
	node := &lostTransportNode{v27NodeStub: newV27NodeStub()}
	svc, _, store, _ := setupV27TrainingFixture(t, node)
	seedClaim(t, svc, StatusTraining, "")
	if _, err := store.SQL.Exec("UPDATE training_jobs SET owner_token='released', started_at=? WHERE id=?", time.Now().UTC().Format(time.RFC3339Nano), testClaimID); err != nil {
		t.Fatal(err)
	}
	svc.RecoverStaleJobs(t.Context())
	deadline := time.Now().Add(2 * time.Second)
	for node.statusCalls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	s53StopNode(t, svc)
	// 旧逻辑需再空转约 8 轮（1.6 秒）才核对停机状态；修复后下一轮查询失败即结束。
	j := s53WaitStatus(svc, testClaimID, StatusFailed, 800*time.Millisecond)
	if j.Status != StatusFailed {
		t.Fatalf("节点确认停机后 0.8 秒内仍未结束：status=%s statusCalls=%d", j.Status, node.statusCalls.Load())
	}
}

// P1-34：监控处于退避睡眠时节点确认停机，巡检应立即结束任务释放占用。
func TestS53RecoverWakesMonitorInBackoff(t *testing.T) {
	origPoll := pollInterval
	pollInterval = time.Minute
	t.Cleanup(func() { pollInterval = origPoll })
	node := &lostTransportNode{v27NodeStub: newV27NodeStub()}
	svc, _, store, _ := setupV27TrainingFixture(t, node)
	seedClaim(t, svc, StatusTraining, "")
	if _, err := store.SQL.Exec("UPDATE training_jobs SET owner_token='released', started_at=? WHERE id=?", time.Now().UTC().Format(time.RFC3339Nano), testClaimID); err != nil {
		t.Fatal(err)
	}
	svc.RecoverStaleJobs(t.Context())
	deadline := time.Now().Add(2 * time.Second)
	for node.statusCalls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	s53StopNode(t, svc)
	svc.RecoverStaleJobs(t.Context())
	j := s53WaitStatus(svc, testClaimID, StatusFailed, time.Second)
	busy, _ := svc.HasActiveTrainingOnNode(t.Context(), "node-v27")
	if j.Status != StatusFailed || busy {
		t.Fatalf("退避期间停卡未唤醒：status=%s busy=%v", j.Status, busy)
	}
}

// P1-34：启动回执丢失（started_at 为空）且启动流程已退出时，停止训练应下发远端取消而非恒返 409。
func TestS53CancelAfterLostLaunchReceipt(t *testing.T) {
	svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
	seedClaim(t, svc, StatusTraining, "")
	if _, err := store.SQL.Exec("UPDATE training_jobs SET owner_token='released', message=? WHERE id=?", lostTransportMessage, testClaimID); err != nil {
		t.Fatal(err)
	}
	if err := svc.Cancel(t.Context(), testClaimID); err != nil {
		t.Fatalf("界面提示可点停止训练，实际：%v", err)
	}
	if j, _ := svc.Get(t.Context(), testClaimID); j.Status != StatusCancelled {
		t.Fatalf("停止后状态=%s", j.Status)
	}
}

// P1-34：启动流程仍在进行（launching）时保持拒绝，避免与启动回执竞争。
func TestS53CancelRejectedWhileLaunching(t *testing.T) {
	svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
	seedClaim(t, svc, StatusTraining, "")
	if _, err := store.SQL.Exec("UPDATE training_jobs SET owner_token='released' WHERE id=?", testClaimID); err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	svc.launching[testClaimID] = true
	svc.mu.Unlock()
	if err := svc.Cancel(t.Context(), testClaimID); !errors.Is(err, ErrConflict) {
		t.Fatalf("启动流程进行中应拒绝停止，实际 %v", err)
	}
}
