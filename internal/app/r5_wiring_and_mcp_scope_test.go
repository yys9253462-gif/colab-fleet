// 本文件对 app.New 全链路装配做第 5 轮集成验收：脱敏备份恢复 gateway_config 立刻失效网关缓存、真实 gateway_keys 的 mcp_read/mcp 端到端分权、以及关闭可信代理时 /api/mcp/snippet 防伪造。
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
)

func TestR5AppWiringBackupGatewayCacheInvalidateAndMCPReadOnlyEndToEnd(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	settings := core.Settings{
		Role:              core.RoleAll,
		Mode:              core.ModeSimulation,
		DataDir:           tmp,
		DBPath:            filepath.Join(tmp, "app_r5.db"),
		VaultDir:          filepath.Join(tmp, "vault"),
		PublicBaseURL:     "https://official.nexus.example",
		TrustProxyHeaders: false,
	}
	application, err := New(ctx, settings)
	if err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	defer application.Close()

	adminTok, _, err := application.Auth.SetupAdmin(ctx, "FAKE-APP-R5-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}

	// 1. 预热网关配置内存缓存，随后经由 Ledger.RestoreBackup 恢复新策略，断言 Gateway.GetConfig 立刻回源生效。
	cfgBefore, err := application.Gateway.GetConfig(ctx)
	if err != nil {
		t.Fatalf("读取初始网关配置失败: %v", err)
	}
	if cfgBefore.RoutingStrategy != "lowest_latency" || cfgBefore.TimeoutSeconds != 300 {
		t.Fatalf("期望初始路由策略 lowest_latency（300s），实际 %+v", cfgBefore)
	}
	if _, err := application.Ledger.RestoreBackup(ctx, ledger.RedactedBackupSnapshot{
		SchemaVersion: "v2",
		Redacted:      true,
		GatewayConfig: &ledger.BackupGatewayConfigSection{
			RoutingStrategy:               "round_robin",
			CircuitBreakerThreshold:       6,
			CircuitBreakerCooldownSeconds: 180,
			MaxRetries:                    3,
			TimeoutSeconds:                240,
		},
	}, "admin"); err != nil {
		t.Fatalf("脱敏备份恢复网关配置失败: %v", err)
	}
	cfgAfter, err := application.Gateway.GetConfig(ctx)
	if err != nil {
		t.Fatalf("恢复后读取网关配置失败: %v", err)
	}
	if cfgAfter.RoutingStrategy != "round_robin" || cfgAfter.TimeoutSeconds != 240 {
		t.Fatalf("备份恢复未触发网关缓存失效，仍读到陈旧策略: %+v", cfgAfter)
	}

	// 2. 在真实 gateway_keys 表中直接写入只读 mcp_read 密钥与完整 mcp 密钥，验证 POST /mcp 端到端分权。
	roRaw := "sk-nexus-fake-e2e-mcp-read-only-01"
	rwRaw := "sk-nexus-fake-e2e-mcp-full-rw-02"
	now := core.UTCNowISO()
	for _, item := range []struct {
		id     string
		name   string
		raw    string
		scopes string
	}{
		{"gk-ro-e2e", "只读巡检密钥", roRaw, `["mcp_read"]`},
		{"gk-rw-e2e", "完整调度密钥", rwRaw, `["mcp"]`},
	} {
		if _, err := application.Store.SQL.ExecContext(ctx,
			`INSERT INTO gateway_keys (id, name, key_prefix, key_hash, scopes_json, rate_limit_rpm, enabled, created_at)
			 VALUES (?, ?, 'sk-nexus-e2e', ?, ?, 120, 1, ?)`,
			item.id, item.name, core.HashToken(item.raw), item.scopes, now,
		); err != nil {
			t.Fatalf("写入测试网关密钥 %s 失败: %v", item.id, err)
		}
	}

	postMCP := func(rawKey, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+rawKey)
		rec := httptest.NewRecorder()
		application.Router.ServeHTTP(rec, req)
		return rec
	}

	// 只读密钥 tools/list 仅返 6 个只读工具
	recROList := postMCP(roRaw, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var roList struct {
		Result struct {
			Tools []mcp.ToolDefinition `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal(recROList.Body.Bytes(), &roList)
	if recROList.Code != http.StatusOK || len(roList.Result.Tools) != 6 {
		t.Fatalf("端到端 mcp_read tools/list 必须仅返 6 工具，实际 code=%d len=%d", recROList.Code, len(roList.Result.Tools))
	}

	// 只读密钥越权调用 exec_code 必须返 HTTP 403 + JSON-RPC -32003
	recRODeny := postMCP(roRaw, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"exec_code","arguments":{"node_id":"n1","code":"id"}}}`)
	if recRODeny.Code != http.StatusForbidden {
		t.Fatalf("端到端 mcp_read 越权调 exec_code 应返 403，实际 %d: %s", recRODeny.Code, recRODeny.Body.String())
	}

	// 完整 mcp 密钥 tools/list 返全部 12 工具（含拆出的安全写工具 unlock_node）
	recRWList := postMCP(rwRaw, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	var rwList struct {
		Result struct {
			Tools []mcp.ToolDefinition `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal(recRWList.Body.Bytes(), &rwList)
	if recRWList.Code != http.StatusOK || len(rwList.Result.Tools) != 12 {
		t.Fatalf("端到端完整 mcp tools/list 应返 12 工具，实际 code=%d len=%d", recRWList.Code, len(rwList.Result.Tools))
	}

	// 3. 验证关闭 TrustProxyHeaders 时 GET /api/mcp/snippet 忽略伪造转发头，使用 PublicBaseURL。
	reqSnip := httptest.NewRequest(http.MethodGet, "/api/mcp/snippet", nil)
	reqSnip.Header.Set("Authorization", "Bearer "+adminTok)
	reqSnip.Host = "127.0.0.1:8765"
	reqSnip.Header.Set("X-Forwarded-Host", "fake-evil.example")
	reqSnip.Header.Set("X-Forwarded-Proto", "https")
	recSnip := httptest.NewRecorder()
	application.Router.ServeHTTP(recSnip, reqSnip)
	var snip struct {
		Endpoint string `json:"endpoint"`
	}
	_ = json.Unmarshal(recSnip.Body.Bytes(), &snip)
	if recSnip.Code != http.StatusOK || snip.Endpoint != "https://official.nexus.example/mcp" {
		t.Fatalf("端到端 /api/mcp/snippet 在 TrustProxyHeaders=false 下未隔离伪造头: code=%d endpoint=%q", recSnip.Code, snip.Endpoint)
	}
}
