// 本文件验证智能体协议（MCP）高危防滥用与防误销毁回归：
// 1. P1-20：未认证 401 请求实施来源 IP 与全局限流采样及非阻塞丢弃，彻底封堵写锁拒绝服务攻击；
// 2. P1-20：审计方法名与工具名严格截断至 128 字符并剥离控制字符，防只读密钥单次写入近 1 MiB 垃圾撑爆审计列；
// 3. P1-22：拆分安全的 unlock_node 与显式确认的高危 release_node，彻底消除“描述写解锁实则无条件毁卡”的契约陷阱。
package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestP120MCPUnauth401RateLimitAndAuditTruncation 验证未认证 401 写库限流采样与超大方法/工具名 128 字符截断。
func TestP120MCPUnauth401RateLimitAndAuditTruncation(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "mcp_p120.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	const roKey = "sk-nexus-fake-mcp-ro-p120-test-only"
	verifier := func(_ context.Context, rawKey string) (string, bool, int, error) {
		if rawKey == roKey {
			return "key-ro-p120", true, http.StatusOK, nil
		}
		return "", false, http.StatusUnauthorized, errors.New("无效测试密钥")
	}

	// 1. 未注入异步队列时，单来源高频 401 洪峰必须受来源 IP 限流约束且不触发无上限直写；关闭可信反代时伪造 XFF 无效。
	svc := mcp.NewService(
		store,
		mcp.WithDefaultMode(core.ModeLive),
		mcp.WithTrustProxyHeaders(false),
		mcp.WithScopedKeyVerifier(verifier),
	)
	r := chi.NewRouter()
	mcp.MountMCP(r, svc)

	for i := 0; i < 40; i++ {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.RemoteAddr = "198.51.100.25:44321"
		// 故意伪造不同 X-Forwarded-For 验证不可信代理头无法绕过单来源限流。
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i+1))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次未认证请求应返回 401，实际 %d", i+1, rec.Code)
		}
	}

	var countSingleIP int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE protocol='mcp' AND status_code=401`).Scan(&countSingleIP); err != nil {
		t.Fatalf("查询 401 审计数量失败: %v", err)
	}
	if countSingleIP > 5 {
		t.Fatalf("单来源 40 次未认证 401 请求应限流采样 <=5 条落库，实际写入 %d 条", countSingleIP)
	}
	if svc.DroppedUnauthAudits() < 35 {
		t.Fatalf("应记录至少 35 次未认证 401 审计丢弃计数，实际 %d", svc.DroppedUnauthAudits())
	}

	// 2. 分散多来源地址洪峰必须受全局上限约束（<=30 条/窗口）。
	for ipIdx := 1; ipIdx <= 25; ipIdx++ {
		for j := 0; j < 4; j++ {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			req.RemoteAddr = fmt.Sprintf("198.51.101.%d:50000", ipIdx)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("多来源未认证请求应返 401，实际 %d", rec.Code)
			}
		}
	}
	var countGlobal int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE protocol='mcp' AND status_code=401`).Scan(&countGlobal); err != nil {
		t.Fatalf("查询全局 401 审计数量失败: %v", err)
	}
	if countGlobal > 30 {
		t.Fatalf("多来源 140 次 401 洪峰应受全局单窗口上限 <=30 保护，实际写入 %d 条", countGlobal)
	}

	// 3. 注入 WithRequestLogger 时同样走采样保护且传给记录器的方法名与错误消息均严格截断。
	var loggerCalls atomic.Int32
	var lastLoggedMethod string
	var lastLoggedErr string
	svcAsync := mcp.NewService(
		nil,
		mcp.WithScopedKeyVerifier(verifier),
		mcp.WithRequestLogger(func(_ context.Context, _, method string, statusCode int, _ int64, errMsg string) {
			loggerCalls.Add(1)
			lastLoggedMethod = method
			lastLoggedErr = errMsg
		}),
	)
	rAsync := chi.NewRouter()
	mcp.MountMCP(rAsync, svcAsync)
	for i := 0; i < 20; i++ {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.RemoteAddr = "203.0.113.9:1234"
		rec := httptest.NewRecorder()
		rAsync.ServeHTTP(rec, req)
	}
	if got := loggerCalls.Load(); got > 5 {
		t.Fatalf("注入 WithRequestLogger 后单来源 20 次 401 仍应采样 <=5 次，实际 %d", got)
	}

	// 4. 只读密钥发送超大 method 与超大中文工具名（含控制字符），必须截断至 <=128 字符，严防撑爆 gateway_requests.model。
	hugeASCII := strings.Repeat("A", 300*1024)
	reqHugeMethod := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":101,"method":"`+hugeASCII+`"}`))
	reqHugeMethod.Header.Set("Authorization", "Bearer "+roKey)
	reqHugeMethod.Header.Set("Content-Type", "application/json")
	recHugeMethod := httptest.NewRecorder()
	r.ServeHTTP(recHugeMethod, reqHugeMethod)
	if len(recHugeMethod.Body.Bytes()) > 2048 {
		t.Fatalf("未知超大方法名响应体不应原样反射超大垃圾，实际长度=%d", len(recHugeMethod.Body.Bytes()))
	}

	hugeUTF8Tool := "危险\n\r\t" + strings.Repeat("鲸", 120*1024)
	toolBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      102,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      hugeUTF8Tool,
			"arguments": map[string]any{},
		},
	})
	reqHugeTool := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(toolBody))
	reqHugeTool.Header.Set("Authorization", "Bearer "+roKey)
	reqHugeTool.Header.Set("Content-Type", "application/json")
	recHugeTool := httptest.NewRecorder()
	r.ServeHTTP(recHugeTool, reqHugeTool)
	if len(recHugeTool.Body.Bytes()) > 2048 {
		t.Fatalf("未知超大工具名响应体不应原样反射超大垃圾，实际长度=%d", len(recHugeTool.Body.Bytes()))
	}

	// 校验数据库 gateway_requests 中写入的 model 与 error_message 均严格截断且无控制字符、UTF-8 合法。
	rows, err := store.SQL.QueryContext(ctx, `SELECT model, COALESCE(error_message, '') FROM gateway_requests WHERE protocol='mcp' AND key_id='key-ro-p120'`)
	if err != nil {
		t.Fatalf("查询只读密钥审计记录失败: %v", err)
	}
	defer rows.Close()
	checked := 0
	for rows.Next() {
		var modelCol, errCol string
		if scanErr := rows.Scan(&modelCol, &errCol); scanErr != nil {
			t.Fatal(scanErr)
		}
		checked++
		if !utf8.ValidString(modelCol) || len([]rune(modelCol)) > 128 {
			t.Fatalf("gateway_requests.model 超出 128 字符上限或含非法 UTF-8: runes=%d", len([]rune(modelCol)))
		}
		for _, ch := range modelCol {
			if unicode.IsControl(ch) {
				t.Fatalf("gateway_requests.model 不应包含控制字符: %q", modelCol)
			}
		}
		if !utf8.ValidString(errCol) || len([]rune(errCol)) > 400 {
			t.Fatalf("gateway_requests.error_message 超出 400 字符上限或含非法 UTF-8: runes=%d", len([]rune(errCol)))
		}
	}
	if checked != 2 {
		t.Fatalf("预期查到 2 条只读密钥审计记录，实际 %d 条", checked)
	}

	// 验证注入记录器侧同样接收截断后的安全字段。
	reqHugeAsync := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(toolBody))
	reqHugeAsync.Header.Set("Authorization", "Bearer "+roKey)
	reqHugeAsync.Header.Set("Content-Type", "application/json")
	recHugeAsync := httptest.NewRecorder()
	rAsync.ServeHTTP(recHugeAsync, reqHugeAsync)
	if len([]rune(lastLoggedMethod)) > 128 || len([]rune(lastLoggedErr)) > 400 {
		t.Fatalf("WithRequestLogger 回调收到未截断的超大字段: methodRunes=%d errRunes=%d", len([]rune(lastLoggedMethod)), len([]rune(lastLoggedErr)))
	}
}

