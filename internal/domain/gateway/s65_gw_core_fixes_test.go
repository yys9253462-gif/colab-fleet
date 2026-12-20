package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestS65_P0_05_SchemaRefExpansionByteBudget(t *testing.T) {
	t.Run("单工具局部引用展开受严格字节预算限制且防转义放大", func(t *testing.T) {
		leaf := strings.Repeat(`"`, 8192) // 带引号字符串在 JSON 序列化时每个字符会翻倍为 2 字节
		props := make(map[string]any, 256)
		for i := 0; i < 256; i++ {
			props[fmt.Sprintf("k%d", i)] = map[string]any{"$ref": "#/$defs/big"}
		}
		schema := map[string]any{
			"type": "object",
			"$defs": map[string]any{
				"big": map[string]any{"type": "string", "description": leaf},
			},
			"properties": props,
		}

		got := inlineLocalSchemaRefs(schema)
		if _, hasDefs := got["$defs"]; !hasDefs {
			t.Fatalf("触发字节上限停止展开时必须保留顶层 $defs，防止上游指针失效")
		}
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("展开结果序列化失败: %v", err)
		}
		// 预期严格受单工具字节上限约束（远低于原先 4+ MiB 放大）
		if len(raw) > 768*1024 {
			t.Fatalf("单工具局部引用展开后字节数超限：%d 字节（期望 <= 768 KiB）", len(raw))
		}
	})

	t.Run("OpenAI多工具请求共享字节预算防跨工具叠加放大", func(t *testing.T) {
		leaf := strings.Repeat("a", 8192)
		tools := make([]any, 0, 12)
		for ti := 0; ti < 12; ti++ {
			props := make(map[string]any, 64)
			for i := 0; i < 64; i++ {
				props[fmt.Sprintf("p%d", i)] = map[string]any{"$ref": "#/$defs/big"}
			}
			tools = append(tools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name": fmt.Sprintf("tool_%d", ti),
					"parameters": map[string]any{
						"type": "object",
						"$defs": map[string]any{
							"big": map[string]any{"type": "string", "description": leaf},
						},
						"properties": props,
					},
				},
			})
		}
		payload := map[string]any{
			"model":    "org/chat",
			"messages": []any{map[string]any{"role": "user", "content": "你好"}},
			"tools":    tools,
		}
		norm, _, errCode, errMsg := prepareChatRequestPayload(payload)
		if errMsg != "" {
			t.Fatalf("合法多工具请求不应报错：%s %s", errCode, errMsg)
		}
		raw, err := json.Marshal(norm)
		if err != nil {
			t.Fatalf("序列化归一化载荷失败: %v", err)
		}
		if len(raw) > 1536*1024 {
			t.Fatalf("OpenAI 多工具请求展开总字节数超限：%d 字节（期望 <= 1536 KiB）", len(raw))
		}
	})

	t.Run("Anthropic多工具请求共享字节预算防跨工具叠加放大", func(t *testing.T) {
		leaf := strings.Repeat("b", 8192)
		tools := make([]any, 0, 12)
		for ti := 0; ti < 12; ti++ {
			props := make(map[string]any, 64)
			for i := 0; i < 64; i++ {
				props[fmt.Sprintf("p%d", i)] = map[string]any{"$ref": "#/$defs/big"}
			}
			tools = append(tools, map[string]any{
				"name": fmt.Sprintf("claude_tool_%d", ti),
				"input_schema": map[string]any{
					"type": "object",
					"$defs": map[string]any{
						"big": map[string]any{"type": "string", "description": leaf},
					},
					"properties": props,
				},
			})
		}
		oaiTools, _, _, _ := translateAnthropicTools(tools)
		raw, err := json.Marshal(oaiTools)
		if err != nil {
			t.Fatalf("序列化转译后工具列表失败: %v", err)
		}
		if len(raw) > 1536*1024 {
			t.Fatalf("Anthropic 多工具请求展开总字节数超限：%d 字节（期望 <= 1536 KiB）", len(raw))
		}
	})
}

