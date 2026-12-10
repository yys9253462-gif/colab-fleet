// 包 proxies 的全链路单元测试：覆盖 9 条 Huma 路由、未鉴权 401、SSRF 拦截、远程同步、并发测活与区域优选拨号。
package proxies_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

type testEnv struct {
	store     *db.Store
	vault     *core.Vault
	authSvc   *auth.Service
	proxySvc  *proxies.Service
	router    chi.Router
	authToken string
}

func setupTestEnv(t *testing.T, svcOpts ...proxies.ServiceOption) *testEnv {
	t.Helper()
	tmp := t.TempDir()
	ctx := context.Background()

	store, err := db.Open(ctx, filepath.Join(tmp, "test.db"), "")
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vault := core.NewVaultWithSecret(tmp, "FAKE-MASTER-SECRET-TEST-ONLY-2026")
	authSvc := auth.NewService(store, 24)
	token, _, err := authSvc.SetupAdmin(ctx, "FAKE-ADMIN-PASS-2026!")
	if err != nil {
		t.Fatalf("初始化测试管理员口令失败：%v", err)
	}

	proxySvc := proxies.NewService(store, vault, svcOpts...)
	r := chi.NewRouter()
	humaCfg := huma.DefaultConfig("星穹算力台测试", "2.0.0")
	api := humachi.New(r, humaCfg)
	proxies.RegisterRoutes(api, proxySvc, authSvc)

	return &testEnv{
		store:     store,
		vault:     vault,
		authSvc:   authSvc,
		proxySvc:  proxySvc,
		router:    r,
		authToken: token,
	}
}

func (e *testEnv) doJSON(t *testing.T, method, path string, body any, withAuth bool) *httptest.ResponseRecorder {
	t.Helper()
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求体失败：%v", err)
		}
		reqBody = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, reqBody)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if withAuth {
		req.Header.Set("Authorization", "Bearer "+e.authToken)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func TestRoutesRequireAuthAndBlockSSRF(t *testing.T) {
	env := setupTestEnv(t)

	// 1. 反向测试：全部核心路由未携带会话令牌时严返 401
	unauthCases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/proxies/overview"},
		{http.MethodGet, "/api/proxies/subscriptions"},
		{http.MethodPost, "/api/proxies/subscriptions"},
		{http.MethodPost, "/api/proxies/subscriptions/psub-fake/sync"},
		{http.MethodDelete, "/api/proxies/subscriptions/psub-fake"},
		{http.MethodGet, "/api/proxies/nodes"},
		{http.MethodPost, "/api/proxies/nodes/test"},
		{http.MethodPatch, "/api/proxies/nodes/pnode-fake"},
		{http.MethodDelete, "/api/proxies/nodes/pnode-fake"},
	}
	for _, tc := range unauthCases {
		rec := env.doJSON(t, tc.method, tc.path, map[string]any{}, false)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("未鉴权访问 %s %s 期望 401，实际=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 2. 反向测试：提交云元数据/回环订阅链接必须被 400 SSRF 拦截
	ssrfURLs := []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:8080/sub",
		"http://0x7f000001/sub",
		"http://0177.0.0.1/sub",
		"http://2130706433/sub",
	}
	for _, badURL := range ssrfURLs {
		rec := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions", map[string]any{"url": badURL}, true)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("SSRF 订阅 URL %s 期望 400 拦截，实际=%d body=%s", badURL, rec.Code, rec.Body.String())
		}
	}

	// 3. 反向测试：仅含 VLESS 后量子加密节点的订阅导入必须返回 400 且给出清晰中文原因
	pqOnly := "vless://11111111-2222-3333-4444-555555555555@93.184.216.34:443?encryption=mlkem768x25519plus.FAKE&security=tls#US-PQ"
	recPQ := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions", map[string]any{"raw_content": pqOnly}, true)
	if recPQ.Code != http.StatusBadRequest || !strings.Contains(recPQ.Body.String(), "VLESS") {
		t.Fatalf("纯 VLESS 后量子订阅应 400 拦截并说明原因，实际=%d body=%s", recPQ.Code, recPQ.Body.String())
	}
}

