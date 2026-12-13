package mcp_test

import (
	"context"
	"encoding/json"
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
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/recipes"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestMCP11ToolsCallbacksAuditLoggingRatesAndDynamicPublicOrigin(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "mcp_parity.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	authSvc := auth.NewService(store, 24)
	adminToken, _, _ := authSvc.SetupAdmin(ctx, "FAKE-MCP-PARITY-PASS-2026-TEST-ONLY")
	gwSvc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))
	keyRes, _ := gwSvc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "MCP全能钥匙", Scopes: []string{"mcp"}})

	verifier := func(vCtx context.Context, rawKey, scope string) (string, int, error) {
		k, err := gwSvc.VerifyGatewayKey(vCtx, rawKey, scope)
		if err != nil {
			return "", http.StatusUnauthorized, err
		}
		return k.ID, http.StatusOK, nil
	}

	mcpSvc := mcp.NewService(
		store,
		mcp.WithDefaultMode(core.ModeLive), mcp.WithTrustProxyHeaders(true),
		mcp.WithKeyVerifier(verifier),
		mcp.WithGPUClaimer(func(_ context.Context, minVRAM float64, prio []string, holder string) (map[string]any, error) {
			return map[string]any{"action": "claimed", "min_vram_gb": minVRAM, "gpu_priority": prio, "holder": holder}, nil
		}),
		mcp.WithNodeUnlocker(func(_ context.Context, nodeID, holder, reason string) (map[string]any, error) {
			return map[string]any{"node_id": nodeID, "holder": holder, "reason": reason, "unlocked": true}, nil
		}),
		mcp.WithNodeReleaser(func(_ context.Context, nodeID string, force bool, reason string) (map[string]any, error) {
			return map[string]any{"node_id": nodeID, "force": force, "reason": reason, "released": true}, nil
		}),
		mcp.WithRecipeDeployer(func(_ context.Context, recipeID string, nodeID *string, params map[string]any, force bool) (map[string]any, error) {
			nid := ""
			if nodeID != nil {
				nid = *nodeID
			}
			return map[string]any{"recipe_id": recipeID, "node_id": nid, "force_override": force, "params": params}, nil
		}),
		mcp.WithRemoteFileLister(func(_ context.Context, nodeID, relPath string) (map[string]any, error) {
			return map[string]any{"node_id": nodeID, "path": relPath, "items": []string{"train.py", "weights/"}}, nil
		}),
	)

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("MCP全量对标单测", "test"))
	mcp.MountMCP(r, mcpSvc)
	mcp.RegisterRoutes(api, mcpSvc, authSvc, "")

	// 1. tools/list 必须完整声明全部 12 个工具（含拆分后的仅解锁 unlock_node 与高危停机 release_node）
	recList := postRPC(r, keyRes.RawKey, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var listOut struct {
		Result struct {
			Tools []mcp.ToolDefinition `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal(recList.Body.Bytes(), &listOut)
	if len(listOut.Result.Tools) != 12 {
		t.Fatalf("预期 MCP 工具总数为 12，实际 %d", len(listOut.Result.Tools))
	}

	// 2. 验证写操作与远端触达工具均可正确调用返回结构化内容
	for _, tc := range []struct {
		body   string
		expect string
	}{
		{`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"claim_or_race_gpu","arguments":{"min_vram_gb":80,"gpu_priority":["G4-Blackwell-96GB"],"holder":"agent-a"}}}`, `"claimed"`},
		{`{"jsonrpc":"2.0","id":31,"method":"tools/call","params":{"name":"unlock_node","arguments":{"node_id":"node-1","holder":"agent-a","reason":"归还独占锁"}}}`, `"unlocked":true`},
		{`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"release_node","arguments":{"node_id":"node-1","confirm_stop":true,"force":true,"reason":"任务结束"}}}`, `"released":true`},
		{`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"deploy_recipe","arguments":{"recipe_id":"model-minimax-h3","node_id":"node-1","force_override":true}}}`, `"model-minimax-h3"`},
		{`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"list_remote_files","arguments":{"node_id":"node-1","path":"/workspace"}}}`, `"train.py"`},
	} {
		rec := postRPC(r, keyRes.RawKey, tc.body)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.expect) {
			t.Fatalf("工具调用失败: req=%s resp=%s", tc.body, rec.Body.String())
		}
	}

	// 3. 验证 list_recipes 返回的显卡费率表与 recipes.DefaultGPUTiers() 100% 统一
	recRecipes := postRPC(r, keyRes.RawKey, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"list_recipes","arguments":{}}}`)
	var recipeCall struct {
		Result struct {
			StructuredContent struct {
				Matrix []struct {
					GPUType   string  `json:"gpu_type"`
					CUPerHour float64 `json:"cu_per_hour"`
				} `json:"gpu_reference_matrix"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	_ = json.Unmarshal(recRecipes.Body.Bytes(), &recipeCall)
	expectedRates := map[string]float64{}
	for _, tier := range recipes.DefaultGPUTiers() {
		expectedRates[tier.GPUType] = tier.CUPerHour
	}
	if len(recipeCall.Result.StructuredContent.Matrix) != len(expectedRates) {
		t.Fatalf("MCP 费率矩阵条目数与 recipes 不一致: got=%d want=%d", len(recipeCall.Result.StructuredContent.Matrix), len(expectedRates))
	}
	for _, item := range recipeCall.Result.StructuredContent.Matrix {
		if want := expectedRates[item.GPUType]; item.CUPerHour != want {
			t.Fatalf("显卡 %s 费率漂移：MCP=%.2f recipes=%.2f", item.GPUType, item.CUPerHour, want)
		}
	}

	// 4. 验证 POST /mcp 调用自动落盘至 gateway_requests（protocol = 'mcp'）
	var mcpLogCount int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE protocol = 'mcp'`).Scan(&mcpLogCount); err != nil {
		t.Fatalf("查询 MCP 流水失败: %v", err)
	}
	if mcpLogCount < 6 {
		t.Fatalf("POST /mcp 调用未自动记录至 gateway_requests 流水表，实际记录数 %d", mcpLogCount)
	}

	// 5. 验证 GET /api/mcp/snippet 根据反代 Host + X-Forwarded-Proto 动态生成公网地址
	reqSnip := httptest.NewRequest(http.MethodGet, "/api/mcp/snippet", nil)
	reqSnip.Header.Set("Authorization", "Bearer "+adminToken)
	reqSnip.RemoteAddr = "127.0.0.1:8080"
	reqSnip.Host = "nexus.prod.example.com"
	reqSnip.Header.Set("X-Forwarded-Proto", "https")
	recSnip := httptest.NewRecorder()
	r.ServeHTTP(recSnip, reqSnip)
	if recSnip.Code != http.StatusOK || !strings.Contains(recSnip.Body.String(), "https://nexus.prod.example.com/mcp") {
		t.Fatalf("反代头动态推导 MCP 公网地址失败: code=%d body=%s", recSnip.Code, recSnip.Body.String())
	}

	// 6. 反向验证：未注入回调的新工具调用返回清晰中文错误（isError=true）且不 panic
	bareSvc := mcp.NewService(store, mcp.WithDefaultMode(core.ModeLive))
	bareRouter := chi.NewRouter()
	mcp.MountMCP(bareRouter, bareSvc)
	recBare := postRPC(bareRouter, "", `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"deploy_recipe","arguments":{"recipe_id":"model-minimax-h3"}}}`)
	if recBare.Code != http.StatusOK || !strings.Contains(recBare.Body.String(), `"isError":true`) || !strings.Contains(recBare.Body.String(), "未挂载") {
		t.Fatalf("未注入回调的 MCP 新工具应返回清晰中文未挂载错误，实际 %s", recBare.Body.String())
	}
}
