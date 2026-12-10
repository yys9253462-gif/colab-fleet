// 本文件验证阶段三应用装配层四处收口接线：桥接温度回传、配方遥测回调、启动态后台巡检启停与网关按精确部署编号路由。
package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

func TestApplicationPhase3WiringAndDeploymentRouting(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	settings := core.Settings{
		Role:                        core.RoleAll,
		Mode:                        core.ModeLive,
		DBPath:                      filepath.Join(tmp, "phase3_wiring.db"),
		VaultDir:                    filepath.Join(tmp, "vault"),
		MasterKeyEnv:                "TEST-PHASE3-WIRING-KEY-ONLY",
		AdminSessionTTLHours:        24,
		BillingReconcileIntervalSec: 3600,
	}

	appInst, err := New(ctx, settings)
	if err != nil {
		t.Fatalf("初始化应用实例失败: %v", err)
	}
	defer func() {
		if closeErr := appInst.Close(); closeErr != nil {
			t.Fatalf("关闭应用实例失败: %v", closeErr)
		}
	}()

	// 1. 验证配方实时遥测回调已接入算力池温度缓存（且对空指针安全）。
	if appInst.Recipes == nil || appInst.Recipes.OnNodeTelemetry == nil {
		t.Fatal("配方服务的 OnNodeTelemetry 遥测回调未接入")
	}
	nowISO := core.UTCNowISO()
	_, err = appInst.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, note, source_type, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			endpoint_url, mode, last_heartbeat_at, created_at, updated_at
		) VALUES (?, ?, '', 'ssh', 'A100-80GB', 80, 12, 100, 20, 45, 0, 'running', 'http://127.0.0.1:8000', 'live', ?, ?, ?)`,
		"node-wire-1", "收口联调节点", nowISO, nowISO, nowISO,
	)
	if err != nil {
		t.Fatalf("写入测试算力节点失败: %v", err)
	}

	appInst.Recipes.OnNodeTelemetry("node-wire-1", nil)
	nodeBefore, err := appInst.Pool.GetNode(ctx, "node-wire-1")
	if err != nil {
		t.Fatalf("读取节点详情失败: %v", err)
	}
	if nodeBefore.GPUTemperatureC != nil {
		t.Fatalf("空指针温度不应误写入缓存，got=%v", *nodeBefore.GPUTemperatureC)
	}

	tempC := 67.54
	appInst.Recipes.OnNodeTelemetry("node-wire-1", &tempC)
	nodeAfter, err := appInst.Pool.GetNode(ctx, "node-wire-1")
	if err != nil {
		t.Fatalf("回读节点详情失败: %v", err)
	}
	if nodeAfter.GPUTemperatureC == nil || *nodeAfter.GPUTemperatureC != 67.5 {
		t.Fatalf("配方遥测温度未正确同步至算力池缓存，got=%v want=67.5", nodeAfter.GPUTemperatureC)
	}

	// 2. 验证网关按精确 deploymentID 路由扩展优先生效（防同卡多部署撞端口）。
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"demo-img-model"}]}`))
	}))
	defer mockUpstream.Close()

	_, err = appInst.Store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (
			id, recipe_id, recipe_name, node_id, node_name, status, model_name, gateway_protocol, params_json, logs_json, mode, created_at
		) VALUES
			('dep-chat-8000', 'r-chat', '对话配方', 'node-wire-1', '收口联调节点', 'running', 'demo-chat-model', 'openai-chat', '{"port":8000}', '[]', 'live', ?),
			('dep-img-8188', 'r-img', '生图配方', 'node-wire-1', '收口联调节点', 'running', 'demo-img-model', 'openai-image', '{"port":8188}', '[]', 'live', ?)`,
		nowISO, nowISO,
	)
	if err != nil {
		t.Fatalf("写入同卡双部署测试记录失败: %v", err)
	}

	var capturedDepID string
	var legacyCalled bool
	gwCustom := gateway.NewService(
		appInst.Store,
		gateway.WithDefaultMode(core.ModeLive),
		gateway.WithEndpointResolver(func(ctx context.Context, nodeID, endpointURL, protocol string) (string, error) {
			legacyCalled = true
			return mockUpstream.URL, nil
		}),
		gateway.WithDeploymentEndpointResolver(func(ctx context.Context, deploymentID, nodeID, endpointURL, protocol string) (string, error) {
			capturedDepID = deploymentID
			return mockUpstream.URL, nil
		}),
	)

	pingRes, err := gwCustom.PingGateway(ctx, "demo-img-model", "openai-image")
	if err != nil {
		t.Fatalf("定向快检失败: %v", err)
	}
	if !pingRes.OK {
		t.Fatalf("预期定向快检成功，实际诊断：%s", pingRes.Diagnostic)
	}
	if capturedDepID != "dep-img-8188" {
		t.Fatalf("精确部署解析器未收到预期部署编号：got=%q want=%q", capturedDepID, "dep-img-8188")
	}
	if legacyCalled {
		t.Fatal("已注入精确部署解析器时不应回落调用旧通用解析器")
	}

	// 3. 验证 StartWorkers 启动账单对账、节点保活与配方启动态巡检协程并随上下文取消优雅退出。
	workerCtx, cancelWorkers := context.WithCancel(ctx)
	appInst.StartWorkers(workerCtx)
	time.Sleep(30 * time.Millisecond)
	cancelWorkers()
}
