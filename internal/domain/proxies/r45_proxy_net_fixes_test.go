// 本文件为第 45 轮代理与网络基础设施审计（#1660）专项回归测试（proxies 包）。
package proxies

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// TestR45PickRegionDialerDirectBlocksCloudMetadata 验证 P1-1：
// PickRegionDialer("DIRECT") 必须与 DialNodeByID("direct") 对齐，使用安全直连拨号器并在拨号前阻断云元数据主机。
func TestR45PickRegionDialerDirectBlocksCloudMetadata(t *testing.T) {
	svc := new(Service)
	for _, region := range []string{"DIRECT", " direct "} {
		rd, err := svc.PickRegionDialer(t.Context(), region)
		if err != nil {
			t.Fatalf("获取直连拨号器（%q）失败：%v", region, err)
		}
		if !rd.IsDirect || rd.DialContext == nil {
			t.Fatalf("直连拨号器字段异常：%+v", rd)
		}
		// 使用已取消上下文确保命中安全策略检查而非真实外连。
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		for _, target := range []string{"metadata.nic.google:443", "169.254.169.254:80"} {
			_, dialErr := rd.DialContext(ctx, "tcp", target)
			if !errors.Is(dialErr, colab.ErrProxyAddressBlocked) {
				t.Fatalf("PickRegionDialer(%q) 未在拨号前拦截云元数据目标 %s：实际返回 %v（%T）", region, target, dialErr, dialErr)
			}
		}
	}
}

// TestR45SyncSubscriptionFailureDoesNotLeakRawToken 验证 P1-2（端到端）：
// 远程订阅同步遭遇连接拒绝时，原始路径令牌与非标查询参数不得写入 last_error 或经接口回显。
func TestR45SyncSubscriptionFailureDoesNotLeakRawToken(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "proxies_r45_sync.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败：%v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vault := core.NewVaultWithSecret(tmp, "FAKE-R45-SYNC-KEY-TEST-ONLY")

	// 申请一个临时本地监听端口并立即关闭，确保同步请求稳定触发连接拒绝。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("分配测试端口失败：%v", err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	const (
		pathToken  = "AbCdEf1234567890SecretPath"
		queryToken = "FAKE-SUB-QUERY-987654"
		shortToken = "FAKE-T-PARAM-321"
	)
	rawURL := "http://" + closedAddr + "/link/" + pathToken + "?sub=" + queryToken + "&t=" + shortToken
	encURL, err := vault.Encrypt(rawURL)
	if err != nil {
		t.Fatalf("加密订阅链接失败：%v", err)
	}
	nowISO := core.UTCNowISO()
	const subID = "psub-r45-leak"
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_subscriptions (id, name, source_type, url_encrypted, enabled, created_at, updated_at)
		VALUES (?, '脱敏同步回归源', 'url', ?, 1, ?, ?)
	`, subID, encURL, nowISO, nowISO); err != nil {
		t.Fatalf("插入测试订阅失败：%v", err)
	}

	svc := NewService(store, vault, WithFetchOptions(proxycore.FetchOptions{AllowPrivateForTest: true}))
	_, syncErr := svc.SyncSubscription(ctx, subID, "admin")
	if syncErr == nil {
		t.Fatal("连接已关闭端口时订阅同步必须失败")
	}

	var savedErr string
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(last_error, '') FROM proxy_subscriptions WHERE id = ?`, subID).Scan(&savedErr); err != nil {
		t.Fatalf("读取落库错误失败：%v", err)
	}
	subs, err := svc.ListSubscriptions(ctx)
	if err != nil || len(subs) != 1 || subs[0].LastError == nil {
		t.Fatalf("订阅列表回显异常：subs=%+v err=%v", subs, err)
	}
	ov, err := svc.Overview(ctx)
	if err != nil || len(ov.Subscriptions) != 1 || ov.Subscriptions[0].LastError == nil {
		t.Fatalf("概览接口回显异常：ov=%+v err=%v", ov, err)
	}

	checkStrings := map[string]string{
		"同步返回错误":       syncErr.Error(),
		"落库last_error": savedErr,
		"订阅列表回显":       *subs[0].LastError,
		"概览接口回显":       *ov.Subscriptions[0].LastError,
	}
	for label, text := range checkStrings {
		for _, secret := range []string{pathToken, queryToken, shortToken} {
			if strings.Contains(text, secret) {
				t.Fatalf("%s 泄露订阅明文凭据 %q：%s", label, secret, text)
			}
		}
	}
}