// TestP122ReleaseNodeAndUnlockNodeContractSafety 验证解锁与停机销毁清晰拆分，严禁仅传 node_id 或未确认即无条件毁卡。
func TestP122ReleaseNodeAndUnlockNodeContractSafety(t *testing.T) {
	// 1. 核查工具声明文档契约：区分安全解锁 unlock_node 与高危停机 release_node。
	allTools := mcp.ToolsSchema()
	toolByName := map[string]mcp.ToolDefinition{}
	for _, item := range allTools {
		toolByName[item.Name] = item
	}
	unlockDef, ok := toolByName["unlock_node"]
	if !ok {
		t.Fatal("ToolsSchema 缺少安全解锁工具 unlock_node")
	}
	if !strings.Contains(unlockDef.Description, "独占锁") || !strings.Contains(unlockDef.Description, "不停机") && !strings.Contains(unlockDef.Description, "绝不触发停机") {
		t.Fatalf("unlock_node 说明未明确表达仅解锁不停机语义: %s", unlockDef.Description)
	}
	releaseDef, ok := toolByName["release_node"]
	if !ok {
		t.Fatal("ToolsSchema 缺少 release_node 工具定义")
	}
	if !strings.Contains(releaseDef.Description, "下线") || !strings.Contains(releaseDef.Description, "confirm_stop") || !strings.Contains(releaseDef.Description, "unlock_node") {
		t.Fatalf("release_node 说明必须明确警示停机下线全部模型并指引 unlock_node 与 confirm_stop: %s", releaseDef.Description)
	}
	if !mcp.IsWriteTool("unlock_node") || !mcp.IsWriteTool("release_node") {
		t.Fatal("unlock_node 与 release_node 必须均归属写操作工具")
	}

	// 2. 真实行为验证：无确认调用 release_node 严禁触发停机回调；unlock_node 与 action=unlock 仅触发解锁回调。
	var unlockCalls, releaseCalls atomic.Int32
	var lastUnlockNode, lastUnlockHolder, lastUnlockReason string
	var lastReleaseNode, lastReleaseReason string
	var lastReleaseForce bool

	svc := mcp.NewService(
		nil,
		mcp.WithNodeUnlocker(func(_ context.Context, nodeID, holder, reason string) (map[string]any, error) {
			unlockCalls.Add(1)
			lastUnlockNode, lastUnlockHolder, lastUnlockReason = nodeID, holder, reason
			return map[string]any{"ok": true, "action": "unlocked", "node_id": nodeID, "holder": holder}, nil
		}),
		mcp.WithNodeReleaser(func(_ context.Context, nodeID string, force bool, reason string) (map[string]any, error) {
			releaseCalls.Add(1)
			lastReleaseNode, lastReleaseForce, lastReleaseReason = nodeID, force, reason
			return map[string]any{"ok": true, "status": "stopped", "node_id": nodeID}, nil
		}),
	)

	call := func(name string, args map[string]any) (isErr bool, text string, sc map[string]any) {
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": args,
			},
		})
		resp, _ := svc.HandleJSONRPC(context.Background(), body)
		var out struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(resp, &out); err != nil {
			t.Fatalf("解析工具响应失败: %v body=%s", err, string(resp))
		}
		if len(out.Result.Content) > 0 {
			text = out.Result.Content[0].Text
		}
		return out.Result.IsError, text, out.Result.StructuredContent
	}

	// 2.1 仅传 node_id 调用 release_node -> 必须被安全拦截，绝不能触发毁卡回调。
	if isErr, txt, _ := call("release_node", map[string]any{"node_id": "node-a1"}); !isErr || !strings.Contains(txt, "unlock_node") || !strings.Contains(txt, "confirm_stop") {
		t.Fatalf("无确认调用 release_node 应返回安全拦截提示，实际 isErr=%v text=%q", isErr, txt)
	}
	// 2.2 仅传 force=true 但未传 confirm_stop=true / action="stop" -> 同样拦截防误毁。
	if isErr, _, _ := call("release_node", map[string]any{"node_id": "node-a1", "force": true}); !isErr {
		t.Fatal("仅传 force=true 未显式确认停机应被拦截")
	}
	// 2.3 矛盾参数 action=unlock + confirm_stop=true -> 必须拦截。
	if isErr, _, _ := call("release_node", map[string]any{"node_id": "node-a1", "action": "unlock", "confirm_stop": true}); !isErr {
		t.Fatal("同时传 action=unlock 与 confirm_stop=true 应返回错误")
	}
	// 2.4 非法 action 值 -> 必须拦截。
	if isErr, _, _ := call("release_node", map[string]any{"node_id": "node-a1", "action": "destroy"}); !isErr {
		t.Fatal("非法 action 值应返回错误")
	}
	if releaseCalls.Load() != 0 || unlockCalls.Load() != 0 {
		t.Fatalf("安全拦截场景不得触发任何底层回调: release=%d unlock=%d", releaseCalls.Load(), unlockCalls.Load())
	}

	// 2.5 调用独立安全工具 unlock_node -> 仅走解锁回调，不触发停机。
	if isErr, _, sc := call("unlock_node", map[string]any{"node_id": "node-a1", "holder": "agent-1", "reason": "归还独占锁"}); isErr || sc["action"] != "unlocked" {
		t.Fatalf("unlock_node 调用失败: isErr=%v sc=%+v", isErr, sc)
	}
	if unlockCalls.Load() != 1 || releaseCalls.Load() != 0 || lastUnlockNode != "node-a1" || lastUnlockHolder != "agent-1" || lastUnlockReason != "归还独占锁" {
		t.Fatalf("unlock_node 回调参数不符: calls=%d/%d node=%q holder=%q reason=%q", unlockCalls.Load(), releaseCalls.Load(), lastUnlockNode, lastUnlockHolder, lastUnlockReason)
	}

	// 2.6 通过 release_node 显式传 action="unlock" -> 同样安全走解锁回调，不触发停机。
	if isErr, _, sc := call("release_node", map[string]any{"node_id": "node-a2", "action": "unlock", "holder": "agent-2", "reason": "释放锁"}); isErr || sc["action"] != "unlocked" {
		t.Fatalf("release_node(action=unlock) 调用失败: isErr=%v sc=%+v", isErr, sc)
	}
	if unlockCalls.Load() != 2 || releaseCalls.Load() != 0 || lastUnlockNode != "node-a2" || lastUnlockHolder != "agent-2" {
		t.Fatalf("release_node(action=unlock) 应仅触发解锁回调: calls=%d/%d", unlockCalls.Load(), releaseCalls.Load())
	}

	// 2.7 显式 confirm_stop=true 调用 release_node -> 正常执行停机回收回调。
	if isErr, _, sc := call("release_node", map[string]any{"node_id": "node-a3", "confirm_stop": true, "force": true, "reason": "确认省费停机"}); isErr || sc["status"] != "stopped" {
		t.Fatalf("release_node(confirm_stop=true) 停机失败: isErr=%v sc=%+v", isErr, sc)
	}
	if releaseCalls.Load() != 1 || lastReleaseNode != "node-a3" || !lastReleaseForce || lastReleaseReason != "确认省费停机" {
		t.Fatalf("release_node(confirm_stop=true) 回调参数不符: calls=%d node=%q force=%v reason=%q", releaseCalls.Load(), lastReleaseNode, lastReleaseForce, lastReleaseReason)
	}

	// 2.8 显式 action="stop" 调用 release_node -> 同样正常执行停机回收回调。
	if isErr, _, sc := call("release_node", map[string]any{"node_id": "node-a4", "action": "stop", "reason": "显式停机"}); isErr || sc["status"] != "stopped" {
		t.Fatalf("release_node(action=stop) 停机失败: isErr=%v sc=%+v", isErr, sc)
	}
	if releaseCalls.Load() != 2 || lastReleaseNode != "node-a4" || lastReleaseForce || lastReleaseReason != "显式停机" {
		t.Fatalf("release_node(action=stop) 回调参数不符: calls=%d node=%q force=%v reason=%q", releaseCalls.Load(), lastReleaseNode, lastReleaseForce, lastReleaseReason)
	}

	// 2.9 未挂载 WithNodeUnlocker 时返回清晰中文提示且不 panic。
	bareSvc := mcp.NewService(nil)
	bareBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      9,
		"method":  "tools/call",
		"params":  map[string]any{"name": "unlock_node", "arguments": map[string]any{"node_id": "node-x"}},
	})
	bareResp, _ := bareSvc.HandleJSONRPC(context.Background(), bareBody)
	if !strings.Contains(string(bareResp), `"isError":true`) || !strings.Contains(string(bareResp), "未挂载") {
		t.Fatalf("未注入解锁回调时应返回清晰中文未挂载提示，实际 %s", string(bareResp))
	}
}
