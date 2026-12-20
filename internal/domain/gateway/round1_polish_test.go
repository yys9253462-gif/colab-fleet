package gateway_test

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

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func seedGatewayTestNodeAndDeployment(t *testing.T, store *db.Store, nodeID, endpointURL, modelName, protocol string) {
	t.Helper()
	now := core.UTCNowISO()
	if _, err := store.SQL.Exec(`INSERT INTO pool_nodes (
		id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
		gpu_util_percent, cu_per_hour, status, mode, verified_stopped, endpoint_url, last_heartbeat_at, created_at, updated_at
	) VALUES (?, ?, 'colab', 'G4-Blackwell-96GB', 96, 10, 195, 20, 10, 12.35, 'running', 'live', 0, ?, ?, ?, ?)`,
		nodeID, "节点-"+nodeID, endpointURL, now, now, now); err != nil {
		t.Fatalf("插入节点失败: %v", err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO recipe_deployments (
		id, recipe_id, recipe_name, node_id, node_name, status, access_url, model_name,
		gateway_base_url, gateway_endpoint_url, gateway_protocol, mode, created_at
	) VALUES (?, 'r-test', '测试模型', ?, ?, 'running', ?, ?, ?, ?, ?, 'live', ?)`,
		"dep-"+nodeID, nodeID, "节点-"+nodeID, endpointURL, modelName, endpointURL, endpointURL, protocol, now); err != nil {
		t.Fatalf("插入部署失败: %v", err)
	}
}

func TestStreamLongThinkingOutlivesTotalTimeoutAndIdleTimeoutCutsHang(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_stream_timeout.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	// 1. 慢吐字但持续出字的长思考上游：每 35ms 吐 1 帧，共 10 帧总耗时 ~350ms（远超 150ms 超时值）
	longThinkUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 10; i++ {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(35 * time.Millisecond):
			}
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"cmpl-long\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"步%d\"}}]}\n\n", i)
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = w.Write([]byte("data: {\"id\":\"cmpl-long\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"完成\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer longThinkUp.Close()

	// 2. 真正僵死上游：吐完第 1 帧后卡死 500ms（超出 120ms 逐帧空闲超时）
	hangUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"cmpl-hang\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"开头\"}}]}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	defer hangUp.Close()

	seedGatewayTestNodeAndDeployment(t, store, "n-long", longThinkUp.URL, "org/DeepThink-32B", "openai-chat")
	seedGatewayTestNodeAndDeployment(t, store, "n-hang", hangUp.URL, "org/HangModel-7B", "openai-chat")

	svc := gateway.NewService(
		store,
		gateway.WithDefaultMode(core.ModeLive),
		gateway.WithStreamHeaderTimeout(150*time.Millisecond),
		gateway.WithStreamIdleTimeout(150*time.Millisecond),
	)
	keyRes, err := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "流式测试钥匙", Scopes: []string{"chat", "messages"}})
	if err != nil {
		t.Fatalf("创建钥匙失败: %v", err)
	}
	r := chi.NewRouter()
	gateway.MountV1Routes(r, svc)

	// 正向 1：OpenAI 流式长思考持续 ~350ms（超过 150ms 阈值两倍多），只要不断吐字绝不中断且绝不熔断节点
	reqOAI := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"org/DeepThink-32B","stream":true,"messages":[{"role":"user","content":"长思考"}]}`))
	reqOAI.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	recOAI := httptest.NewRecorder()
	r.ServeHTTP(recOAI, reqOAI)
	if recOAI.Code != http.StatusOK || !strings.Contains(recOAI.Body.String(), "步9") || !strings.Contains(recOAI.Body.String(), "[DONE]") {
		t.Fatalf("OpenAI 长思考流不应因总时长超过单帧空闲超时被硬杀: code=%d body=%s", recOAI.Code, recOAI.Body.String())
	}
	if svc.IsCircuitOpen("n-long") {
		t.Fatal("长思考正常完成后绝不应熔断健康节点")
	}

	// 正向 2：Anthropic 流式长思考同样持续 ~350ms 顺利输出至 message_stop
	reqAnth := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"org/DeepThink-32B","stream":true,"max_tokens":128,"messages":[{"role":"user","content":"长思考"}]}`))
	reqAnth.Header.Set("x-api-key", keyRes.RawKey)
	recAnth := httptest.NewRecorder()
	r.ServeHTTP(recAnth, reqAnth)
	if recAnth.Code != http.StatusOK || !strings.Contains(recAnth.Body.String(), "步9") || !strings.Contains(recAnth.Body.String(), "message_stop") {
		t.Fatalf("Anthropic 长思考流不应被总时长误杀: code=%d body=%s", recAnth.Code, recAnth.Body.String())
	}

	// 反向：真正僵死上游在 ~150ms 空闲超时后立即中止并记录 504，不拖满 500ms；
	// 默认熔断阈值为 3，单次 504 计入失败计数但不立即熔断，达阈值（第 3 次）后必须正确打开熔断防止坏节点成为流式黑洞。
	t0 := time.Now()
	reqHang := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"org/HangModel-7B","stream":true,"messages":[{"role":"user","content":"hang"}]}`))
	reqHang.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	recHang := httptest.NewRecorder()
	r.ServeHTTP(recHang, reqHang)
	elapsed := time.Since(t0)
	if elapsed > 400*time.Millisecond {
		t.Fatalf("逐帧空闲看门狗未在 150ms 及时中止僵死流，实际耗时 %v", elapsed)
	}
	if !strings.Contains(recHang.Body.String(), "stream_idle_timeout") {
		t.Fatalf("僵死流应写出 stream_idle_timeout 错误帧，实际 %s", recHang.Body.String())
	}
	if svc.IsCircuitOpen("n-hang") {
		t.Fatal("默认熔断阈值 3 下，首次流中空闲超时不应提前误熔断")
	}
	var lastStatus int
	_ = store.SQL.QueryRow(`SELECT status_code FROM gateway_requests WHERE model = 'org/HangModel-7B' ORDER BY rowid DESC LIMIT 1`).Scan(&lastStatus)
	if lastStatus != http.StatusGatewayTimeout {
		t.Fatalf("僵死流空闲超时应记录 504，实际 %d", lastStatus)
	}

	// 第 2 次通过 Anthropic 流式路径验证同样及时中止、写出 stream_idle_timeout 错误码并记录 504；
	// 第 3 次达到阈值后必须真实触发熔断。
	reqHangAnth := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"org/HangModel-7B","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hang"}]}`))
	reqHangAnth.Header.Set("x-api-key", keyRes.RawKey)
	recHangAnth := httptest.NewRecorder()
	r.ServeHTTP(recHangAnth, reqHangAnth)
	if !strings.Contains(recHangAnth.Body.String(), `"code":"stream_idle_timeout"`) {
		t.Fatalf("Anthropic 僵死流应写出 stream_idle_timeout 错误码，实际 %s", recHangAnth.Body.String())
	}
	reqHang3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"org/HangModel-7B","stream":true,"messages":[{"role":"user","content":"hang"}]}`))
	reqHang3.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	recHang3 := httptest.NewRecorder()
	r.ServeHTTP(recHang3, reqHang3)
	if !svc.IsCircuitOpen("n-hang") {
		t.Fatal("连续 3 次流中 504 空闲超时达阈值后必须触发节点熔断")
	}
}

