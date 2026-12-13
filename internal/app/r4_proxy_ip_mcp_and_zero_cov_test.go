// 本文件验证第 4 轮红队 P0-3 反向代理来源 IP 右向左剥离防绕过防爆破、MCP 429 归因与 holder 语义对齐，并清零 app A 档 0% 函数。
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestR4TrustedProxyXFFRightToLeftPreventsBruteForceBypass(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	settings := core.Settings{
		Host:                 "127.0.0.1",
		Port:                 18944,
		Role:                 core.RoleAll,
		Mode:                 core.ModeSimulation,
		DataDir:              tmp,
		DBPath:               filepath.Join(tmp, "r4_xff.db"),
		VaultDir:             filepath.Join(tmp, "vault"),
		TrustProxyHeaders:    true,
		TrustedProxies:       []string{"127.0.0.1", "10.0.0.0/8"},
		AdminSessionTTLHours: 24,
	}
	application, err := New(ctx, settings)
	if err != nil {
		t.Fatalf("初始化测试应用失败: %v", err)
	}
	t.Cleanup(func() { _ = application.Close() })

	if _, _, err := application.Auth.SetupAdmin(ctx, "FAKE-R4-ADMIN-PASS-2026-TEST-ONLY"); err != nil {
		t.Fatalf("初始化管理员口令失败: %v", err)
	}

	// 1. 攻击者经可信反代 127.0.0.1 -> 10.1.2.3 转发，真实来源 IP 为 203.0.113.77，
	// 每次在 X-Forwarded-For 最左段伪造不同随机 IP 企图绕过 10 次防爆破锁定。
	// 从右向左剥离可信代理（10.1.2.3）后应始终锁定真实来源 203.0.113.77，第 10 次失败即触发 429 + Retry-After！
	for i := 1; i <= 10; i++ {
		body := bytes.NewBufferString(`{"password":"WRONG-PASS-TEST-ONLY"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", body)
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "127.0.0.1:41234"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d, 203.0.113.77, 10.1.2.3", i))
		rec := httptest.NewRecorder()
		application.Router.ServeHTTP(rec, req)
		if i < 10 && rec.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次错误口令应返回 401，实际 %d (%s)", i, rec.Code, rec.Body.String())
		}
		if i == 10 {
			if rec.Code != http.StatusTooManyRequests || strings.TrimSpace(rec.Header().Get("Retry-After")) == "" {
				t.Fatalf("伪造 XFF 首段不得绕过防爆破锁定，第 10 次预期 429+Retry-After，实际 code=%d retry=%q", rec.Code, rec.Header().Get("Retry-After"))
			}
		}
	}

	// 2. 攻击者从非可信公网直连 198.51.100.99 伪造任意 X-Forwarded-For，必须完全忽略该头，直接取 198.51.100.99。
	untrustedReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	untrustedReq.RemoteAddr = "198.51.100.99:5555"
	untrustedReq.Header.Set("X-Forwarded-For", "1.1.1.1, 8.8.8.8")
	if got := extractClientSource(untrustedReq, settings); got != "198.51.100.99" {
		t.Fatalf("非可信直连对端必须忽略 X-Forwarded-For，预期 198.51.100.99 实际 %q", got)
	}

	// 3. 验证 MCP 经 app 挂载：429 限流下发 Retry-After 头且审计保留真实 key_id；claim_or_race_gpu holder="" 不强加锁。
	nowISO := core.UTCNowISO()
	_, _ = application.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, gpu_util_percent, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('n-mcp-free', '空闲测试卡', 'colab', 'G4-96GB', 96, 0, 0, 12.35, 'running', 'simulation', ?, ?, ?)`,
		nowISO, nowISO, nowISO)

	keyRes, err := application.Gateway.CreateKey(ctx, gateway.GatewayKeyCreateInput{
		Name:         "MCP限流实测密钥",
		Scopes:       []string{"mcp"},
		RateLimitRPM: 1,
	})
	if err != nil {
		t.Fatalf("创建 MCP 测试密钥失败: %v", err)
	}

	// 第 1 次调用 claim_or_race_gpu 且 holder 留空 -> 必须成功且不强行写入 "mcp-agent" 独占锁。
	claimPayload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"claim_or_race_gpu","arguments":{"min_vram_gb":16}}}`
	req1 := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(claimPayload))
	req1.Header.Set("Content-Type", "application/json")
	req1.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	rec1 := httptest.NewRecorder()
	application.Router.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK || strings.Contains(rec1.Body.String(), "mcp-agent") {
		t.Fatalf("holder 留空时不应强行写入 mcp-agent 独占锁: code=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// 第 2 次触发 RPM=1 限流 -> 必须返回 429 + Retry-After 头且 gateway_requests 审计记入真实 key_id！
	req2 := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	rec2 := httptest.NewRecorder()
	application.Router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests || strings.TrimSpace(rec2.Header().Get("Retry-After")) == "" {
		t.Fatalf("MCP 限流必须返回 429 + Retry-After 头: code=%d retry=%q", rec2.Code, rec2.Header().Get("Retry-After"))
	}
	// MCP 审计日志已接入推理网关异步批量写入队列，断言落库前先主动刷盘。
	application.Gateway.FlushRequestLogs(2 * time.Second)
	var loggedKeyID string
	_ = application.Store.SQL.QueryRowContext(ctx,
		`SELECT COALESCE(key_id, '') FROM gateway_requests WHERE status_code = 429 ORDER BY created_at DESC LIMIT 1`,
	).Scan(&loggedKeyID)
	if loggedKeyID != keyRes.Key.ID {
		t.Fatalf("MCP 429 审计日志缺失真实 key_id 归因: want=%q got=%q", keyRes.Key.ID, loggedKeyID)
	}
}

func TestR4OpenAPIOnlyExportAndBridgeExecZeroCov(t *testing.T) {
	// 1. 覆盖 NewOpenAPIOnly 与 ExportOpenAPIJSON。
	oaApp := NewOpenAPIOnly()
	raw, err := oaApp.ExportOpenAPIJSON()
	if err != nil || len(raw) < 1000 {
		t.Fatalf("ExportOpenAPIJSON 失败: len=%d err=%v", len(raw), err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc["openapi"] == "" {
		t.Fatalf("导出的 OpenAPI 文档非合法 JSON: err=%v", err)
	}

	// 2. 覆盖 (*colabRuntimeBridge).Exec（工作台 Python/Bash 命令包装与缺失节点失败分支）。
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "bridge_exec_r4.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	tunnels := colab.NewTunnelManager()
	t.Cleanup(func() { tunnels.CloseAll() })
	bridge := newColabRuntimeBridge(store, nil, nil, tunnels)
	out, execErr := bridge.Exec(ctx, workbench.NodeTarget{ID: "missing-node"}, "python", "print(1)", 2*time.Second)
	if execErr == nil || out.ExitCode == 0 {
		t.Fatalf("缺失节点下 bridge.Exec 应安全返回错误与非零退出码: out=%+v err=%v", out, execErr)
	}
}
