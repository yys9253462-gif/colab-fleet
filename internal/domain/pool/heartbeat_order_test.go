package pool

import (
	"context"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

type orderedPing struct {
	*fakePoolOperator
	started chan struct{}
	finish  chan struct{}
}

func (p *orderedPing) PingKeepAlive(ctx context.Context, req KeepAliveRequest) (KeepAliveResult, error) {
	close(p.started)
	select {
	case <-p.finish:
		return p.keepAliveResult, nil
	case <-ctx.Done():
		return KeepAliveResult{}, ctx.Err()
	}
}

type pingReceipt struct {
	hb  HeartbeatResult
	err error
}

func gatedHeartbeat(t *testing.T, e *poolTestEnv, at time.Time, result KeepAliveResult, automatic bool) func() pingReceipt {
	t.Helper()
	ctx := t.Context()
	op := &orderedPing{&fakePoolOperator{keepAliveResult: result}, make(chan struct{}), make(chan struct{})}
	svc := NewService(e.store, e.vault, nil, nil, core.ModeLive, op)
	svc.SetNowFunc(func() time.Time { return at })
	done := make(chan pingReceipt, 1)
	go func() {
		if automatic {
			_, err := svc.RunKeepAliveTick(ctx)
			done <- pingReceipt{err: err}
			return
		}
		hb, err := svc.HeartbeatNode(ctx, "node", "test")
		done <- pingReceipt{hb, err}
	}()
	select {
	case <-op.started:
	case r := <-done:
		t.Fatalf("未启动预期心跳：%v %s", r.err, r.hb.Message)
	case <-time.After(5 * time.Second):
		t.Fatal("等待心跳启动超时")
	}
	return func() pingReceipt {
		close(op.finish)
		select {
		case r := <-done:
			if r.err != nil {
				t.Fatal(r.err)
			}
			return r
		case <-time.After(5 * time.Second):
			t.Fatal("等待心跳结束超时")
			return pingReceipt{}
		}
	}
}

func heartbeatSample(used, temp float64, label string) KeepAliveResult {
	return KeepAliveResult{Alive: true, ProxyURL: "https://" + label + ".example.invalid", ProxyToken: label, ProxyTokenExpiresAt: "2030-01-01T00:00:00Z", Telemetry: &TelemetrySnapshot{
		VRAMTotalGB: 96, VRAMUsedGB: used, GPUUtilPercent: used, DiskTotalGB: 200, DiskUsedGB: used + 5, GPUTemperatureC: &temp,
	}}
}

func TestHeartbeatOverlappingSuccessReceipts(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		reverse, sameSecond, automatic bool
	}{
		{"新采样先返回", true, false, false}, {"旧采样先返回", false, false, false}, {"同秒逆序", true, true, false}, {"同秒正序", false, true, false}, {"自动和手动交错", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPoolTestEnv(t)
			at := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
			next := at.Add(time.Minute)
			if tc.sameSecond {
				next = at
			}
			seedAccountAndColabNode(t, e.store, "account", "node", 100, 1, "2000-01-01T00:00:00Z", "")
			old := gatedHeartbeat(t, e, at, heartbeatSample(8, 35, "first"), tc.automatic)
			newer := gatedHeartbeat(t, e, next, heartbeatSample(48, 60, "second"), false)
			var last pingReceipt
			if tc.reverse {
				newer()
				last = old()
			} else {
				old()
				last = newer()
			}
			n, err := e.svc.GetNode(t.Context(), "node")
			if err != nil {
				t.Fatal(err)
			}
			if n.KeepAliveCount != 2 || n.VRAMUsedGB != 48 || n.GPUUtilPercent != 48 || n.DiskUsedGB != 53 || n.GPUTemperatureC == nil || *n.GPUTemperatureC != 60 || n.LastKeepAliveAt == nil || *n.LastKeepAliveAt != next.Format(time.RFC3339) || n.LastHeartbeatAt != next.Format(time.RFC3339) {
				t.Errorf("两次成功后计数=%d，显存=%g，负载=%g，磁盘=%g，温度=%v，最近连通=%s", n.KeepAliveCount, n.VRAMUsedGB, n.GPUUtilPercent, n.DiskUsedGB, n.GPUTemperatureC, n.LastHeartbeatAt)
			}
			var route, encrypted string
			if err := e.store.Reader().QueryRow("SELECT proxy_url,proxy_token_encrypted FROM pool_nodes WHERE id='node'").Scan(&route, &encrypted); err != nil {
				t.Fatal(err)
			}
			p, err := e.vault.Decrypt(encrypted)
			if err != nil || p != "second" || route != "https://second.example.invalid" {
				t.Error("最新代理路由或合成凭据被较早回执替换")
			}
			if !tc.automatic && (!last.hb.OK || last.hb.KeepAliveCount != 2 || last.hb.VRAMUsedGB != 48 || last.hb.GPUTemperatureC == nil || *last.hb.GPUTemperatureC != 60 || last.hb.TokenRefreshed == tc.reverse || last.hb.LastKeepAliveAt == nil || *last.hb.LastKeepAliveAt != next.Format(time.RFC3339)) {
				t.Errorf("最后回执未反映数据库实际计数、采样或凭据采纳结果：计数 %d，显存 %g，刷新 %v", last.hb.KeepAliveCount, last.hb.VRAMUsedGB, last.hb.TokenRefreshed)
			}
		})
	}
}

