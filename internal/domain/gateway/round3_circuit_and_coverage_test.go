package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func openGatewayInternalTestStore(t *testing.T, name string) *db.Store {
	t.Helper()
	store, err := db.Open(context.Background(), filepath.Join(t.TempDir(), name), "")
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// TestCircuitBreakerConcurrentStressAndStateMachine 验证高并发读写熔断器状态时零竞争崩溃且状态机不变量恒成立。
func TestCircuitBreakerConcurrentStressAndStateMachine(t *testing.T) {
	ctx := context.Background()
	store := openGatewayInternalTestStore(t, "gw_circuit_stress.db")
	svc := NewService(store, WithDefaultMode(core.ModeLive))

	threshold := 2
	cooldown := 30
	if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{
		CircuitBreakerThreshold:       &threshold,
		CircuitBreakerCooldownSeconds: &cooldown,
	}); err != nil {
		t.Fatalf("初始化熔断测试配置失败: %v", err)
	}

	// 空节点编号安全边界
	if svc.IsCircuitOpen("") {
		t.Fatal("空节点编号不应判定为熔断")
	}
	svc.RecordNodeFailure(ctx, "", "空节点忽略")
	svc.RecordNodeSuccess("")

	nodeIDs := []string{"node-r3-1", "node-r3-2", "node-r3-3", "node-r3-4"}
	const (
		readers      = 12
		failWriters  = 6
		okWriters    = 4
		resetWriters = 2
		iterations   = 400
	)

	startCh := make(chan struct{})
	var wg sync.WaitGroup

	// 并发高频读：IsCircuitOpen + OpenCircuitNodes
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-startCh
			for i := 0; i < iterations; i++ {
				nid := nodeIDs[(id+i)%len(nodeIDs)]
				_ = svc.IsCircuitOpen(nid)
				if i%25 == 0 {
					openList := svc.OpenCircuitNodes()
					for _, openID := range openList {
						if strings.TrimSpace(openID) == "" {
							t.Errorf("熔断列表出现空节点编号")
							return
						}
					}
				}
			}
		}(r)
	}

	// 并发高频故障写入：RecordNodeFailure
	for w := 0; w < failWriters; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-startCh
			for i := 0; i < iterations; i++ {
				nid := nodeIDs[(id+i)%len(nodeIDs)]
				svc.RecordNodeFailure(ctx, nid, fmt.Sprintf("并发超时 #%d", i))
			}
		}(w)
	}

	// 并发高频成功恢复：RecordNodeSuccess
	for w := 0; w < okWriters; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-startCh
			for i := 0; i < iterations; i++ {
				nid := nodeIDs[(id+i)%len(nodeIDs)]
				svc.RecordNodeSuccess(nid)
			}
		}(w)
	}

	// 并发单点与全池复位：ResetCircuitBreakers
	for w := 0; w < resetWriters; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-startCh
			for i := 0; i < iterations/2; i++ {
				if i%3 == 0 {
					_, _ = svc.ResetCircuitBreakers("")
				} else {
					_, _ = svc.ResetCircuitBreakers(nodeIDs[(id+i)%len(nodeIDs)])
				}
			}
		}(w)
	}

	close(startCh)
	wg.Wait()

	// 压测后复位并核验确定性状态机流转
	_, rem := svc.ResetCircuitBreakers("")
	if len(rem) != 0 {
		t.Fatalf("全池复位后仍残留熔断节点: %v", rem)
	}
	svc.RecordNodeFailure(ctx, "node-r3-1", "第 1 次失败未达阈值")
	if svc.IsCircuitOpen("node-r3-1") {
		t.Fatal("未达阈值 2 不应提前触发熔断")
	}
	svc.RecordNodeFailure(ctx, "node-r3-1", "第 2 次失败达到阈值")
	if !svc.IsCircuitOpen("node-r3-1") {
		t.Fatal("达到阈值 2 后必须立即进入熔断态")
	}
	svc.RecordNodeSuccess("node-r3-1")
	if svc.IsCircuitOpen("node-r3-1") {
		t.Fatal("上游成功响应后必须立即解除节点熔断")
	}
}