func TestVideoTimeoutFloor600AndHigherConfigLimit3600(t *testing.T) {
	if got := gateway.EffectiveUpstreamTimeout(300, "video"); got != 600*time.Second {
		t.Fatalf("300s 配置下视频超时底线必须为 600s，实际 %v", got)
	}
	if got := gateway.EffectiveUpstreamTimeout(60, "video"); got != 600*time.Second {
		t.Fatalf("60s 配置下视频超时底线必须为 600s，实际 %v", got)
	}
	if got := gateway.EffectiveUpstreamTimeout(900, "video"); got != 900*time.Second {
		t.Fatalf("更高配置 900s 下视频超时应采用 900s，实际 %v", got)
	}
	if got := gateway.EffectiveUpstreamTimeout(300, "image"); got != 600*time.Second {
		t.Fatalf("300s 配置下生图超时底线必须为 600s，实际 %v", got)
	}
	if got := gateway.EffectiveUpstreamTimeout(60, "image"); got != 600*time.Second {
		t.Fatalf("60s 配置下生图超时底线必须为 600s，实际 %v", got)
	}
	if got := gateway.EffectiveUpstreamTimeout(900, "image"); got != 900*time.Second {
		t.Fatalf("更高配置 900s 下生图超时应采用 900s，实际 %v", got)
	}
	if got := gateway.EffectiveUpstreamTimeout(300, "chat"); got != 300*time.Second {
		t.Fatalf("对话模态保持 300s 配置，实际 %v", got)
	}

	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_vid_cfg.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))
	cfg0, err := svc.GetConfig(ctx)
	if err != nil || cfg0.VideoMinTimeoutSeconds != 600 {
		t.Fatalf("默认配置应声明 VideoMinTimeoutSeconds=600，实际 cfg=%+v err=%v", cfg0, err)
	}
	high := 2400
	cfgHigh, err := svc.UpdateConfig(ctx, gateway.GatewayConfigPatchInput{TimeoutSeconds: &high})
	if err != nil || cfgHigh.TimeoutSeconds != 2400 || cfgHigh.VideoMinTimeoutSeconds != 2400 {
		t.Fatalf("应支持将超时上限配置至 2400s（最高 3600s），实际 cfg=%+v err=%v", cfgHigh, err)
	}
	tooHigh := 3601
	if _, err := svc.UpdateConfig(ctx, gateway.GatewayConfigPatchInput{TimeoutSeconds: &tooHigh}); err == nil {
		t.Fatal("超出 3600s 上限的配置应返回错误")
	}
}

