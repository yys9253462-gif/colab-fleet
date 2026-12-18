package racer

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS60BlockedPeerDoesNotEmitProbeInterruptedContextCanceled 复现瑞典线上日志噪音：
// 同轮一路因 ErrAllocationPreflight 将账号置入 30 秒冷却后，尚未进入 Allocate 的同账号兄弟路
// 撞上 continuous.blocked(id) 时，绝不得误报「探测被提前中断：context canceled」。
func TestS60BlockedPeerDoesNotEmitProbeInterruptedContextCanceled(t *testing.T) {
	var (
		calls    atomic.Int32
		holdPeer = make(chan struct{})
		allSeen  = make(chan struct{}, 1)
	)
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
		return ReviewSnapshot{Kind: "cli", Owner: "owner-b2", Endpoints: nil, Rate: 0}, nil
	}
	a.fn = func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
		n := calls.Add(1)
		if n == 1 {
			return nil, colab.ErrAllocationPreflight
		}
		select {
		case allSeen <- struct{}{}:
		default:
		}
		<-holdPeer
		return nil, colab.ErrAllocationPeerPreflightSkipped
	}
	env := newRacerTestEnv(t, a, nil)
	registerTestCLIAccount(t, env, "acc-b2")

	// 插入测试订阅与两条可用代理地区（US 与 JP），确保同账号多区域并发
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := env.store.SQL.Exec(
		`INSERT INTO proxy_subscriptions (id, name, url_encrypted, enabled, node_count, created_at, updated_at)
		 VALUES ('sub-s60', 's60-sub', 'FAKE-TEST-ONLY', 1, 2, ?, ?)`,
		now, now,
	); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		id, code, label, name string
	}{
		{"p-s60-us", "US", "美国", "美国测试节点"},
		{"p-s60-jp", "JP", "日本", "日本测试节点"},
	} {
		if _, err := env.store.SQL.Exec(
			`INSERT INTO proxy_nodes (id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended, server, port, config_encrypted, enabled, latency_ms, last_test_ok, created_at, updated_at)
			 VALUES (?, 'sub-s60', ?, 'hysteria2', ?, ?, 'X', 1, '127.0.0.1', 443, 'FAKE-TEST-ONLY', 1, 100, 1, ?, ?)`,
			item.id, item.name, item.code, item.label, now, now,
		); err != nil {
			t.Fatal(err)
		}
	}

	direct := true
	row, err := env.svc.StartTask(t.Context(), StartRacerRequest{
		Name:                   "s60-blocked-skip",
		AccountIDs:             []string{"acc-b2"},
		GPUPriority:            []string{"G4-Blackwell-96GB"},
		MaxAttempts:            0,
		IntervalSeconds:        1,
		RegionCodes:            []string{"US", "JP"},
		RegionProbeConcurrency: 3,
		IncludeDirectRegion:    &direct,
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	close(holdPeer)
	_, _ = env.svc.StopTask(t.Context(), row.ID, "admin")
	var got RacerTaskOut
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cur, gErr := env.svc.GetTask(t.Context(), row.ID)
		if gErr == nil {
			got = cur
			if cur.Status != "running" {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, ev := range got.Logs {
		if strings.Contains(ev.Message, "探测被提前中断") {
			t.Fatalf("账号冷却跳过路径误报了探测被提前中断：%s", ev.Message)
		}
	}
}
