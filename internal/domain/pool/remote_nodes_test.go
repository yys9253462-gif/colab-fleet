package pool

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestRemoteNodeDiscoveryUsesVerifiedObservation(t *testing.T) {
	e := newPoolTestEnv(t)
	now := time.Now().UTC().Truncate(time.Second)
	created := now.Add(-time.Minute).Format(time.RFC3339)
	const id = "node-colab-discovered"
	seedAccountAndColabNode(t, e.store, "owner", id, 100, 12.35, created, "")
	if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET cli_session_name=NULL,vram_used_gb=0,gpu_util_percent=0 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	estimate := now.Add(-23 * time.Hour)
	e.svc.SetRemoteNodeProbe(t.Context(), func(ctx context.Context, target RemoteNodeTarget) (RemoteNodeObservation, error) {
		if target.NodeID != id || target.Endpoint != "m-s-"+id || target.AccountID != "owner" || target.SessionName != "" {
			t.Error("观测目标错误")
		}
		temp := 49.0
		return RemoteNodeObservation{Models: []string{"Example/Test"}, EstimatedAt: estimate, Telemetry: &TelemetrySnapshot{VRAMTotalGB: 96, VRAMUsedGB: 72, GPUUtilPercent: 34, GPUTemperatureC: &temp}}, nil
	})
	var view struct {
		Items []struct {
			Models   []string `json:"remote_models"`
			Observed string   `json:"remote_observed_at"`
			Estimate string   `json:"runtime_estimated_at"`
			Started  string   `json:"runtime_started_at"`
			Created  string   `json:"created_at"`
			Used     float64  `json:"vram_used_gb"`
			Util     float64  `json:"gpu_util_percent"`
			Temp     float64  `json:"gpu_temperature_c"`
		}
		Stats PoolStats
	}
	deadline := time.Now().Add(time.Second)
	for {
		r := e.doJSON(t, http.MethodGet, "/api/pool/nodes", nil, true)
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &view) != nil || len(view.Items) != 1 {
			t.Fatalf("读取节点列表失败，HTTP %d", r.Code)
		}
		if view.Items[0].Observed != "" || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	n := view.Items[0]
	if n.Observed == "" || len(n.Models) != 1 || n.Models[0] != "Example/Test" || n.Estimate != estimate.Format(time.RFC3339) || n.Used != 72 || n.Util != 34 || n.Temp != 49 || view.Stats.UsedVRAMGB != 72 {
		t.Fatalf("异地纳管未自动取得模型、开卡估计时间和显卡遥测：%+v", n)
	}
	if n.Created != created || n.Started != "" {
		t.Fatal("估算值不应替换纳管时间或官方开卡时间")
	}
	var unchanged bool
	if err := e.store.Reader().QueryRow(`SELECT created_at=? AND runtime_started_at IS NULL AND vram_used_gb=0 AND NOT EXISTS(SELECT 1 FROM recipe_deployments) FROM pool_nodes WHERE id=?`, created, id).Scan(&unchanged); err != nil || !unchanged {
		t.Fatalf("只读观测不应写回数据库：%v", err)
	}
}