func TestFullSubscriptionNodeCRUDAndEncryptedStorage(t *testing.T) {
	env := setupTestEnv(t)

	clashText := `
proxies:
  - {name: "美东-哥伦布 01", type: vless, server: 93.184.216.34, port: 443, uuid: "11111111-2222-3333-4444-555555555555", tls: true, servername: us.example.org}
  - {name: "日本东京 Hy2", type: hysteria2, server: 93.184.216.35, port: 8443, ports: 20000-30000, password: FAKE-HY2-PASS-TEST-ONLY, sni: jp.example.org}
  - {name: "剩余流量 100GB", type: trojan, server: 93.184.216.36, port: 443, password: FAKE-PASS-TEST-ONLY}
`
	// 1. POST /api/proxies/subscriptions
	recCreate := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions", map[string]any{
		"name":        "主力多区节点",
		"raw_content": clashText,
	}, true)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("导入订阅期望 201，实际=%d body=%s", recCreate.Code, recCreate.Body.String())
	}
	var created proxies.CreateSubscriptionResult
	if err := json.Unmarshal(recCreate.Body.Bytes(), &created); err != nil {
		t.Fatalf("解码创建响应失败：%v", err)
	}
	if created.ImportedNodes != 2 || created.SkippedTotal != 1 || created.Subscription.RegionCount != 2 {
		t.Fatalf("导入统计不符：%+v", created)
	}
	if recCreate.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("响应头必须含 Cache-Control: no-store")
	}

	// 验证数据库密文落库且不含明文密钥
	var cfgEnc string
	if err := env.store.SQL.QueryRow(`SELECT config_encrypted FROM proxy_nodes WHERE protocol = 'hysteria2' LIMIT 1`).Scan(&cfgEnc); err != nil {
		t.Fatalf("查询落库密文失败：%v", err)
	}
	if strings.Contains(cfgEnc, "FAKE-HY2-PASS-TEST-ONLY") || !strings.HasPrefix(cfgEnc, "v2gcm:") {
		t.Fatalf("节点配置必须经 AES-256-GCM 加密落库，实际前缀异常")
	}

	// 2. GET /api/proxies/overview & GET /api/proxies/subscriptions
	recOv := env.doJSON(t, http.MethodGet, "/api/proxies/overview", nil, true)
	if recOv.Code != http.StatusOK {
		t.Fatalf("概览接口失败：%d %s", recOv.Code, recOv.Body.String())
	}
	var ov proxies.OverviewOut
	_ = json.Unmarshal(recOv.Body.Bytes(), &ov)
	if ov.TotalSubscriptions != 1 || ov.TotalNodes != 2 || len(ov.Regions) != 2 {
		t.Fatalf("概览统计异常：%+v", ov)
	}
	if strings.Contains(recOv.Body.String(), "FAKE-HY2-PASS-TEST-ONLY") || strings.Contains(recOv.Body.String(), "93.184.216.34") {
		t.Fatalf("概览接口绝不允许泄露明文密码或完整服务器 IP")
	}

	recSubs := env.doJSON(t, http.MethodGet, "/api/proxies/subscriptions", nil, true)
	if recSubs.Code != http.StatusOK || !strings.Contains(recSubs.Body.String(), created.Subscription.ID) {
		t.Fatalf("订阅列表查询异常：%d %s", recSubs.Code, recSubs.Body.String())
	}

	// 3. GET /api/proxies/nodes?region_code=US
	recUS := env.doJSON(t, http.MethodGet, "/api/proxies/nodes?region_code=US", nil, true)
	if recUS.Code != http.StatusOK {
		t.Fatalf("按地区筛选节点失败：%d", recUS.Code)
	}
	var nodeList struct {
		Total int               `json:"total"`
		Items []proxies.NodeOut `json:"items"`
	}
	_ = json.Unmarshal(recUS.Body.Bytes(), &nodeList)
	if nodeList.Total != 1 || nodeList.Items[0].RegionCode != "US" {
		t.Fatalf("期望筛选出 1 个 US 节点，实际=%+v", nodeList)
	}
	usNodeID := nodeList.Items[0].ID

	// 4. PATCH /api/proxies/nodes/{id} 停用并重命名
	disabled := false
	newName := "美东哥伦布主线"
	recPatch := env.doJSON(t, http.MethodPatch, "/api/proxies/nodes/"+usNodeID, map[string]any{
		"enabled": disabled,
		"name":    newName,
	}, true)
	if recPatch.Code != http.StatusOK {
		t.Fatalf("更新节点失败：%d %s", recPatch.Code, recPatch.Body.String())
	}
	var patched proxies.NodeOut
	_ = json.Unmarshal(recPatch.Body.Bytes(), &patched)
	if patched.Enabled || patched.Name != newName {
		t.Fatalf("节点更新未生效：%+v", patched)
	}

	// 5. DELETE /api/proxies/nodes/{id} 并验证订阅节点数回算
	recDelNode := env.doJSON(t, http.MethodDelete, "/api/proxies/nodes/"+usNodeID, nil, true)
	if recDelNode.Code != http.StatusOK {
		t.Fatalf("删除单节点失败：%d %s", recDelNode.Code, recDelNode.Body.String())
	}
	recAfterDel := env.doJSON(t, http.MethodGet, "/api/proxies/nodes", nil, true)
	_ = json.Unmarshal(recAfterDel.Body.Bytes(), &nodeList)
	if nodeList.Total != 1 {
		t.Fatalf("删除后应剩余 1 个节点，实际=%d", nodeList.Total)
	}

	// 6. DELETE /api/proxies/subscriptions/{id} 级联删除剩余节点
	recDelSub := env.doJSON(t, http.MethodDelete, "/api/proxies/subscriptions/"+created.Subscription.ID, nil, true)
	if recDelSub.Code != http.StatusOK {
		t.Fatalf("删除订阅失败：%d %s", recDelSub.Code, recDelSub.Body.String())
	}
	recEmpty := env.doJSON(t, http.MethodGet, "/api/proxies/nodes", nil, true)
	_ = json.Unmarshal(recEmpty.Body.Bytes(), &nodeList)
	if nodeList.Total != 0 {
		t.Fatalf("删订阅后节点应级联清零，实际=%d", nodeList.Total)
	}
}

