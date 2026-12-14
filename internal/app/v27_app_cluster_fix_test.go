// 本文件验证应用壳层总控、多副本集群协同、优雅停机收敛、异常恢复与压缩中间件、网关隧道凭据缓存回写等修复。
package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/recipes"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestV27GracefulShutdownEarlyCancelAndBoundedParallelClose(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	a.closeDrainTimeout = 250 * time.Millisecond

	// 1. 注册一个本机在途抢卡取消句柄，验证 MarkShuttingDown 立即提前取消抢卡，不等到 Close 阶段。
	racerCanceled := make(chan struct{})
	a.Racer.RegisterActiveCancelForTest("race-early-cancel", func() {
		select {
		case <-racerCanceled:
		default:
			close(racerCanceled)
		}
	})

	// 2. 注入一个忽略取消信号的卡死后台协程，验证 Close 受并行收敛硬超时上限约束，绝不无限挂死。
	unblockStuck := make(chan struct{})
	defer close(unblockStuck)
	if !a.launchWorker(func() {
		<-unblockStuck
	}) {
		t.Fatal("启动测试后台协程失败")
	}

	a.MarkShuttingDown()
	select {
	case <-racerCanceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("MarkShuttingDown 未提前非阻塞取消本机在途抢卡任务")
	}

	start := time.Now()
	if err := a.Close(); err != nil {
		t.Fatalf("优雅停机返回异常: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("并行停机收敛突破预设上限: elapsed=%v", elapsed)
	}
}

type nonClosingBus struct {
	bus.Bus
}

func (b nonClosingBus) Close() error { return nil }

func (b nonClosingBus) TryLockLease(ctx context.Context, key string, ttl, maxHold time.Duration) (bus.LockLease, bool, error) {
	return bus.TryLockLease(ctx, b.Bus, key, ttl, maxHold)
}

