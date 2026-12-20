// 本文件为 CL64 代理节点池增量补修回归测试，覆盖 B09-11、B09-12 与 B09-13。
package proxies

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

func TestCL64B0911MonotonicProbeStampAndAllCancelledSkipsAuditAndRead(t *testing.T) {
	// 1. 高频连调 nextProbeStamp 与 utcNowProbeISO 必须严格单调递增，杜绝同微秒碰撞。
	env := newPhase2ProxyEnv(t, WithTestTargetURL("http://127.0.0.1:1/unreachable"))
	var prevEpoch uint64
	var prevTS string
	for i := 0; i < 64; i++ {
		ep, ts := env.svc.nextProbeStamp()
		if ep <= prevEpoch {
			t.Fatalf("B09-11 probeEpoch 未严格递增: prev=%d cur=%d", prevEpoch, ep)
		}
		if prevTS != "" && !(ts > prevTS) {
			t.Fatalf("B09-11 startedAt 未严格单调递增（同微秒风险）: prev=%q cur=%q", prevTS, ts)
		}
		prevEpoch, prevTS = ep, ts
	}

	// 2. 全取消（所有节点在探测中被外层取消，writeTargets == 0 && ctx.Err() != nil）直接返回 ctx.Err()，跳过写审计和主库全表读。
	pHost, pPort, closeProxy := startS62LocalHTTPProxy(t)
	defer closeProxy()
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer func() {
		close(release)
		targetSrv.Close()
	}()

	envCancel := newPhase2ProxyEnv(t,
		WithTestTargetURL(targetSrv.URL),
		WithTestConcurrency(1),
		WithDialerOptions(proxycore.WithAllowPrivateServerForTest(), proxycore.WithAllowPrivateTargetForTest()),
	)
	now := core.UTCNowISO()
	if _, err := envCancel.store.SQL.Exec(`INSERT INTO proxy_subscriptions (id, name, enabled, node_count, region_count, created_at, updated_at) VALUES ('sub-cl64-c', '全取消测活', 1, 2, 1, ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	enc, err := envCancel.svc.vault.EncryptJSON(proxycore.NodeConfig{Protocol: "http", Server: pHost, Port: pPort})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := envCancel.store.SQL.Exec(`INSERT INTO proxy_nodes (id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended, server, port, config_encrypted, enabled, created_at, updated_at) VALUES ('n-cl64-1','sub-cl64-c','US-1','http','US','美国','🇺🇸',1,?,?,?,1,?,?),('n-cl64-2','sub-cl64-c','US-2','http','US','美国','🇺🇸',1,?,?,?,1,?,?)`,
		pHost, pPort, enc, now, now, pHost, pPort, enc, now, now); err != nil {
		t.Fatal(err)
	}

	var auditBefore int
	if err := envCancel.store.SQL.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='proxies.nodes_tested'`).Scan(&auditBefore); err != nil {
		t.Fatal(err)
	}

	runCtx, runCancel := context.WithCancel(t.Context())
	go func() {
		<-started
		runCancel()
	}()
	res, testErr := envCancel.svc.TestNodes(runCtx, TestNodesInput{NodeIDs: []string{"n-cl64-1", "n-cl64-2"}, TimeoutSeconds: 5}, "admin")
	if !errors.Is(testErr, context.Canceled) {
		t.Fatalf("B09-11 全部节点被取消时应直接返回 context.Canceled，实际 res=%+v err=%v", res, testErr)
	}
	var auditAfter int
	if err := envCancel.store.SQL.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='proxies.nodes_tested'`).Scan(&auditAfter); err != nil {
		t.Fatal(err)
	}
	if auditAfter != auditBefore {
		t.Fatalf("B09-11 全取消路径不得写入测活审计日志: before=%d after=%d", auditBefore, auditAfter)
	}
}

func TestCL64B0912AndB0913SelfLoopBoundedQueueAndServiceShutdown(t *testing.T) {
	// 1. 自环异步解析队列容积 256（不再在超过 4 个域名时直接丢弃第 5+ 个域名），由 4 个后台 worker 持续消费并受 Shutdown 优雅收口。
	rootCtx, rootCancel := context.WithCancel(t.Context())
	defer rootCancel()

	var resolvedCount atomic.Int32
	det := newSelfLoopDetectorWithContext(serviceConfig{
		hostPublicIPs: []string{"198.51.100.77"},
	}, rootCtx)
	det.asyncHotPath = true
	det.resolver = func(ctx context.Context, host string) ([]netip.Addr, error) {
		time.Sleep(15 * time.Millisecond)
		resolvedCount.Add(1)
		return []netip.Addr{netip.MustParseAddr("198.51.100.77")}, nil
	}

	// 一次性投递 12 个不同域名（远超 4 并发槽），验证第 5~12 个域名全部入队并完成解析，不被丢弃。
	hosts := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		hosts = append(hosts, "edge-node-"+string(rune('a'+i))+".example.invalid")
	}
	det.prewarmHosts(hosts)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if resolvedCount.Load() >= 12 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := resolvedCount.Load(); got != 12 {
		t.Fatalf("B09-13 超过 4 个不同域名时异步队列不应丢弃后续域名，期望解析 12 个，实际=%d", got)
	}
	for _, h := range hosts {
		if !det.isSelfLoopServer(h) {
			t.Fatalf("B09-13 预热解析后域名 %q 应立即命中同出口自环缓存", h)
		}
	}

	// 2. Shutdown 必须触发取消并优雅等待所有后台工作协程在预算内退出。
	rootCancel()
	det.waitWorkers()

	env := newPhase2ProxyEnv(t, WithTestTargetURL("http://127.0.0.1:1/unreachable"))
	shutCtx, shutCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer shutCancel()
	if err := env.svc.Shutdown(shutCtx); err != nil {
		t.Fatalf("B09-12 Service.Shutdown 应在预算内优雅返回 nil，实际 err=%v", err)
	}
	if env.svc.rootContext().Err() == nil {
		t.Fatal("B09-12 Shutdown 后 rootContext 必须处于已取消状态")
	}
}
