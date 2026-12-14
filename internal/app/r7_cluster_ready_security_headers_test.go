// 本文件验证第 7 轮公网安全与缓存响应头（动态 /api/* no-store、不覆写 /api/recipes 条件缓存、Permissions-Policy、HTTPS HSTS）、
// 跨副本 cluster:control 集群控制四类广播（含防回环）、存储维护分布式锁与 /api/ready 真实 RedisBus 断连 503。
package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
)

func TestDynamicAPICacheHeadersSecurityHeadersAndRecipesPreserved(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	application, err := New(ctx, core.Settings{
		Host:                 "127.0.0.1",
		Port:                 18811,
		Role:                 core.RoleAll,
		TrustProxyHeaders:    true,
		Mode:                 core.ModeSimulation,
		DataDir:              tmp,
		DBPath:               filepath.Join(tmp, "headers.db"),
		VaultDir:             filepath.Join(tmp, "vault"),
		AdminSessionTTLHours: 24,
	})
	if err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	defer application.Close()

	// 1. 动态公开接口（/api/health、/api/ready、/api/auth/status）全部自动携带 Cache-Control: no-store 与 Permissions-Policy；
	//    纯 HTTP 访问不下发 HSTS，携带 X-Forwarded-Proto: https 时精准下发含 includeSubDomains 的 HSTS。
	for _, p := range []string{"/api/health", "/api/ready", "/api/auth/status"} {
		recHTTP := httptest.NewRecorder()
		application.Router.ServeHTTP(recHTTP, httptest.NewRequest(http.MethodGet, p, nil))
		if recHTTP.Code != http.StatusOK {
			t.Fatalf("%s 应返回 200，实际 %d", p, recHTTP.Code)
		}
		if gotCC := recHTTP.Header().Get("Cache-Control"); gotCC != "no-store" {
			t.Fatalf("%s 缺少默认 Cache-Control: no-store，实际 %q", p, gotCC)
		}
		if gotPP := recHTTP.Header().Get("Permissions-Policy"); gotPP != defaultPermissionsPolicy {
			t.Fatalf("%s 缺少规范 Permissions-Policy，实际 %q", p, gotPP)
		}
		if gotHSTS := recHTTP.Header().Get("Strict-Transport-Security"); gotHSTS != "" {
			t.Fatalf("纯 HTTP 请求 %s 不应下发 HSTS，实际 %q", p, gotHSTS)
		}

		reqHTTPS := httptest.NewRequest(http.MethodGet, p, nil)
		reqHTTPS.RemoteAddr = "127.0.0.1:8080"
		// 从右向左采信最靠近后端的可信代理追加协议：客户端伪造首段 http 不得剥离 HTTPS 保护。
		reqHTTPS.Header.Set("X-Forwarded-Proto", "http, https")
		recHTTPS := httptest.NewRecorder()
		application.Router.ServeHTTP(recHTTPS, reqHTTPS)
		if gotHSTS := recHTTPS.Header().Get("Strict-Transport-Security"); gotHSTS != defaultStrictTransportHeader {
			t.Fatalf("HTTPS 代理请求 %s 应下发 %q，实际 %q", p, defaultStrictTransportHeader, gotHSTS)
		}

		// 反向验证：客户端伪造首段 https 但可信代理实际追加 http 时不得下发 HSTS。
		reqSpoof := httptest.NewRequest(http.MethodGet, p, nil)
		reqSpoof.RemoteAddr = "127.0.0.1:8080"
		reqSpoof.Header.Set("X-Forwarded-Proto", "https, http")
		recSpoof := httptest.NewRecorder()
		application.Router.ServeHTTP(recSpoof, reqSpoof)
		if gotHSTS := recSpoof.Header().Get("Strict-Transport-Security"); gotHSTS != "" {
			t.Fatalf("可信代理末段为 http 时不应下发 HSTS，实际 %q", gotHSTS)
		}
	}

	// 2. /api/recipes 必须保留自身的 private, no-cache + 弱 ETag 304，严禁被中间件 no-store 覆盖。
	setupReq := httptest.NewRequest(http.MethodPost, "/api/auth/setup", bytes.NewBufferString(`{"password":"Fake-Header-Pass-99!"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	recSetup := httptest.NewRecorder()
	application.Router.ServeHTTP(recSetup, setupReq)
	if recSetup.Code != http.StatusOK {
		t.Fatalf("初始化管理员口令失败: %d %s", recSetup.Code, recSetup.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(recSetup.Body.Bytes(), &tokResp)

	reqRecipes := httptest.NewRequest(http.MethodGet, "/api/recipes", nil)
	reqRecipes.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	recRecipes := httptest.NewRecorder()
	application.Router.ServeHTTP(recRecipes, reqRecipes)
	if recRecipes.Code != http.StatusOK {
		t.Fatalf("GET /api/recipes 失败: %d", recRecipes.Code)
	}
	if cc := recRecipes.Header().Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("/api/recipes 的条件缓存头被中间件误覆盖: got=%q want=%q", cc, "private, no-cache")
	}
	etag := recRecipes.Header().Get("ETag")
	reqRecipes304 := httptest.NewRequest(http.MethodGet, "/api/recipes", nil)
	reqRecipes304.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	reqRecipes304.Header.Set("If-None-Match", etag)
	recRecipes304 := httptest.NewRecorder()
	application.Router.ServeHTTP(recRecipes304, reqRecipes304)
	if recRecipes304.Code != http.StatusNotModified {
		t.Fatalf("/api/recipes 携带 ETag 应继续命中 304，实际 %d", recRecipes304.Code)
	}

	// 3. 路由层验证 /favicon.ico 同样不会返回 text/html。
	recFav := httptest.NewRecorder()
	application.Router.ServeHTTP(recFav, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
	if recFav.Code != http.StatusOK || !strings.Contains(recFav.Header().Get("Content-Type"), "image/svg+xml") {
		t.Fatalf("全栈路由 /favicon.ico 异常: code=%d ct=%q", recFav.Code, recFav.Header().Get("Content-Type"))
	}
}

func TestClusterControlBroadcastAcrossInstancesAndStorageLock(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "shared_cluster.db")
	vaultDir := filepath.Join(tmp, "vault")

	// 先初始化实例 A 与实例 B，模拟多副本共享同一底层事件总线。
	appA, err := New(ctx, core.Settings{
		Host: "127.0.0.1", Port: 18812, Role: core.RoleAll, Mode: core.ModeSimulation,
		DataDir: tmp, DBPath: dbPath, VaultDir: vaultDir, AdminSessionTTLHours: 24,
	})
	if err != nil {
		t.Fatalf("初始化实例 A 失败: %v", err)
	}
	defer appA.Close()

	appB, err := New(ctx, core.Settings{
		Host: "127.0.0.1", Port: 18813, Role: core.RoleAll, Mode: core.ModeSimulation,
		DataDir: tmp, DBPath: dbPath, VaultDir: vaultDir, AdminSessionTTLHours: 24,
	})
	if err != nil {
		t.Fatalf("初始化实例 B 失败: %v", err)
	}
	defer appB.Close()

	// 将两个独立实例接入同一个共享事件总线（模拟生产 RedisBus 多副本互联）。
	sharedBus := bus.NewMemoryBus()
	defer sharedBus.Close()
	for _, a := range []*Application{appA, appB} {
		if a.controlCancel != nil {
			a.controlCancel()
			if a.controlDone != nil {
				<-a.controlDone
			}
		}
		a.Bus = sharedBus
		a.wireClusterControl()
		a.startClusterControlLoop()
	}

	// 信号 1：实例 B 先预热配置缓存（300s），实例 A 更新为 188s，实例 B 经广播失效后应立刻读到 188s！
	cfgB1, err := appB.Gateway.GetConfig(ctx)
	if err != nil || cfgB1.TimeoutSeconds != gateway.DefaultTimeoutSeconds {
		t.Fatalf("实例 B 初始配置异常: %+v err=%v", cfgB1, err)
	}
	newTimeout := 188
	if _, err := appA.Gateway.UpdateConfig(ctx, gateway.GatewayConfigPatchInput{TimeoutSeconds: &newTimeout}); err != nil {
		t.Fatalf("实例 A 更新网关配置失败: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cfgB2, _ := appB.Gateway.GetConfig(ctx)
		if cfgB2.TimeoutSeconds == newTimeout {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if cfgB2, _ := appB.Gateway.GetConfig(ctx); cfgB2.TimeoutSeconds != newTimeout {
		t.Fatalf("集群控制广播未失效实例 B 配置缓存: got=%d want=%d", cfgB2.TimeoutSeconds, newTimeout)
	}

	// 信号 2：实例 B 对 node-x 熔断 -> 实例 A 手动复位熔断 -> 实例 B 毫秒级自动清零熔断表！
	for i := 0; i < 4; i++ {
		appB.Gateway.RecordNodeFailure(ctx, "node-x", "dial tcp timeout")
	}
	if !appB.Gateway.IsCircuitOpen("node-x") {
		t.Fatal("实例 B 节点 node-x 应处于熔断状态")
	}
	appA.Gateway.ResetCircuitBreakers("node-x")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !appB.Gateway.IsCircuitOpen("node-x") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if appB.Gateway.IsCircuitOpen("node-x") {
		t.Fatal("集群控制广播未复位实例 B 的节点熔断状态")
	}

	// 信号 3：实例 B 启动模拟长跑抢卡任务，实例 A 调 StopTask，验证实例 B 收到跨副本取消广播！
	taskCtx, taskCancel := context.WithCancel(context.Background())
	defer taskCancel()
	nowISO := core.UTCNowISO()
	_, err = appA.Store.SQL.ExecContext(ctx, `
		INSERT INTO racer_tasks (id, name, status, account_ids_json, gpu_priority_json, min_vram_gb, max_attempts, interval_seconds, cli_backoff_mode, region_codes_json, logs_json, mode, created_at)
		VALUES ('race-cross-01', '跨副本取消实测', 'running', '[]', '["T4-16GB"]', 0, 5, 1, 'fast', '[]', '[]', 'simulation', ?)`,
		nowISO)
	if err != nil {
		t.Fatalf("写入跨副本抢卡任务失败: %v", err)
	}
	// 向实例 B 注册可观测任务回调（模拟实例 B 正在执行该任务的在途上下文）。
	canceledCh := make(chan struct{})
	appB.Racer.SetOnTasksStopped(nil)
	appB.Racer.RegisterActiveCancelForTest("race-cross-01", func() {
		taskCancel()
		select {
		case <-canceledCh:
		default:
			close(canceledCh)
		}
	})
	if _, err := appA.Racer.StopTask(ctx, "race-cross-01", "admin"); err != nil {
		t.Fatalf("实例 A 停止跨副本抢卡任务失败: %v", err)
	}
	select {
	case <-canceledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("超时：实例 B 未收到实例 A 的跨副本抢卡取消广播")
	}
	if taskCtx.Err() == nil {
		t.Fatal("跨副本取消后实例 B 的任务上下文应已取消")
	}

	// 信号 4：存储维护分布式互斥锁验证（锁被占用时跳过，释放后清理过期 oauth_pkce_sessions）。
	oldISO := time.Now().UTC().Add(-3 * time.Hour).Format(time.RFC3339)
	_, err = appA.Store.SQL.ExecContext(ctx, `
		INSERT INTO oauth_pkce_sessions (session_id, state, code_verifier, code_challenge, payload_json, expires_at, consumed, created_at)
		VALUES ('pkce-old-1', 'st-old-1', 'v', 'c', '{}', ?, 0, ?)`, oldISO, oldISO)
	if err != nil {
		t.Fatalf("插入过期 PKCE 会话失败: %v", err)
	}
	relLock, acquired, err := sharedBus.TryLock(ctx, "storage:maintenance", time.Minute)
	if err != nil || !acquired {
		t.Fatalf("预占存储维护锁失败: acquired=%v err=%v", acquired, err)
	}
	if ran := appA.runStorageMaintenanceOnce(ctx); ran {
		t.Fatal("存储维护锁被占用时应跳过执行")
	}
	relLock()
	if ran := appA.runStorageMaintenanceOnce(ctx); !ran {
		t.Fatal("释放存储维护锁后应正常执行")
	}
	var remPKCE int
	_ = appA.Store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM oauth_pkce_sessions WHERE session_id = 'pkce-old-1'`).Scan(&remPKCE)
	if remPKCE != 0 {
		t.Fatalf("过期 PKCE 会话未被清理，剩余 %d 条", remPKCE)
	}
}

func TestReadyEndpointWithRealRedisBusDetectsOutage(t *testing.T) {
	// 启动极简内嵌 RESP 测试端，验证真实 RedisBus 挂入 Application 后 /api/ready 正常 200 与失联 503。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动测试 RESP 监听失败: %v", err)
	}
	var mu sync.Mutex
	conns := map[net.Conn]struct{}{}
	closeServer := func() {
		_ = ln.Close()
		mu.Lock()
		for c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	}
	t.Cleanup(closeServer)

	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			mu.Lock()
			conns[c] = struct{}{}
			mu.Unlock()
			go func(conn net.Conn) {
				defer func() {
					mu.Lock()
					delete(conns, conn)
					mu.Unlock()
					_ = conn.Close()
				}()
				r := bufio.NewReader(conn)
				for {
					line, rErr := r.ReadString('\n')
					if rErr != nil {
						return
					}
					if !strings.HasPrefix(line, "*") {
						continue
					}
					upperLine := ""
					// 粗略读完 RESP 数组全部参数以识别命令名
					var argc int
					for i := 1; i < len(line); i++ {
						if line[i] >= '0' && line[i] <= '9' {
							argc = argc*10 + int(line[i]-'0')
						}
					}
					args := make([]string, 0, argc)
					for i := 0; i < argc; i++ {
						hdr, hErr := r.ReadString('\n')
						if hErr != nil {
							return
						}
						var sz int
						for j := 1; j < len(hdr); j++ {
							if hdr[j] >= '0' && hdr[j] <= '9' {
								sz = sz*10 + int(hdr[j]-'0')
							}
						}
						buf := make([]byte, sz+2)
						if _, fErr := io.ReadFull(r, buf); fErr != nil {
							return
						}
						args = append(args, string(buf[:sz]))
					}
					if len(args) == 0 {
						continue
					}
					upperLine = strings.ToUpper(args[0])
					switch upperLine {
					case "PING":
						_, _ = io.WriteString(conn, "+PONG\r\n")
					case "HELLO":
						_, _ = io.WriteString(conn, "-ERR unknown command 'HELLO'\r\n")
					case "SUBSCRIBE":
						for _, ch := range args[1:] {
							_, _ = io.WriteString(conn, fmt.Sprintf("*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:1\r\n", len(ch), ch))
						}
					case "UNSUBSCRIBE":
						for _, ch := range args[1:] {
							_, _ = io.WriteString(conn, fmt.Sprintf("*3\r\n$11\r\nunsubscribe\r\n$%d\r\n%s\r\n:0\r\n", len(ch), ch))
						}
					case "PUBLISH":
						_, _ = io.WriteString(conn, ":0\r\n")
					default:
						_, _ = io.WriteString(conn, "+OK\r\n")
					}
				}
			}(c)
		}
	}()

	ctx := context.Background()
	tmp := t.TempDir()
	application, err := New(ctx, core.Settings{
		Host:                 "127.0.0.1",
		Port:                 18819,
		Role:                 core.RoleAll,
		TrustProxyHeaders:    true,
		Mode:                 core.ModeSimulation,
		DataDir:              tmp,
		DBPath:               filepath.Join(tmp, "redis_ready.db"),
		VaultDir:             filepath.Join(tmp, "vault"),
		RedisURL:             "redis://" + ln.Addr().String() + "/0",
		AdminSessionTTLHours: 24,
	})
	if err != nil {
		t.Fatalf("连接测试 Redis 初始化应用失败: %v", err)
	}
	defer application.Close()

	// 1. Redis 在线时 /api/ready 应返 200 且含 "redis":"ok"。
	recOK := httptest.NewRecorder()
	application.Router.ServeHTTP(recOK, httptest.NewRequest(http.MethodGet, "/api/ready", nil))
	if recOK.Code != http.StatusOK || !strings.Contains(recOK.Body.String(), `"redis":"ok"`) {
		t.Fatalf("Redis 在线时 /api/ready 异常: code=%d body=%s", recOK.Code, recOK.Body.String())
	}

	// 2. 模拟 Redis 宕机失联，/api/ready 必须诚实返 503 且提示 Redis 不可用。
	closeServer()
	reqDown := httptest.NewRequest(http.MethodGet, "/api/ready", nil)
	ctxDown, cancelDown := context.WithTimeout(ctx, 2*time.Second)
	defer cancelDown()
	recDown := httptest.NewRecorder()
	application.Router.ServeHTTP(recDown, reqDown.WithContext(ctxDown))
	if recDown.Code != http.StatusServiceUnavailable || !strings.Contains(recDown.Body.String(), "Redis") {
		t.Fatalf("Redis 失联时 /api/ready 应返 503 并提示 Redis 异常，实际 code=%d body=%s", recDown.Code, recDown.Body.String())
	}
}