// TestIsCircuitOpenNoUnlockedStructFieldRead 用语法树守卫验证 IsCircuitOpen 严禁在 RUnlock 之后锁外读取共享状态字段。
func TestIsCircuitOpenNoUnlockedStructFieldRead(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "routing.go", nil, 0)
	if err != nil {
		t.Fatalf("解析 routing.go 失败: %v", err)
	}

	var fn *ast.FuncDecl
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if ok && fd.Name != nil && fd.Name.Name == "IsCircuitOpen" {
			fn = fd
			break
		}
	}
	if fn == nil || fn.Body == nil {
		t.Fatal("未在 routing.go 中找到 IsCircuitOpen 函数声明")
	}

	// 检查是否存在 defer s.circuitMu.RUnlock()；若无，则必须保证首次显式 RUnlock 之后不再出现 st.openUntil / st.* 读取
	hasDeferRUnlock := false
	var firstExplicitRUnlockPos token.Pos
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.DeferStmt:
			if sel, ok := node.Call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "RUnlock" {
				hasDeferRUnlock = true
			}
		case *ast.CallExpr:
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "RUnlock" {
				if firstExplicitRUnlockPos == token.NoPos || node.Pos() < firstExplicitRUnlockPos {
					firstExplicitRUnlockPos = node.Pos()
				}
			}
		}
		return true
	})

	if hasDeferRUnlock {
		return
	}
	if firstExplicitRUnlockPos == token.NoPos {
		t.Fatal("IsCircuitOpen 未检测到 circuitMu.RUnlock 调用，存在持锁泄漏或无锁读隐患")
	}

	// 定位最后一次 RUnlock 之后的全部语句，若出现 st.<field> 访问则直接判为锁外竞态报红
	var unlockEnd token.Pos
	for _, stmt := range fn.Body.List {
		es, ok := stmt.(*ast.ExprStmt)
		if !ok {
			continue
		}
		call, ok := es.X.(*ast.CallExpr)
		if !ok {
			continue
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "RUnlock" {
			if stmt.End() > unlockEnd {
				unlockEnd = stmt.End()
			}
		}
	}
	if unlockEnd == token.NoPos {
		t.Fatal("IsCircuitOpen 顶层未找到显式 RUnlock 语句")
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Pos() <= unlockEnd {
			return true
		}
		if ident, ok := sel.X.(*ast.Ident); ok && ident.Name == "st" {
			pos := fset.Position(sel.Pos())
			t.Errorf("IsCircuitOpen 在 RUnlock 之后（%s:%d）仍锁外读取共享指针字段 st.%s，存在数据竞争风险",
				pos.Filename, pos.Line, sel.Sel.Name)
		}
		return true
	})
}

// TestInvalidateConfigCacheAndUpstreamTimeout 验证配置微缓存失效回源以及 upstreamTimeout 默认回退与动态生效。
func TestInvalidateConfigCacheAndUpstreamTimeout(t *testing.T) {
	ctx := context.Background()
	store := openGatewayInternalTestStore(t, "gw_cfg_cache_timeout.db")
	svc := NewService(store, WithDefaultMode(core.ModeLive))

	// 初始空库应回退默认超时 300 秒
	if got := svc.upstreamTimeout(ctx); got != DefaultTimeoutSeconds {
		t.Fatalf("默认上游超时应为 %d 秒，实际 %d 秒", DefaultTimeoutSeconds, got)
	}

	// 写入配置后立即命中缓存
	customTimeout := 120
	if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{TimeoutSeconds: &customTimeout}); err != nil {
		t.Fatalf("更新网关超时配置失败: %v", err)
	}
	if got := svc.upstreamTimeout(ctx); got != 120 {
		t.Fatalf("更新后 upstreamTimeout 应返回 120 秒，实际 %d 秒", got)
	}

	// 绕过服务层直接改库：未失效缓存前仍读旧缓存 120；调用 InvalidateConfigCache 后必须立即回源读到 245
	if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_config SET timeout_seconds = 245 WHERE id = 1`); err != nil {
		t.Fatalf("直改数据库配置失败: %v", err)
	}
	if got := svc.upstreamTimeout(ctx); got != 120 {
		t.Fatalf("缓存有效期内应仍命中 120 秒，实际 %d 秒", got)
	}
	svc.InvalidateConfigCache()
	if got := svc.upstreamTimeout(ctx); got != 245 {
		t.Fatalf("调用 InvalidateConfigCache 后必须回源读到最新 245 秒，实际 %d 秒", got)
	}

	// 若库中被写入非法 <=0 超时，清空缓存后应自动兜底回退默认超时
	if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_config SET timeout_seconds = 0 WHERE id = 1`); err != nil {
		t.Fatalf("写入零超时测试数据失败: %v", err)
	}
	svc.InvalidateConfigCache()
	if got := svc.upstreamTimeout(ctx); got != DefaultTimeoutSeconds {
		t.Fatalf("非法零超时应回退默认值 %d 秒，实际 %d 秒", DefaultTimeoutSeconds, got)
	}
}

