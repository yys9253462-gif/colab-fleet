// 包 gateway 控制面接口、密钥限流作用域、配置校验、试验场历史与 BUG-88 定向快检单元测试。
package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type testHarness struct {
	store      *db.Store
	authSvc    *auth.Service
	gwSvc      *gateway.Service
	router     chi.Router
	adminToken string
}

func newGatewayHarness(t *testing.T, mode core.RuntimeMode) *testHarness {
	t.Helper()
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_test.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	authSvc := auth.NewService(store, 24)
	tok, _, err := authSvc.SetupAdmin(ctx, "FAKE-ADMIN-PASS-2026-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化测试管理员口令失败: %v", err)
	}

	gwSvc := gateway.NewService(store, gateway.WithDefaultMode(mode))
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("网关单测契约", "test"))
	gateway.RegisterRoutes(api, gwSvc, authSvc)
	gateway.MountV1Routes(r, gwSvc)

	return &testHarness{
		store:      store,
		authSvc:    authSvc,
		gwSvc:      gwSvc,
		router:     r,
		adminToken: tok,
	}
}

func (h *testHarness) seedDeployment(
	t *testing.T,
	nodeID, gpuType, endpointURL, modelName, protocol, mode, tuningJSON string,
	cuPerHour, balance float64,
) {
	t.Helper()
	now := core.UTCNowISO()
	accID := "acc-" + nodeID
	_, err := h.store.SQL.Exec(
		`INSERT OR REPLACE INTO accounts (
			id, alias, email, tier, role, status, cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at
		) VALUES (?, ?, ?, 'pro_plus', 'compute', 'active', ?, ?, ?, ?, ?)`,
		accID, "测试号-"+nodeID, nodeID+"@example.test", balance, balance, cuPerHour, now, now,
	)
	if err != nil {
		t.Fatalf("写入测试账号失败: %v", err)
	}
	_, err = h.store.SQL.Exec(
		`INSERT OR REPLACE INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			endpoint_url, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES (?, ?, 'colab', ?, ?, 96.0, 20.0, 195.0, 30.0, 40.0, ?, 'running', ?, ?, 0, ?, ?, ?)`,
		nodeID, "节点-"+nodeID, accID, gpuType, cuPerHour, endpointURL, mode, now, now, now,
	)
	if err != nil {
		t.Fatalf("写入测试节点失败: %v", err)
	}
	if tuningJSON == "" {
		tuningJSON = "{}"
	}
	_, err = h.store.SQL.Exec(
		`INSERT INTO recipe_deployments (
			id, recipe_id, recipe_name, node_id, node_name, status,
			model_name, gateway_base_url, gateway_endpoint_url, gateway_protocol,
			runtime_tuning_json, mode, created_at
		) VALUES (?, 'rcp-test', ?, ?, ?, 'running', ?, ?, ?, ?, ?, ?, ?)`,
		"dep-"+nodeID+"-"+protocol, modelName, nodeID, "节点-"+nodeID,
		modelName, endpointURL, endpointURL, protocol, tuningJSON, mode, now,
	)
	if err != nil {
		t.Fatalf("写入测试模型部署失败: %v", err)
	}
}

