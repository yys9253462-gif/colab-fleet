// 包 mcp 原生 JSON-RPC 2.0 协议、权限校验与实时算力池工具调用单元测试。
package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func setupMCPTest(t *testing.T) (*db.Store, chi.Router, string, string, string) {
	t.Helper()
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "mcp_test.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	authSvc := auth.NewService(store, 24)
	adminToken, _, err := authSvc.SetupAdmin(ctx, "FAKE-MCP-ADMIN-PASS-2026-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}

	gwSvc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))
	mcpKeyRes, err := gwSvc.CreateKey(ctx, gateway.GatewayKeyCreateInput{
		Name:   "智能体全权密钥",
		Scopes: []string{"chat", "mcp"},
	})
	if err != nil {
		t.Fatalf("创建 MCP 密钥失败: %v", err)
	}
	chatOnlyKeyRes, err := gwSvc.CreateKey(ctx, gateway.GatewayKeyCreateInput{
		Name:   "无MCP权限密钥",
		Scopes: []string{"chat"},
	})
	if err != nil {
		t.Fatalf("创建无 MCP 密钥失败: %v", err)
	}

	verifier := func(vCtx context.Context, rawKey, scope string) (string, int, error) {
		k, vErr := gwSvc.VerifyGatewayKey(vCtx, rawKey, scope)
		if vErr != nil {
			if errors.Is(vErr, gateway.ErrKeyScopeDenied) {
				return "", http.StatusForbidden, vErr
			}
			if errors.Is(vErr, gateway.ErrRateLimited) {
				return "", http.StatusTooManyRequests, vErr
			}
			return "", http.StatusUnauthorized, vErr
		}
		return k.ID, http.StatusOK, nil
	}

	codeRunner := func(_ context.Context, nodeID, lang, code string, _ int) (map[string]any, error) {
		return map[string]any{
			"node_id":   nodeID,
			"language":  lang,
			"exit_code": 0,
			"stdout":    "MCP 远端回显: " + code,
		}, nil
	}

	mcpSvc := mcp.NewService(
		store,
		mcp.WithDefaultMode(core.ModeLive),
		mcp.WithKeyVerifier(verifier),
		mcp.WithCodeRunner(codeRunner),
	)

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("MCP单测契约", "test"))
	mcp.MountMCP(r, mcpSvc)
	mcp.RegisterRoutes(api, mcpSvc, authSvc, "https://nexus.example.test")

	now := core.UTCNowISO()
	_, _ = store.SQL.Exec(
		`INSERT INTO accounts (
			id, alias, email, tier, role, status, credentials_encrypted, cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at
		) VALUES
			('acc-a2', 'A2主力号', 'a2@example.test', 'pro_plus', 'compute', 'active', 'FAKE-CIPHER-DO-NOT-LEAK', 2800.50, 3000.0, 12.35, ?, ?),
			('acc-a3', 'A3音画号', 'a3@example.test', 'pro_plus', 'compute', 'active', 'FAKE-CIPHER-DO-NOT-LEAK-2', 1600.25, 2000.0, 12.35, ?, ?)`,
		now, now, now, now,
	)
	_, _ = store.SQL.Exec(
		`INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES
			('node-a2', 'A2黑井', 'colab', 'acc-a2', 'G4-Blackwell-96GB', 96.0, 91.0, 195.0, 80.0, 35.0, 12.35, 'running', 'live', 0, ?, ?, ?),
			('node-a3', 'A3黑井', 'colab', 'acc-a3', 'G4-Blackwell-96GB', 96.0, 12.0, 195.0, 60.0, 18.0, 12.35, 'running', 'live', 0, ?, ?, ?)`,
		now, now, now, now, now, now,
	)
	_, _ = store.SQL.Exec(
		`INSERT INTO recipe_deployments (
			id, recipe_id, recipe_name, node_id, node_name, status, model_name,
			gateway_base_url, gateway_endpoint_url, gateway_protocol, mode, created_at
		) VALUES ('dep-qwen4', 'r-q4', '千问四代', 'node-a2', 'A2黑井', 'running', 'OpenUncensored/Qwen4-35B-A3B-Uncensored',
		          'https://a2.example.test', 'https://a2.example.test', 'openai-chat', 'live', ?)`,
		now,
	)
	_, _ = store.SQL.Exec(
		`INSERT INTO ledger_records (
			id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, mode, note, created_at
		) VALUES ('led-today', 'acc-a2', 'A2主力号', 'node-a2', 'G4-Blackwell-96GB', 30.0, 6.18, 'live', '谷歌官方账单余额同步实扣', ?)`,
		now,
	)

	return store, r, adminToken, mcpKeyRes.RawKey, chatOnlyKeyRes.RawKey
}

