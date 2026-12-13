// 本文件验证第 5 轮 MCP 读写分权（mcp_read 仅 6 只读工具、越权调 5 写工具返 HTTP 403 + -32003 并记审计；mcp 保持 11 工具）与 /api/mcp/snippet 可信代理头隔离。
package mcp_test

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

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestR5MCPReadWriteScopeSplitAndSnippetProxyHeaderTrust(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "mcp_r5_split.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	authSvc := auth.NewService(store, 24)
	adminToken, _, err := authSvc.SetupAdmin(ctx, "FAKE-MCP-R5-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化管理员口令失败: %v", err)
	}

	const (
		readOnlyKey = "sk-nexus-fake-mcp-read-only-key"
		fullRWKey   = "sk-nexus-fake-mcp-full-rw-key"
	)
	var writeToolCalls atomic.Int32

	scopedVerifier := func(_ context.Context, rawKey string) (string, bool, int, error) {
		switch rawKey {
		case readOnlyKey:
			return "key-ro-1", true, http.StatusOK, nil
		case fullRWKey:
			return "key-rw-1", false, http.StatusOK, nil
		default:
			return "", false, http.StatusUnauthorized, errors.New("无效测试密钥")
		}
	}

	mcpSvc := mcp.NewService(
		store,
		mcp.WithDefaultMode(core.ModeLive),
		mcp.WithTrustProxyHeaders(false),
		mcp.WithScopedKeyVerifier(scopedVerifier),
		mcp.WithCodeRunner(func(_ context.Context, nodeID, language, code string, timeoutSec int) (map[string]any, error) {
			writeToolCalls.Add(1)
			return map[string]any{"node_id": nodeID, "exit_code": 0, "stdout": "ok"}, nil
		}),
		mcp.WithGPUClaimer(func(_ context.Context, minVRAM float64, prio []string, holder string) (map[string]any, error) {
			writeToolCalls.Add(1)
			return map[string]any{"claimed": true}, nil
		}),
		mcp.WithNodeUnlocker(func(_ context.Context, nodeID, holder, reason string) (map[string]any, error) {
			writeToolCalls.Add(1)
			return map[string]any{"unlocked": true}, nil
		}),
		mcp.WithNodeReleaser(func(_ context.Context, nodeID string, force bool, reason string) (map[string]any, error) {
			writeToolCalls.Add(1)
			return map[string]any{"released": true}, nil
		}),
		mcp.WithRecipeDeployer(func(_ context.Context, recipeID string, nodeID *string, params map[string]any, force bool) (map[string]any, error) {
			writeToolCalls.Add(1)
			return map[string]any{"deployed": true}, nil
		}),
		mcp.WithRemoteFileLister(func(_ context.Context, nodeID, relPath string) (map[string]any, error) {
			writeToolCalls.Add(1)
			return map[string]any{"items": []string{"README.md"}}, nil
		}),
	)

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("MCP分权与代理头测试", "test"))
	mcp.MountMCP(r, mcpSvc)
	mcp.RegisterRoutes(api, mcpSvc, authSvc, "https://trusted.nexus.example")

	// 1. 只读密钥调 tools/list 严格仅见 6 个控制面只读工具，绝不含任何写操作工具。
	recROList := postRPC(r, readOnlyKey, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if recROList.Code != http.StatusOK {
		t.Fatalf("只读密钥 tools/list 应返 200，实际 %d: %s", recROList.Code, recROList.Body.String())
	}
	var roList struct {
		Result struct {
			Tools []mcp.ToolDefinition `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recROList.Body.Bytes(), &roList); err != nil {
		t.Fatal(err)
	}
	if len(roList.Result.Tools) != 6 {
		t.Fatalf("mcp_read 密钥 tools/list 必须仅暴露 6 个只读工具，实际 %d 个", len(roList.Result.Tools))
	}
	for _, tool := range roList.Result.Tools {
		if mcp.IsWriteTool(tool.Name) {
			t.Fatalf("mcp_read 密钥 tools/list 泄漏了写操作工具: %s", tool.Name)
		}
	}

	// 2. 只读密钥调用只读工具（pool_overview / list_recipes）必须成功（HTTP 200）。
	for _, roCall := range []string{
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"pool_overview","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_recipes","arguments":{}}}`,
	} {
		rec := postRPC(r, readOnlyKey, roCall)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"error"`) {
			t.Fatalf("mcp_read 调用只读工具失败: code=%d body=%s", rec.Code, rec.Body.String())
		}
	}

	// 3. 只读密钥逐一越权调用全部 6 个写操作/远端触达工具：全部必须返 HTTP 403 + JSON-RPC -32003 且绝不触发底层回调。
	writeCases := []string{
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"exec_code","arguments":{"node_id":"n1","code":"id"}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"claim_or_race_gpu","arguments":{"min_vram_gb":16}}}`,
		`{"jsonrpc":"2.0","id":16,"method":"tools/call","params":{"name":"unlock_node","arguments":{"node_id":"n1"}}}`,
		`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"release_node","arguments":{"node_id":"n1","confirm_stop":true}}}`,
		`{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"deploy_recipe","arguments":{"recipe_id":"r1"}}}`,
		`{"jsonrpc":"2.0","id":15,"method":"tools/call","params":{"name":"list_remote_files","arguments":{"node_id":"n1"}}}`,
	}
	for _, wc := range writeCases {
		rec := postRPC(r, readOnlyKey, wc)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("mcp_read 越权调用写工具必须返回 HTTP 403，实际 %d: req=%s body=%s", rec.Code, wc, rec.Body.String())
		}
		var errResp struct {
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil || errResp.Error == nil || errResp.Error.Code != mcp.ErrCodeForbidden {
			t.Fatalf("越权响应必须携带 JSON-RPC 错误码 %d，实际 body=%s", mcp.ErrCodeForbidden, rec.Body.String())
		}
	}
	if writeToolCalls.Load() != 0 {
		t.Fatalf("只读密钥越权调用竟击穿并执行了底层写工具回调（次数=%d）", writeToolCalls.Load())
	}

	// 验证全部 6 次 403 越权拦截均已落库审计表。
	var deniedAuditCount int
	if err := store.SQL.QueryRowContext(
		ctx,
		`SELECT COUNT(1) FROM gateway_requests WHERE protocol = 'mcp' AND key_id = 'key-ro-1' AND status_code = 403`,
	).Scan(&deniedAuditCount); err != nil {
		t.Fatal(err)
	}
	if deniedAuditCount != 6 {
		t.Fatalf("期望 6 条 403 越权审计流水，实际 %d 条", deniedAuditCount)
	}

	// 4. 完整 mcp 密钥保持向下兼容：tools/list 返回全部 12 工具，写工具正常执行返 200。
	recRWList := postRPC(r, fullRWKey, `{"jsonrpc":"2.0","id":20,"method":"tools/list"}`)
	var rwList struct {
		Result struct {
			Tools []mcp.ToolDefinition `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal(recRWList.Body.Bytes(), &rwList)
	if len(rwList.Result.Tools) != 12 {
		t.Fatalf("完整 mcp 密钥应可见 12 个工具，实际 %d", len(rwList.Result.Tools))
	}
	recRWCall := postRPC(r, fullRWKey, `{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"exec_code","arguments":{"node_id":"n1","code":"echo hi"}}}`)
	if recRWCall.Code != http.StatusOK || writeToolCalls.Load() != 1 {
		t.Fatalf("完整 mcp 密钥调用写工具失败: code=%d calls=%d body=%s", recRWCall.Code, writeToolCalls.Load(), recRWCall.Body.String())
	}

	// 5. 关闭 TrustProxyHeaders 时，/api/mcp/snippet 严禁采信伪造的 X-Forwarded-Host / X-Forwarded-Proto。
	type snippetResp struct {
		Endpoint     string `json:"endpoint"`
		ClientConfig struct {
			MCPServers struct {
				ColabNexus struct {
					URL string `json:"url"`
				} `json:"colab-nexus"`
			} `json:"mcpServers"`
		} `json:"client_config"`
	}
	reqSnip := httptest.NewRequest(http.MethodGet, "/api/mcp/snippet", nil)
	reqSnip.Header.Set("Authorization", "Bearer "+adminToken)
	reqSnip.Host = "local-direct.internal:8765"
	reqSnip.Header.Set("X-Forwarded-Host", "evil.attacker.example")
	reqSnip.Header.Set("X-Forwarded-Proto", "https")
	recSnip := httptest.NewRecorder()
	r.ServeHTTP(recSnip, reqSnip)
	if recSnip.Code != http.StatusOK {
		t.Fatalf("GET /api/mcp/snippet 失败: %d %s", recSnip.Code, recSnip.Body.String())
	}
	var snip1 snippetResp
	if err := json.Unmarshal(recSnip.Body.Bytes(), &snip1); err != nil {
		t.Fatalf("解析 /api/mcp/snippet 响应失败: %v", err)
	}
	if snip1.Endpoint != "https://trusted.nexus.example/mcp" || snip1.ClientConfig.MCPServers.ColabNexus.URL != "https://trusted.nexus.example/mcp" {
		t.Fatalf("TrustProxyHeaders=false 时应优先采用配置的 PublicBaseURL 且绝不采信伪造转发头，实际 endpoint=%q client_url=%q", snip1.Endpoint, snip1.ClientConfig.MCPServers.ColabNexus.URL)
	}

	// 无 PublicBaseURL 且关闭 TrustProxyHeaders 时，仅回退直连 Host 且忽略伪造 X-Forwarded-Proto。
	rNoPub := chi.NewRouter()
	apiNoPub := humachi.New(rNoPub, huma.DefaultConfig("无公网地址测试", "test"))
	mcp.RegisterRoutes(apiNoPub, mcpSvc, authSvc, "")
	reqSnip2 := httptest.NewRequest(http.MethodGet, "/api/mcp/snippet", nil)
	reqSnip2.Header.Set("Authorization", "Bearer "+adminToken)
	reqSnip2.Host = "127.0.0.1:8765"
	reqSnip2.Header.Set("X-Forwarded-Host", "spoof.attacker.example")
	reqSnip2.Header.Set("X-Forwarded-Proto", "https")
	recSnip2 := httptest.NewRecorder()
	rNoPub.ServeHTTP(recSnip2, reqSnip2)
	var snip2 snippetResp
	_ = json.Unmarshal(recSnip2.Body.Bytes(), &snip2)
	if recSnip2.Code != http.StatusOK || snip2.Endpoint != "http://127.0.0.1:8765/mcp" || snip2.ClientConfig.MCPServers.ColabNexus.URL != "http://127.0.0.1:8765/mcp" {
		t.Fatalf("无 PublicBaseURL 且关闭可信代理时应回退直连 Host 且忽略伪造转发头，实际 code=%d endpoint=%q client_url=%q", recSnip2.Code, snip2.Endpoint, snip2.ClientConfig.MCPServers.ColabNexus.URL)
	}
}