// startR45LocalHTTPProxy 启动仅用于本文件单测的最小 HTTP 代理（支持普通代理转发）。
func startR45LocalHTTPProxy(t *testing.T) (string, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			upConn, err := net.DialTimeout("tcp", r.Host, 3*time.Second)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				_ = upConn.Close()
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			clientConn, _, err := hj.Hijack()
			if err != nil {
				_ = upConn.Close()
				return
			}
			_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			go func() {
				defer upConn.Close()
				defer clientConn.Close()
				_, _ = io.Copy(upConn, clientConn)
			}()
			go func() {
				defer upConn.Close()
				defer clientConn.Close()
				_, _ = io.Copy(clientConn, upConn)
			}()
			return
		}
		outReq, err := http.NewRequestWithContext(r.Context(), r.Method, r.RequestURI, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		outReq.Header = r.Header.Clone()
		resp, err := http.DefaultTransport.RoundTrip(outReq)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	return srv.Listener.Addr().String(), srv.Close
}

// TestR45TestNodesQueuedNodeUsesFreshEpochAndBatchWrite 验证 P2-1：
//  1. 批量测活中仍在队列排队的节点尚未分配代际与时间戳；期间若定向测活先提交失败结果，
//     随后排到队尾节点真正开测成功时必须获得更高代际并正常落库，不再被误判为旧结果静默丢弃；
//  2. 超过单批写回阈值（100）时能够分批事务完整落库且动态放大超时预算。
func TestR45TestNodesQueuedNodeUsesFreshEpochAndBatchWrite(t *testing.T) {
	// 先校验动态写回超时预算曲线。
	if d := calcProbeSaveTimeout(0); d != 5*time.Second {
		t.Fatalf("0 节点预算期望 5s，实际 %v", d)
	}
	if d := calcProbeSaveTimeout(probeSaveBatchSize); d <= 5*time.Second {
		t.Fatalf("单批满额预算应大于 5s，实际 %v", d)
	}
	if d := calcProbeSaveTimeout(500); d != 15*time.Second {
		t.Fatalf("500 节点（5 批）预算期望 15s，实际 %v", d)
	}
	if d := calcProbeSaveTimeout(18000); d != 60*time.Second {
		t.Fatalf("18000 节点预算应封顶 60s，实际 %v", d)
	}

	ctx := context.Background()
	proxyAddr, closeProxy := startR45LocalHTTPProxy(t)
	defer closeProxy()

	var reqCount atomic.Int32
	firstNodeEntered := make(chan struct{})
	releaseFirstNode := make(chan struct{})

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch reqCount.Add(1) {
		case 1:
			// 第 1 次请求：批量测活正在测 node-a，此时 node-b 仍在队列等待。
			close(firstNodeEntered)
			<-releaseFirstNode
			w.WriteHeader(http.StatusOK)
		case 2:
			// 第 2 次请求：插队的定向测活对 node-b 返回 500 失败并提前落库。
			w.WriteHeader(http.StatusInternalServerError)
		default:
			// 第 3 次请求：批量测活随后真正取出 node-b 开测，返回 200 健康。
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer targetSrv.Close()

	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "r45_queue_probe.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败：%v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	vault := core.NewVaultWithSecret(tmp, "FAKE-R45-QUEUE-KEY-TEST-ONLY")

	// 单次请求并发限制为 1，确保 node-b 在 node-a 探测完成前必然处于排队状态。
	svc := NewService(
		store,
		vault,
		WithTestConcurrency(1),
		WithTestTargetURL(targetSrv.URL),
		WithDialerOptions(proxycore.WithAllowPrivateServerForTest(), proxycore.WithAllowPrivateTargetForTest()),
	)

	pHost, pPortStr, err := net.SplitHostPort(proxyAddr)
	if err != nil {
		t.Fatalf("拆分本地代理地址失败：%v", err)
	}
	pPort, _ := strconv.Atoi(pPortStr)
	cfgEnc, err := vault.EncryptJSON(proxycore.NodeConfig{Protocol: "http", Server: pHost, Port: pPort})
	if err != nil {
		t.Fatalf("加密本地代理配置失败：%v", err)
	}
	nowISO := core.UTCNowISO()
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_subscriptions (id, name, source_type, url_encrypted, node_count, region_count, enabled, created_at, updated_at)
		VALUES ('psub-q', '排队代际测试订阅', 'content', '', 2, 1, 1, ?, ?)
	`, nowISO, nowISO); err != nil {
		t.Fatalf("插入测试订阅失败：%v", err)
	}
	for _, nid := range []string{"pnode-q-a", "pnode-q-b"} {
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO proxy_nodes (
				id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended,
				server, port, config_encrypted, enabled, created_at, updated_at
			) VALUES (?, 'psub-q', ?, 'http', 'US', '美国', '🇺🇸', 1, ?, ?, ?, 1, ?, ?)
		`, nid, "US-"+nid, pHost, pPort, cfgEnc, nowISO, nowISO); err != nil {
			t.Fatalf("插入测试节点 %s 失败：%v", nid, err)
		}
	}

	var batchWg sync.WaitGroup
	var batchRes *TestNodesResult
	var batchErr error
	batchWg.Add(1)
	go func() {
		defer batchWg.Done()
		batchRes, batchErr = svc.TestNodes(ctx, TestNodesInput{
			NodeIDs:        []string{"pnode-q-a", "pnode-q-b"},
			TimeoutSeconds: 5,
		}, "admin")
	}()

	select {
	case <-firstNodeEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("等待批量测活进入首节点超时")
	}

	// node-b 尚在批量测活队列等待期间，另起定向测活将其写为失败（last_test_ok=0）。
	targetedRes, err := svc.TestNodes(ctx, TestNodesInput{
		NodeIDs:        []string{"pnode-q-b"},
		TimeoutSeconds: 5,
	}, "admin")
	if err != nil || targetedRes.Failed != 1 {
		t.Fatalf("插队定向测活期望失败 1 条：res=%+v err=%v", targetedRes, err)
	}

	// 放行批量测活首节点，使其按真实时序在之后真正开测 node-b 并获 200 健康结果。
	close(releaseFirstNode)
	batchWg.Wait()
	if batchErr != nil {
		t.Fatalf("批量测活失败：%v", batchErr)
	}
	if batchRes.Healthy != 2 {
		t.Fatalf("批量测活期望 2 条全部健康，实际：%+v", batchRes)
	}

	var nodeBOK int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(last_test_ok, -1) FROM proxy_nodes WHERE id = 'pnode-q-b'`).Scan(&nodeBOK); err != nil {
		t.Fatalf("查询 node-b 最终健康状态失败：%v", err)
	}
	if nodeBOK != 1 {
		t.Fatalf("排队后更晚真正开测的健康结果被旧定向失败静默丢弃：期望 last_test_ok=1，实际 %d", nodeBOK)
	}
	if len(batchRes.Regions) != 1 || batchRes.Regions[0].HealthyNodes != 2 {
		t.Fatalf("返回 Regions 汇总与当次测活结果不一致：%+v", batchRes.Regions)
	}

	// 场景 2：插入 115 个 VLESS 非法加密节点（跨 2 批，零网络开销毫秒完成），验证分批事务全量写回。
	const totalBatchNodes = probeSaveBatchSize + 15
	pqCfgEnc, err := vault.EncryptJSON(proxycore.NodeConfig{
		Protocol:   "vless",
		Server:     "93.184.216.34",
		Port:       443,
		UUID:       "11111111-2222-3333-4444-555555555555",
		Encryption: "mlkem768x25519plus.FAKE-TEST",
	})
	if err != nil {
		t.Fatalf("加密批量测试节点配置失败：%v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_subscriptions (id, name, source_type, url_encrypted, node_count, region_count, enabled, created_at, updated_at)
		VALUES ('psub-batch', '分批落库验证订阅', 'content', '', ?, 1, 1, ?, ?)
	`, totalBatchNodes, nowISO, nowISO); err != nil {
		t.Fatalf("插入分批订阅失败：%v", err)
	}
	batchIDs := make([]string, 0, totalBatchNodes)
	for i := 0; i < totalBatchNodes; i++ {
		nid := fmt.Sprintf("pnode-batch-%03d", i)
		batchIDs = append(batchIDs, nid)
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO proxy_nodes (
				id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended,
				server, port, config_encrypted, enabled, created_at, updated_at
			) VALUES (?, 'psub-batch', ?, 'vless', 'JP', '日本', '🇯🇵', 1, '93.184.216.34', 443, ?, 1, ?, ?)
		`, nid, fmt.Sprintf("JP-Batch-%03d", i), pqCfgEnc, nowISO, nowISO); err != nil {
			t.Fatalf("插入分批节点 %s 失败：%v", nid, err)
		}
	}

	multiRes, err := svc.TestNodes(ctx, TestNodesInput{NodeIDs: batchIDs, TimeoutSeconds: 3}, "admin")
	if err != nil {
		t.Fatalf("跨批次写回测活失败：%v", err)
	}
	if multiRes.Tested != totalBatchNodes || multiRes.Failed != totalBatchNodes {
		t.Fatalf("跨批次测活计数不符：%+v", multiRes)
	}
	var disabledCount int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM proxy_nodes WHERE subscription_id = 'psub-batch' AND enabled = 0 AND last_test_ok = 0`).Scan(&disabledCount); err != nil {
		t.Fatalf("核对跨批次落库结果失败：%v", err)
	}
	if disabledCount != totalBatchNodes {
		t.Fatalf("跨批次写回漏写节点：期望 %d，实际 %d", totalBatchNodes, disabledCount)
	}
}