func TestGatewayKeysConfigPlaygroundAndRateLimit(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	ctx := context.Background()

	// 1. 未鉴权访问控制面必须返回 401
	reqUnauth := httptest.NewRequest(http.MethodGet, "/api/gateway/keys", nil)
	recUnauth := httptest.NewRecorder()
	h.router.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("未登录调用控制面应返回 401，实际 %d", recUnauth.Code)
	}

	// 2. 通过 Huma 签发密钥并校验：仅返一次明文，数据库中绝无明文，仅存不可逆哈希
	createBody := `{"name":"仅对话限流密钥","scopes":["chat"],"rate_limit_rpm":2}`
	reqCreate := httptest.NewRequest(http.MethodPost, "/api/gateway/keys", bytes.NewBufferString(createBody))
	reqCreate.Header.Set("Authorization", "Bearer "+h.adminToken)
	reqCreate.Header.Set("Content-Type", "application/json")
	recCreate := httptest.NewRecorder()
	h.router.ServeHTTP(recCreate, reqCreate)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("签发网关密钥失败: status=%d body=%s", recCreate.Code, recCreate.Body.String())
	}

	var created gateway.GatewayKeyCreateResult
	if err := json.Unmarshal(recCreate.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析签发响应失败: %v", err)
	}
	if created.RawKey == "" || created.Key.ID == "" {
		t.Fatalf("签发响应缺少明文或密钥编号: %+v", created)
	}

	// 核实数据库不存明文密钥
	var storedHash string
	if err := h.store.SQL.QueryRow(`SELECT key_hash FROM gateway_keys WHERE id = ?`, created.Key.ID).Scan(&storedHash); err != nil {
		t.Fatalf("查询密钥哈希失败: %v", err)
	}
	if storedHash == created.RawKey || storedHash != core.HashToken(created.RawKey) {
		t.Fatalf("数据库未按 SHA-256 哈希安全存储网关密钥")
	}

	// 3. 作用域反向拦截（仅有 chat 权限访问 videos 必须拒绝）与 RPM=2 限流拦截
	if _, err := h.gwSvc.VerifyGatewayKey(ctx, created.RawKey, "videos"); err == nil {
		t.Fatalf("缺少 videos 作用域却意外放行")
	}
	if _, err := h.gwSvc.VerifyGatewayKey(ctx, created.RawKey, "chat"); err != nil {
		t.Fatalf("第 1 次合法调用应通过: %v", err)
	}
	if _, err := h.gwSvc.VerifyGatewayKey(ctx, created.RawKey, "chat"); err != nil {
		t.Fatalf("第 2 次合法调用应通过: %v", err)
	}
	if _, err := h.gwSvc.VerifyGatewayKey(ctx, created.RawKey, "chat"); err == nil {
		t.Fatalf("第 3 次超出 RPM=2 限流却未拦截")
	}

	// 4. 禁用密钥后立刻拒访
	disabled := false
	if _, err := h.gwSvc.UpdateKey(ctx, created.Key.ID, gateway.GatewayKeyPatchInput{Enabled: &disabled}); err != nil {
		t.Fatalf("禁用密钥失败: %v", err)
	}
	if _, err := h.gwSvc.VerifyGatewayKey(ctx, created.RawKey, "chat"); err == nil {
		t.Fatalf("禁用密钥后仍被放行")
	}

	// 5. 默认网关配置超时为 300 秒，且非法策略返回 400
	cfg, err := h.gwSvc.GetConfig(ctx)
	if err != nil || cfg.TimeoutSeconds != 300 {
		t.Fatalf("默认超时应为 300s，实际 cfg=%+v err=%v", cfg, err)
	}
	reqBadCfg := httptest.NewRequest(http.MethodPatch, "/api/gateway/config", bytes.NewBufferString(`{"routing_strategy":"invalid_algo"}`))
	reqBadCfg.Header.Set("Authorization", "Bearer "+h.adminToken)
	reqBadCfg.Header.Set("Content-Type", "application/json")
	recBadCfg := httptest.NewRecorder()
	h.router.ServeHTTP(recBadCfg, reqBadCfg)
	if recBadCfg.Code != http.StatusBadRequest {
		t.Fatalf("非法路由策略应返回 400，实际 %d", recBadCfg.Code)
	}

	// 6. 试验场历史任务创建、查询与删除闭环
	task, err := h.gwSvc.CreatePlaygroundTask(ctx, gateway.PlaygroundTaskCreateInput{
		TaskType:   "video",
		Model:      "MiniMaxAI/MiniMax-H3",
		Prompt:     "蓝鲸跃出海面",
		OutputText: "已生成 124 帧音画合轨视频",
	})
	if err != nil {
		t.Fatalf("保存试验场任务失败: %v", err)
	}
	tasks, err := h.gwSvc.ListPlaygroundTasks(ctx, "video", 10)
	if err != nil || len(tasks) != 1 || tasks[0].ID != task.ID {
		t.Fatalf("查询试验场任务异常: tasks=%+v err=%v", tasks, err)
	}
	if err := h.gwSvc.DeletePlaygroundTask(ctx, task.ID); err != nil {
		t.Fatalf("删除试验场任务失败: %v", err)
	}
}

func TestGatewayPingTargetedNoFullPoolScan_BUG88(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)

	var fastHits atomic.Int32
	var slowHits atomic.Int32

	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fastHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"OpenUncensored/Qwen4-35B-A3B-Uncensored"}]}`))
	}))
	defer fastSrv.Close()

	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slowHits.Add(1)
		time.Sleep(1500 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slowSrv.Close()

	h.seedDeployment(t, "node-a2-fast", "G4-Blackwell-96GB", fastSrv.URL, "OpenUncensored/Qwen4-35B-A3B-Uncensored", "openai-chat", "live", "{}", 12.35, 2800.0)
	h.seedDeployment(t, "node-a3-slow", "G4-Blackwell-96GB", slowSrv.URL, "MiniMaxAI/MiniMax-H3", "openai-video", "live", "{}", 12.35, 1600.0)

	started := time.Now()
	req := httptest.NewRequest(http.MethodPost, "/api/gateway/ping", bytes.NewBufferString(`{"model":"OpenUncensored/Qwen4-35B-A3B-Uncensored"}`))
	req.Header.Set("Authorization", "Bearer "+h.adminToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	elapsed := time.Since(started)

	if rec.Code != http.StatusOK {
		t.Fatalf("定向 ping 应返回 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	var out gateway.GatewayPingResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析 ping 结果失败: %v", err)
	}
	if !out.OK || out.ProbedNodesCount != 1 || out.MatchedNodeID != "node-a2-fast" {
		t.Fatalf("BUG-88 定向快检断言失败: %+v", out)
	}
	if fastHits.Load() != 1 || slowHits.Load() != 0 {
		t.Fatalf("BUG-88 严禁扫描无关慢节点: fastHits=%d slowHits=%d", fastHits.Load(), slowHits.Load())
	}
	if elapsed > 1*time.Second {
		t.Fatalf("定向快检耗时过长(%v)，疑似触发全池扫描", elapsed)
	}
}
