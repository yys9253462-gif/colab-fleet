package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestPhase2GracefulShutdownDrainsSSEAndWSWithin2Seconds(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	settings := core.Settings{
		Host:                 "127.0.0.1",
		Port:                 0,
		Role:                 core.RoleAll,
		Mode:                 core.ModeSimulation,
		DataDir:              tmp,
		DBPath:               filepath.Join(tmp, "shutdown_e2e.db"),
		VaultDir:             filepath.Join(tmp, "vault"),
		AdminSessionTTLHours: 24,
	}

	application, err := New(ctx, settings)
	if err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	defer application.Close()

	// 写入一台运行中演练节点供工作台 WebSocket 接入。
	now := core.UTCNowISO()
	if _, err := application.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-sd-1', '停机演练卡', 'colab', 'L4-24GB', 24, 'running', 'simulation', ?, ?, ?)`, now, now, now); err != nil {
		t.Fatalf("写入测试节点失败: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听随机端口失败: %v", err)
	}
	srv := &http.Server{Handler: application.Router, ReadHeaderTimeout: 5 * time.Second}
	srv.RegisterOnShutdown(func() { application.MarkShuttingDown() })
	go func() { _ = srv.Serve(ln) }()

	baseURL := "http://" + ln.Addr().String()
	httpClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	defer httpClient.CloseIdleConnections()

	// 1. 初始化管理员口令并获取令牌。
	resp, err := httpClient.Post(baseURL+"/api/auth/setup", "application/json", bytes.NewBufferString(`{"password":"Fake-Shutdown-Pass-1!"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("初始化管理员口令失败: err=%v resp=%v", err, resp)
	}
	var loginOut struct {
		AccessToken string `json:"access_token"`
	}
	rawSetup, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err := json.Unmarshal(rawSetup, &loginOut); err != nil || loginOut.AccessToken == "" {
		t.Fatalf("解析登录令牌失败: %s", string(rawSetup))
	}
	// 验证默认关闭公网文档时，响应不含 $schema 与 Link 头。
	if strings.Contains(string(rawSetup), `"$schema"`) || resp.Header.Get("Link") != "" {
		t.Fatalf("关闭公网文档后不应再输出 $schema 或 Link 头: body=%s link=%q", string(rawSetup), resp.Header.Get("Link"))
	}

	// 2. 验证 /api/health 实时响应运行模式热切换。
	patchReq, _ := http.NewRequest(http.MethodPatch, baseURL+"/api/settings", bytes.NewBufferString(`{"mode":"live"}`))
	patchReq.Header.Set("Authorization", "Bearer "+loginOut.AccessToken)
	patchReq.Header.Set("Content-Type", "application/json")
	patchResp, err := httpClient.Do(patchReq)
	if err != nil || patchResp.StatusCode != http.StatusOK {
		t.Fatalf("切换运行模式失败: err=%v resp=%v", err, patchResp)
	}
	_, _ = io.Copy(io.Discard, patchResp.Body)
	patchResp.Body.Close()
	healthResp, err := httpClient.Get(baseURL + "/api/health")
	if err != nil || healthResp.StatusCode != http.StatusOK {
		t.Fatalf("查询 /api/health 失败: err=%v resp=%v", err, healthResp)
	}
	healthRaw, _ := io.ReadAll(healthResp.Body)
	healthResp.Body.Close()
	if !strings.Contains(string(healthRaw), `"mode":"live"`) {
		t.Fatalf("/api/health 未实时反映已切换的运行模式: %s", string(healthRaw))
	}
	if strings.Contains(string(healthRaw), `"$schema"`) || healthResp.Header.Get("Link") != "" {
		t.Fatalf("/api/health 不应携带失效 $schema 或 Link 头: body=%s link=%q", string(healthRaw), healthResp.Header.Get("Link"))
	}

	// 切回 simulation 以便工作台终端连接演练节点。
	patchBack, _ := http.NewRequest(http.MethodPatch, baseURL+"/api/settings", bytes.NewBufferString(`{"mode":"simulation"}`))
	patchBack.Header.Set("Authorization", "Bearer "+loginOut.AccessToken)
	patchBack.Header.Set("Content-Type", "application/json")
	if r, e := httpClient.Do(patchBack); e == nil {
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
	}

	// 3. 建立活跃 SSE 长连接（GET /api/racer/stream）。
	sseReq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/racer/stream", nil)
	sseReq.Header.Set("Authorization", "Bearer "+loginOut.AccessToken)
	sseResp, err := httpClient.Do(sseReq)
	if err != nil || sseResp.StatusCode != http.StatusOK {
		t.Fatalf("连接 SSE 长流失败: err=%v resp=%v", err, sseResp)
	}
	defer sseResp.Body.Close()
	// 读出初始 ready 帧确保流已进入阻塞 select 循环。
	buf := make([]byte, 512)
	if n, rErr := sseResp.Body.Read(buf); rErr != nil || !strings.Contains(string(buf[:n]), "stream_ready") {
		t.Fatalf("未收到 SSE ready 帧: n=%d err=%v body=%q", n, rErr, string(buf[:n]))
	}

	// 4. 建立活跃 WebSocket 终端长连接（GET /api/workbench/ws/node-sd-1）。
	wsURL := "ws://" + ln.Addr().String() + "/api/workbench/ws/node-sd-1"
	wsConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + loginOut.AccessToken}},
	})
	if err != nil {
		t.Fatalf("连接工作台 WebSocket 失败: %v", err)
	}
	defer wsConn.CloseNow()
	if _, _, err := wsConn.Read(ctx); err != nil {
		t.Fatalf("读取工作台欢迎帧失败: %v", err)
	}

	// 5. 在同时挂着活跃 SSE + WS 情况下发起优雅停机，必须在预算窗口内零报错退出！
	shutTimeout, maxElapsed := phase2GracefulShutdownBudgets()
	start := time.Now()
	shutCtx, cancel := context.WithTimeout(context.Background(), shutTimeout)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("优雅停机在活跃长连接下失败（耗时 %v）: %v", time.Since(start), err)
	}
	if elapsed := time.Since(start); elapsed > maxElapsed {
		t.Fatalf("优雅停机耗时过长: %v > %v", elapsed, maxElapsed)
	}
}

func TestPhase2ResolveEndpointNeverSwallowsLoadTunnelErrors(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "resolve_err.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	bridge := newColabRuntimeBridge(store, core.NewVaultWithSecret(tmp, "FAKE-RESOLVE-KEY-TEST-ONLY"), nil, nil)
	// 反向验证：节点不存在且 endpointURL 为空时，ResolveEndpointForDeployment 必须返回错误，绝不静默返回空串+nil。
	got, err := bridge.ResolveEndpointForDeployment(ctx, "dep-missing", "node-not-exist", "", "openai-chat")
	if err == nil || got != "" {
		t.Fatalf("节点缺失隧道参数时必须显式返回错误而非静默吞错: got=%q err=%v", got, err)
	}
	if addr, err := bridge.ResolveEndpointForDeployment(ctx, "missing", "node-not-exist", "https://service.invalid/v1", "openai-chat"); err == nil || addr != "" {
		t.Error("缺少节点时返回了直连地址")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := bridge.ResolveEndpointForDeployment(cancelled, "", "missing", "http://127.0.0.1:18080", "openai-chat"); err == nil {
		t.Error("查库失败不应降级直连")
	}
	// 仅允许没有部署编号的回环测试。
	gotStatic, errStatic := bridge.ResolveEndpointForDeployment(ctx, "", "node-not-exist", "http://127.0.0.1:18080/", "openai-chat")
	if errStatic != nil || gotStatic != "http://127.0.0.1:18080" {
		t.Fatalf("静态外部直连回退失败: got=%q err=%v", gotStatic, errStatic)
	}
}

func TestPhase2MCPCallbacksWiredInApplication(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	application, err := New(ctx, core.Settings{
		Role:         core.RoleAll,
		Mode:         core.ModeSimulation,
		DBPath:       filepath.Join(tmp, "mcp_wired.db"),
		VaultDir:     filepath.Join(tmp, "vault"),
		MasterKeyEnv: "FAKE-MCP-WIRED-KEY-TEST-ONLY",
	})
	if err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	t.Cleanup(func() {
		_ = application.Store.Close()
		_ = application.Bus.Close()
	})

	// 插入 1 个在线模拟节点，供 MCP 工具全链路验证
	nowISO := core.UTCNowISO()
	_, err = application.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-mcp-1', 'MCP测试G4', 'colab', 'G4-Blackwell-96GB', 96.0, 200.0, 12.35, 'running', 'simulation', ?, ?, ?)`,
		nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("造模拟节点失败: %v", err)
	}

	callTool := func(name string, args map[string]any) map[string]any {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "req-" + name,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": args,
			},
		})
		respBytes, isNotif := application.MCP.HandleJSONRPC(ctx, payload)
		if isNotif {
			t.Fatalf("工具 %s 不应判定为通知报文", name)
		}
		var env map[string]any
		if err := json.Unmarshal(respBytes, &env); err != nil {
			t.Fatalf("解析工具 %s 响应失败: %v", name, err)
		}
		res, _ := env["result"].(map[string]any)
		if isErr, _ := res["isError"].(bool); isErr {
			t.Fatalf("工具 %s 返回业务错误（回调未接通或执行失败）: %s", name, string(respBytes))
		}
		sc, _ := res["structuredContent"].(map[string]any)
		return sc
	}

	// 1. claim_or_race_gpu：命中已有空闲卡并自动锁定
	claimed := callTool("claim_or_race_gpu", map[string]any{
		"min_vram_gb":  40,
		"gpu_priority": []string{"G4"},
		"holder":       "mcp-ci-bot",
	})
	if claimed["claimed"] != true || claimed["node_id"] != "node-mcp-1" || claimed["lock_holder"] != "mcp-ci-bot" {
		t.Fatalf("claim_or_race_gpu 返回异常: %+v", claimed)
	}

	// 2. list_remote_files：浏览模拟节点工作区文件
	files := callTool("list_remote_files", map[string]any{
		"node_id": "node-mcp-1",
		"path":    "",
	})
	if files["node_id"] != "node-mcp-1" {
		t.Fatalf("list_remote_files 返回异常: %+v", files)
	}

	// 3. deploy_recipe：调用真实 recipes.DeployRecipe 在该节点部署内置配方
	recs, err := application.Recipes.ListRecipes(ctx, "")
	if err != nil || len(recs) == 0 {
		t.Fatalf("加载内置配方失败: %v", err)
	}
	deployed := callTool("deploy_recipe", map[string]any{
		"recipe_id":      recs[0].ID,
		"node_id":        "node-mcp-1",
		"force_override": true,
	})
	if deployed["node_id"] != "node-mcp-1" || deployed["deployment_id"] == "" {
		t.Fatalf("deploy_recipe 返回异常: %+v", deployed)
	}

	// 4. release_node：带 confirm_stop=true 与 force=true 强制释放已锁节点并级联停服
	released := callTool("release_node", map[string]any{
		"node_id":      "node-mcp-1",
		"confirm_stop": true,
		"force":        true,
		"reason":       "MCP 单测结束释放",
	})
	if released["ok"] != true || released["status"] != "stopped" {
		t.Fatalf("release_node 返回异常: %+v", released)
	}
}