func postRPC(router chi.Router, apiKey, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(body))
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestMCPAuthAndJSONRPCProtocolEndToEnd(t *testing.T) {
	_, router, adminToken, mcpKey, chatOnlyKey := setupMCPTest(t)

	// 1. 反向鉴权拦截：无密钥 401，缺少 mcp 作用域 403
	if rec := postRPC(router, "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("无密钥调用 POST /mcp 应返 401，实际 %d", rec.Code)
	}
	if rec := postRPC(router, chatOnlyKey, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("缺少 mcp 作用域密钥应返 403，实际 %d", rec.Code)
	}

	// 2. 非法 JSON 报 -32700，未知方法报 -32601，未知工具报 -32602
	if rec := postRPC(router, mcpKey, `{bad json`); !strings.Contains(rec.Body.String(), "-32700") {
		t.Fatalf("损坏 JSON 应返 -32700，实际 %s", rec.Body.String())
	}
	if rec := postRPC(router, mcpKey, `{"jsonrpc":"2.0","id":2,"method":"unknown/op"}`); !strings.Contains(rec.Body.String(), "-32601") {
		t.Fatalf("未知方法应返 -32601，实际 %s", rec.Body.String())
	}
	if rec := postRPC(router, mcpKey, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ghost_tool"}}`); !strings.Contains(rec.Body.String(), "-32602") {
		t.Fatalf("未知工具应返 -32602，实际 %s", rec.Body.String())
	}

	// 3. initialize 与 notifications/initialized 通知报文（202 Accepted）
	recInit := postRPC(router, mcpKey, `{"jsonrpc":"2.0","id":10,"method":"initialize","params":{}}`)
	if recInit.Code != http.StatusOK || !strings.Contains(recInit.Body.String(), mcp.ProtocolVersion) || !strings.Contains(recInit.Body.String(), "colab-nexus-v2") {
		t.Fatalf("initialize 响应异常: code=%d body=%s", recInit.Code, recInit.Body.String())
	}
	recNotify := postRPC(router, mcpKey, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if recNotify.Code != http.StatusAccepted {
		t.Fatalf("通知报文应返 202 Accepted，实际 %d", recNotify.Code)
	}

	// 4. tools/list 校验全部 7 个工具
	recList := postRPC(router, mcpKey, `{"jsonrpc":"2.0","id":11,"method":"tools/list"}`)
	var listResp struct {
		Result struct {
			Tools []mcp.ToolDefinition `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal(recList.Body.Bytes(), &listResp)
	if len(listResp.Result.Tools) < 7 {
		t.Fatalf("tools/list 应至少返回 7 个工具，实际 %d", len(listResp.Result.Tools))
	}

	// 5. tools/call 实测 pool_overview（实时账号总余额 4400.75、燃速 24.70、运行节点 2、在线模型 1）
	recOv := postRPC(router, mcpKey, `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"pool_overview","arguments":{}}}`)
	var ovResp struct {
		Result struct {
			IsError           bool           `json:"isError"`
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	_ = json.Unmarshal(recOv.Body.Bytes(), &ovResp)
	if ovResp.Result.IsError || ovResp.Result.StructuredContent["total_cu_balance"] != 4400.75 || ovResp.Result.StructuredContent["total_burn_rate_per_hour"] != 24.7 || ovResp.Result.StructuredContent["online_models_count"] != float64(1) {
		t.Fatalf("pool_overview 实时算力池数据不吻合: %+v", ovResp.Result.StructuredContent)
	}

	// 6. list_accounts 绝不能泄露任何凭据密文
	recAcc := postRPC(router, mcpKey, `{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"list_accounts","arguments":{"status":"active"}}}`)
	if strings.Contains(recAcc.Body.String(), "FAKE-CIPHER") || !strings.Contains(recAcc.Body.String(), "A2主力号") {
		t.Fatalf("list_accounts 脱敏或数据返回异常: %s", recAcc.Body.String())
	}

	// 7. list_models、get_billing_summary 与 exec_code 工具联动
	recMod := postRPC(router, mcpKey, `{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"list_models","arguments":{}}}`)
	if !strings.Contains(recMod.Body.String(), "Qwen4-35B-A3B-Uncensored") {
		t.Fatalf("list_models 未返回在线模型: %s", recMod.Body.String())
	}
	recBill := postRPC(router, mcpKey, `{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"get_billing_summary","arguments":{"days":30}}}`)
	if !strings.Contains(recBill.Body.String(), "6.18") {
		t.Fatalf("get_billing_summary 未返回今日实扣 6.18: %s", recBill.Body.String())
	}
	recExec := postRPC(router, mcpKey, `{"jsonrpc":"2.0","id":16,"method":"tools/call","params":{"name":"exec_code","arguments":{"node_id":"node-a2","code":"nvidia-smi"}}}`)
	if !strings.Contains(recExec.Body.String(), "MCP 远端回显: nvidia-smi") {
		t.Fatalf("exec_code 工具执行异常: %s", recExec.Body.String())
	}

	// 8. 控制面 GET /api/mcp/snippet 鉴权与片段验证
	recSnipUnauth := httptest.NewRecorder()
	router.ServeHTTP(recSnipUnauth, httptest.NewRequest(http.MethodGet, "/api/mcp/snippet", nil))
	if recSnipUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("未登录获取 MCP 接入片段应返 401，实际 %d", recSnipUnauth.Code)
	}
	reqSnip := httptest.NewRequest(http.MethodGet, "/api/mcp/snippet", nil)
	reqSnip.Header.Set("Authorization", "Bearer "+adminToken)
	recSnip := httptest.NewRecorder()
	router.ServeHTTP(recSnip, reqSnip)
	if recSnip.Code != http.StatusOK || !strings.Contains(recSnip.Body.String(), "https://nexus.example.test/mcp") {
		t.Fatalf("获取 MCP 接入片段失败: code=%d body=%s", recSnip.Code, recSnip.Body.String())
	}
}

func TestMCPGetGuideAndRuntimeModeKeyCompatibility(t *testing.T) {
	store, router, _, _, _ := setupMCPTest(t)

	// 1. GET /mcp 返回友好 200 JSON 中文指引（不再空体 405）
	recGet := httptest.NewRecorder()
	router.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /mcp 预期返回 200 中文指引，实际 %d", recGet.Code)
	}
	var guide map[string]any
	if err := json.Unmarshal(recGet.Body.Bytes(), &guide); err != nil {
		t.Fatalf("GET /mcp 响应非合法 JSON: %v body=%s", err, recGet.Body.String())
	}
	if guide["ok"] != true || guide["method_required"] != "POST /mcp" || strings.Contains(recGet.Body.String(), "available_tools") {
		t.Fatalf("GET /mcp 接入指引字段异常或不应默认暴露工具清单: %+v", guide)
	}

	// 2. RuntimeMode 优先读取 system_settings.runtime_mode
	mcpSvc := mcp.NewService(store, mcp.WithDefaultMode(core.ModeLive))
	_, err := store.SQL.Exec(`INSERT INTO system_settings (key, value_json, updated_at) VALUES ('runtime_mode', '"simulation"', ?)`, core.UTCNowISO())
	if err != nil {
		t.Fatalf("写入 runtime_mode 失败: %v", err)
	}
	if got := mcpSvc.RuntimeMode(context.Background()); got != core.ModeSimulation {
		t.Fatalf("MCP RuntimeMode 未优先识别 runtime_mode=simulation，实际 %s", got)
	}
}