func TestAccountBatchChangeInvalidatesPreflightCacheImmediately(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	application, err := New(ctx, core.Settings{
		Host:                 "127.0.0.1",
		Port:                 18821,
		Role:                 core.RoleAll,
		TrustProxyHeaders:    true,
		Mode:                 core.ModeLive,
		DataDir:              tmp,
		DBPath:               filepath.Join(tmp, "preflight_batch_sync.db"),
		VaultDir:             filepath.Join(tmp, "vault"),
		AdminSessionTTLHours: 24,
	})
	if err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	defer application.Close()

	// 1. 初始化管理员口令并拿会话令牌
	setupReq := httptest.NewRequest(http.MethodPost, "/api/auth/setup", bytes.NewBufferString(`{"password":"Fake-Batch-Sync-99!"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	recSetup := httptest.NewRecorder()
	application.Router.ServeHTTP(recSetup, setupReq)
	if recSetup.Code != http.StatusOK {
		t.Fatalf("初始化管理员口令失败: %d %s", recSetup.Code, recSetup.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(recSetup.Body.Bytes(), &tokResp)

	doJSON := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = bytes.NewBufferString(body)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		application.Router.ServeHTTP(rec, req)
		return rec
	}

	readPreflight := func() (float64, int) {
		t.Helper()
		rec := doJSON(http.MethodGet, "/api/system/preflight", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/system/preflight 失败: %d %s", rec.Code, rec.Body.String())
		}
		var out struct {
			ExpiringSoonCU        float64 `json:"expiring_soon_cu"`
			ExpiringAccountsCount int     `json:"expiring_accounts_count"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("解析 preflight 响应失败: %v", err)
		}
		return out.ExpiringSoonCU, out.ExpiringAccountsCount
	}

	// 2. 创建活跃测试账号，并先调一次 preflight 预热 5 秒微缓存。
	recAcc := doJSON(http.MethodPost, "/api/accounts", `{"alias":"临期秒刷号","email":"r7-sync@example.test","tier":"pro","role":"compute","cu_balance":10}`)
	if recAcc.Code != http.StatusCreated && recAcc.Code != http.StatusOK {
		t.Fatalf("创建测试账号失败: %d %s", recAcc.Code, recAcc.Body.String())
	}
	var accResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(recAcc.Body.Bytes(), &accResp)
	if accResp.ID == "" {
		t.Fatalf("账号编号为空: %s", recAcc.Body.String())
	}

	if cu, cnt := readPreflight(); cu != 0 || cnt != 0 {
		t.Fatalf("初始预检临期应为 0/0，实际 %.4f/%d", cu, cnt)
	}

	// 3. 0 秒间隔新增一笔 10 天后到期的 12.5 CU 临期批次 -> 立刻重查 preflight（1 秒内）必须秒级返回 12.5 / 1！
	recAdd := doJSON(http.MethodPost, "/api/accounts/"+accResp.ID+"/batches", `{"granted_cu":12.5,"valid_days":10,"note":"10天临期批次"}`)
	if recAdd.Code != http.StatusCreated && recAdd.Code != http.StatusOK {
		t.Fatalf("新增临期批次失败: %d %s", recAdd.Code, recAdd.Body.String())
	}
	var batchResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(recAdd.Body.Bytes(), &batchResp)

	if cu, cnt := readPreflight(); cu != 12.5 || cnt != 1 {
		t.Fatalf("新增临期批次后 1 秒内 preflight 应立即返回 12.5/1（不得命中陈旧缓存），实际 %.4f/%d", cu, cnt)
	}

	// 4. 0 秒间隔删除该临期批次 -> 立刻重查 preflight（1 秒内）必须秒级归零 0 / 0！
	recDel := doJSON(http.MethodDelete, "/api/accounts/"+accResp.ID+"/batches/"+batchResp.ID, "")
	if recDel.Code != http.StatusOK {
		t.Fatalf("删除批次失败: %d %s", recDel.Code, recDel.Body.String())
	}
	if cu, cnt := readPreflight(); cu != 0 || cnt != 0 {
		t.Fatalf("删除临期批次后 1 秒内 preflight 应立即归零 0/0（不得命中陈旧 5 秒缓存），实际 %.4f/%d", cu, cnt)
	}

	// 5. 验证新增的一键清理过期批次接口 DELETE /api/accounts/{id}/batches/expired 端到端正常返回。
	recClean := doJSON(http.MethodDelete, "/api/accounts/"+accResp.ID+"/batches/expired", "")
	if recClean.Code != http.StatusOK || !strings.Contains(recClean.Body.String(), `"account_id":"`+accResp.ID+`"`) {
		t.Fatalf("清理过期批次接口异常: %d %s", recClean.Code, recClean.Body.String())
	}
}