func TestS65_P1_051_GW01_NonOpenSuccessKeepsOpenEpoch(t *testing.T) {
	store := openGatewayInternalTestStore(t, "s65_gw01.db")
	svc := NewService(store, WithDefaultMode(core.ModeLive))
	ctx := t.Context()
	th := 3
	if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{CircuitBreakerThreshold: &th}); err != nil {
		t.Fatalf("更新熔断配置失败: %v", err)
	}

	// 偶发 1 次失败（未达阈值，未熔断）
	t0, ok := svc.tryAcquireCircuitAttempt("node-gw01", 30*time.Second)
	if !ok {
		t.Fatalf("健康节点认领令牌失败")
	}
	svc.recordNodeFailureWithToken(ctx, t0, "瞬时断连")
	if svc.IsCircuitOpen("node-gw01") {
		t.Fatalf("1 次失败不应触发熔断")
	}

	// 并发 5 个请求同时进入，持有相同 openEpoch
	toks := make([]circuitAttemptToken, 5)
	for i := range toks {
		toks[i], ok = svc.tryAcquireCircuitAttempt("node-gw01", 30*time.Second)
		if !ok {
			t.Fatalf("并发请求 %d 认领令牌失败", i)
		}
	}

	// 短请求 toks[0] 先成功，不应推高未熔断节点的 circuitOpenEpoch
	svc.recordNodeSuccessWithToken(toks[0])

	// 其余 4 个并发请求全部失败（超过阈值 3），必须正常触发熔断
	for i := 1; i < len(toks); i++ {
		svc.recordNodeFailureWithToken(ctx, toks[i], "节点异常宕机")
	}
	if !svc.IsCircuitOpen("node-gw01") {
		t.Fatalf("未熔断节点偶发成功后，同批 4 次并发故障被吞噬导致熔断失灵")
	}
}

func TestS65_P1_052_GW03_HalfOpenVisibleAndStolenProbeUnlock(t *testing.T) {
	store := openGatewayInternalTestStore(t, "s65_gw03.db")
	svc := NewService(store, WithDefaultMode(core.ModeLive))
	ctx := t.Context()
	th := 1
	if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{CircuitBreakerThreshold: &th}); err != nil {
		t.Fatalf("更新熔断配置失败: %v", err)
	}
	svc.RecordNodeFailure(ctx, "node-ho", "502")
	svc.circuitMu.Lock()
	svc.circuits["node-ho"].openUntil = time.Now().Add(-time.Second)
	svc.circuitMu.Unlock()

	tok1, ok := svc.tryAcquireCircuitAttempt("node-ho", 50*time.Millisecond)
	if !ok || !tok1.isHalfOpenProbe {
		t.Fatalf("冷却期满后应认领半开探针")
	}
	if !svc.IsCircuitOpen("node-ho") {
		t.Fatalf("半开探针在途期间 IsCircuitOpen 应为 true")
	}
	openNodes := svc.OpenCircuitNodes()
	if len(openNodes) != 1 || openNodes[0] != "node-ho" {
		t.Fatalf("半开探针占满期间 OpenCircuitNodes 必须返回该节点以暴露管理面复位入口，实际=%v", openNodes)
	}

	// 长流超 probeTTL 后被 tok2 抢占探针，原探针 tok1 成功返回时必须解锁节点，避免二次 503 盲区
	time.Sleep(65 * time.Millisecond)
	tok2, ok2 := svc.tryAcquireCircuitAttempt("node-ho", 5*time.Second)
	if !ok2 || tok2.probeEpoch <= tok1.probeEpoch {
		t.Fatalf("超租约后应允许新探针抢占")
	}
	svc.recordNodeSuccessWithToken(tok1)
	if svc.IsCircuitOpen("node-ho") {
		t.Fatalf("同熔断周期原半开探针成功完成后应解锁节点，实际仍被锁死")
	}
}

