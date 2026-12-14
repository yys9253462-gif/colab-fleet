package app

import (
	"context"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"net/http"
	"testing"
	"time"
)

func TestAuditControlRecoversTraining(t *testing.T) {
	// 仅操作临时库中的 preparing 记录，没有节点、账号或远端训练进程。
	a := newTestApp(t, core.RoleControl, core.ModeLive)
	_, err := a.Store.SQL.Exec(`INSERT INTO training_jobs (id,name,node_id,status,created_at,updated_at) VALUES ('audit','示例','demo','preparing','2026','2026')`)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a.updates = nil
	a.StartWorkers(ctx)
	var status string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err = a.Store.Reader().QueryRow("SELECT status FROM training_jobs WHERE id='audit'").Scan(&status); err == nil && status == "failed" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Errorf("控制面重启应异步恢复未完成的准备任务：%s %v", status, err)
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