func TestSyncConcurrentProbeAndPickRegionDialer(t *testing.T) {
	// 启动目标测活服务
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("COLAB-PROBE-OK"))
	}))
	defer targetSrv.Close()

	// 启动真实本地 HTTP 代理作为测试出口
	proxyAddr, closeProxy := startLocalHTTPProxy(t)
	defer closeProxy()
	pHost, pPortStr, _ := net.SplitHostPort(proxyAddr)
	pPort, _ := strconv.Atoi(pPortStr)

	// 启动本地订阅服务器，测试首次导入与远程 Sync 同步（含节点更新）
	syncVersion := 1
	subSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if syncVersion == 1 {
			_, _ = fmt.Fprintf(w, "http://93.184.216.34:8080#US-Old\n")
			return
		}
		_, _ = fmt.Fprintf(w, "http://93.184.216.34:8080#US-Old\nhttp://93.184.216.35:8080#JP-New\n")
	}))
	defer subSrv.Close()

	env := setupTestEnv(
		t,
		proxies.WithTestTargetURL(targetSrv.URL),
		proxies.WithFetchOptions(proxycore.FetchOptions{AllowPrivateForTest: true}),
		proxies.WithDialerOptions(proxycore.WithAllowPrivateServerForTest(), proxycore.WithAllowPrivateTargetForTest()),
	)

	// 1. URL 订阅导入 + 远程同步
	recURL := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions", map[string]any{
		"name": "远端同步测试",
		"url":  subSrv.URL + "/sub?token=FAKE-SUB-TOKEN-TEST-ONLY",
	}, true)
	if recURL.Code != http.StatusCreated {
		t.Fatalf("远端订阅导入失败：%d %s", recURL.Code, recURL.Body.String())
	}
	var subRes proxies.CreateSubscriptionResult
	_ = json.Unmarshal(recURL.Body.Bytes(), &subRes)
	if strings.Contains(subRes.Subscription.URLMasked, "FAKE-SUB-TOKEN-TEST-ONLY") {
		t.Fatalf("订阅链接脱敏失败，泄露令牌：%s", subRes.Subscription.URLMasked)
	}

	syncVersion = 2
	recSync := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions/"+subRes.Subscription.ID+"/sync", nil, true)
	if recSync.Code != http.StatusOK {
		t.Fatalf("远程同步接口失败：%d %s", recSync.Code, recSync.Body.String())
	}
	var synced proxies.SubscriptionOut
	_ = json.Unmarshal(recSync.Body.Bytes(), &synced)
	if synced.NodeCount != 2 || synced.RegionCount != 2 {
		t.Fatalf("同步后节点数应更新为 2、地区数 2，实际=%+v", synced)
	}

	// 2. 插入一条指向本地真实代理的 US 节点，实测并发批量测活与 PickRegionDialer 真实穿代理拨号
	nowISO := core.UTCNowISO()
	liveCfgEnc, err := env.vault.EncryptJSON(proxycore.NodeConfig{
		Protocol: "http",
		Server:   pHost,
		Port:     pPort,
	})
	if err != nil {
		t.Fatalf("加密本地测试节点配置失败：%v", err)
	}
	liveNodeID := "pnode-live-us-01"
	if _, err := env.store.SQL.Exec(`
		INSERT INTO proxy_nodes (
			id, subscription_id, name, protocol, region_code, region_label,
			region_flag, colab_recommended, server, port, config_encrypted,
			enabled, created_at, updated_at
		) VALUES (?, ?, ?, 'http', 'US', '美国', '🇺🇸', 1, ?, ?, ?, 1, ?, ?)
	`, liveNodeID, subRes.Subscription.ID, "美东哥伦布实测代理", pHost, pPort, liveCfgEnc, nowISO, nowISO); err != nil {
		t.Fatalf("插入实测节点失败：%v", err)
	}

	// 3. POST /api/proxies/nodes/test 仅测活该节点，验证毫秒延迟与 last_test_ok 写库
	recTest := env.doJSON(t, http.MethodPost, "/api/proxies/nodes/test", map[string]any{
		"node_ids":        []string{liveNodeID},
		"timeout_seconds": 5,
	}, true)
	if recTest.Code != http.StatusOK {
		t.Fatalf("批量测活接口失败：%d %s", recTest.Code, recTest.Body.String())
	}
	var probeRes proxies.TestNodesResult
	_ = json.Unmarshal(recTest.Body.Bytes(), &probeRes)
	if probeRes.Tested != 1 || probeRes.Healthy != 1 || probeRes.Failed != 0 {
		t.Fatalf("期望测活 1/1 通过，实际=%+v", probeRes)
	}

	// 4. PickRegionDialer("US") 必须优先挑中刚测通的 liveNodeID 并能真实穿代理请求目标服务
	picked, err := env.proxySvc.PickRegionDialer(context.Background(), "US")
	if err != nil {
		t.Fatalf("PickRegionDialer(US) 失败：%v", err)
	}
	defer func() { _ = picked.Close() }()
	if picked.NodeID != liveNodeID || picked.IsDirect {
		t.Fatalf("应优先选中已测通的 US 节点 %s，实际=%+v", liveNodeID, picked)
	}
	httpClient := &http.Client{
		Transport: &http.Transport{Proxy: nil, DialContext: picked.DialContext},
		Timeout:   5 * time.Second,
	}
	resp, err := httpClient.Get(targetSrv.URL)
	if err != nil {
		t.Fatalf("使用 PickRegionDialer 发起真实请求失败：%v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "COLAB-PROBE-OK" {
		t.Fatalf("穿代理请求响应不符：%q", string(body))
	}

	// 5. PickRegionDialer("DIRECT") 返回本机直连；PickRegionDialer("ZZ") 反向拦截返回 ErrNoAvailableNode
	directPick, err := env.proxySvc.PickRegionDialer(context.Background(), "DIRECT")
	if err != nil || !directPick.IsDirect || directPick.DialContext == nil {
		t.Fatalf("DIRECT 选路异常：pick=%+v err=%v", directPick, err)
	}
	if _, err := env.proxySvc.PickRegionDialer(context.Background(), "ZZ"); !errors.Is(err, proxies.ErrNoAvailableNode) {
		t.Fatalf("无节点地区 ZZ 应返回 ErrNoAvailableNode，实际=%v", err)
	}
}

func startLocalHTTPProxy(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听测试代理失败：%v", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				dst, dErr := net.DialTimeout("tcp", r.Host, 3*time.Second)
				if dErr != nil {
					http.Error(w, dErr.Error(), http.StatusBadGateway)
					return
				}
				hj, ok := w.(http.Hijacker)
				if !ok {
					_ = dst.Close()
					return
				}
				src, _, hErr := hj.Hijack()
				if hErr != nil {
					_ = dst.Close()
					return
				}
				_, _ = src.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				go func() { defer dst.Close(); defer src.Close(); _, _ = io.Copy(dst, src) }()
				go func() { defer dst.Close(); defer src.Close(); _, _ = io.Copy(src, dst) }()
				return
			}
			outReq := r.Clone(r.Context())
			outReq.RequestURI = ""
			resp, rErr := http.DefaultTransport.RoundTrip(outReq)
			if rErr != nil {
				http.Error(w, rErr.Error(), http.StatusBadGateway)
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
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String(), func() { _ = srv.Close(); _ = ln.Close() }
}
