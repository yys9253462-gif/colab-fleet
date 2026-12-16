// 本文件覆盖波次 2A 审计问题 #1638 的全部 7 项安全与契约修复回归测试（2 项 P1 + 5 项 P2）：
// 1. [P1] 匿名未认证前置限流 429 归入匿名桶，无凭证多来源洪峰绝不饿死已认证 403/429 审计；
// 2. [P1] handleToolCall 与审计落库前统一脱敏底层数据库报错及回调中的凭据/带密连接串；
// 3. [P2] 6 个只读工具按声明严格校验参数类型与多余字段，并保留 days/limit/offset 传 null 拒绝契约；
// 4. [P2] claim_or_race_gpu 的 gpu_priority 强制项数上限（16）、单项长度上限（64）并去重；
// 5. [P2] anonAuthRateLimiter 限制单来源在途并发查库槽位，防突发并发无效探测击穿查库前限流；
// 6. [P2] 6 个只读工具与 MountMCP 补齐空存储/空服务实例防护，严禁空指针崩溃；
// 7. [P2] JSON-RPC 2.0 请求编号 id 仅允许 null、数字或不超过 256 字节的字符串，防非法类型与反射绕过。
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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestWave2AP1Anon429FloodDoesNotStarveIdentifiedRejectAudit 验证 P1-1：
// 匿名多来源打满前置限流后持续制造 429 洪峰，绝不能耗尽已识别拒绝审计桶，
// 同窗口内已认证只读密钥的 403 越权审计与已认证密钥的 429 限流审计必须正常落库。
func TestWave2AP1Anon429FloodDoesNotStarveIdentifiedRejectAudit(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "wave2a_p1_anon429.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	const (
		roKey      = "sk-nexus-fake-wave2a-ro-key-only"
		limitedKey = "sk-nexus-fake-wave2a-limited-key-only"
	)

	verifier := func(_ context.Context, rawKey string) (string, bool, int, error) {
		switch rawKey {
		case roKey:
			return "key-wave2a-ro", true, http.StatusOK, nil
		case limitedKey:
			return "key-wave2a-rl", false, http.StatusTooManyRequests, &mcp.RateLimitError{
				RetryAfterSeconds: 30,
				Err:               errors.New("已认证密钥触发每分钟配额上限"),
			}
		default:
			return "", false, http.StatusUnauthorized, errors.New("网关接口密钥无效或已禁用")
		}
	}

	svc := mcp.NewService(
		store,
		mcp.WithDefaultMode(core.ModeLive),
		mcp.WithAnonAuthRateLimit(1),
		mcp.WithScopedKeyVerifier(verifier),
	)
	r := chi.NewRouter()
	mcp.MountMCP(r, svc)

	// 15 个不同匿名来源地址：每个先触发 1 次 401 打满前置限流，再发 10 次触发 150 次匿名 429（超过已识别拒绝桶全局上限 120）。
	anon429Count := 0
	for ipIdx := 1; ipIdx <= 15; ipIdx++ {
		remote := fmt.Sprintf("198.51.100.%d:51000", ipIdx)
		for attempt := 0; attempt < 11; attempt++ {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			req.RemoteAddr = remote
			req.Header.Set("Authorization", "Bearer sk-nexus-fake-probe-anon")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if attempt == 0 {
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("来源 %s 首次无效请求应返 401，实际 %d", remote, rec.Code)
				}
			} else {
				if rec.Code != http.StatusTooManyRequests {
					t.Fatalf("来源 %s 第 %d 次超限请求应返 429，实际 %d", remote, attempt+1, rec.Code)
				}
				anon429Count++
			}
		}
	}
	if anon429Count != 150 {
		t.Fatalf("预期构造 150 次匿名 429 洪峰，实际 %d 次", anon429Count)
	}

	// 同窗口内：已认证只读密钥越权调用写工具（403）与已认证密钥触发配额限流（429），两者审计绝不能被匿名 429 洪峰饿死。
	reqForbidden := httptest.NewRequest(
		http.MethodPost,
		"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"exec_code","arguments":{"node_id":"n1","code":"id"}}}`),
	)
	reqForbidden.RemoteAddr = "192.0.2.50:42000"
	reqForbidden.Header.Set("Authorization", "Bearer "+roKey)
	reqForbidden.Header.Set("Content-Type", "application/json")
	recForbidden := httptest.NewRecorder()
	r.ServeHTTP(recForbidden, reqForbidden)
	if recForbidden.Code != http.StatusForbidden {
		t.Fatalf("只读密钥越权调用写工具应返 403，实际 %d", recForbidden.Code)
	}

	reqKeyRL := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"ping"}`))
	reqKeyRL.RemoteAddr = "192.0.2.51:42001"
	reqKeyRL.Header.Set("Authorization", "Bearer "+limitedKey)
	reqKeyRL.Header.Set("Content-Type", "application/json")
	recKeyRL := httptest.NewRecorder()
	r.ServeHTTP(recKeyRL, reqKeyRL)
	if recKeyRL.Code != http.StatusTooManyRequests {
		t.Fatalf("已认证超配额密钥应返 429，实际 %d", recKeyRL.Code)
	}

	var forbiddenSaved, keyRLSaved, anonSaved int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE protocol='mcp' AND key_id='key-wave2a-ro' AND status_code=403`).Scan(&forbiddenSaved); err != nil {
		t.Fatal(err)
	}
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE protocol='mcp' AND key_id='key-wave2a-rl' AND status_code=429`).Scan(&keyRLSaved); err != nil {
		t.Fatal(err)
	}
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE protocol='mcp' AND key_id IS NULL AND status_code IN (401, 429)`).Scan(&anonSaved); err != nil {
		t.Fatal(err)
	}
	if forbiddenSaved != 1 {
		t.Fatalf("匿名 429 洪峰饿死了已认证只读密钥 403 越权审计：期望落库 1 条，实际 %d 条（droppedUnauth=%d droppedReject=%d）",
			forbiddenSaved, svc.DroppedUnauthAudits(), svc.DroppedRejectAudits())
	}
	if keyRLSaved != 1 {
		t.Fatalf("匿名 429 洪峰饿死了已认证密钥 429 限流审计：期望落库 1 条，实际 %d 条", keyRLSaved)
	}
	if anonSaved > 30 {
		t.Fatalf("匿名 401/429 合计审计落库超过匿名桶全局上限 30：实际 %d 条", anonSaved)
	}
	if svc.DroppedRejectAudits() != 0 {
		t.Fatalf("匿名 429 洪峰不应污染已识别拒绝审计丢弃计数器，期望 0，实际 %d", svc.DroppedRejectAudits())
	}
}

