package pool

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestPoolReleasesInvalidatedNodes(t *testing.T) {
	e := newPoolTestEnv(t)
	seedAccountAndColabNode(t, e.store, "a", "node", 100, 1, "2025-01-01T00:00:00Z", "")
	seedClearNode(t, e, "cleared", "colab", "T4", "stopped", 1)
	var got []string
	e.svc.SetOnNodeInvalidated(func(id string) { got = append(got, id) })
	e.op.keepAliveResult = KeepAliveResult{SessionGone: true}
	hb, err := e.svc.HeartbeatNode(t.Context(), "node", "test")
	if err != nil || !hb.SessionGone {
		t.Fatal("终止回执缺失", err)
	}
	result, err := e.svc.ClearStoppedNodes(t.Context(), []string{"cleared", "unknown"}, "test")
	if err != nil || result.Removed != 1 {
		t.Fatal("未删除测试实例", err)
	}
	if len(got) != 2 || got[0] != "node" || got[1] != "cleared" {
		t.Fatalf("隧道未清理 %v", got)
	}
}

func TestHeartbeatSurvivesRoutineSync(t *testing.T) {
	e := newPoolTestEnv(t)
	seedAccountAndColabNode(t, e.store, "a", "node", 100, 1, "2025-01-01T00:00:00Z", "")
	finish := gatedHeartbeat(t, e, time.Now().UTC(), heartbeatSample(58, 42, "new"), false)
	if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET colab_presence_revision=colab_presence_revision+1"); err != nil {
		t.Fatal(err)
	}
	hb := finish().hb
	if !hb.OK || !hb.TokenRefreshed || hb.VRAMUsedGB != 58 {
		t.Fatalf("普通同步吞掉本次新回执，刷新 %t 显存 %.2f", hb.TokenRefreshed, hb.VRAMUsedGB)
	}
}

func TestRestoreUnverifiedKeepsCLIName(t *testing.T) {
	e := newPoolTestEnv(t)
	seedAccountAndColabNode(t, e.store, "a", "node", 100, 1, "2025-01-01T00:00:00Z", "")
	if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET status='stopped',verified_stopped=0"); err != nil {
		t.Fatal(err)
	}
	e.op.orphans = map[string][]RemoteAssignment{"a": {{ColabEndpoint: "m-s-node", GPUType: "T4", CUPerHour: 1}}}
	if _, err := e.svc.ScanAccountsForUntracked(t.Context(), []string{"a"}, "test"); err != nil {
		t.Fatal(err)
	}
	requireClearCount(t, e, 1, "SELECT COUNT(*) FROM pool_nodes WHERE status='running' AND cli_session_name='sess-node'")
}

func TestVanishedGraceUnderstandsSQLTimestamp(t *testing.T) {
	e := newPoolTestEnv(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })
	seedAccountAndColabNode(t, e.store, "a", "node", 100, 1, "2026-01-01 11:59:59", "")
	nodes, err := e.svc.scanCandidates(t.Context(), "a", "live")
	if err != nil || len(nodes) != 1 {
		t.Fatal("未取候选", err)
	}
	if err := e.svc.markVanishedCloudNodes(t.Context(), "a", "live", nodes, nil, "test"); err != nil {
		t.Fatal(err)
	}
	requireClearCount(t, e, 1, "SELECT COUNT(*) FROM pool_nodes WHERE status='running'")
}

func TestRemoteNodesQueueAndPersistKnownStart(t *testing.T) {
	e := newPoolTestEnv(t)
	now := time.Now().UTC().Truncate(time.Second)
	seedAccountAndColabNode(t, e.store, "a", "node-race-0", 100, 1, now.Format(time.RFC3339), "")
	for i := 1; i < 5; i++ {
		id := fmt.Sprintf("node-colab-%d", i)
		if _, err := e.store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,source_type,gpu_type,mode,status,colab_endpoint,last_heartbeat_at,created_at,updated_at) VALUES(?,?,'a','colab','T4','live','running',?,?,?,?)`, id, id, id, now.Format(time.RFC3339), now.Format(time.RFC3339), now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}
	release := make(chan struct{})
	var calls atomic.Int32
	e.svc.SetRemoteNodeProbe(t.Context(), func(ctx context.Context, target RemoteNodeTarget) (RemoteNodeObservation, error) {
		<-release
		calls.Add(1)
		return RemoteNodeObservation{StartedAt: now.Add(-time.Hour)}, nil
	})
	err := e.svc.RefreshRemoteNodes(t.Context(), "a")
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(2 * time.Second)
	for {
		var n int
		if err := e.store.Reader().QueryRow("SELECT COUNT(*) FROM pool_nodes WHERE runtime_started_at=?", now.Add(-time.Hour).Format(time.RFC3339)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 5 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("5 台节点仅调度 %d，持久化 %d", calls.Load(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRemoteTransientFailureKeepsRecentSample(t *testing.T) {
	e := newPoolTestEnv(t)
	at := time.Now().UTC()
	e.svc.SetNowFunc(func() time.Time { return at })
	seedAccountAndColabNode(t, e.store, "a", "node-colab-one", 100, 1, at.Format(time.RFC3339), "")
	var calls int
	e.svc.SetRemoteNodeProbe(t.Context(), func(context.Context, RemoteNodeTarget) (RemoteNodeObservation, error) {
		calls++
		if calls == 2 {
			return RemoteNodeObservation{}, context.DeadlineExceeded
		}
		return RemoteNodeObservation{Models: []string{"fixture"}}, nil
	})
	for _, age := range []time.Duration{0, remoteRefresh, time.Minute} {
		at = at.Add(age)
		if err := e.svc.RefreshRemoteNodes(t.Context(), "a"); err != nil {
			t.Fatal(err)
		}
		c := e.svc.remote.Load()
		for end := time.Now().Add(2 * time.Second); ; {
			c.mu.Lock()
			done := len(c.slots) == 0
			c.mu.Unlock()
			if done {
				break
			}
			if time.Now().After(end) {
				t.Fatal("探测超时")
			}
			time.Sleep(time.Millisecond)
		}
		n, err := e.svc.GetNode(t.Context(), "node-colab-one")
		if err != nil || len(n.RemoteModels) != 1 {
			t.Errorf("瞬时超时丢弃有效样本 %v", err)
		}
	}
	if calls != 3 {
		t.Errorf("失败后的短退避未生效：%d", calls)
	}
}