func TestS65_P1_043_M5_CircuitSkipDoesNotConsumeAttempts(t *testing.T) {
	runCase := func(t *testing.T, protocolPath string, headerName string, body string) {
		t.Helper()
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		maxRetries := 1
		failover := "failover"
		th := 1
		cd := 60
		if _, err := svc.UpdateConfig(t.Context(), GatewayConfigPatchInput{
			RoutingStrategy:               &failover,
			MaxRetries:                    &maxRetries,
			CircuitBreakerThreshold:       &th,
			CircuitBreakerCooldownSeconds: &cd,
		}); err != nil {
			t.Fatalf("更新配置失败: %v", err)
		}

		var hitC atomic.Int32
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"节点A故障"}}`))
		}))
		defer srvA.Close()

		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srvB.Close()

		srvC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitC.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-c","choices":[{"index":0,"message":{"role":"assistant","content":"来自健康备卡C"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":5}}`))
		}))
		defer srvC.Close()

		// failover 按创建时间倒序，先建 C、再建 B、最后建 A -> targets=[A, B, C]
		seedR29NodeAndDep(t, svc, "node-c-ok", srvC.URL, "org/m5-model", "openai-chat", "live", "", "2026-12-01T00:00:01Z", false)
		seedR29NodeAndDep(t, svc, "node-b-halfopen", srvB.URL, "org/m5-model", "openai-chat", "live", "", "2026-12-01T00:00:02Z", false)
		seedR29NodeAndDep(t, svc, "node-a-503", srvA.URL, "org/m5-model", "openai-chat", "live", "", "2026-12-01T00:00:03Z", false)

		// 制造 B 节点冷却刚到期且在请求进入路由后、执行到 B 时已被熔断/半开占位：
		// 先令 B 熔断冷却已到期（IsCircuitOpen=false，进候选列表），并在 A 被命中时抢占 B 的半开探针。
		svc.circuitMu.Lock()
		svc.circuits["node-b-halfopen"] = &circuitState{
			failures:  1,
			openUntil: time.Now().Add(-10 * time.Millisecond),
			openEpoch: 1,
		}
		svc.circuitOpenEpoch["node-b-halfopen"] = 1
		svc.circuitMu.Unlock()

		srvA2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// 在 A 尝试期间，模拟并发流量抢占 B 的唯一半开探针
			_, _ = svc.tryAcquireCircuitAttempt("node-b-halfopen", 30*time.Second)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"节点A故障"}}`))
		}))
		defer srvA2.Close()
		_, _ = svc.store.SQL.Exec(`UPDATE pool_nodes SET endpoint_url = ? WHERE id = ?`, srvA2.URL, "node-a-503")

		req := httptest.NewRequest(http.MethodPost, protocolPath, strings.NewReader(body))
		if headerName == "Authorization" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		} else {
			req.Header.Set(headerName, apiKey)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || hitC.Load() != 1 {
			t.Fatalf("%s 熔断跳过节点B消耗了尝试额度，未能切至健康节点C：status=%d hitC=%d body=%s",
				protocolPath, rec.Code, hitC.Load(), rec.Body.String())
		}
	}

	t.Run("OpenAI对话路径", func(t *testing.T) {
		runCase(t, "/v1/chat/completions", "Authorization", `{"model":"org/m5-model","messages":[{"role":"user","content":"你好"}]}`)
	})
	t.Run("Anthropic消息路径", func(t *testing.T) {
		runCase(t, "/v1/messages", "x-api-key", `{"model":"org/m5-model","max_tokens":32,"messages":[{"role":"user","content":"你好"}]}`)
	})
}

func TestS65_P1_047_M6_ValidateStreamTypeTimeout(t *testing.T) {
	releaseUpstream := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"error":`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-releaseUpstream
	}))
	defer func() {
		close(releaseUpstream)
		srv.Close()
	}()

	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	svc.streamHeaderTimeout = 100 * time.Millisecond
	svc.streamIdleTimeout = 100 * time.Millisecond
	zero := 0
	_, _ = svc.UpdateConfig(t.Context(), GatewayConfigPatchInput{MaxRetries: &zero})
	seedR29NodeAndDep(t, svc, "node-hang-200json", srv.URL, "org/hang-model", "openai-chat", "live", "", "", false)

	for _, tc := range []struct {
		name   string
		path   string
		header string
		body   string
	}{
		{"OpenAI流式", "/v1/chat/completions", "Authorization", `{"model":"org/hang-model","stream":true,"messages":[{"role":"user","content":"你好"}]}`},
		{"Anthropic流式", "/v1/messages", "x-api-key", `{"model":"org/hang-model","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"你好"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 1200*time.Millisecond)
			defer cancel()
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)).WithContext(ctx)
			if tc.header == "Authorization" {
				req.Header.Set("Authorization", "Bearer "+apiKey)
			} else {
				req.Header.Set(tc.header, apiKey)
			}
			rec := httptest.NewRecorder()
			start := time.Now()
			router.ServeHTTP(rec, req)
			elapsed := time.Since(start)
			if ctx.Err() != nil || elapsed > 600*time.Millisecond {
				t.Fatalf("%s 遇上游 200 JSON 半截响应体卡死，耗时 %v（期望在看门狗 100ms 内超时释放）", tc.name, elapsed)
			}
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("%s 预期返回 502，实际 %d body=%s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestS65_P1_049_M7_NonChatPathsUseTokenCircuitBreaker(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	th := 1
	cd := 60
	zero := 0
	_, _ = svc.UpdateConfig(t.Context(), GatewayConfigPatchInput{
		CircuitBreakerThreshold:       &th,
		CircuitBreakerCooldownSeconds: &cd,
		MaxRetries:                    &zero,
	})

	t.Run("向量嵌入慢请求晚到成功不抹除新熔断且冷却期满半开防惊群", func(t *testing.T) {
		entered := make(chan struct{}, 4)
		release := make(chan struct{})
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`))
		}))
		defer srv.Close()

		seedR29NodeAndDep(t, svc, "node-emb-m7", srv.URL, "org/emb-m7", "openai-chat", "live", "", "", false)

		// 1. 慢请求 A 发出并在途
		doneA := make(chan int, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"org/emb-m7","input":"hello"}`))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			doneA <- rec.Code
		}()
		<-entered

		// 期间节点发生故障进入熔断
		svc.RecordNodeFailure(t.Context(), "node-emb-m7", "502")
		if !svc.IsCircuitOpen("node-emb-m7") {
			t.Fatalf("前置条件失败：节点应已熔断")
		}

		// 放行慢请求 A 返回 200，绝不能抹除刚生效的熔断冷却
		close(release)
		if code := <-doneA; code != http.StatusOK {
			t.Fatalf("请求 A 预期 200，实际 %d", code)
		}
		if !svc.IsCircuitOpen("node-emb-m7") {
			t.Fatalf("晚到成功的向量嵌入请求错误抹除了生效中的熔断器")
		}

		// 2. 冷却期满半开并发 4 路请求，仅允许 1 路探针穿透，其余 3 路直接返回 503
		release2 := make(chan struct{})
		hits.Store(0)
		srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			<-release2
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}]}`))
		}))
		defer srv2.Close()
		_, _ = svc.store.SQL.Exec(`UPDATE pool_nodes SET endpoint_url = ? WHERE id = ?`, srv2.URL, "node-emb-m7")
		svc.circuitMu.Lock()
		svc.circuits["node-emb-m7"].openUntil = time.Now().Add(-time.Second)
		svc.circuitMu.Unlock()

		var wg sync.WaitGroup
		var code503 atomic.Int32
		start := make(chan struct{})
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"org/emb-m7","input":"probe"}`))
				req.Header.Set("Authorization", "Bearer "+apiKey)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code == http.StatusServiceUnavailable {
					code503.Add(1)
				}
			}()
		}
		close(start)
		time.Sleep(80 * time.Millisecond)
		if hits.Load() != 1 {
			close(release2)
			wg.Wait()
			t.Fatalf("半开防惊群失效：预期仅 1 路探针穿透，实际 hits=%d", hits.Load())
		}
		close(release2)
		wg.Wait()
		if code503.Load() != 3 {
			t.Fatalf("其余 3 路并发应快速返回 503，实际 503 数=%d", code503.Load())
		}
	})

	t.Run("生图扩词使用令牌熔断不击穿对话卡半开保护", func(t *testing.T) {
		svc2, _, router2, _, apiKey2 := openPhase2GatewayEnv(t, core.ModeLive)
		zero2 := 0
		one2 := 1
		_, _ = svc2.UpdateConfig(t.Context(), GatewayConfigPatchInput{
			MaxRetries:              &zero2,
			CircuitBreakerThreshold: &one2,
		})

		chatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer chatSrv.Close()
		imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII="}]}`))
		}))
		defer imgSrv.Close()

		seedR29NodeAndDep(t, svc2, "node-chat-ho", chatSrv.URL, "org/chat-ho", "openai-chat", "live", "", "", false)
		seedR29NodeAndDep(t, svc2, "node-img-ho", imgSrv.URL, "org/img-ho", "openai-image", "live", "", "", false)

		// 将对话卡置为半开探针占满态
		svc2.RecordNodeFailure(t.Context(), "node-chat-ho", "502")
		svc2.circuitMu.Lock()
		svc2.circuits["node-chat-ho"].openUntil = time.Now().Add(-time.Second)
		svc2.circuitMu.Unlock()
		probeTok, ok := svc2.tryAcquireCircuitAttempt("node-chat-ho", 30*time.Second)
		if !ok || !probeTok.isHalfOpenProbe {
			t.Fatalf("前置条件失败：对话卡应认领半开探针")
		}

		// 触发带扩词的生图请求：应优雅跳过半开占满的对话卡、不破坏其半开锁、且正常完成生图
		req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"org/img-ho","prompt":"一只猫","enhance_prompt":true}`))
		req.Header.Set("Authorization", "Bearer "+apiKey2)
		rec := httptest.NewRecorder()
		router2.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("扩词跳过半开卡后仍应正常出图，实际 status=%d body=%s", rec.Code, rec.Body.String())
		}
		if !svc2.IsCircuitOpen("node-chat-ho") {
			t.Fatalf("生图扩词破坏了对话卡的半开单探针保护")
		}
	})
}

func TestS65_P1_050_A19_02_MediaAndTranscriptionHideInternalAddr(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	zero := 0
	_, _ = svc.UpdateConfig(t.Context(), GatewayConfigPatchInput{MaxRetries: &zero})

	// 创建随即关闭的本地回环监听以拿到确定性 connection refused 地址
	closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closedSrv.URL
	closedSrv.Close()

	seedR29NodeAndDep(t, svc, "node-vid-leak", closedURL, "org/vid-leak", "openai-video", "live", "", "", false)
	seedR29NodeAndDep(t, svc, "node-asr-leak", closedURL, "org/asr-leak", "audio-transcriptions", "live", "", "", false)

	// 1. 视频请求 502 不得泄露 127.0.0.1 或端口
	reqVid := httptest.NewRequest(http.MethodPost, "/v1/videos/generations", strings.NewReader(`{"model":"org/vid-leak","prompt":"测试"}`))
	reqVid.Header.Set("Authorization", "Bearer "+apiKey)
	recVid := httptest.NewRecorder()
	router.ServeHTTP(recVid, reqVid)
	if recVid.Code != http.StatusBadGateway {
		t.Fatalf("视频连接失败预期 502，实际 %d", recVid.Code)
	}
	if strings.Contains(recVid.Body.String(), "127.0.0.1") || strings.Contains(recVid.Body.String(), "dial tcp") || strings.Contains(recVid.Body.String(), "http://") {
		t.Fatalf("视频 502 错误响应泄露内部回环地址与端口：%s", recVid.Body.String())
	}

	// 2. 语音转写 502 不得泄露 127.0.0.1 或端口
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("model", "org/asr-leak")
	fw, _ := mw.CreateFormFile("file", "test.wav")
	_, _ = fw.Write([]byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x00\x00\x00\x00"))
	_ = mw.Close()
	reqASR := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &mp)
	reqASR.Header.Set("Authorization", "Bearer "+apiKey)
	reqASR.Header.Set("Content-Type", mw.FormDataContentType())
	recASR := httptest.NewRecorder()
	router.ServeHTTP(recASR, reqASR)
	if recASR.Code != http.StatusBadGateway {
		t.Fatalf("转写连接失败预期 502，实际 %d", recASR.Code)
	}
	if strings.Contains(recASR.Body.String(), "127.0.0.1") || strings.Contains(recASR.Body.String(), "dial tcp") || strings.Contains(recASR.Body.String(), "http://") {
		t.Fatalf("语音转写 502 错误响应泄露内部回环地址与端口：%s", recASR.Body.String())
	}
}

func TestS65_P2_044_A18_06_OpenUpstreamStreamHeaderTimerRace(t *testing.T) {
	prev := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prev)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1500 * time.Microsecond)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	svc := NewService(nil)
	for i := 0; i < 300; i++ {
		resp, cancelStream, err := svc.openUpstreamStream(t.Context(), 1500*time.Microsecond, func(ctx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
		})
		if err != nil {
			continue
		}
		errBefore := resp.Request.Context().Err()
		time.Sleep(2 * time.Millisecond)
		errAfter := resp.Request.Context().Err()
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		cancelStream()
		if errBefore == nil && errAfter != nil {
			t.Fatalf("第 %d 轮复现首响头定时器竞态：返回成功时上下文正常，2ms 后被延迟调度的定时器取消 (%v)", i+1, errAfter)
		}
	}
}

func TestS65_P2_048_GW04_PruneStaleEpochsAndCAS(t *testing.T) {
	store := openGatewayInternalTestStore(t, "s65_gw04.db")
	svc := NewService(store, WithDefaultMode(core.ModeLive))
	ctx := t.Context()

	svc.RecordNodeFailure(ctx, "dead-node-1", "502")
	svc.RecordNodeSuccess("dead-node-1")
	svc.ResetCircuitBreakers("dead-node-2")

	svc.PruneStaleNodeStates(map[string]struct{}{}, time.Now().Add(24*time.Hour))
	svc.circuitMu.RLock()
	leakedOpen := len(svc.circuitOpenEpoch)
	leakedReset := len(svc.circuitNodeResetEpoch)
	svc.circuitMu.RUnlock()
	if leakedOpen != 0 || leakedReset != 0 {
		t.Fatalf("下线节点代际映射未回收：circuitOpenEpoch=%d circuitNodeResetEpoch=%d", leakedOpen, leakedReset)
	}
}