func TestUpstream4xxPassthroughNo502AndNoCircuitTrip(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_4xx.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		msgs, _ := req["messages"].([]any)
		prompt := ""
		if len(msgs) > 0 {
			if m, ok := msgs[0].(map[string]any); ok {
				prompt, _ = m["content"].(string)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch prompt {
		case "ctx-400":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"This model's maximum context length is 16384 tokens. However, you requested 24000 tokens.","type":"invalid_request_error"}}`))
		case "alias-404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"The model alias does not exist"}}`))
		case "param-422":
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"detail":"temperature must be <= 2.0"}`))
		case "embedded-400":
			// 某些兼容引擎在 HTTP 200 JSON 中内嵌 400 客户端错
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"error":{"code":400,"type":"exceed_context_size_error","message":"request exceeds context size"}}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
		}
	}))
	defer up.Close()

	seedGatewayTestNodeAndDeployment(t, store, "n-4xx", up.URL, "Qwen/Qwen3-14B", "openai-chat")
	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))
	keyRes, _ := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "4xx透传测试钥匙", Scopes: []string{"chat", "messages"}})
	r := chi.NewRouter()
	gateway.MountV1Routes(r, svc)

	cases := []struct {
		prompt     string
		wantStatus int
		wantSubstr string
	}{
		{"ctx-400", http.StatusBadRequest, "上下文上限"},
		{"alias-404", http.StatusNotFound, "未找到目标模型"},
		{"param-422", http.StatusUnprocessableEntity, "temperature must be <= 2.0"},
		{"embedded-400", http.StatusBadRequest, "上下文上限"},
	}

	for _, tc := range cases {
		// 连续触发 2 次（合计 8 次，远超熔断阈值 3），验证始终精确透传 4xx 且节点零熔断
		for rep := 0; rep < 2; rep++ {
			body := fmt.Sprintf(`{"model":"Qwen/Qwen3-14B","stream":false,"messages":[{"role":"user","content":%q}]}`, tc.prompt)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(body))
			req.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("场景 %s 应透传原 %d 而非包装 502，实际 %d body=%s", tc.prompt, tc.wantStatus, rec.Code, rec.Body.String())
			}
			var errEnv struct {
				Error struct {
					Message string `json:"message"`
					Type    string `json:"type"`
					Code    string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &errEnv); err != nil {
				t.Fatalf("场景 %s 响应非合法 JSON: %v body=%s", tc.prompt, err, rec.Body.String())
			}
			if errEnv.Error.Type != "invalid_request_error" || !strings.Contains(errEnv.Error.Message, tc.wantSubstr) {
				t.Fatalf("场景 %s 错误类型或中文诊断不符预期: got=%+v wantSubstr=%q", tc.prompt, errEnv.Error, tc.wantSubstr)
			}
		}
	}

	if svc.IsCircuitOpen("n-4xx") {
		t.Fatal("连续上游 4xx 客户端错误绝不应触发健康节点熔断")
	}
	var bad502Count int
	_ = store.SQL.QueryRow(`SELECT COUNT(*) FROM gateway_requests WHERE status_code = 502`).Scan(&bad502Count)
	if bad502Count != 0 {
		t.Fatalf("上游 4xx 错误被错误记录为 502（%d 条）", bad502Count)
	}
}

func TestHotPathLastUsedThrottleConfigLatencyCacheAndRPMEviction(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_hotpath.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	svc := gateway.NewService(
		store,
		gateway.WithDefaultMode(core.ModeLive),
		gateway.WithLastUsedWriteInterval(60*time.Second),
	)
	keyRes, err := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "节流缓存测试钥匙", Scopes: []string{"chat"}, RateLimitRPM: 100})
	if err != nil {
		t.Fatalf("创建钥匙失败: %v", err)
	}

	// 1. 验证 last_used_at 60s 写库节流
	if _, err := svc.VerifyGatewayKey(ctx, keyRes.RawKey, "chat"); err != nil {
		t.Fatalf("首次鉴权失败: %v", err)
	}
	const sentinel = "2020-01-01T00:00:00Z"
	if _, err := store.SQL.Exec(`UPDATE gateway_keys SET last_used_at = ? WHERE id = ?`, sentinel, keyRes.Key.ID); err != nil {
		t.Fatalf("写入哨兵时间失败: %v", err)
	}
	for i := 0; i < 8; i++ {
		if _, err := svc.VerifyGatewayKey(ctx, keyRes.RawKey, "chat"); err != nil {
			t.Fatalf("第 %d 次高频鉴权失败: %v", i+2, err)
		}
	}
	var dbLastUsed string
	_ = store.SQL.QueryRow(`SELECT COALESCE(last_used_at, '') FROM gateway_keys WHERE id = ?`, keyRes.Key.ID).Scan(&dbLastUsed)
	if dbLastUsed != sentinel {
		t.Fatalf("60s 节流窗口内不应重复写库覆盖 last_used_at，实际已变为 %q", dbLastUsed)
	}

	// 2. 验证 rpmWindows 过期桶驱逐止漏
	if svc.RPMWindowCountForTest() != 1 {
		t.Fatalf("校验后内存中应有 1 个限流桶，实际 %d", svc.RPMWindowCountForTest())
	}
	if evicted := svc.SweepExpiredRPMWindows(time.Now().Add(2 * time.Minute)); evicted != 1 || svc.RPMWindowCountForTest() != 0 {
		t.Fatalf("超过 1 分钟窗口后应自动驱逐闲置限流桶，evicted=%d remain=%d", evicted, svc.RPMWindowCountForTest())
	}

	// 3. 验证 GetConfig 15s 微缓存及 UpdateConfig 立即刷新
	cfg1, err := svc.GetConfig(ctx)
	if err != nil {
		t.Fatalf("读取初始配置失败: %v", err)
	}
	_, _ = store.SQL.Exec(`INSERT INTO gateway_config (id, routing_strategy, circuit_breaker_threshold, circuit_breaker_cooldown_seconds, max_retries, timeout_seconds, updated_at)
		VALUES (1, 'failover', 9, 99, 5, 777, '2026-12-09T00:00:00Z')
		ON CONFLICT(id) DO UPDATE SET timeout_seconds = 777`)
	cfgCached, _ := svc.GetConfig(ctx)
	if cfgCached.TimeoutSeconds != cfg1.TimeoutSeconds {
		t.Fatalf("15s 配置微缓存未命中，绕过缓存读取到 %d", cfgCached.TimeoutSeconds)
	}
	wantSec := 450
	if _, err := svc.UpdateConfig(ctx, gateway.GatewayConfigPatchInput{TimeoutSeconds: &wantSec}); err != nil {
		t.Fatalf("更新配置失败: %v", err)
	}
	cfgAfterUpdate, _ := svc.GetConfig(ctx)
	if cfgAfterUpdate.TimeoutSeconds != 450 {
		t.Fatalf("UpdateConfig 后配置缓存未即刻刷新，实际 %d", cfgAfterUpdate.TimeoutSeconds)
	}

	// 4. 验证节点平均延迟 20s 短时缓存与手工失效（显式切至 lowest_latency 策略以独立验证延迟微缓存）
	latStrategy := "lowest_latency"
	if _, err := svc.UpdateConfig(ctx, gateway.GatewayConfigPatchInput{RoutingStrategy: &latStrategy}); err != nil {
		t.Fatalf("切换 lowest_latency 策略失败: %v", err)
	}
	seedGatewayTestNodeAndDeployment(t, store, "n-lat-a", "http://127.0.0.1:9001", "org/CacheModel", "openai-chat")
	seedGatewayTestNodeAndDeployment(t, store, "n-lat-b", "http://127.0.0.1:9002", "org/CacheModel", "openai-chat")
	now := core.UTCNowISO()
	_, _ = store.SQL.Exec(`INSERT INTO gateway_requests (id, protocol, model, node_id, routing_strategy, status_code, latency_ms, mode, created_at)
		VALUES ('l-a', 'openai-chat', 'org/CacheModel', 'n-lat-a', 'lowest_latency', 200, 50, 'live', ?),
		       ('l-b', 'openai-chat', 'org/CacheModel', 'n-lat-b', 'lowest_latency', 200, 500, 'live', ?)`, now, now)
	targets1, _, err := svc.ResolveModelTargets(ctx, "org/CacheModel", "chat")
	if err != nil || len(targets1) != 2 || targets1[0].NodeID != "n-lat-a" {
		t.Fatalf("首次路由应选低延迟节点 n-lat-a，实际 err=%v targets=%+v", err, targets1)
	}
	// 改库让 n-lat-b 更低，验证 20s 内命中缓存保持 n-lat-a，InvalidateLatencyCache 后切为 n-lat-b
	_, _ = store.SQL.Exec(`UPDATE gateway_requests SET latency_ms = 5000 WHERE id = 'l-a'; UPDATE gateway_requests SET latency_ms = 10 WHERE id = 'l-b'`)
	targets2, _, _ := svc.ResolveModelTargets(ctx, "org/CacheModel", "chat")
	if targets2[0].NodeID != "n-lat-a" {
		t.Fatalf("20s 延迟微缓存未命中，意外提前重扫全表切到了 %s", targets2[0].NodeID)
	}
	svc.InvalidateLatencyCache()
	targets3, _, _ := svc.ResolveModelTargets(ctx, "org/CacheModel", "chat")
	if targets3[0].NodeID != "n-lat-b" {
		t.Fatalf("失效延迟缓存后应立即反映新延迟选中 n-lat-b，实际 %s", targets3[0].NodeID)
	}
}