// TestGatewayServiceOptionsWiring 验证 WithHTTPClient、WithEndpointResolver 与 WithDeploymentEndpointResolver 注入及解析优先级。
func TestGatewayServiceOptionsWiring(t *testing.T) {
	ctx := context.Background()
	store := openGatewayInternalTestStore(t, "gw_opts.db")

	customClient := &http.Client{Timeout: 42 * time.Second}
	nodeCalled := 0
	depCalled := 0

	svc := NewService(
		store,
		WithHTTPClient(nil), // 传 nil 不应清空默认客户端
		WithHTTPClient(customClient),
		WithEndpointResolver(func(_ context.Context, nodeID, endpointURL, protocol string) (string, error) {
			nodeCalled++
			return "http://127.0.0.1:19001/" + nodeID, nil
		}),
		WithDeploymentEndpointResolver(func(_ context.Context, depID, nodeID, endpointURL, protocol string) (string, error) {
			depCalled++
			return "http://127.0.0.1:19002/" + depID + "/" + nodeID, nil
		}),
	)

	if svc.httpClient == customClient || svc.httpClient.Timeout != customClient.Timeout || svc.httpClient.CheckRedirect == nil || customClient.CheckRedirect != nil {
		t.Fatal("WithHTTPClient 未将自定义客户端注入到 Service")
	}

	// 同时配置两个解析器时，优先命中部署级解析器
	ep, err := svc.resolveEndpoint(ctx, RouteTarget{DeploymentID: "dep-opt-1", NodeID: "node-opt-1", EndpointURL: "http://fallback.invalid", GatewayProtocol: "openai-chat"})
	if err != nil {
		t.Fatalf("部署级端点解析失败: %v", err)
	}
	if ep != "http://127.0.0.1:19002/dep-opt-1/node-opt-1" || depCalled != 1 || nodeCalled != 0 {
		t.Fatalf("端点解析优先级异常: ep=%s depCalled=%d nodeCalled=%d", ep, depCalled, nodeCalled)
	}

	// 仅配置节点级解析器时，回落到 WithEndpointResolver
	svcNodeOnly := NewService(
		store,
		WithEndpointResolver(func(_ context.Context, nodeID, endpointURL, protocol string) (string, error) {
			return "http://127.0.0.1:19003/" + nodeID + "/", nil
		}),
	)
	ep2, err := svcNodeOnly.resolveEndpoint(ctx, RouteTarget{DeploymentID: "dep-opt-2", NodeID: "node-opt-2", GatewayProtocol: "openai-chat"})
	if err != nil {
		t.Fatalf("节点级端点解析失败: %v", err)
	}
	if ep2 != "http://127.0.0.1:19003/node-opt-2" {
		t.Fatalf("节点级端点解析未去尾斜杠或值异常: %s", ep2)
	}
}