func TestRemoteNodeObservationsAreScopedAndExpiring(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	e.svc.SetNowFunc(func() time.Time { return now })
	const id = "node-orphan-acquired"
	seedAccountAndColabNode(t, e.store, "owner", id, 100, 12.35, now.Format(time.RFC3339), "")
	call := 0
	e.svc.SetRemoteNodeProbe(ctx, func(_ context.Context, target RemoteNodeTarget) (RemoteNodeObservation, error) {
		call++
		if call > 1 {
			return RemoteNodeObservation{}, context.DeadlineExceeded
		}
		return RemoteNodeObservation{Models: []string{"one"}, EstimatedAt: now.Add(-time.Hour)}, nil
	})
	refresh := func() {
		t.Helper()
		if err := e.svc.RefreshRemoteNodes(ctx, "owner"); err != nil {
			t.Fatal(err)
		}
		c := e.svc.remote.Load()
		for end := time.Now().Add(time.Second); ; {
			c.mu.Lock()
			done := len(c.slots) == 0
			c.mu.Unlock()
			if done {
				return
			}
			if time.Now().After(end) {
				t.Fatal("未完成只读刷新")
			}
			time.Sleep(time.Millisecond)
		}
	}
	get := func() NodeOut {
		t.Helper()
		n, err := e.svc.GetNode(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	refresh()
	refresh()
	if call != 1 {
		t.Fatalf("重复同步未合并，探测 %d 次", call)
	}
	n := get()
	if len(n.RemoteModels) != 1 || n.RuntimeEstimatedAt == nil {
		t.Fatal("账号同步后未见到远端记录")
	}
	n.RemoteModels[0] = "changed"
	if get().RemoteModels[0] != "one" {
		t.Fatal("调用方改动污染了缓存")
	}
	for _, change := range []string{
		"colab_endpoint='another-endpoint'", "cli_session_name='new-name'", "status='stopped'", "mode='simulation'",
	} {
		if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET " + change); err != nil {
			t.Fatal(err)
		}
		if get().RemoteObservedAt != nil {
			t.Fatalf("节点变化后仍使用旧实例的观测：%s", change)
		}
		if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET status='running',mode='live',cli_session_name=?,colab_endpoint=?,zero_cu_t4=0", "sess-"+id, "m-s-"+id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.store.SQL.Exec("INSERT OR REPLACE INTO system_settings (key,value_json,updated_at) VALUES ('runtime_mode','\"simulation\"',?)", now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if get().RemoteObservedAt != nil {
		t.Error("演练模式不应显示真实运行时观测")
	}
	if _, err := e.store.SQL.Exec("UPDATE system_settings SET value_json='\"live\"' WHERE key='runtime_mode'"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	if get().RemoteObservedAt != nil {
		t.Fatal("仍展示过期观测")
	}
	refresh()
	if call != 2 || get().RemoteObservedAt != nil {
		t.Fatal("超时未回退至待核实")
	}
}

func TestRemoteNodeProbeCancellationAndBoundedConcurrency(t *testing.T) {
	lifetime, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &Service{}
	ready := make(chan struct{}, 10)
	stopped := make(chan struct{}, 10)
	s.SetRemoteNodeProbe(lifetime, func(ctx context.Context, target RemoteNodeTarget) (RemoteNodeObservation, error) {
		ready <- struct{}{}
		<-ctx.Done()
		stopped <- struct{}{}
		return RemoteNodeObservation{Models: []string{"ignored"}}, nil
	})
	account, ep := "owner", "endpoint"
	n := NodeOut{SourceType: "colab", Status: "running", Mode: "live", AccountID: &account, ColabEndpoint: &ep, remoteEligible: true}
	for _, id := range []string{"node-race-local", "node-colab-discovered", "node-colab-discovered", "node-adopt-two", "node-orphan-three"} {
		n.ID = id
		s.observeRemoteNode(&n, true)
	}
	for range 2 {
		select {
		case <-ready:
		case <-time.After(time.Second):
			t.Fatal("未启动并发只读刷新")
		}
	}
	c := s.remote.Load()
	c.mu.Lock()
	records := len(c.records)
	c.mu.Unlock()
	if records != 2 {
		t.Fatalf("超出并发界限或重复观测：%d", records)
	}
	cancel()
	for range 2 {
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("停止服务未取消观测")
		}
	}
	if len(ready) != 0 {
		t.Fatal("启动额外的观测")
	}
}

func TestRemoteNodeRejectsInconsistentAndUnsafeValues(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	n := NodeOut{CreatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339), VRAMUsedGB: 82}
	sample := cleanRemoteObservation(RemoteNodeObservation{
		Models:      []string{"Example/Test", "Example/Test", "invalid\nline", "/home/example/model"},
		StartedAt:   now.Add(time.Hour),
		EstimatedAt: now.Add(-time.Hour),
		Telemetry:   &TelemetrySnapshot{DiskTotalGB: 10},
	})
	applyRemoteObservation(&n, sample, now)
	if n.RuntimeEstimatedAt != nil || n.RuntimeStartedAt != nil || n.VRAMUsedGB != 82 || len(n.RemoteModels) != 1 || n.RemoteModels[0] != "Example/Test" {
		t.Fatal("未拒绝冲突时间、敏感模型名或不完整遥测")
	}
	official := now.Add(-4 * time.Hour).Format(time.RFC3339)
	n.RuntimeStartedAt = &official
	applyRemoteObservation(&n, RemoteNodeObservation{StartedAt: now.Add(-6 * time.Hour), EstimatedAt: now.Add(-3 * time.Hour)}, now)
	if n.RuntimeEstimatedAt != nil || *n.RuntimeStartedAt != official {
		t.Fatal("原开卡回执不应被远端估算覆盖")
	}
}
