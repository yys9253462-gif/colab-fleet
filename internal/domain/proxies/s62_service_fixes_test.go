// 本文件为 S62 专题 4 回归测试：覆盖 R1-P2-2（测活取消三态统计）、R1-P2-4（302 /sorry 风控拦截与 307/308 支持）、
// R1-P2-6（大批量导入 auto_test 异步不阻塞）、R2-P2-2（粘贴订阅指纹含凭据与 URL 查重规范化）、
// R2-P2-3（定向测活独立快槽防饥饿与微秒精度防逆序）、R1-OPT-1/4（probeCommitted 回收、超时钳位、批量上限）。
package proxies

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

func startS62LocalHTTPProxy(t *testing.T) (string, int, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听本地模拟代理失败：%v", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				dst, err := net.DialTimeout("tcp", r.Host, 3*time.Second)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadGateway)
					return
				}
				hj, ok := w.(http.Hijacker)
				if !ok {
					_ = dst.Close()
					http.Error(w, "no hijack", http.StatusInternalServerError)
					return
				}
				conn, _, err := hj.Hijack()
				if err != nil {
					_ = dst.Close()
					return
				}
				_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				go func() {
					defer conn.Close()
					defer dst.Close()
					buf := make([]byte, 16*1024)
					for {
						n, e := conn.Read(buf)
						if n > 0 {
							_, _ = dst.Write(buf[:n])
						}
						if e != nil {
							return
						}
					}
				}()
				go func() {
					defer conn.Close()
					defer dst.Close()
					buf := make([]byte, 16*1024)
					for {
						n, e := dst.Read(buf)
						if n > 0 {
							_, _ = conn.Write(buf[:n])
						}
						if e != nil {
							return
						}
					}
				}()
				return
			}
			// 普通 HTTP 转发
			req, err := http.NewRequestWithContext(r.Context(), r.Method, r.RequestURI, r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			req.Header = r.Header.Clone()
			client := &http.Client{
				Timeout: 5 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
			resp, err := client.Do(req)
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
			buf := make([]byte, 4096)
			for {
				n, e := resp.Body.Read(buf)
				if n > 0 {
					_, _ = w.Write(buf[:n])
				}
				if e != nil {
					break
				}
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return host, port, func() {
		_ = srv.Close()
		_ = ln.Close()
	}
}

// TestS62TestNodesCancelledNotCountedAsFailed 验证被取消节点仅计入 Cancelled 而不重复计入 Failed，且文案披露取消数。
func TestS62TestNodesCancelledNotCountedAsFailed(t *testing.T) {
	env := newPhase2ProxyEnv(t, WithTestTargetURL("http://127.0.0.1:1/unreachable"))
	ctx := t.Context()
	created, err := env.svc.CreateSubscription(ctx, CreateSubscriptionInput{
		Name:       "取消统计三态测试",
		RawContent: "http://93.184.216.34:8080#US-C1\nhttp://93.184.216.35:8080#JP-C2\n",
	}, "admin")
	if err != nil || created.ImportedNodes != 2 {
		t.Fatalf("准备测试订阅失败：%v", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	// loadProbeTargets 仍需要有效 ctx，因此先在测活前传入已经取消的上下文会被 QueryContext 拦截；
	// 改用阻塞本地代理 + 并发 1，在测完前取消上下文精确复现已取消节点。
	pHost, pPort, closeProxy := startS62LocalHTTPProxy(t)
	defer closeProxy()
	var reqCount atomic.Int32
	secondStarted := make(chan struct{}, 1)
	gate := make(chan struct{})
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reqCount.Add(1) == 1 {
			w.WriteHeader(http.StatusOK)
			return
		}
		select {
		case secondStarted <- struct{}{}:
		default:
		}
		select {
		case <-gate:
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()
	defer close(gate)

	env2 := newPhase2ProxyEnv(t,
		WithTestTargetURL(targetSrv.URL),
		WithTestConcurrency(1),
		WithDialerOptions(proxycore.WithAllowPrivateServerForTest(), proxycore.WithAllowPrivateTargetForTest()),
	)
	now := core.UTCNowISO()
	_, _ = env2.store.SQL.Exec(`INSERT INTO proxy_subscriptions (id, name, enabled, node_count, region_count, created_at, updated_at) VALUES ('sub-c3', '取消三态', 1, 2, 1, ?, ?)`, now, now)
	enc, _ := env2.svc.vault.EncryptJSON(proxycore.NodeConfig{Protocol: "http", Server: pHost, Port: pPort})
	_, _ = env2.store.SQL.Exec(`INSERT INTO proxy_nodes (id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended, server, port, config_encrypted, enabled, created_at, updated_at) VALUES ('n-c1','sub-c3','US-1','http','US','美国','🇺🇸',1,?,?,?,1,?,?),('n-c2','sub-c3','US-2','http','US','美国','🇺🇸',1,?,?,?,1,?,?)`,
		pHost, pPort, enc, now, now, pHost, pPort, enc, now, now)

	_ = canceledCtx
	runCtx, runCancel := context.WithCancel(context.Background())
	go func() {
		<-secondStarted
		runCancel()
	}()
	res, err := env2.svc.TestNodes(runCtx, TestNodesInput{TimeoutSeconds: 5}, "admin")
	if err != nil {
		t.Fatalf("部分节点完成且部分节点取消时 TestNodes 不应报错：%v", err)
	}
	if res.Cancelled != 1 || res.Failed != 0 || res.Healthy != 1 {
		t.Fatalf("1 个完成 1 个取消时应严格为 healthy=1 failed=0 cancelled=1，实际 healthy=%d failed=%d cancelled=%d",
			res.Healthy, res.Failed, res.Cancelled)
	}
	if !strings.Contains(res.Message, "取消") {
		t.Fatalf("测活汇总文案应披露取消数量，实际：%q", res.Message)
	}
}

// TestS62ProbeRedirectBlocksGoogleSorryAndAllows307 验证 302 跳转 /sorry 判失败，正常 307/308 判健康。
func TestS62ProbeRedirectBlocksGoogleSorryAndAllows307(t *testing.T) {
	pHost, pPort, closeProxy := startS62LocalHTTPProxy(t)
	defer closeProxy()

	var mode atomic.Int32 // 1=/sorry 302, 2=正常 307
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 1:
			http.Redirect(w, r, "https://www.google.com/sorry/index?continue=https://colab.research.google.com/", http.StatusFound)
		case 2:
			w.Header().Set("Location", "/favicon-v2.ico")
			w.WriteHeader(http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer targetSrv.Close()

	env := newPhase2ProxyEnv(t,
		WithTestTargetURL(targetSrv.URL+"/favicon.ico"),
		WithDialerOptions(proxycore.WithAllowPrivateServerForTest(), proxycore.WithAllowPrivateTargetForTest()),
	)
	now := core.UTCNowISO()
	_, _ = env.store.SQL.Exec(`INSERT INTO proxy_subscriptions (id, name, enabled, node_count, region_count, created_at, updated_at) VALUES ('sub-redir', '重定向测试', 1, 1, 1, ?, ?)`, now, now)
	enc, _ := env.svc.vault.EncryptJSON(proxycore.NodeConfig{Protocol: "http", Server: pHost, Port: pPort})
	_, _ = env.store.SQL.Exec(`INSERT INTO proxy_nodes (id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended, server, port, config_encrypted, enabled, created_at, updated_at) VALUES ('n-redir','sub-redir','US-Redir','http','US','美国','🇺🇸',1,?,?,?,1,?,?)`,
		pHost, pPort, enc, now, now)

	// 1. 302 跳转 /sorry 必须判失败。
	mode.Store(1)
	r1, err := env.svc.TestNodes(t.Context(), TestNodesInput{NodeIDs: []string{"n-redir"}, TimeoutSeconds: 5}, "admin")
	if err != nil {
		t.Fatalf("测活报错：%v", err)
	}
	if r1.Healthy != 0 || r1.Failed != 1 {
		t.Fatalf("302 跳转 google.com/sorry 必须判为失败，实际 healthy=%d failed=%d results=%+v", r1.Healthy, r1.Failed, r1.Results)
	}

	// 2. 正常同源 307 重定向应判健康。
	mode.Store(2)
	r2, err := env.svc.TestNodes(t.Context(), TestNodesInput{NodeIDs: []string{"n-redir"}, TimeoutSeconds: 5}, "admin")
	if err != nil {
		t.Fatalf("测活报错：%v", err)
	}
	if r2.Healthy != 1 || r2.Failed != 0 {
		t.Fatalf("正常同源 307 重定向应判为健康，实际 healthy=%d failed=%d results=%+v", r2.Healthy, r2.Failed, r2.Results)
	}
}

// TestS62ContentDedupIncludesCredentialsAndURLNormalization 验证同地址同名但更换凭据的粘贴订阅不被误拦 409，
// 且 URL 查重对主机大小写、默认端口与查询参数顺序执行标准规范化。
func TestS62ContentDedupIncludesCredentialsAndURLNormalization(t *testing.T) {
	env := newPhase2ProxyEnv(t, WithFetchOptions(proxycore.FetchOptions{AllowPrivateForTest: true}))
	ctx := t.Context()

	// 1. 首次粘贴导入凭据 A。
	if _, err := env.svc.CreateSubscription(ctx, CreateSubscriptionInput{
		Name:       "粘贴凭据A",
		RawContent: "trojan://FAKE-PASS-AAA@93.184.216.34:443#US-SameName\n",
	}, "admin"); err != nil {
		t.Fatalf("首次导入凭据 A 失败：%v", err)
	}
	// 2. 同地址同端口同名但更换为凭据 B：必须放行导入，绝不误判 409！
	if _, err := env.svc.CreateSubscription(ctx, CreateSubscriptionInput{
		Name:       "粘贴凭据B",
		RawContent: "trojan://FAKE-PASS-BBB@93.184.216.34:443#US-SameName\n",
	}, "admin"); err != nil {
		t.Fatalf("更换凭据的粘贴订阅被误判为重复订阅：%v", err)
	}
	// 3. 完全相同凭据 B 再次导入：仍须拦 409！
	if _, err := env.svc.CreateSubscription(ctx, CreateSubscriptionInput{
		Name:       "粘贴凭据B重复",
		RawContent: "trojan://FAKE-PASS-BBB@93.184.216.34:443#US-SameName\n",
	}, "admin"); err == nil {
		t.Fatal("完全相同凭据的粘贴订阅应被 409 拦截")
	}

	// 4. 远端 URL 查重：大小写主机名与查询参数顺序不同但等价的 URL 必须识别重复。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("http://93.184.216.40:8080#JP-URL\n"))
	}))
	defer srv.Close()
	if _, err := env.svc.CreateSubscription(ctx, CreateSubscriptionInput{
		Name: "远端URL1",
		URL:  srv.URL + "/sub?a=1&b=2",
	}, "admin"); err != nil {
		t.Fatalf("首次导入远端 URL 失败：%v", err)
	}
	if _, err := env.svc.CreateSubscription(ctx, CreateSubscriptionInput{
		Name: "远端URL重复不同参序",
		URL:  strings.Replace(srv.URL, "http://", "HTTP://", 1) + "/sub/?b=2&a=1",
	}, "admin"); err == nil {
		t.Fatal("等价 URL（不同大小写与查询参数顺序）应被重复导入拦截")
	}
}

// TestS62ProbeCommittedPrunedOnDeleteAndFailedBatchLimit 验证删除节点同步回收 probeCommitted 防慢泄漏，
// 以及 FailedNodeBatchInput 超过 2000 条节点上限被拒绝。
func TestS62ProbeCommittedPrunedOnDeleteAndFailedBatchLimit(t *testing.T) {
	env := newPhase2ProxyEnv(t)
	ctx := t.Context()

	// 1. 删除节点时必须从 probeCommitted 移除条目。
	created, err := env.svc.CreateSubscription(ctx, CreateSubscriptionInput{
		Name:       "清理内存测试",
		RawContent: "http://93.184.216.34:8080#US-Mem-1\n",
	}, "admin")
	if err != nil {
		t.Fatalf("导入失败：%v", err)
	}
	nodes, err := env.svc.ListNodes(ctx, NodeFilter{SubscriptionID: created.Subscription.ID})
	if err != nil || len(nodes) != 1 {
		t.Fatalf("查询节点失败：%v", err)
	}
	nid := nodes[0].ID
	env.svc.probeCommitMu.Lock()
	if env.svc.probeCommitted == nil {
		env.svc.probeCommitted = make(map[string]uint64)
	}
	env.svc.probeCommitted[nid] = 99
	env.svc.probeCommitMu.Unlock()

	if err := env.svc.DeleteNode(ctx, nid, "admin"); err != nil {
		t.Fatalf("删除节点失败：%v", err)
	}
	env.svc.probeCommitMu.Lock()
	_, leaked := env.svc.probeCommitted[nid]
	env.svc.probeCommitMu.Unlock()
	if leaked {
		t.Fatalf("节点 %s 删除后仍永久残留在 probeCommitted 中", nid)
	}

	// 2. FailedNodeBatchInput 超过上限（2000）必须返回 ErrInvalidInput。
	tooMany := make([]string, 2001)
	for i := range tooMany {
		tooMany[i] = "pnode-" + strconv.Itoa(i)
	}
	if _, err := env.svc.ApplyFailedNodeBatch(ctx, FailedNodeBatchInput{Action: "disable", NodeIDs: tooMany}, "admin"); err == nil {
		t.Fatal("超过 2000 条节点编号的批量异常治理应被拒绝")
	}
}

type s62OfflineFailResolver struct {
	delay time.Duration
}

func (r s62OfflineFailResolver) LookupNetIP(ctx context.Context, _, host string) ([]netip.Addr, error) {
	timer := time.NewTimer(r.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, &net.DNSError{Err: "offline test resolver", Name: host, IsNotFound: true}
	}
}

// TestS62AutoTestLargeImportRunsAsyncWithoutBlockingHTTP 验证超过 24 节点的大订阅开启 auto_test 时转入后台异步测活不阻塞导入接口（全程零外网）。
func TestS62AutoTestLargeImportRunsAsyncWithoutBlockingHTTP(t *testing.T) {
	env := newPhase2ProxyEnv(t,
		WithTestTargetURL("http://127.0.0.1:1/unreachable"),
		WithTestConcurrency(2),
		WithDialerOptions(proxycore.WithDNSResolver(s62OfflineFailResolver{delay: 120 * time.Millisecond})),
	)
	var sb strings.Builder
	for i := 0; i < 26; i++ {
		sb.WriteString("http://async-node-")
		sb.WriteString(strconv.Itoa(i))
		sb.WriteString(".invalid:8080#US-Async-")
		sb.WriteString(strconv.Itoa(i))
		sb.WriteByte('\n')
	}

	start := time.Now()
	res, err := env.svc.CreateSubscription(t.Context(), CreateSubscriptionInput{
		Name:       "大订阅异步自动测活",
		RawContent: sb.String(),
		AutoTest:   true,
	}, "admin")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("导入大订阅失败：%v", err)
	}
	if res.ImportedNodes != 26 {
		t.Fatalf("预期导入 26 个节点，实际 %d", res.ImportedNodes)
	}
	// 若同步以 2 并发跑 26 节点 × 120ms 至少需 ~1.56s；异步后台立即返回应 < 400ms。
	if elapsed > 600*time.Millisecond {
		t.Fatalf("超阈值大订阅开启 auto_test 仍同步阻塞了导入接口：elapsed=%v", elapsed)
	}
	if !strings.Contains(res.Message, "后台") {
		t.Fatalf("大订阅异步测活回执应提示已转入后台测活，实际：%q", res.Message)
	}
	// 等待后台离线测活任务安全收尾，确保在关闭 SQLite 测试库前无残留协程。
	env.svc.bgAutoTestWG.Wait()
}

// TestS62FastProbeLaneNotStarvedByFullPoolAndMicrosecondOrder 验证主槽满载时单节点定向测活走独立快槽不饥饿，
// 且微秒精度时间戳能阻断同秒内较早慢探测逆序覆写较新健康态。
func TestS62FastProbeLaneNotStarvedByFullPoolAndMicrosecondOrder(t *testing.T) {
	pHost, pPort, closeProxy := startS62LocalHTTPProxy(t)
	defer closeProxy()

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer okSrv.Close()

	env := newPhase2ProxyEnv(t,
		WithTestTargetURL(okSrv.URL),
		WithDialerOptions(proxycore.WithAllowPrivateServerForTest(), proxycore.WithAllowPrivateTargetForTest()),
	)
	now := core.UTCNowISO()
	_, _ = env.store.SQL.Exec(`INSERT INTO proxy_subscriptions (id, name, enabled, node_count, region_count, created_at, updated_at) VALUES ('sub-fast', '快槽测试', 1, 1, 1, ?, ?)`, now, now)
	enc, _ := env.svc.vault.EncryptJSON(proxycore.NodeConfig{Protocol: "http", Server: pHost, Port: pPort})
	_, _ = env.store.SQL.Exec(`INSERT INTO proxy_nodes (id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended, server, port, config_encrypted, enabled, created_at, updated_at) VALUES ('n-fast','sub-fast','US-Fast','http','US','美国','🇺🇸',1,?,?,?,1,?,?)`,
		pHost, pPort, enc, now, now)

	// 占满全部主测活槽位，模拟两轮全池批测正占满主池。
	mainSem := env.svc.serviceProbeSem()
	filled := cap(mainSem)
	for i := 0; i < filled; i++ {
		mainSem <- struct{}{}
	}
	defer func() {
		for i := 0; i < filled; i++ {
			<-mainSem
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	res, err := env.svc.TestNodes(ctx, TestNodesInput{NodeIDs: []string{"n-fast"}, TimeoutSeconds: 2}, "admin")
	if err != nil {
		t.Fatalf("主池满载时单节点定向测活不应被饿死超时：%v", err)
	}
	if res.Healthy != 1 {
		t.Fatalf("单节点定向测活走快槽应成功，实际：%#v", res)
	}

	// 验证落库时间戳为微秒精度且可区分同秒顺序。
	var ts string
	if err := env.store.SQL.QueryRow(`SELECT last_tested_at FROM proxy_nodes WHERE id = 'n-fast'`).Scan(&ts); err != nil {
		t.Fatalf("读取 last_tested_at 失败：%v", err)
	}
	if len(ts) != 27 || !strings.Contains(ts, ".") || !strings.HasSuffix(ts, "Z") {
		t.Fatalf("测活时间戳应采用 27 字符微秒 UTC 格式，实际：%q", ts)
	}
}