// TestServeSimulationChatUnaryAndStream 端到端验证演练态 /v1/chat/completions 同步与流式 SSE 响应、思考字段镜像与日志留痕。
func TestServeSimulationChatUnaryAndStream(t *testing.T) {
	ctx := context.Background()
	store := openGatewayInternalTestStore(t, "gw_sim_chat.db")
	now := core.UTCNowISO()

	if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO pool_nodes (
	id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
	gpu_util_percent, cu_per_hour, status, mode, verified_stopped, endpoint_url,
	last_heartbeat_at, created_at, updated_at
) VALUES (
	'node-sim-chat', '演练对话卡', 'colab', 'L4-24GB', 24, 6, 195, 20,
	15, 1.9, 'running', 'simulation', 0, 'http://127.0.0.1:8000', ?, ?, ?
)`, now, now, now); err != nil {
		t.Fatalf("写入演练节点失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status, params_json,
	access_url, logs_json, model_name, gateway_base_url, gateway_endpoint_url,
	gateway_protocol, runtime_tuning_json, mode, created_at
) VALUES (
	'dep-sim-chat', 'model-qwen3-8b', 'Qwen3-8B', 'node-sim-chat', '演练对话卡', 'running',
	'{"port":8000}', 'http://127.0.0.1:8000', '[]', 'Qwen/Qwen3-8B',
	'http://127.0.0.1/v1', 'http://127.0.0.1/v1/chat/completions', 'openai-chat', '{}', 'simulation', ?
)`, now); err != nil {
		t.Fatalf("写入演练部署失败: %v", err)
	}

	svc := NewService(store, WithDefaultMode(core.ModeSimulation))
	keyOut, err := svc.CreateKey(ctx, GatewayKeyCreateInput{Name: "演练对话密钥", Scopes: []string{"chat"}})
	if err != nil {
		t.Fatalf("签发网关密钥失败: %v", err)
	}

	router := chi.NewRouter()
	MountV1Routes(router, svc)

	// 1. 同步非流式演练对话
	unaryBody := []byte(`{"model":"Qwen/Qwen3-8B","messages":[{"role":"user","content":"你好，请确认演练链路"}],"stream":false}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(unaryBody))
	req.Header.Set("Authorization", "Bearer "+keyOut.RawKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("演练同步对话状态码应为 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Nexus-Mode") != string(core.ModeSimulation) || rec.Header().Get("X-Nexus-Node-Id") != "node-sim-chat" {
		t.Fatalf("演练同步对话响应头缺失或错误: mode=%q node=%q", rec.Header().Get("X-Nexus-Mode"), rec.Header().Get("X-Nexus-Node-Id"))
	}
	var unaryResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &unaryResp); err != nil {
		t.Fatalf("解析演练同步对话响应失败: %v", err)
	}
	choices, _ := unaryResp["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("演练同步对话 choices 数量异常: %+v", unaryResp)
	}
	msg, _ := choices[0].(map[string]any)["message"].(map[string]any)
	if strings.TrimSpace(fmt.Sprint(msg["reasoning_content"])) == "" || !strings.Contains(fmt.Sprint(msg["content"]), "Qwen/Qwen3-8B") {
		t.Fatalf("演练同步对话思考字段镜像或回显内容异常: %+v", msg)
	}

	// 2. 流式 SSE 演练对话
	streamBody := []byte(`{"model":"Qwen/Qwen3-8B","messages":[{"role":"user","content":"流式测试"}],"stream":true}`)
	reqS := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(streamBody))
	reqS.Header.Set("Authorization", "Bearer "+keyOut.RawKey)
	reqS.Header.Set("Content-Type", "application/json")
	recS := httptest.NewRecorder()
	router.ServeHTTP(recS, reqS)

	if recS.Code != http.StatusOK {
		t.Fatalf("演练流式对话状态码应为 200，实际 %d: %s", recS.Code, recS.Body.String())
	}
	sseBody := recS.Body.String()
	if !strings.Contains(sseBody, `"reasoning_content"`) || !strings.Contains(sseBody, "data: [DONE]") {
		t.Fatalf("演练流式 SSE 缺少思考镜像或结束帧: %s", sseBody)
	}

	// 3. 验证两条演练请求均已记入网关日志
	logs, err := svc.ListRequests(ctx, 10)
	if err != nil || len(logs) < 2 {
		t.Fatalf("演练对话请求日志未正确入库: err=%v len=%d", err, len(logs))
	}
}
