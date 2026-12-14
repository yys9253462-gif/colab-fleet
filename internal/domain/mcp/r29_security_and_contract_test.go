// 本文件对 r29 智能体协议（MCP）安全与稳定性修复（G-03、VER-P2-06、VER-P2-07、P2-05）执行行为回归验证。
package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestR29MCPAnonPreAuthLimitSeparatedBucketsAndRejectSampling 验证 VER-P2-06：
// 1. 匿名/无效密钥高频探测在鉴权查库前触发来源 IP 限流（429 + Retry-After）且停止调用 verifier；
// 2. 匿名 401 全局池打满后，已识别的过期密钥 401 审计仍正常落库不被饿死；
// 3. 403/429 拒绝审计纳入独立采样限流，防刷库；
// 4. 鉴权失败公网响应绝不透出底层 SQL 报错原文。
func TestR29MCPAnonPreAuthLimitSeparatedBucketsAndRejectSampling(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "mcp_r29_p206.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	const (
		expiredKey = "sk-nexus-fake-expired-r29-test-only"
		roKey      = "sk-nexus-fake-ro-r29-test-only"
		dbErrKey   = "sk-nexus-fake-dberr-r29-test-only"
	)

	var verifierCalls atomic.Int32
	verifier := func(_ context.Context, rawKey string) (string, bool, int, error) {
		verifierCalls.Add(1)
		switch rawKey {
		case expiredKey:
			return "key-expired-r29", false, http.StatusUnauthorized, errors.New("当前网关接口密钥已过期，请续期或轮换密钥")
		case roKey:
			return "key-ro-r29", true, http.StatusOK, nil
		case dbErrKey:
			return "", false, http.StatusServiceUnavailable, errors.New("sql: no such table: gateway_keys (sqlite error)")
		default:
			return "", false, http.StatusUnauthorized, errors.New("网关接口密钥无效或已禁用")
		}
	}

	svc := mcp.NewService(
		store,
		mcp.WithDefaultMode(core.ModeLive),
		mcp.WithAnonAuthRateLimit(5),
		mcp.WithScopedKeyVerifier(verifier),
	)
	r := chi.NewRouter()
	mcp.MountMCP(r, svc)

	// 1. 单来源 IP 发送 10 次匿名/无效密钥请求：前 5 次进入 verifier 返 401，第 6~10 次在查库前直接被拦截返 429，verifier 调用次数止步于 5。
	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.RemoteAddr = "198.51.100.77:55000"
		req.Header.Set("Authorization", "Bearer sk-nexus-fake-random-probe")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if i < 5 {
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("第 %d 次无效探测应返 401，实际 %d", i+1, rec.Code)
			}
		} else {
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
				t.Fatalf("第 %d 次超限探测应在鉴权查库前返 429 + Retry-After，实际 code=%d retry=%q", i+1, rec.Code, rec.Header().Get("Retry-After"))
			}
		}
	}
	if got := verifierCalls.Load(); got != 5 {
		t.Fatalf("VER-P2-06 失败：超限后不应再触发鉴权查库，期望 verifier 调用 5 次，实际 %d 次", got)
	}

	// 2. 用 10 个不同匿名 IP 打满全局 30 条匿名 401 审计上限，再发已识别过期密钥 401，确认不被匿名池饿死。
	for ip := 1; ip <= 10; ip++ {
		for j := 0; j < 4; j++ {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			req.RemoteAddr = fmt.Sprintf("203.0.113.%d:40000", ip)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
		}
	}
	reqExp := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`))
	reqExp.RemoteAddr = "192.0.2.88:41000"
	reqExp.Header.Set("Authorization", "Bearer "+expiredKey)
	recExp := httptest.NewRecorder()
	r.ServeHTTP(recExp, reqExp)
	if recExp.Code != http.StatusUnauthorized {
		t.Fatalf("过期密钥应返 401，实际 %d", recExp.Code)
	}
	var expAuditCnt int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE protocol='mcp' AND key_id='key-expired-r29' AND status_code=401`).Scan(&expAuditCnt); err != nil {
		t.Fatal(err)
	}
	if expAuditCnt != 1 {
		t.Fatalf("匿名 401 洪峰不应饿死已识别过期密钥的 401 审计，期望 1 条，实际 %d 条", expAuditCnt)
	}

	// 3. 403 越权高频刷库必须纳入独立采样限流（单键上限 10 条/窗口）。
	for i := 0; i < 25; i++ {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"exec_code","arguments":{"node_id":"n1","code":"id"}}}`))
		req.RemoteAddr = "192.0.2.99:42000"
		req.Header.Set("Authorization", "Bearer "+roKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("只读密钥调写工具应返 403，实际 %d", rec.Code)
		}
	}
	var forbiddenAuditCnt int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE protocol='mcp' AND key_id='key-ro-r29' AND status_code=403`).Scan(&forbiddenAuditCnt); err != nil {
		t.Fatal(err)
	}
	if forbiddenAuditCnt > 10 || svc.DroppedRejectAudits() < 15 {
		t.Fatalf("403 越权高频刷库应受独立采样限流保护（<=10 条，丢弃>=15），实际落库=%d 丢弃=%d", forbiddenAuditCnt, svc.DroppedRejectAudits())
	}

	// 4. 底层 DB 报错绝不能原样透出给公网未认证调用方。
	reqDB := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"ping"}`))
	reqDB.RemoteAddr = "192.0.2.100:43000"
	reqDB.Header.Set("Authorization", "Bearer "+dbErrKey)
	recDB := httptest.NewRecorder()
	r.ServeHTTP(recDB, reqDB)
	lowBody := strings.ToLower(recDB.Body.String())
	if strings.Contains(lowBody, "no such table") || strings.Contains(lowBody, "sqlite") || strings.Contains(lowBody, "gateway_keys") {
		t.Fatalf("MCP 鉴权失败响应泄露底层数据库错误原文: %s", recDB.Body.String())
	}
}

// TestR29MCPConflictReleaseAndMandatoryUnlockHolder 验证 VER-P2-07、G-03 与 P2-05：
// 1. release_node 显式拒绝 action="stop"+confirm_stop=false、action="unlock"+force=true、action="stop"+holder 等冲突参数；
// 2. unlock_node 与 release_node(action="unlock") 严格要求明确非空 holder，严禁省略持有人强解他人锁；
// 3. 工具错误含 \x00 经审计剥离，深分页 offset 超上限与异常 min_vram_gb 均拒绝。
func TestR29MCPConflictReleaseAndMandatoryUnlockHolder(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "mcp_r29_p207.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 校验 ToolsSchema 契约：unlock_node 必须将 holder 声明为 required。
	foundUnlock := false
	for _, tool := range mcp.ToolsSchema() {
		if tool.Name == "unlock_node" {
			foundUnlock = true
			reqFields, _ := tool.InputSchema["required"].([]string)
			if !slices.Contains(reqFields, "holder") {
				t.Fatalf("unlock_node Schema 的 required 必须包含 holder，实际 %+v", reqFields)
			}
		}
	}
	if !foundUnlock {
		t.Fatal("ToolsSchema 缺少 unlock_node")
	}

	var unlockCalls, releaseCalls, claimCalls atomic.Int32
	svc := mcp.NewService(
		store,
		mcp.WithDefaultMode(core.ModeSimulation),
		mcp.WithNodeUnlocker(func(_ context.Context, nodeID, holder, _ string) (map[string]any, error) {
			unlockCalls.Add(1)
			return map[string]any{"ok": true, "node_id": nodeID, "holder": holder}, nil
		}),
		mcp.WithNodeReleaser(func(_ context.Context, nodeID string, _ bool, _ string) (map[string]any, error) {
			releaseCalls.Add(1)
			return map[string]any{"ok": true, "node_id": nodeID, "status": "stopped"}, nil
		}),
		mcp.WithGPUClaimer(func(_ context.Context, minVRAM float64, _ []string, _ string) (map[string]any, error) {
			claimCalls.Add(1)
			return map[string]any{"claimed": true, "min_vram_gb": minVRAM}, nil
		}),
		mcp.WithCodeRunner(func(_ context.Context, nodeID, _, _ string, _ int) (map[string]any, error) {
			return nil, fmt.Errorf("bad node %s\x00injected", nodeID)
		}),
	)

	r := chi.NewRouter()
	mcp.MountMCP(r, svc)

	callTool := func(name string, args map[string]any) (bool, string) {
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(rec, req)
		var out struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("解析工具响应失败: %v body=%s", err, rec.Body.String())
		}
		txt := ""
		if len(out.Result.Content) > 0 {
			txt = out.Result.Content[0].Text
		}
		return out.Result.IsError, txt
	}

	// 1. release_node 反向冲突与语义矛盾参数必须全部拒绝且零副作用。
	conflictCases := []struct {
		desc string
		args map[string]any
	}{
		{"action=stop + confirm_stop=false", map[string]any{"node_id": "n1", "action": "stop", "confirm_stop": false}},
		{"action=unlock + force=true", map[string]any{"node_id": "n1", "action": "unlock", "holder": "agent-a", "force": true}},
		{"action=stop + holder", map[string]any{"node_id": "n1", "action": "stop", "holder": "agent-a"}},
		{"confirm_stop=true + holder", map[string]any{"node_id": "n1", "confirm_stop": true, "holder": "agent-a"}},
		{"action=unlock 省略 holder", map[string]any{"node_id": "n1", "action": "unlock"}},
		{"action=unlock 空白 holder", map[string]any{"node_id": "n1", "action": "unlock", "holder": "   "}},
	}
	for _, tc := range conflictCases {
		if isErr, txt := callTool("release_node", tc.args); !isErr {
			t.Fatalf("release_node 冲突用例「%s」应被拒绝，实际成功: %s", tc.desc, txt)
		}
	}

	// 2. unlock_node 省略或传空白 holder 必须明确拒绝，严禁强解他人独占锁。
	for _, args := range []map[string]any{
		{"node_id": "n1"},
		{"node_id": "n1", "holder": ""},
		{"node_id": "n1", "holder": "   "},
	} {
		if isErr, txt := callTool("unlock_node", args); !isErr || !strings.Contains(txt, "holder") {
			t.Fatalf("unlock_node(%+v) 省略持有人应明确拒绝，实际 isErr=%v txt=%q", args, isErr, txt)
		}
	}
	if unlockCalls.Load() != 0 || releaseCalls.Load() != 0 {
		t.Fatalf("拦截场景不应触发任何回调: unlock=%d release=%d", unlockCalls.Load(), releaseCalls.Load())
	}

	// 携带明确 holder 时 unlock_node 正常放行。
	if isErr, txt := callTool("unlock_node", map[string]any{"node_id": "n1", "holder": "agent-owner"}); isErr {
		t.Fatalf("携带明确 holder 解锁应成功，实际失败: %s", txt)
	}
	if unlockCalls.Load() != 1 {
		t.Fatalf("期望解锁回调 1 次，实际 %d", unlockCalls.Load())
	}

	// 3. 含 \x00 的工具报错写入审计表时必须剥离空字节。
	if isErr, _ := callTool("exec_code", map[string]any{"node_id": "n1", "code": "id"}); !isErr {
		t.Fatal("预期 exec_code 返回模拟错误")
	}
	var savedErr string
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(error_message, '') FROM gateway_requests WHERE model='tools/call:exec_code' ORDER BY rowid DESC LIMIT 1`).Scan(&savedErr); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(savedErr, 0) || !strings.Contains(savedErr, "bad node n1injected") {
		t.Fatalf("MCP 审计错误消息未剥离空字节: %q", savedErr)
	}

	// 4. list_nodes 深分页超过 100000 与 claim_or_race_gpu 越界 min_vram_gb 必须拦截。
	if isErr, _ := callTool("list_nodes", map[string]any{"offset": 100001}); !isErr {
		t.Fatal("list_nodes offset > 100000 应返回错误")
	}
	for _, badVRAM := range []any{0, -8, 4096, "huge"} {
		if isErr, _ := callTool("claim_or_race_gpu", map[string]any{"min_vram_gb": badVRAM}); !isErr {
			t.Fatalf("claim_or_race_gpu 非法 min_vram_gb=%v 应返回错误", badVRAM)
		}
	}
	if claimCalls.Load() != 0 {
		t.Fatalf("非法 min_vram_gb 不应调用 claimGPU 回调，实际 %d 次", claimCalls.Load())
	}
}
