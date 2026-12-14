package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/training"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 只模拟远端回执。控制面仍通过真实协调锁、节点状态和任务归属条件恢复。
type recoveryNodeStub struct {
	training.NodeOps
	calls      atomic.Int32
	idleChecks atomic.Int32
}

func (n *recoveryNodeStub) ExecNodeCommand(_ context.Context, node, command string, _ time.Duration) (string, string, int, error) {
	// 没有原始阶段标识的历史任务只能查询空闲证据，不能发出停止指令。
	if node == "legacy" && strings.Contains(command, `"verify_idle":true`) && !strings.Contains(command, `"token":`) {
		n.idleChecks.Add(1)
		return `__NEXUS_TRAIN__{"ok":true,"idle":false}`, "", 0, nil
	}
	n.calls.Add(1)
	if !strings.Contains(command, "voice_train.py cancel '/content/nexus_train/train-") ||
		!strings.Contains(command, `"stage":"prep"`) || !strings.Contains(command, `"token":"prep-`+node+`"`) {
		return "", "", 1, fmt.Errorf("停止请求未携带原任务的准备阶段标识")
	}
	if node == "uncertain" {
		return `__NEXUS_TRAIN__{"ok":true,"stopped":false}`, "", 0, nil
	}
	return `__NEXUS_TRAIN__{"ok":true,"stopped":true}`, "", 0, nil
}

func installRecoveryStub(a *Application) *recoveryNodeStub {
	node := &recoveryNodeStub{}
	a.Training.BeginShutdown()
	a.Training = training.NewService(a.Store, node, nil, nil, a.Settings.DataDir, a.Settings.Mode)
	a.Training.SetInstanceID(a.instanceID)
	a.Training.SetClusterOwnership(true)
	return node
}

func seedPreparingJob(t *testing.T, a *Application, id, node, token string) {
	t.Helper()
	if _, err := a.Store.SQL.ExecContext(t.Context(), `INSERT INTO pool_nodes(id,name,gpu_type,status,mode,last_heartbeat_at,created_at,updated_at)
 VALUES(?,?,'T4','running','live','','','') ON CONFLICT(id) DO NOTHING`, node, node); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.SQL.ExecContext(t.Context(), `INSERT INTO training_jobs(id,name,node_id,status,created_at,updated_at,owner_token)
 VALUES(?,?,?,'preparing','2020-01-01T00:00:00Z','2020-01-01T00:00:00Z',?)`, id, id, node, token); err != nil {
		t.Fatal(err)
	}
}

func waitForConfirmedRecovery(t *testing.T, a *Application, id string) {
	t.Helper()
	var status, finished, token string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := a.Store.Reader().QueryRowContext(t.Context(), "SELECT status,finished_at,owner_token FROM training_jobs WHERE id=?", id).Scan(&status, &finished, &token); err != nil {
			t.Fatal(err)
		}
		if status == "failed" && finished != "" && token == "" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("控制面未在确认停止后完成回收，任务 %s 状态 %s", id, status)
}

func TestAuditControlRecoversTraining(t *testing.T) {
	a := newTestApp(t, core.RoleControl, core.ModeLive)
	a.updates = nil
	stub := installRecoveryStub(a)
	seedPreparingJob(t, a, "train-000000000001", "confirmed", "prep-confirmed")
	seedPreparingJob(t, a, "train-000000000002", "uncertain", "prep-uncertain")
	seedPreparingJob(t, a, "train-000000000003", "legacy", "")
	a.StartWorkers(t.Context())
	waitForConfirmedRecovery(t, a, "train-000000000001")
	// 等首轮扫描释放未确认任务的临时租约，确保观察的是回执后的状态。
	deadline := time.Now().Add(2 * time.Second)
	for {
		var owner string
		if err := a.Store.Reader().QueryRow("SELECT owner_id FROM training_jobs WHERE node_id='uncertain'").Scan(&owner); err != nil {
			t.Fatal(err)
		}
		if stub.calls.Load() == 2 && stub.idleChecks.Load() == 1 && owner == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("应核对两次停止回执和一次历史任务空闲证明，实际 %d/%d", stub.calls.Load(), stub.idleChecks.Load())
		}
		time.Sleep(15 * time.Millisecond)
	}
	for _, node := range []string{"legacy", "uncertain", "confirmed"} {
		busy, err := a.Training.HasActiveTrainingOnNode(t.Context(), node)
		if err != nil || busy != (node != "confirmed") {
			t.Errorf("节点 %s 占用状态错误 busy=%t err=%v", node, busy, err)
		}
	}
	var token string
	if err := a.Store.Reader().QueryRow("SELECT owner_token FROM training_jobs WHERE node_id='uncertain'").Scan(&token); err != nil || token != "prep-uncertain" {
		t.Error("未确认的准备任务失去重试标识")
	}
}

func TestAuditDriveEmptyAuthorization(t *testing.T) {
	b := &colabRuntimeBridge{}
	ch := make(chan struct{})
	close(ch)
	b.driveMounts.m = map[string]*driveMountAttempt{"n": {mount: &colab.DriveMount{}, ready: ch}}
	if b.FinishDriveMount(t.Context(), "n") == nil {
		t.Fatal("无授权链接应明确失败")
	}
}

type auditPanicTransport struct{}

func (auditPanicTransport) RoundTrip(*http.Request) (*http.Response, error) { panic("模拟异常") }
func TestAuditPanelCheckPanicReleasesWaiters(t *testing.T) {
	c := &panelUpdateChecker{client: &http.Client{Transport: auditPanicTransport{}}}
	func() { defer func() { _ = recover() }(); _ = c.check(t.Context(), 0) }()
	if c.inFlight != nil {
		t.Fatal("异常后仍占用检查更新通道")
	}
}