func TestLateHeartbeatDiagnosticsRespectConfirmedRequest(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		oldFailure, newFailure bool
	}{
		{"较早超时晚于新成功", true, false}, {"较早成功晚于新超时", false, true}, {"较早超时晚于新超时", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPoolTestEnv(t)
			at := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
			seedAccountAndColabNode(t, e.store, "account", "node", 100, 1, "2000-01-01T00:00:00Z", "")
			oldResult, newResult := heartbeatSample(8, 35, "first"), heartbeatSample(48, 60, "second")
			if tc.oldFailure {
				oldResult = KeepAliveResult{ErrorMessage: "旧请求超时"}
			}
			if tc.newFailure {
				newResult = KeepAliveResult{ErrorMessage: "新请求超时"}
			}
			old := gatedHeartbeat(t, e, at, oldResult, false)
			newer := gatedHeartbeat(t, e, at, newResult, false)
			newer()
			last := old()
			n, err := e.svc.GetNode(t.Context(), "node")
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if tc.oldFailure && tc.newFailure {
				want = 0
			}
			if n.KeepAliveCount != want || last.hb.KeepAliveCount != want {
				t.Errorf("最后回执/实存计数 %d/%d，期望 %d", last.hb.KeepAliveCount, n.KeepAliveCount, want)
			}
			if tc.newFailure && (n.LastKeepAliveError == nil || *n.LastKeepAliveError != "新请求超时") || !tc.newFailure && n.LastKeepAliveError != nil {
				t.Error("较旧回执覆盖了最新探测诊断")
			}
		})
	}
}