func TestV27MultiReplicaTrainingCoordinatorPreventsFalseKillAndFailover(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "train_coord.db")
	vaultDir := filepath.Join(tmp, "vault")

	newCtrl := func(port int) *Application {
		t.Helper()
		inst, err := New(ctx, core.Settings{
			Host: "127.0.0.1", Port: port, Role: core.RoleControl, Mode: core.ModeLive,
			DataDir: tmp, DBPath: dbPath, VaultDir: vaultDir, AdminSessionTTLHours: 24,
			MasterKeyEnv: "FAKE-TRAIN-COORD-KEY-TEST-ONLY",
		})
		if err != nil {
			t.Fatalf("初始化控制面副本失败: %v", err)
		}
		inst.updates = nil
		inst.trainingCoordRetry = 40 * time.Millisecond
		t.Cleanup(func() { _ = inst.Close() })
		return inst
	}

	ctrlA := newCtrl(18901)
	ctrlB := newCtrl(18902)
	sharedBus := bus.NewMemoryBus()
	t.Cleanup(func() { _ = sharedBus.Close() })
	// 模拟多副本共用外部存活的集群总线：单副本 Close() 仅释放自身锁并断连，不关闭整套集群共享总线。
	ctrlA.Bus = nonClosingBus{Bus: sharedBus}
	ctrlB.Bus = nonClosingBus{Bus: sharedBus}

	// 写入一条历史遗留 preparing 任务，由首副本 A 启动时同步恢复。
	if _, err := ctrlA.Store.SQL.ExecContext(ctx,
		`INSERT INTO training_jobs (id,name,node_id,status,created_at,updated_at) VALUES ('train-old-01','旧准备任务','node-a','preparing','2026','2026')`,
	); err != nil {
		t.Fatalf("插入历史准备任务失败: %v", err)
	}
	ctxA, cancelA := context.WithCancel(ctx)
	ctrlA.StartWorkers(ctxA)

	var oldStatus string
	deadlineOld := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadlineOld) {
		if err := ctrlA.Store.Reader().QueryRowContext(ctx, `SELECT status FROM training_jobs WHERE id='train-old-01'`).Scan(&oldStatus); err == nil && oldStatus == "failed" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if oldStatus != "failed" {
		t.Fatalf("首副本未恢复历史遗留准备任务: status=%q", oldStatus)
	}

	// 模拟副本 A 正在执行的新 preparing 任务，随后副本 B 重启启动 StartWorkers。
	if _, err := ctrlA.Store.SQL.ExecContext(ctx,
		`INSERT INTO training_jobs (id,name,node_id,status,created_at,updated_at) VALUES ('train-live-a','副本A正在准备','node-a','preparing','2026','2026')`,
	); err != nil {
		t.Fatalf("插入副本 A 活跃准备任务失败: %v", err)
	}
	ctxB, cancelB := context.WithCancel(ctx)
	defer cancelB()
	ctrlB.StartWorkers(ctxB)
	time.Sleep(100 * time.Millisecond)

	var liveStatus string
	if err := ctrlA.Store.Reader().QueryRowContext(ctx, `SELECT status FROM training_jobs WHERE id='train-live-a'`).Scan(&liveStatus); err != nil || liveStatus != "preparing" {
		t.Fatalf("副本 B 重启误杀了副本 A 正在进行的 preparing 任务: status=%q err=%v", liveStatus, err)
	}

	// 模拟副本 A 下线释放分布式协调锁，副本 B 应在故障转移重试周期内接管并恢复该孤儿准备任务。
	cancelA()
	_ = ctrlA.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := ctrlB.Store.Reader().QueryRowContext(ctx, `SELECT status FROM training_jobs WHERE id='train-live-a'`).Scan(&liveStatus); err == nil && liveStatus == "failed" {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("副本 A 下线释放锁后，副本 B 未按预期自动接管恢复，当前状态=%q", liveStatus)
}

func TestV27MultiReplicaAlertDedupDeliversExactlyOnce(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "alerts_dedup.db")
	vaultDir := filepath.Join(tmp, "vault")

	var delivered atomic.Int32
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delivered.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	sharedBus := bus.NewMemoryBus()
	defer sharedBus.Close()

	workers := make([]*Application, 0, 3)
	for i := 0; i < 3; i++ {
		inst, err := New(ctx, core.Settings{
			Host: "127.0.0.1", Port: 18910 + i, Role: core.RoleWorker, Mode: core.ModeSimulation,
			DataDir: tmp, DBPath: dbPath, VaultDir: vaultDir, AdminSessionTTLHours: 24,
			MasterKeyEnv: "FAKE-ALERT-DEDUP-KEY-TEST-ONLY",
		})
		if err != nil {
			t.Fatalf("初始化后台副本 %d 失败: %v", i, err)
		}
		inst.Bus = sharedBus
		inst.Ledger.SetAllowPrivateWebhooksForTest(true)
		t.Cleanup(func() { _ = inst.Close() })
		workers = append(workers, inst)
	}

	// 写入一条订阅全部告警的本地测试 Webhook 通道。
	hooks := []ledger.WebhookItem{
		{
			ID:      "wh-dedup-test",
			Name:    "去重实测通道",
			Channel: "generic",
			URL:     hookSrv.URL,
			Enabled: true,
			Events:  []string{"*"},
		},
	}
	if _, err := workers[0].Ledger.UpdateSettings(ctx, ledger.UpdateSettingsRequest{Webhooks: &hooks}, "admin"); err != nil {
		t.Fatalf("写入测试告警通道失败: %v", err)
	}

	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	for _, w := range workers {
		w.startAlertDispatcher(workerCtx)
	}

	// 广播同一条抢卡成功事件，3 个共享总线的后台副本同时收到后，经分布式去重锁应严格只发出 1 次 Webhook。
	ev1, _ := json.Marshal(racer.RacerLogEntry{
		Type:      "winner_locked",
		TaskID:    "race-dedup-001",
		Message:   "成功锁定 L4-24GB",
		Timestamp: "2026-12-14T01:00:00Z",
	})
	if err := sharedBus.Publish(ctx, racer.TopicRacerEvents, ev1); err != nil {
		t.Fatalf("发布首条告警事件失败: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && delivered.Load() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	// 稍等慢副本全部消费完，确认不会二次投递。
	time.Sleep(150 * time.Millisecond)
	if got := delivered.Load(); got != 1 {
		t.Fatalf("3 副本共享同一告警事件应严格投递 1 次，实际 %d 次", got)
	}

	// 再广播一条不同任务编号的新事件，必须正常投递（总数变为 2）。
	ev2, _ := json.Marshal(racer.RacerLogEntry{
		Type:      "task_failed",
		TaskID:    "race-dedup-002",
		Message:   "库存耗尽",
		Timestamp: "2026-12-14T01:00:05Z",
	})
	if err := sharedBus.Publish(ctx, racer.TopicRacerEvents, ev2); err != nil {
		t.Fatalf("发布第二条告警事件失败: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && delivered.Load() < 2 {
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if got := delivered.Load(); got != 2 {
		t.Fatalf("第二条不同告警事件应正常投递，期望总计 2 次，实际 %d 次", got)
	}
}

func TestV27PanicRecoveryGzipAbortAndUnifiedJSONNotFound(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)

	// 构造与生产完全一致的中间件链，挂载两种异常路由：写前崩溃与半截缓冲后崩溃。
	r := chi.NewRouter()
	r.Use(a.requestIDAndSecurityHeadersMiddleware)
	r.Use(a.recoverPanicMiddleware)
	r.Use(a.clientSourceMiddleware)
	r.Use(a.apiGzipMiddleware)
	r.Get("/api/_test/panic-buffered", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"partial":true`))
		panic("模拟写入小于 512 字节缓冲后崩溃")
	})
	r.Get("/api/_test/panic-before-write", func(w http.ResponseWriter, req *http.Request) {
		panic("模拟写前崩溃")
	})
	r.Get("/api/_test/abort-sentinel", func(w http.ResponseWriter, req *http.Request) {
		panic(http.ErrAbortHandler)
	})

	for _, tc := range []struct {
		name string
		path string
	}{
		{"半截缓冲崩溃不误刷200", "/api/_test/panic-buffered"},
		{"写前崩溃返回标准500", "/api/_test/panic-before-write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			req.Header.Set("X-Request-ID", "req-panic-check-01")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("异常路径应严格返回 HTTP 500，严禁误刷 200，实际 %d body=%s", rec.Code, rec.Body.String())
			}
			if rec.Header().Get("Content-Encoding") != "" {
				t.Fatalf("500 异常响应不应残留 Content-Encoding: %q", rec.Header().Get("Content-Encoding"))
			}
			if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("500 异常响应应返回 JSON，实际 Content-Type=%q", rec.Header().Get("Content-Type"))
			}
			var payload map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("500 异常响应体不是合法 JSON: %v body=%s", err, rec.Body.String())
			}
			if payload["request_id"] != "req-panic-check-01" || payload["detail"] == "" {
				t.Fatalf("500 异常响应缺少 request_id 或 detail: %+v", payload)
			}
		})
	}

	// 验证 http.ErrAbortHandler 哨兵异常原样上抛不被吞掉。
	t.Run("保留ErrAbortHandler哨兵语义", func(t *testing.T) {
		defer func() {
			rec := recover()
			if rec != http.ErrAbortHandler {
				t.Fatalf("预期原样抛出 http.ErrAbortHandler，实际=%v", rec)
			}
		}()
		req := httptest.NewRequest(http.MethodGet, "/api/_test/abort-sentinel", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		r.ServeHTTP(httptest.NewRecorder(), req)
	})

	// 验证非压缩 /api/* 请求也带去重 Vary: Accept-Encoding，且压缩请求不重复追加。
	recPlain := httptest.NewRecorder()
	a.Router.ServeHTTP(recPlain, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if vary := recPlain.Header().Values("Vary"); len(vary) != 1 || vary[0] != "Accept-Encoding" {
		t.Fatalf("未带压缩头的 /api/* 应设置唯一 Vary: Accept-Encoding，实际 %v", vary)
	}

	// 验证独立 gateway 与 worker 角色的未知路径返回标准 JSON 404，而非纯文本。
	for _, role := range []core.ProcessRole{core.RoleGateway, core.RoleWorker} {
		subApp := newTestApp(t, role, core.ModeSimulation)
		for _, p := range []string{"/v1/not-exist", "/api/not-exist"} {
			rec := httptest.NewRecorder()
			subApp.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Header().Get("Content-Type"), "application/json") || !strings.Contains(rec.Body.String(), "接口不存在") {
				t.Fatalf("角色 %s 访问 %s 应返回统一 JSON 404，实际 code=%d ct=%q body=%s",
					role, p, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
			}
		}
	}
}

func TestV27GatewayAdapterRefreshWritesFreshOptsToCache(t *testing.T) {
	b := &colabRuntimeBridge{}
	staleOpts := colab.TunnelConnectOptions{
		NodeID:     "node-refresh-1",
		ProxyURL:   "https://runtime-stale.example.invalid",
		ProxyToken: "FAKE-STALE-TOKEN-TEST-ONLY",
	}
	freshOpts := colab.TunnelConnectOptions{
		NodeID:     "node-refresh-1",
		ProxyURL:   "https://runtime-fresh.example.invalid",
		ProxyToken: "FAKE-FRESH-TOKEN-TEST-ONLY",
	}

	var calls int
	ensureFn := func(_ context.Context, opts colab.TunnelConnectOptions, _ int) (string, error) {
		calls++
		if opts.ProxyToken == staleOpts.ProxyToken {
			return "", colab.ErrTunnelAuth
		}
		if opts.ProxyToken == freshOpts.ProxyToken {
			return "http://127.0.0.1:41234", nil
		}
		return "", errors.New("未预期的隧道凭据")
	}
	reloadFn := func(_ context.Context, _ string, forceRefresh bool) (colab.TunnelConnectOptions, string, error) {
		if !forceRefresh {
			t.Fatal("认证失效重试必须传入 forceRefresh=true")
		}
		return freshOpts, "colab", nil
	}

	localURL, activeOpts, err := b.ensureColabForwardWithRefresh(t.Context(), "node-refresh-1", staleOpts, 8000, ensureFn, reloadFn)
	if err != nil {
		t.Fatalf("刷新凭据重试建连失败: %v", err)
	}
	if calls != 2 || localURL != "http://127.0.0.1:41234" {
		t.Fatalf("建连重试次数或本地地址异常: calls=%d url=%q", calls, localURL)
	}
	if activeOpts.ProxyToken != freshOpts.ProxyToken || activeOpts.ProxyURL != freshOpts.ProxyURL {
		t.Fatalf("刷新成功后未回写最新隧道参数，仍残留旧凭据: %+v", activeOpts)
	}

	// 验证写入 routeCache 后的读取值确为刷新后的新凭据。
	b.routeCache.put("k1", "node-refresh-1", resolvedRoute{sourceType: "colab", opts: activeOpts, remotePort: 8000})
	hit, ok := b.routeCache.get("k1")
	if !ok || hit.opts.ProxyToken != freshOpts.ProxyToken {
		t.Fatalf("routeCache 中未缓存刷新后的最新凭据: ok=%v hit=%+v", ok, hit)
	}
}

func TestV27MCPAsyncRequestLoggerTruncatesAndFlushes(t *testing.T) {
	ctx := t.Context()
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)

	keyRes, err := a.Gateway.CreateKey(ctx, gateway.GatewayKeyCreateInput{
		Name:   "MCP异步日志实测密钥",
		Scopes: []string{"mcp_read"},
	})
	if err != nil {
		t.Fatalf("创建测试密钥失败: %v", err)
	}

	longMethod := "method-" + strings.Repeat("x", 300)
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  longMethod,
	})
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	rec := httptest.NewRecorder()
	a.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /mcp 请求返回异常状态码: %d body=%s", rec.Code, rec.Body.String())
	}

	// 主动刷盘网关异步队列，验证 MCP 审计日志经异步队列成功落库且超长方法名已安全截断至 <= 128 字符。
	a.Gateway.FlushRequestLogs(2 * time.Second)

	var loggedModel, loggedKey string
	err = a.Store.Reader().QueryRowContext(ctx,
		`SELECT model, COALESCE(key_id, '') FROM gateway_requests WHERE protocol = 'mcp' ORDER BY created_at DESC LIMIT 1`,
	).Scan(&loggedModel, &loggedKey)
	if err != nil {
		t.Fatalf("查询异步落库的 MCP 请求审计失败: %v", err)
	}
	if loggedKey != keyRes.Key.ID {
		t.Fatalf("MCP 异步日志密钥归因错误: want=%q got=%q", keyRes.Key.ID, loggedKey)
	}
	if len([]rune(loggedModel)) > 128 {
		t.Fatalf("MCP 异步日志超长方法名未被截断: len=%d", len([]rune(loggedModel)))
	}
}

func TestV27SSHHostPinRoutesAndDeleteNodeCleanup(t *testing.T) {
	ctx := t.Context()
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)

	adminTok, _, err := a.Auth.SetupAdmin(ctx, "FAKE-SSH-PIN-ROUTE-PASS-99!")
	if err != nil {
		t.Fatalf("初始化管理员口令失败: %v", err)
	}
	if a.Tunnels.PreferredHostKeyAlgorithm == nil {
		t.Fatal("TunnelManager.PreferredHostKeyAlgorithm 未接入 SSHHostKeyAlgorithmLookup")
	}

	nowISO := core.UTCNowISO()
	// 插入一台云端卡与两台共享同一规范化主机的自有安全外壳节点。
	for _, stmt := range []struct {
		id, name, src, host string
		port                int
	}{
		{"n-colab-pin", "云端对照卡", "colab", "", 0},
		{"n-ssh-pin-1", "自有主卡1", "ssh", "[2001:db8::10]", 2222},
		{"n-ssh-pin-2", "自有同机卡2", "ssh", "2001:db8::10", 2222},
	} {
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, ssh_host, ssh_port, mode, last_heartbeat_at, created_at, updated_at)
			VALUES (?, ?, ?, 'A100-80GB', 80, 'stopped', NULLIF(?, ''), ?, 'simulation', ?, ?, ?)`,
			stmt.id, stmt.name, stmt.src, stmt.host, stmt.port, nowISO, nowISO, nowISO,
		); err != nil {
			t.Fatalf("写入测试节点 %s 失败: %v", stmt.id, err)
		}
	}

	// 1. 未认证请求必须返 401；非自有安全外壳节点返 400；不存在节点返 404。
	recUnauth := httptest.NewRecorder()
	a.Router.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/api/pool/nodes/n-ssh-pin-1/ssh-host-pin", nil))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("未认证查看指纹应返 401，实际 %d", recUnauth.Code)
	}
	doAuth := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		rec := httptest.NewRecorder()
		a.Router.ServeHTTP(rec, req)
		return rec
	}
	if rec := doAuth(http.MethodGet, "/api/pool/nodes/n-colab-pin/ssh-host-pin"); rec.Code != http.StatusBadRequest {
		t.Fatalf("云端节点查看 SSH 指纹应返 400，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doAuth(http.MethodGet, "/api/pool/nodes/node-not-found/ssh-host-pin"); rec.Code != http.StatusNotFound {
		t.Fatalf("不存在节点查看 SSH 指纹应返 404，实际 %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. 初始未钉扎 -> 首次握手钉扎 -> 接口读回精确指纹与算法 -> 算法查表命中。
	recEmpty := doAuth(http.MethodGet, "/api/pool/nodes/n-ssh-pin-1/ssh-host-pin")
	if recEmpty.Code != http.StatusOK || !strings.Contains(recEmpty.Body.String(), `"pinned":false`) {
		t.Fatalf("未钉扎节点查看结果异常: code=%d body=%s", recEmpty.Code, recEmpty.Body.String())
	}
	verifyCtx := colab.WithSSHHostKeyType(ctx, "ssh-ed25519")
	if err := a.Tunnels.VerifyHost(verifyCtx, "[2001:db8::10]:2222", "SHA256:FAKE-PIN-FP-001"); err != nil {
		t.Fatalf("首次钉扎主机指纹失败: %v", err)
	}
	if alg := a.Tunnels.PreferredHostKeyAlgorithm(ctx, "[2001:db8::10]:2222"); alg != "ssh-ed25519" {
		t.Fatalf("历史算法查表未命中，期望 ssh-ed25519 实际 %q", alg)
	}
	recPinned := doAuth(http.MethodGet, "/api/pool/nodes/n-ssh-pin-1/ssh-host-pin")
	if recPinned.Code != http.StatusOK || !strings.Contains(recPinned.Body.String(), `"pinned":true`) ||
		!strings.Contains(recPinned.Body.String(), "SHA256:FAKE-PIN-FP-001") || !strings.Contains(recPinned.Body.String(), "ssh-ed25519") {
		t.Fatalf("已钉扎指纹查看结果异常: code=%d body=%s", recPinned.Code, recPinned.Body.String())
	}

	// 3. 管理员重置指纹：清除落库记录、写审计日志并向集群广播隧道失效。
	ctrlSub, ctrlStop := a.Bus.Subscribe(ctx, bus.TopicClusterControl)
	defer ctrlStop()
	recReset := doAuth(http.MethodDelete, "/api/pool/nodes/n-ssh-pin-1/ssh-host-pin")
	if recReset.Code != http.StatusOK || !strings.Contains(recReset.Body.String(), `"cleared":true`) {
		t.Fatalf("管理员重置指纹失败: code=%d body=%s", recReset.Code, recReset.Body.String())
	}
	select {
	case ev := <-ctrlSub:
		msg, pErr := bus.ParseClusterControl(ev.Payload)
		if pErr != nil || msg.Action != bus.ControlInvalidateNodeTunnel || msg.Target != "n-ssh-pin-1" {
			t.Fatalf("重置指纹广播消息不符: msg=%+v err=%v", msg, pErr)
		}
	case <-time.After(time.Second):
		t.Fatal("管理员重置指纹后未广播节点隧道失效消息")
	}
	var auditCnt int
	if err := a.Store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='pool.ssh_host_pin_reset' AND resource='n-ssh-pin-1'`).Scan(&auditCnt); err != nil || auditCnt != 1 {
		t.Fatalf("重置指纹未落盘审计日志: cnt=%d err=%v", auditCnt, err)
	}
	if recAfter := doAuth(http.MethodGet, "/api/pool/nodes/n-ssh-pin-1/ssh-host-pin"); recAfter.Code != http.StatusOK || !strings.Contains(recAfter.Body.String(), `"pinned":false`) {
		t.Fatalf("重置后仍残留旧指纹: code=%d body=%s", recAfter.Code, recAfter.Body.String())
	}

	// 4. 重新钉扎后验证删节点联动清理：删除第一台仍有同主机第二台引用时不误删，删除最后一台自动清理指纹。
	if err := a.Tunnels.VerifyHost(verifyCtx, "[2001:db8::10]:2222", "SHA256:FAKE-PIN-FP-002"); err != nil {
		t.Fatalf("重新钉扎主机指纹失败: %v", err)
	}
	if err := a.Pool.DeleteNode(ctx, "n-ssh-pin-1", "admin"); err != nil {
		t.Fatalf("删除第一台自有安全外壳节点失败: %v", err)
	}
	if pin, err := GetSSHHostPin(ctx, a.Store, "2001:db8::10", 2222); err != nil || pin == nil {
		t.Fatalf("仍有同主机节点引用时不应提前清理共享指纹: pin=%+v err=%v", pin, err)
	}
	if err := a.Pool.DeleteNode(ctx, "n-ssh-pin-2", "admin"); err != nil {
		t.Fatalf("删除最后一台自有安全外壳节点失败: %v", err)
	}
	if pin, err := GetSSHHostPin(ctx, a.Store, "2001:db8::10", 2222); err != nil || pin != nil {
		t.Fatalf("删除最后一台同主机自有节点后应自动联动清理主机指纹: pin=%+v err=%v", pin, err)
	}
}

func TestV27ActiveTrainingGuardsPoolStopResetAndMCPUnlock(t *testing.T) {
	ctx := t.Context()
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	nowISO := core.UTCNowISO()

	if _, err := a.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES
			('n-train-busy', '正在训练卡', 'ssh', 'A100-80GB', 80, 200, 0, 'running', 'simulation', ?, ?, ?),
			('n-unlock-ok', '待解锁卡', 'colab', 'L4-24GB', 24, 150, 1.96, 'running', 'simulation', ?, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO,
	); err != nil {
		t.Fatalf("写入测试节点失败: %v", err)
	}
	if _, err := a.Store.SQL.ExecContext(ctx, `
		INSERT INTO training_jobs (id, name, node_id, status, created_at, updated_at)
		VALUES ('train-guard-01', '活跃微调任务', 'n-train-busy', 'training', ?, ?)`,
		nowISO, nowISO,
	); err != nil {
		t.Fatalf("写入活跃训练任务失败: %v", err)
	}

	// 1. 活跃训练节点禁止非强制停机。
	if _, err := a.Pool.StopNode(ctx, "n-train-busy", pool.StopNodeRequest{Force: false}, "admin"); !errors.Is(err, pool.ErrNodeStateConflict) {
		t.Fatalf("存在活跃训练任务时非强制停机应返回 ErrNodeStateConflict，实际: %v", err)
	}

	// 2. 活跃训练节点禁止非强制重置。
	if _, err := a.Recipes.ResetNode(ctx, "n-train-busy", recipes.NodeResetRequest{Force: false}, "admin"); !errors.Is(err, recipes.ErrConflict) {
		t.Fatalf("存在活跃训练任务时非强制重置节点应返回 ErrConflict，实际: %v", err)
	}

	// 3. MCP claim_or_race_gpu 避开正在训练的节点，且不带锁认领时也不会误选训练卡。
	callMCP := func(name string, args map[string]any) (map[string]any, bool) {
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "req-" + name,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		respBytes, _ := a.MCP.HandleJSONRPC(ctx, payload)
		var env map[string]any
		_ = json.Unmarshal(respBytes, &env)
		res, _ := env["result"].(map[string]any)
		isErr, _ := res["isError"].(bool)
		sc, _ := res["structuredContent"].(map[string]any)
		return sc, isErr
	}
	claimed, isErr := callMCP("claim_or_race_gpu", map[string]any{
		"min_vram_gb":  16,
		"gpu_priority": []string{"A100", "L4"},
		"holder":       "agent-alpha",
	})
	if isErr || claimed["node_id"] != "n-unlock-ok" {
		t.Fatalf("MCP 领卡应跳过正训练的 A100 并认领空闲 L4，实际 isErr=%v res=%+v", isErr, claimed)
	}

	// 4. MCP unlock_node 传入错误 holder 拒解他人锁；传入正确 holder 安全解锁且不销毁节点。
	if _, wrongErr := callMCP("unlock_node", map[string]any{
		"node_id": "n-unlock-ok",
		"holder":  "agent-other",
	}); !wrongErr {
		t.Fatal("MCP unlock_node 传入不匹配的 holder 时应拒绝误解锁他人独占锁")
	}
	unlocked, unlockErr := callMCP("unlock_node", map[string]any{
		"node_id": "n-unlock-ok",
		"holder":  "agent-alpha",
		"reason":  "任务执行完毕释放独占锁",
	})
	if unlockErr || unlocked["ok"] != true || unlocked["status"] != "running" {
		t.Fatalf("MCP unlock_node 正常解锁失败: isErr=%v res=%+v", unlockErr, unlocked)
	}
	nodeAfter, err := a.Pool.GetNode(ctx, "n-unlock-ok")
	if err != nil || nodeAfter.Status != "running" || (nodeAfter.LockHolder != nil && *nodeAfter.LockHolder != "") {
		t.Fatalf("unlock_node 后节点应保持 running 且锁已清空: node=%+v err=%v", nodeAfter, err)
	}
}

func TestV27CrossReplicaRecipeCatalogAndProxyDialerBroadcast(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "cross_broadcast.db")
	vaultDir := filepath.Join(tmp, "vault")

	newInst := func(port int) *Application {
		t.Helper()
		inst, err := New(ctx, core.Settings{
			Host: "127.0.0.1", Port: port, Role: core.RoleAll, Mode: core.ModeSimulation,
			DataDir: tmp, DBPath: dbPath, VaultDir: vaultDir, AdminSessionTTLHours: 24,
			MasterKeyEnv: "FAKE-CROSS-BCAST-KEY-TEST-ONLY",
		})
		if err != nil {
			t.Fatalf("初始化副本失败: %v", err)
		}
		t.Cleanup(func() { _ = inst.Close() })
		return inst
	}

	appA := newInst(18931)
	appB := newInst(18932)
	sharedBus := bus.NewMemoryBus()
	t.Cleanup(func() { _ = sharedBus.Close() })
	for _, inst := range []*Application{appA, appB} {
		if inst.controlCancel != nil {
			inst.controlCancel()
			if inst.controlDone != nil {
				<-inst.controlDone
			}
		}
		inst.Bus = sharedBus
		inst.wireClusterControl()
		inst.startClusterControlLoop()
	}

	// 1. 验证配方常规增删改跨副本广播 ControlInvalidateRecipeCatalog：在副本 A 克隆内置配方后，副本 B 目录版本号自动递增。
	revBBefore := appB.Recipes.CatalogRevision()
	list, err := appA.Recipes.ListRecipes(ctx, "")
	if err != nil || len(list) == 0 {
		t.Fatalf("读取内置配方列表失败: err=%v len=%d", err, len(list))
	}
	cloned, err := appA.Recipes.CloneRecipeWithName(ctx, list[0].ID, "跨副本广播验证配方", "admin")
	if err != nil {
		t.Fatalf("副本 A 克隆自定义配方失败: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && appB.Recipes.CatalogRevision() == revBBefore {
		time.Sleep(15 * time.Millisecond)
	}
	revBAfterClone := appB.Recipes.CatalogRevision()
	if revBAfterClone <= revBBefore {
		t.Fatalf("副本 A 新增配方后副本 B 目录版本号未跨副本递增: before=%d after=%d", revBBefore, revBAfterClone)
	}

	// 删除自定义配方同样触发跨副本目录失效广播。
	if _, err := appA.Recipes.DeleteCustomRecipe(ctx, cloned.Recipe.ID, "admin"); err != nil {
		t.Fatalf("副本 A 删除自定义配方失败: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && appB.Recipes.CatalogRevision() == revBAfterClone {
		time.Sleep(15 * time.Millisecond)
	}
	if appB.Recipes.CatalogRevision() <= revBAfterClone {
		t.Fatalf("副本 A 删除配方后副本 B 目录版本号未跨副本递增: before=%d after=%d", revBAfterClone, appB.Recipes.CatalogRevision())
	}

	// 2. 验证代理节点停用/变更触发跨副本代理拨号器失效广播，精确递增远端副本节点代数且无广播回环。
	nowISO := core.UTCNowISO()
	if _, err := appA.Store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_subscriptions (id, name, source_type, url_encrypted, node_count, region_count, enabled, created_at, updated_at)
		VALUES ('sub-bcast-1', '广播测试订阅', 'manual', '', 1, 1, 1, ?, ?)`, nowISO, nowISO,
	); err != nil {
		t.Fatalf("写入测试代理订阅失败: %v", err)
	}
	if _, err := appA.Store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_nodes (id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended, config_encrypted, enabled, created_at, updated_at)
		VALUES ('pn-bcast-1', 'sub-bcast-1', 'US-Bcast-1', 'socks', 'US', '美国', '🇺🇸', 1, 'enc-fixture', 1, ?, ?)`,
		nowISO, nowISO,
	); err != nil {
		t.Fatalf("写入测试代理节点失败: %v", err)
	}

	genABefore := appA.Proxies.DialerGeneration("pn-bcast-1")
	genBBefore := appB.Proxies.DialerGeneration("pn-bcast-1")
	disabled := false
	if _, err := appA.Proxies.UpdateNode(ctx, "pn-bcast-1", proxies.UpdateNodeInput{Enabled: &disabled}, "admin"); err != nil {
		t.Fatalf("副本 A 停用代理节点失败: %v", err)
	}
	if got := appA.Proxies.DialerGeneration("pn-bcast-1"); got != genABefore+1 {
		t.Fatalf("副本 A 停用代理节点后本机代数应恰好 +1，实际 before=%d after=%d", genABefore, got)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && appB.Proxies.DialerGeneration("pn-bcast-1") == genBBefore {
		time.Sleep(15 * time.Millisecond)
	}
	// 短暂观察确认不发生广播回环递增。
	time.Sleep(80 * time.Millisecond)
	if got := appB.Proxies.DialerGeneration("pn-bcast-1"); got != genBBefore+1 {
		t.Fatalf("副本 B 收到代理节点失效广播后代数应恰好 +1（无回环），实际 before=%d after=%d", genBBefore, got)
	}
	if got := appA.Proxies.DialerGeneration("pn-bcast-1"); got != genABefore+1 {
		t.Fatalf("副本 A 代数不应被广播回环二次递增，实际 before=%d after=%d", genABefore, got)
	}
}