// TestWave2AP1ToolErrorSanitizationAndAuditRedaction 验证 P1-2：
// 1. 只读工具遇到底层数据库异常时，对外响应与审计表均返回安全中文提示，绝不泄露表名/驱动/SQL 原文；
// 2. 写工具回调返回底层数据库报错时同样转为安全中文提示；
// 3. 写工具回调返回包含令牌、密钥或带密连接串的业务/远端报错时，对外响应与审计表均彻底脱敏且保留安全业务上下文。
func TestWave2AP1ToolErrorSanitizationAndAuditRedaction(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "wave2a_p1_sanitize.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	const fullKey = "sk-nexus-fake-wave2a-full-key-only"
	verifier := func(_ context.Context, rawKey string) (string, bool, int, error) {
		if rawKey == fullKey {
			return "key-wave2a-full", false, http.StatusOK, nil
		}
		return "", false, http.StatusUnauthorized, errors.New("无效测试密钥")
	}

	// 假凭据与假带密连接串占位符（严禁真实凭据）。
	const (
		fakePGPass    = "FAKE-PG-PASS-9988"
		fakeRedisPass = "FAKE-REDIS-PASS-7766"
		fakeProxyPass = "FAKE-PROXY-PASS-5544"
		fakeBearerTok = "sk-nexus-fake-leaked-secret-0001"
		fakeHFToken   = "hf_FAKEtokenABCDEF1234567890"
		fakeQueryTok  = "FAKE-QUERY-TOKEN-3322"
		fakeDSNPass   = "FAKE-DSN-PASS-1100"
	)

	svc := mcp.NewService(
		store,
		mcp.WithDefaultMode(core.ModeLive),
		mcp.WithScopedKeyVerifier(verifier),
		mcp.WithRecipeDeployer(func(_ context.Context, recipeID string, _ *string, _ map[string]any, _ bool) (map[string]any, error) {
			if recipeID == "db-err-recipe" {
				return nil, errors.New(`pq: relation "recipe_deployments" does not exist (SQLSTATE 42P01)`)
			}
			return nil, fmt.Errorf(
				"远端部署脚本执行失败：上游 postgres://ops:%s@db.internal:5432/nexus 缓存 redis://default:%s@cache.internal:6379/0 代理 http://u:%s@proxy.example.invalid 鉴权 Authorization: Bearer %s 模型令牌 %s 拉取地址 https://hub.example.invalid/file?access_token=%s 连接参数 host=db.internal password=%s",
				fakePGPass, fakeRedisPass, fakeProxyPass, fakeBearerTok, fakeHFToken, fakeQueryTok, fakeDSNPass,
			)
		}),
		mcp.WithCodeRunner(func(_ context.Context, _, _, _ string, _ int) (map[string]any, error) {
			return nil, errors.New("sqlite3: database is locked while writing workbench_logs")
		}),
		mcp.WithRemoteFileLister(func(_ context.Context, _, relPath string) (map[string]any, error) {
			return nil, fmt.Errorf("远端目录 %s does not exist", relPath)
		}),
	)

	r := chi.NewRouter()
	mcp.MountMCP(r, svc)

	callAndExtract := func(name string, args map[string]any) string {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      10,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		rec := postRPC(r, fullKey, string(payload))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 预期 HTTP 200 工具错误体，实际 %d: %s", name, rec.Code, rec.Body.String())
		}
		var out struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("解析响应失败: %v body=%s", err, rec.Body.String())
		}
		if !out.Result.IsError || len(out.Result.Content) == 0 {
			t.Fatalf("%s 预期返回 isError=true，实际 %s", name, rec.Body.String())
		}
		return out.Result.Content[0].Text
	}

	// 1. 只读工具底层数据库错误（删改表制造 SQLite no such table）：响应与审计表均不得泄露 SQL/表名/驱动细节。
	if _, err := store.SQL.ExecContext(ctx, `ALTER TABLE pool_nodes RENAME TO pool_nodes_hidden_for_test`); err != nil {
		t.Fatal(err)
	}
	roErrText := callAndExtract("list_nodes", map[string]any{})
	var roAuditErr string
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(error_message, '') FROM gateway_requests WHERE model='tools/call:list_nodes' ORDER BY rowid DESC LIMIT 1`).Scan(&roAuditErr); err != nil {
		t.Fatal(err)
	}
	for label, text := range map[string]string{"响应": roErrText, "审计": roAuditErr} {
		low := strings.ToLower(text)
		for _, forbidden := range []string{"no such table", "pool_nodes", "sqlite", "sql:", "select "} {
			if strings.Contains(low, forbidden) {
				t.Fatalf("只读工具 %s 泄露了底层数据库错误信息（命中 %q）: %q", label, forbidden, text)
			}
		}
	}

	// 2. 写工具回调返回 PostgreSQL/SQLite 驱动错误：同样必须转为安全中文提示。
	pgErrText := callAndExtract("deploy_recipe", map[string]any{"recipe_id": "db-err-recipe"})
	var pgAuditErr string
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(error_message, '') FROM gateway_requests WHERE model='tools/call:deploy_recipe' ORDER BY rowid DESC LIMIT 1`).Scan(&pgAuditErr); err != nil {
		t.Fatal(err)
	}
	for label, text := range map[string]string{"响应": pgErrText, "审计": pgAuditErr} {
		low := strings.ToLower(text)
		for _, forbidden := range []string{"pq:", "recipe_deployments", "sqlstate", "42p01", "does not exist"} {
			if strings.Contains(low, forbidden) {
				t.Fatalf("deploy_recipe %s 泄露了底层 PostgreSQL 错误（命中 %q）: %q", label, forbidden, text)
			}
		}
	}

	busyErrText := callAndExtract("exec_code", map[string]any{"node_id": "node-1", "code": "echo hi"})
	lowBusy := strings.ToLower(busyErrText)
	if strings.Contains(lowBusy, "sqlite") || strings.Contains(lowBusy, "workbench_logs") || strings.Contains(lowBusy, "database is locked") {
		t.Fatalf("exec_code 泄露了底层 SQLite 锁错误细节: %q", busyErrText)
	}

	// 3. 写工具回调返回包含多类敏感凭据与带密连接串的远端业务错误：响应与审计表均不得残留任何明文凭据，同时保留可读中文业务提示。
	secretErrText := callAndExtract("deploy_recipe", map[string]any{"recipe_id": "secret-leak-recipe"})
	var secretAuditErr string
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(error_message, '') FROM gateway_requests WHERE model='tools/call:deploy_recipe' ORDER BY rowid DESC LIMIT 1`).Scan(&secretAuditErr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(secretErrText, "远端部署脚本执行失败") {
		t.Fatalf("业务错误脱敏后应保留安全业务语义前缀，实际: %q", secretErrText)
	}
	leaks := []string{fakePGPass, fakeRedisPass, fakeProxyPass, fakeBearerTok, fakeHFToken, fakeQueryTok, fakeDSNPass}
	for label, text := range map[string]string{"响应": secretErrText, "审计": secretAuditErr} {
		for _, secret := range leaks {
			if strings.Contains(text, secret) {
				t.Fatalf("写工具 %s 泄露了敏感凭据/连接串密码 %q: %q", label, secret, text)
			}
		}
	}

	// 4. 正常业务路径提示（如远端目录 does not exist）不应被误判为数据库存储错误。
	fileErrText := callAndExtract("list_remote_files", map[string]any{"node_id": "node-1", "path": "/workspace/missing"})
	if !strings.Contains(fileErrText, "远端目录 /workspace/missing") {
		t.Fatalf("正常远端目录业务报错不应被误判为数据库错误，实际: %q", fileErrText)
	}
}

// TestWave2AP2ReadToolsStrictSchemaValidation 验证 P2-1：
// 全部 6 个只读工具按 ToolsSchema 严格拒绝未声明的多余字段与错误参数类型，并保留 days/limit/offset 传 null 拒绝的契约。
func TestWave2AP2ReadToolsStrictSchemaValidation(t *testing.T) {
	_, svc := mcpReadFixture(t)

	badCases := []struct {
		tool string
		args string
		desc string
	}{
		{"pool_overview", `{"mode":"live"}`, "pool_overview 禁止多余字段"},
		{"pool_overview", `{"extra":null}`, "pool_overview 禁止值为 null 的多余字段"},
		{"list_accounts", `{"status":["active"]}`, "list_accounts status 非字符串"},
		{"list_accounts", `{"status":123}`, "list_accounts status 为数字"},
		{"list_accounts", `{"status":null}`, "list_accounts status 为 null"},
		{"list_accounts", `{"state":"active"}`, "list_accounts 拼错字段名"},
		{"list_nodes", `{"source":"colab"}`, "list_nodes 拼错 source_type"},
		{"list_nodes", `{"status":["running"]}`, "list_nodes status 非字符串"},
		{"list_nodes", `{"source_type":123}`, "list_nodes source_type 非字符串"},
		{"list_nodes", `{"gpu_type":true}`, "list_nodes gpu_type 非字符串"},
		{"list_nodes", `{"limit":null}`, "list_nodes limit 传 null 必须拒绝"},
		{"list_nodes", `{"offset":null}`, "list_nodes offset 传 null 必须拒绝"},
		{"list_models", `{"proto":"openai-chat"}`, "list_models 拼错 protocol"},
		{"list_models", `{"protocol":["openai-chat"]}`, "list_models protocol 非字符串"},
		{"list_models", `{"limit":null}`, "list_models limit 传 null 必须拒绝"},
		{"list_models", `{"offset":null}`, "list_models offset 传 null 必须拒绝"},
		{"list_recipes", `{"cat":"llm"}`, "list_recipes 拼错 category"},
		{"list_recipes", `{"category":42}`, "list_recipes category 非字符串"},
		{"list_recipes", `{"limit":null}`, "list_recipes limit 传 null 必须拒绝"},
		{"list_recipes", `{"offset":null}`, "list_recipes offset 传 null 必须拒绝"},
		{"get_billing_summary", `{"window_days":7}`, "get_billing_summary 拼错 days"},
		{"get_billing_summary", `{"days":null}`, "get_billing_summary days 传 null 必须拒绝"},
	}

	for _, tc := range badCases {
		data, failed := callReadTool(t, svc, tc.tool, tc.args)
		if !failed || data != nil {
			t.Errorf("只读工具校验失败 [%s]: %s(%s) 预期返回 isError=true，实际 failed=%v data=%v", tc.desc, tc.tool, tc.args, failed, data)
		}
	}

	// 正向核对：合法参数依然全部正常放行。
	goodCases := []struct {
		tool string
		args string
	}{
		{"pool_overview", `{}`},
		{"list_accounts", `{"status":"active"}`},
		{"list_nodes", `{"status":"running","source_type":"colab","gpu_type":"T4","limit":10,"offset":0}`},
		{"list_models", `{"protocol":"openai-chat","limit":10,"offset":0}`},
		{"list_recipes", `{"category":"llm","limit":10,"offset":0}`},
		{"get_billing_summary", `{"days":7}`},
	}
	for _, tc := range goodCases {
		data, failed := callReadTool(t, svc, tc.tool, tc.args)
		if failed || data == nil {
			t.Errorf("只读工具合法参数被误拒: %s(%s)", tc.tool, tc.args)
		}
	}
}

// TestWave2AP2ClaimGPUPriorityBoundsAndDedup 验证 P2-2：
// claim_or_race_gpu 对 gpu_priority 强制最多 16 项、单项不超过 64 字符并去重，同时校验 ToolsSchema 声明。
func TestWave2AP2ClaimGPUPriorityBoundsAndDedup(t *testing.T) {
	// 1. 核对 ToolsSchema 中 gpu_priority 的 maxItems 与 items.maxLength 声明。
	found := false
	for _, tool := range mcp.ToolsSchema() {
		if tool.Name != "claim_or_race_gpu" {
			continue
		}
		found = true
		props, _ := tool.InputSchema["properties"].(map[string]any)
		gpSchema, _ := props["gpu_priority"].(map[string]any)
		itemsSchema, _ := gpSchema["items"].(map[string]any)
		if gpSchema["maxItems"] != 16 || itemsSchema["maxLength"] != 64 {
			t.Fatalf("claim_or_race_gpu 的 gpu_priority Schema 应声明 maxItems=16 且 items.maxLength=64，实际 %+v", gpSchema)
		}
	}
	if !found {
		t.Fatal("ToolsSchema 缺少 claim_or_race_gpu")
	}

	var gotPriority []string
	var calls atomic.Int32
	svc := mcp.NewService(
		nil,
		mcp.WithGPUClaimer(func(_ context.Context, _ float64, prio []string, _ string) (map[string]any, error) {
			calls.Add(1)
			gotPriority = slices.Clone(prio)
			return map[string]any{"claimed": true, "gpu_priority": prio}, nil
		}),
	)

	callClaim := func(args map[string]any) (bool, string) {
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": "claim_or_race_gpu", "arguments": args},
		})
		resp, _ := svc.HandleJSONRPC(context.Background(), body)
		var out struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(resp, &out); err != nil {
			t.Fatalf("解析响应失败: %v body=%s", err, string(resp))
		}
		txt := ""
		if len(out.Result.Content) > 0 {
			txt = out.Result.Content[0].Text
		}
		return out.Result.IsError, txt
	}

	// 2. 超过 16 项（哪怕全为重复项）必须直接拒绝，不触发回调。
	tooMany := make([]string, 17)
	for i := range tooMany {
		tooMany[i] = "L4-24GB"
	}
	if isErr, _ := callClaim(map[string]any{"gpu_priority": tooMany}); !isErr {
		t.Fatal("gpu_priority 超过 16 项时必须拒绝")
	}

	// 3. 单项超过 64 字符必须拒绝，不触发回调。
	tooLong := strings.Repeat("G", 65)
	if isErr, _ := callClaim(map[string]any{"gpu_priority": []string{tooLong}}); !isErr {
		t.Fatal("gpu_priority 单项超过 64 字符时必须拒绝")
	}
	if calls.Load() != 0 {
		t.Fatalf("超限请求不应触发 claimGPU 回调，实际触发 %d 次", calls.Load())
	}

	// 4. 合法范围内包含大小写重复项时，应保留顺序并大小写无关去重。
	isErr, txt := callClaim(map[string]any{
		"gpu_priority": []string{" G4-Blackwell-96GB ", "l4-24gb", "g4-blackwell-96gb", "L4-24GB", "T4-16GB"},
	})
	if isErr {
		t.Fatalf("合法 gpu_priority 调用失败: %s", txt)
	}
	want := []string{"G4-Blackwell-96GB", "l4-24gb", "T4-16GB"}
	if !slices.Equal(gotPriority, want) {
		t.Fatalf("gpu_priority 未按预期去重保序: got=%v want=%v", gotPriority, want)
	}
}

// TestWave2AP2AnonAuthInflightConcurrencyCap 验证 P2-3：
// 单来源地址突发高并发伪造密钥探测时，必须受在途并发查库槽位与剩余配额双重限制，
// 绝不允许在首批查库完成前放任数十上百个并发请求同时穿透到数据库校验回调，且完成后合法请求不受槽位泄漏影响。
func TestWave2AP2AnonAuthInflightConcurrencyCap(t *testing.T) {
	const (
		limitPerIP    = 20
		burstRequests = 40
		validKey      = "sk-nexus-fake-wave2a-good-key"
	)

	var activeInflight atomic.Int32
	var maxObservedInflight atomic.Int32
	var invalidVerifierCalls atomic.Int32
	gate := make(chan struct{})
	firstEntered := make(chan struct{}, burstRequests)

	verifier := func(_ context.Context, rawKey string) (string, bool, int, error) {
		if rawKey == validKey {
			return "key-wave2a-good", true, http.StatusOK, nil
		}
		invalidVerifierCalls.Add(1)
		cur := activeInflight.Add(1)
		for {
			prev := maxObservedInflight.Load()
			if cur <= prev || maxObservedInflight.CompareAndSwap(prev, cur) {
				break
			}
		}
		select {
		case firstEntered <- struct{}{}:
		default:
		}
		<-gate
		activeInflight.Add(-1)
		return "", false, http.StatusUnauthorized, errors.New("网关接口密钥无效")
	}

	svc := mcp.NewService(
		nil,
		mcp.WithAnonAuthRateLimit(limitPerIP),
		mcp.WithScopedKeyVerifier(verifier),
	)
	r := chi.NewRouter()
	mcp.MountMCP(r, svc)

	var wg sync.WaitGroup
	var got429 atomic.Int32
	var got401 atomic.Int32

	for i := 0; i < burstRequests; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			req.RemoteAddr = "198.51.100.200:52000"
			req.Header.Set("Authorization", "Bearer sk-nexus-fake-concurrent-probe")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			switch rec.Code {
			case http.StatusTooManyRequests:
				got429.Add(1)
			case http.StatusUnauthorized:
				got401.Add(1)
			}
		}()
	}

	// 等待首批并发进入查库槽位，稍等片刻让其余并发撞击限流器后再统一放行。
	select {
	case <-firstEntered:
	case <-time.After(2 * time.Second):
		close(gate)
		t.Fatal("等待并发探针进入 verifier 超时")
	}
	time.Sleep(50 * time.Millisecond)
	close(gate)
	wg.Wait()

	if maxObserved := maxObservedInflight.Load(); maxObserved > 8 {
		t.Fatalf("单来源突发并发穿透了在途并发查库槽位上限（期望 <=8，实际同时进入查库 %d）", maxObserved)
	}
	if called := invalidVerifierCalls.Load(); called > limitPerIP {
		t.Fatalf("突发并发击穿每窗口前置限流配额（期望 <=%d，实际查库 %d 次）", limitPerIP, called)
	}
	if got429.Load() == 0 {
		t.Fatalf("突发 40 并发无效探测未触发任何 429 前置拦截（401=%d 429=%d）", got401.Load(), got429.Load())
	}

	// 另取一个干净来源 IP 连续并发发起合法密钥请求，确认槽位正确释放、不误杀正常业务调用。
	for i := 0; i < 20; i++ {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"ping"}`))
		req.RemoteAddr = "192.0.2.210:53000"
		req.Header.Set("Authorization", "Bearer "+validKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("合法密钥第 %d 次请求被误限流：code=%d body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
}

// TestWave2AP2NilStoreAndNilServiceGuards 验证 P2-4：
// 1. 全部 6 个只读工具在 NewService(nil) 与空的 &db.Store{} 上调用均返回受控中文错误，绝不空指针崩溃；
// 2. MountMCP(r, nil) 挂载后访问 POST /mcp 与 GET /mcp 及空 *Service 调用 HandleJSONRPC 均不崩溃。
func TestWave2AP2NilStoreAndNilServiceGuards(t *testing.T) {
	readTools := []string{
		"pool_overview",
		"list_accounts",
		"list_nodes",
		"list_models",
		"list_recipes",
		"get_billing_summary",
	}

	for _, tc := range []struct {
		label string
		svc   *mcp.Service
	}{
		{"nil_store", mcp.NewService(nil)},
		{"empty_store_nil_reader", mcp.NewService(&db.Store{})},
	} {
		t.Run(tc.label, func(t *testing.T) {
			for _, toolName := range readTools {
				data, failed := callReadTool(t, tc.svc, toolName, `{}`)
				if !failed || data != nil {
					t.Errorf("%s 调用 %s 应返回 isError=true 且无崩溃，实际 failed=%v data=%v", tc.label, toolName, failed, data)
				}
			}
		})
	}

	// MountMCP 传入 nil 服务时不得 panic。
	r := chi.NewRouter()
	mcp.MountMCP(r, nil)

	recGet := httptest.NewRecorder()
	r.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	if recGet.Code != http.StatusOK && recGet.Code != http.StatusServiceUnavailable {
		t.Fatalf("MountMCP(nil) GET /mcp 响应异常: %d", recGet.Code)
	}

	recPost := httptest.NewRecorder()
	reqPost := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	reqPost.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(recPost, reqPost)
	if recPost.Code != http.StatusServiceUnavailable {
		t.Fatalf("MountMCP(nil) POST /mcp 应安全返回 503，实际 %d body=%s", recPost.Code, recPost.Body.String())
	}

	// 直接在 nil *Service 上调用 HandleJSONRPC 不得崩溃。
	var nilSvc *mcp.Service
	resp, isNotif := nilSvc.HandleJSONRPC(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if isNotif || !strings.Contains(string(resp), `"error"`) {
		t.Fatalf("nil Service.HandleJSONRPC 应返回受控错误，实际 isNotif=%v resp=%s", isNotif, string(resp))
	}
}

// TestWave2AP2JSONRPCIDTypeAndLengthValidation 验证 P2-5：
// 1. 拒绝布尔、数组、对象、超过 256 字节的字符串与超长数字作为 JSON-RPC id，统一返回 -32600 且 id:null，阻断反射绕过；
// 2. 合法的 null、整数/长整数、<=256 字节字符串仍正常回显。
func TestWave2AP2JSONRPCIDTypeAndLengthValidation(t *testing.T) {
	svc := mcp.NewService(nil)

	invalidIDs := []struct {
		desc string
		raw  string
	}{
		{"布尔真值", `true`},
		{"布尔假值", `false`},
		{"数组", `[1,2,3]`},
		{"对象", `{"nested":"bad"}`},
		{"257字节ASCII字符串", `"` + strings.Repeat("x", 257) + `"`},
		{"超大垃圾字符串反射载荷", `"` + strings.Repeat("Z", 100*1024) + `"`},
		{"超过256字节的超长数字", strings.Repeat("9", 300)},
	}

	for _, tc := range invalidIDs {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"ping"}`, tc.raw)
		resp, isNotif := svc.HandleJSONRPC(context.Background(), []byte(body))
		if isNotif {
			t.Fatalf("非法 id [%s] 不应被视为通知帧", tc.desc)
		}
		if len(resp) > 1024 {
			t.Fatalf("非法 id [%s] 响应体疑似被反射放大：len=%d", tc.desc, len(resp))
		}
		var out struct {
			ID    json.RawMessage `json:"id"`
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(resp, &out); err != nil || out.Error == nil || out.Error.Code != -32600 {
			t.Fatalf("非法 id [%s] 应按 -32600 拒绝，实际 resp=%s", tc.desc, string(resp))
		}
		if string(bytes.TrimSpace(out.ID)) != "null" {
			t.Fatalf("非法 id [%s] 拒绝响应必须回显 id:null，实际 id=%s", tc.desc, string(out.ID))
		}
	}

	// 合法边界值：256 字节字符串、null、长整数均应正常放行并准确回显。
	valid256 := `"` + strings.Repeat("a", 256) + `"`
	for _, idRaw := range []string{"null", "0", "9007199254740993", "-9007199254740993", valid256} {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"ping"}`, idRaw)
		resp, isNotif := svc.HandleJSONRPC(context.Background(), []byte(body))
		if isNotif {
			t.Fatalf("合法 id %s 不应被视为通知帧", idRaw)
		}
		var out struct {
			ID    json.RawMessage `json:"id"`
			Error any             `json:"error"`
		}
		if err := json.Unmarshal(resp, &out); err != nil || out.Error != nil || string(bytes.TrimSpace(out.ID)) != idRaw {
			t.Fatalf("合法 id %s 应成功响应并原样回显，实际 resp=%s", idRaw, string(resp))
		}
	}
}