func TestHeartbeatCountsButPreservesNewerAccountObservation(t *testing.T) {
	e := newPoolTestEnv(t)
	seedAccountAndColabNode(t, e.store, "account", "node", 100, 1, "2000-01-01T00:00:00Z", "")
	at := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	finish := gatedHeartbeat(t, e, at, heartbeatSample(8, 35, "first"), false)
	current, err := e.vault.Encrypt("sync-fixture")
	if err != nil {
		t.Fatal(err)
	}
	// 与官方账号同步相同：已独立确认会话并提交更新的路由，尚未返回的心跳不能回退它。
	if _, err := e.store.SQL.Exec(`UPDATE pool_nodes SET colab_presence_revision=colab_presence_revision+1,
		proxy_url='https://sync.example.invalid',proxy_token_encrypted=?,last_heartbeat_at=? WHERE id='node'`, current, at.Add(time.Minute).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	r := finish().hb
	var route, encrypted, last string
	var count int
	if err := e.store.Reader().QueryRow("SELECT proxy_url,proxy_token_encrypted,last_heartbeat_at,keep_alive_count FROM pool_nodes WHERE id='node'").Scan(&route, &encrypted, &last, &count); err != nil {
		t.Fatal(err)
	}
	if !r.OK || r.TokenRefreshed || r.KeepAliveCount != 1 || count != 1 || route != "https://sync.example.invalid" || encrypted != current || last != at.Add(time.Minute).Format(time.RFC3339) {
		t.Error("旧心跳未能保留账号同步已确认的路由和连通时间，或未正确累加成功次数")
	}
}

func TestOverlappingSessionGoneRequiresLatestIssuedHeartbeat(t *testing.T) {
	for _, olderGone := range []bool{true, false} {
		name := "较新的回收晚于旧成功"
		if olderGone {
			name = "旧回收先于已发起的新成功返回"
		}
		t.Run(name, func(t *testing.T) {
			e := newPoolTestEnv(t)
			at := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
			seedAccountAndColabNode(t, e.store, "account", "node", 100, 1, "2000-01-01T00:00:00Z", "")
			if _, err := e.store.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,status,mode,created_at)
				VALUES('deployment','recipe','本地模型','node','running','live','2000')`); err != nil {
				t.Fatal(err)
			}
			first, second := heartbeatSample(8, 35, "first"), KeepAliveResult{SessionGone: true}
			if olderGone {
				first, second = second, heartbeatSample(48, 60, "second")
			}
			old := gatedHeartbeat(t, e, at, first, false)
			newer := gatedHeartbeat(t, e, at, second, false)
			oldResult, newResult := old().hb, newer().hb
			n, err := e.svc.GetNode(t.Context(), "node")
			if err != nil {
				t.Fatal(err)
			}
			var deployment string
			if err := e.store.Reader().QueryRow("SELECT status FROM recipe_deployments WHERE id='deployment'").Scan(&deployment); err != nil {
				t.Fatal(err)
			}
			if olderGone {
				if oldResult.SessionGone || !newResult.OK || n.Status != "running" || !n.KeepAliveEnabled || deployment != "running" {
					t.Errorf("旧回收在新探测已发出后生效：节点 %s，部署 %s，新成功 %v", n.Status, deployment, newResult.OK)
				}
			} else if !oldResult.OK || !newResult.SessionGone || newResult.KeepAliveCount != 1 || n.Status != "stopped" || n.KeepAliveEnabled || deployment != "stopped" {
				t.Errorf("新确认回收未接在旧成功之后生效：节点 %s，部署 %s，回收 %v，计数 %d", n.Status, deployment, newResult.SessionGone, newResult.KeepAliveCount)
			}
		})
	}
}

func TestHeartbeatClockSkewKeepsLastSeenMonotonic(t *testing.T) {
	e := newPoolTestEnv(t)
	at := time.Date(2026, 2, 1, 0, 1, 0, 0, time.UTC)
	seedAccountAndColabNode(t, e.store, "account", "node", 100, 1, "2000-01-01T00:00:00Z", "")
	old := gatedHeartbeat(t, e, at, heartbeatSample(8, 35, "first"), false)
	newer := gatedHeartbeat(t, e, at.Add(-time.Minute), heartbeatSample(48, 60, "second"), false)
	old()
	last := newer().hb
	n, err := e.svc.GetNode(t.Context(), "node")
	if err != nil {
		t.Fatal(err)
	}
	if !last.OK || last.VRAMUsedGB != 48 || last.LastKeepAliveAt == nil || *last.LastKeepAliveAt != at.Format(time.RFC3339) ||
		n.LastHeartbeatAt != at.Format(time.RFC3339) || n.UpdatedAt != at.Format(time.RFC3339) {
		t.Errorf("较慢时钟应采纳新显存并保留已确认时间，实际显存 %g，连通 %s，更新 %s", last.VRAMUsedGB, n.LastHeartbeatAt, n.UpdatedAt)
	}
}

func TestHeartbeatOrdersLegacyTimesByInstant(t *testing.T) {
	at := time.Date(2026, 2, 1, 0, 2, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, stored string
		want         time.Time
	}{
		{"空格时间较晚", "2026-02-01 00:03:00", at.Add(time.Minute)},
		{"东八区时间较早", "2026-02-01T08:01:00+08:00", at},
		{"西五区跨日前一日较晚", "2026-01-31T19:03:00-05:00", at.Add(time.Minute)},
		{"同秒带小数的旧时间较晚", "2026-02-01T00:02:00.5Z", at.Add(500 * time.Millisecond)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPoolTestEnv(t)
			seedAccountAndColabNode(t, e.store, "account", "node", 100, 1, "2000-01-01T00:00:00Z", "")
			if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET last_keep_alive_at=?,last_heartbeat_at=?,updated_at=? WHERE id='node'", tc.stored, tc.stored, tc.stored); err != nil {
				t.Fatal(err)
			}
			hb := gatedHeartbeat(t, e, at, heartbeatSample(48, 60, "newer"), false)().hb
			n, err := e.svc.GetNode(t.Context(), "node")
			if err != nil {
				t.Fatal(err)
			}
			if !hb.OK || hb.LastKeepAliveAt == nil || hb.VRAMUsedGB != 48 {
				t.Fatal("心跳未采纳最新观测")
			}
			for _, raw := range []string{*hb.LastKeepAliveAt, n.LastHeartbeatAt, n.UpdatedAt} {
				got, ok := parseISOUTC(raw)
				if !ok || !got.Equal(tc.want) {
					t.Errorf("历史值 %s，心跳后 %s，期望时刻 %s", tc.stored, raw, tc.want.Format(time.RFC3339Nano))
				}
			}
		})
	}
}
