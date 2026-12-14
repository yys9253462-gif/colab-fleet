package pool

import (
	"errors"
	"testing"
	"time"
)

func TestR35SSHPartialUpdate(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	if _, err := e.store.SQL.Exec(`INSERT INTO pool_nodes(id,name,source_type,gpu_type,ssh_host,ssh_port,ssh_user,ssh_auth_type,endpoint_url,status,last_heartbeat_at,created_at,updated_at)
 VALUES('ssh','ssh','ssh','T4','server.example.org',22,'tester','password','ssh://tester@server.example.org:22','running','','','original')`); err != nil {
		t.Fatal(err)
	}
	n, err := e.svc.GetNode(ctx, "ssh")
	if err != nil {
		t.Fatal(err)
	}
	req := UpdateNodeRequest{SSHHost: n.SSHHost, SSHPort: &n.SSHPort, SSHUser: n.SSHUser, SSHAuthType: n.SSHAuthType, GPUType: &n.GPUType, Status: &n.Status}
	var sets []string
	var args []any
	changed, status, err := e.svc.appendSSHUpdates(ctx, n, &sets, &args, req)
	if err != nil || changed || status || len(sets) != 0 || len(args) != 0 {
		t.Errorf("未变列进入写集合 %v %v", sets, err)
	}
	if got, err := e.svc.UpdateNode(ctx, n.ID, req, "test"); err != nil || got.UpdatedAt != "original" {
		t.Errorf("原样保存更新时间 %s %v", got.UpdatedAt, err)
	}
	blank := "   "
	if _, err := e.svc.UpdateNode(ctx, n.ID, UpdateNodeRequest{SSHCredential: &blank}, "test"); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("接受空白凭据 %v", err)
	}
	if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET ssh_auth_type=NULL WHERE id='ssh'"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.UpdateNode(ctx, n.ID, UpdateNodeRequest{SSHAuthType: n.SSHAuthType}, "test"); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("历史未知认证方式未要求新凭据 %v", err)
	}
}

func TestR35StopChecksTrainingWithoutHook(t *testing.T) {
	e := newPoolTestEnv(t)
	seedAccountAndColabNode(t, e.store, "a", "node", 100, 1, time.Now().UTC().Format(time.RFC3339), "")
	if _, err := e.store.SQL.Exec("INSERT INTO training_jobs(id,name,node_id,status,created_at,updated_at) VALUES('train-000000000001','fixture','node','preparing','','')"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.StopNode(t.Context(), "node", StopNodeRequest{}, "test"); !errors.Is(err, ErrNodeStateConflict) || e.op.releaseCalls != 0 {
		t.Errorf("训练中发起停机 %v %d", err, e.op.releaseCalls)
	}
}

func TestR35StopCreationChangeIsConflict(t *testing.T) {
	e := newPoolTestEnv(t)
	seedAccountAndColabNode(t, e.store, "a", "node", 100, 1, time.Now().UTC().Format(time.RFC3339), "")
	if _, err := e.store.SQL.Exec("CREATE TRIGGER revive AFTER INSERT ON training_node_guards BEGIN UPDATE pool_nodes SET created_at='2025-01-01T00:00:00Z' WHERE id=NEW.node_id; END"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.StopNode(t.Context(), "node", StopNodeRequest{Force: true}, "test"); !errors.Is(err, ErrNodeStateConflict) || e.op.releaseCalls != 0 {
		t.Errorf("重建时应拒绝旧回执并提示刷新 %v %d", err, e.op.releaseCalls)
	}
}