// TestR45PickRegionDialerRespectsContextCancel 验证 P2-4：
// PickRegionDialer 在上下文已取消时必须及时返回上下文取消错误，不得对候选纯 IP 节点反复启停内核或误报 ErrNoAvailableNode。
func TestR45PickRegionDialerRespectsContextCancel(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "r45_pick_cancel.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败：%v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	vault := core.NewVaultWithSecret(tmp, "FAKE-R45-CANCEL-KEY-TEST-ONLY")
	svc := NewService(store, vault)

	if _, err := svc.CreateSubscription(ctx, CreateSubscriptionInput{
		Name: "取消响应测试源",
		Content: strings.Join([]string{
			"http://user1:FAKE-PASS-1@93.184.216.34:8080#US-Cancel-1",
			"http://user2:FAKE-PASS-2@93.184.216.35:8080#US-Cancel-2",
		}, "\n"),
	}, "admin"); err != nil {
		t.Fatalf("导入测试节点失败：%v", err)
	}

	// 场景 1：调用前上下文已取消。
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = svc.PickRegionDialer(canceledCtx, "US")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消上下文调用 PickRegionDialer 必须返回 context.Canceled，实际：%v", err)
	}

	// 场景 2：选出候选列表后、处理首个域名候选时发生取消，循环必须立刻中止返回 context.Canceled 而非继续遍历后续纯 IP 候选并误报 ErrNoAvailableNode。
	loopCtx, loopCancel := context.WithCancel(ctx)
	var lookupCount atomic.Int32
	svcWithResolver := NewService(store, vault, WithDialerOptions(proxycore.WithDNSResolver(cancelOnLookupResolver{
		onLookup: func() {
			lookupCount.Add(1)
			loopCancel()
		},
	})))
	// 插入一个排在最前（延迟更低）的域名候选节点，以便在首个候选的 DNS 阶段触发取消，验证后续 2 个纯 IP 候选不会被启停。
	nowISO := core.UTCNowISO()
	domEnc, err := vault.EncryptJSON(proxycore.NodeConfig{Protocol: "http", Server: "edge-first.example.org", Port: 8080})
	if err != nil {
		t.Fatalf("加密域名节点失败：%v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_nodes (
			id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended,
			server, port, config_encrypted, enabled, latency_ms, last_test_ok, created_at, updated_at
		) VALUES ('pnode-aaa-first', (SELECT id FROM proxy_subscriptions LIMIT 1), 'US-First-Domain', 'http', 'US', '美国', '🇺🇸', 1,
		          'edge-first.example.org', 8080, ?, 1, 10, 1, ?, ?)
	`, domEnc, nowISO, nowISO); err != nil {
		t.Fatalf("写入优先域名节点失败：%v", err)
	}

	_, err = svcWithResolver.PickRegionDialer(loopCtx, "US")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("循环中途取消必须返回 context.Canceled 而非 ErrNoAvailableNode，实际：%v", err)
	}
	if lookupCount.Load() != 1 {
		t.Fatalf("期望在首个候选取消后立即退出，实际解析次数=%d", lookupCount.Load())
	}
}

type cancelOnLookupResolver struct {
	onLookup func()
}

func (r cancelOnLookupResolver) LookupNetIP(ctx context.Context, _, _ string) ([]netip.Addr, error) {
	if r.onLookup != nil {
		r.onLookup()
	}
	return nil, context.Canceled
}
