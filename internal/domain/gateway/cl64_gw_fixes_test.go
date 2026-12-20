package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestCL64_B05_F03_EnhancePromptTimeoutNoCircuitAndPreferLowInFlight(t *testing.T) {
	t.Run("选卡优先实时在途并发低而非盲从历史均时", func(t *testing.T) {
		svc, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeLive)
		seedR29NodeAndDep(t, svc, "node-busy-fast", "http://127.0.0.1:19901", "org/chat-busy", "openai-chat", "live", "", "", false)
		seedR29NodeAndDep(t, svc, "node-idle-slow", "http://127.0.0.1:19902", "org/chat-idle", "openai-chat", "live", "", "", false)

		// 写入历史平均延迟：node-busy-fast 更低(10ms)，node-idle-slow 略高(80ms)
		svc.LogRequest(t.Context(), GatewayRequestLog{
			Protocol: "openai-chat", Model: "org/chat-busy", NodeID: "node-busy-fast",
			StatusCode: http.StatusOK, LatencyMS: 10, Mode: string(core.ModeLive),
		})
		svc.LogRequest(t.Context(), GatewayRequestLog{
			Protocol: "openai-chat", Model: "org/chat-idle", NodeID: "node-idle-slow",
			StatusCode: http.StatusOK, LatencyMS: 80, Mode: string(core.ModeLive),
		})
		svc.InvalidateLatencyCache()

		cfg, _ := svc.GetConfig(t.Context())
		// 阳性对照：两卡在途均为 0 时，延迟更低的 node-busy-fast 排首位
		baseCands := svc.resolvePromptEnhancerTargets(t.Context(), cfg, GatewayKey{}, "")
		if len(baseCands) < 2 || baseCands[0].NodeID != "node-busy-fast" {
			t.Fatalf("阳性对照失败：0 在途时应按低延迟首选 node-busy-fast，实际 %+v", baseCands)
		}

		// 模拟 node-busy-fast 当前有 4 路长思考对话在途
		r1 := svc.beginNodeInFlight("node-busy-fast")
		r2 := svc.beginNodeInFlight("node-busy-fast")
		r3 := svc.beginNodeInFlight("node-busy-fast")
		r4 := svc.beginNodeInFlight("node-busy-fast")
		defer func() { r1(); r2(); r3(); r4() }()

		cands := svc.resolvePromptEnhancerTargets(t.Context(), cfg, GatewayKey{}, "")
		if len(cands) < 2 {
			t.Fatalf("预期返回 2 个候选对话节点，实际 %d", len(cands))
		}
		if cands[0].NodeID != "node-idle-slow" {
			t.Fatalf("扩词选卡未优先空闲在途低节点：期望首选 node-idle-slow，实际首选 %s", cands[0].NodeID)
		}
	})

	t.Run("25秒扩词短超时绝不熔断健康主对话节点", func(t *testing.T) {
		svc, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeLive)
		svc.promptEnhanceTimeout = 120 * time.Millisecond
		th := 1
		cd := 60
		_, _ = svc.UpdateConfig(t.Context(), GatewayConfigPatchInput{
			CircuitBreakerThreshold:       &th,
			CircuitBreakerCooldownSeconds: &cd,
		})

		// 模拟对话卡正忙于长思考：耗时大于扩词短超时，但外层请求上下文并未取消
		blockCh := make(chan struct{})
		slowChat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-blockCh:
			case <-r.Context().Done():
			}
		}))
		defer slowChat.Close()
		defer close(blockCh)

		seedR29NodeAndDep(t, svc, "node-chat-busy-ok", slowChat.URL, "org/chat-ok", "openai-chat", "live", "", "", false)
		cfg, _ := svc.GetConfig(t.Context())
		imgTarget := RouteTarget{NodeID: "node-img", ModelName: "org/flux-test", Modality: "image"}

		// 连续 3 次外层未取消、仅触发内部扩词短超时，阈值=1 下也绝不可熔断健康主对话卡！
		for i := 0; i < 3; i++ {
			fwd := map[string]any{"prompt": "一只猫", "enhance_prompt": true}
			orig, expanded, _ := svc.maybeEnhanceImagePrompt(t.Context(), cfg, GatewayKey{ID: "k-1"}, imgTarget, fwd)
			if orig != "一只猫" || expanded != "" {
				t.Fatalf("第 %d 次扩词超时应优雅回退原文：orig=%q expanded=%q", i+1, orig, expanded)
			}
		}
		if svc.IsCircuitOpen("node-chat-busy-ok") {
			t.Fatalf("外层未取消仅触发扩词短超时不应把健康主对话节点打入熔断！")
		}
	})
}

func TestCL64_B05_F06_PatchRevisedPromptPreservesPayloadAndNoEscape(t *testing.T) {
	bigB64 := strings.Repeat("QUFB", 4096)
	raw := []byte(fmt.Sprintf(`{"created":1700000000,"data":[{"b64_json":%q,"extra":"a<b&c>d"}]}`, bigB64))
	patched := patchEnhancedRevisedPrompt(raw, "一只猫", "一只在阳光下的<橘猫>&蓝天", "org/qwen")
	if strings.Contains(string(patched), `\u003c`) || strings.Contains(string(patched), `\u0026`) {
		t.Fatalf("patchEnhancedRevisedPrompt 不得转义 HTML 字符：%s", string(patched[:min(len(patched), 300)]))
	}
	var out struct {
		Created int64 `json:"created"`
		Data    []struct {
			B64           string `json:"b64_json"`
			RevisedPrompt string `json:"revised_prompt"`
			Extra         string `json:"extra"`
		} `json:"data"`
		Meta struct {
			OriginalPrompt string `json:"original_prompt"`
			RevisedPrompt  string `json:"revised_prompt"`
			EnhancerModel  string `json:"enhancer_model"`
		} `json:"x_nexus_prompt_enhancer"`
	}
	if err := json.Unmarshal(patched, &out); err != nil {
		t.Fatalf("改写后 JSON 非法：%v", err)
	}
	if out.Created != 1700000000 || len(out.Data) != 1 || out.Data[0].B64 != bigB64 || out.Data[0].RevisedPrompt != "一只在阳光下的<橘猫>&蓝天" || out.Data[0].Extra != "a<b&c>d" || out.Meta.EnhancerModel != "org/qwen" {
		t.Fatalf("改写后载荷字段不匹配：%+v", out.Meta)
	}
}

func TestCL64_B05_F06_MediaBackpressureReturns503AndRetryAfter(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	svc.mediaMaxInFlightCount = 1

	entered := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-releaseCh:
		case <-r.Context().Done():
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"created":1700000000,"data":[{"b64_json":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+X2m8AAAAASUVORK5CYII="}]}`))
	}))
	defer imgSrv.Close()

	seedR29NodeAndDep(t, svc, "node-img-bp", imgSrv.URL, "org/flux-bp", "openai-image", "live", "", "", false)

	// 第 1 路占满媒体并发背压预算
	firstDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"org/flux-bp","prompt":"cat"}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		firstDone <- rec.Code
	}()
	<-entered

	// 第 2 路并发触发背压，必须立即返回 503 + Retry-After: 5
	req2 := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"org/flux-bp","prompt":"dog"}`))
	req2.Header.Set("Authorization", "Bearer "+apiKey)
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusServiceUnavailable {
		close(releaseCh)
		<-firstDone
		t.Fatalf("大媒体背压满额预期 503，实际 %d body=%s", rec2.Code, rec2.Body.String())
	}
	if rec2.Header().Get("Retry-After") != "5" {
		close(releaseCh)
		<-firstDone
		t.Fatalf("大媒体背压 503 必须返回 Retry-After: 5，实际 %q", rec2.Header().Get("Retry-After"))
	}

	// 释放第 1 路后，第 3 路恢复正常 200
	close(releaseCh)
	if code1 := <-firstDone; code1 != http.StatusOK {
		t.Fatalf("第 1 路生图预期 200，实际 %d", code1)
	}
	req3 := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"org/flux-bp","prompt":"bird"}`))
	req3.Header.Set("Authorization", "Bearer "+apiKey)
	rec3 := httptest.NewRecorder()
	router.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("释放背压预算后第 3 路预期 200，实际 %d body=%s", rec3.Code, rec3.Body.String())
	}
}

func TestCL64_B05_F07_StreamKeepaliveCommentsDoNotResetWatchdogInfinitely(t *testing.T) {
	t.Run("OpenAI流式纯SSE注释与空行不得无限续命看门狗", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		svc.streamIdleTimeout = 250 * time.Millisecond
		zero := 0
		_, _ = svc.UpdateConfig(t.Context(), GatewayConfigPatchInput{MaxRetries: &zero})

		stopSrv := make(chan struct{})
		zombieSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			// 先发一帧合法首块，随后仅持续发送空行和 SSE 注释心跳，永不发新 data 帧
			_, _ = w.Write([]byte("data: {\"id\":\"cmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n"))
			if fl != nil {
				fl.Flush()
			}
			ticker := time.NewTicker(40 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-stopSrv:
					return
				case <-ticker.C:
					_, _ = w.Write([]byte(": keepalive\n\n"))
					if fl != nil {
						fl.Flush()
					}
				}
			}
		}))
		defer zombieSrv.Close()
		defer close(stopSrv)

		seedR29NodeAndDep(t, svc, "node-zombie-oai", zombieSrv.URL, "org/zombie-oai", "openai-chat", "live", "", "", false)

		done := make(chan int, 1)
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/zombie-oai","stream":true,"messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			done <- rec.Code
		}()

		select {
		case <-done:
		case <-time.After(1200 * time.Millisecond):
			t.Fatalf("OpenAI 流式被纯 SSE 注释与空行无限续命看门狗，未在空闲时限内掐断僵尸流！")
		}
		if got := svc.NodeInFlightCount("node-zombie-oai"); got != 0 {
			t.Fatalf("僵尸流断开后节点在途计数未归零：%d", got)
		}
	})

	t.Run("Anthropic流式纯SSE注释与空行不得无限续命看门狗", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		svc.streamIdleTimeout = 250 * time.Millisecond
		zero := 0
		_, _ = svc.UpdateConfig(t.Context(), GatewayConfigPatchInput{MaxRetries: &zero})

		stopSrv := make(chan struct{})
		zombieSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: {\"id\":\"cmpl-2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n"))
			if fl != nil {
				fl.Flush()
			}
			ticker := time.NewTicker(40 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-stopSrv:
					return
				case <-ticker.C:
					_, _ = w.Write([]byte(": keepalive\n\n"))
					if fl != nil {
						fl.Flush()
					}
				}
			}
		}))
		defer zombieSrv.Close()
		defer close(stopSrv)

		seedR29NodeAndDep(t, svc, "node-zombie-anth", zombieSrv.URL, "org/zombie-anth", "openai-chat", "live", "", "", false)

		done := make(chan int, 1)
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/zombie-anth","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			done <- rec.Code
		}()

		select {
		case <-done:
		case <-time.After(1200 * time.Millisecond):
			t.Fatalf("Anthropic 流式被纯 SSE 注释与空行无限续命看门狗，未在空闲时限内掐断僵尸流！")
		}
		if got := svc.NodeInFlightCount("node-zombie-anth"); got != 0 {
			t.Fatalf("Anthropic 僵尸流断开后节点在途计数未归零：%d", got)
		}
	})

	t.Run("流式绝对总时长硬顶自动掐断持续慢滴数据流并释放inFlight", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		svc.streamIdleTimeout = 2 * time.Second
		svc.streamMaxDuration = 300 * time.Millisecond
		zero := 0
		_, _ = svc.UpdateConfig(t.Context(), GatewayConfigPatchInput{MaxRetries: &zero})

		stopSrv := make(chan struct{})
		dripSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			ticker := time.NewTicker(40 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-stopSrv:
					return
				case <-ticker.C:
					_, _ = w.Write([]byte("data: {\"id\":\"cmpl-drip\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n"))
					if fl != nil {
						fl.Flush()
					}
				}
			}
		}))
		defer dripSrv.Close()
		defer close(stopSrv)

		seedR29NodeAndDep(t, svc, "node-drip-max", dripSrv.URL, "org/drip-max", "openai-chat", "live", "", "", false)
		done := make(chan struct{}, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/drip-max","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			done <- struct{}{}
		}()
		select {
		case <-done:
		case <-time.After(1500 * time.Millisecond):
			t.Fatalf("持续发有效 data 帧的慢流未在单流最大时长硬顶（300ms）内被掐断！")
		}
		if got := svc.NodeInFlightCount("node-drip-max"); got != 0 {
			t.Fatalf("流式最大时长硬顶断开后节点在途计数未归零：%d", got)
		}
	})
}

func TestCL64_B05_F08_RPMRingShrinksWhenLimitLowered(t *testing.T) {
	svc, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
	keyID := "key-shrink-cl64"
	// 先以高配额 5000 灌入 2500 条请求令底层 buf 扩容至 >= 2500
	for i := 0; i < 2500; i++ {
		if ok, _ := svc.allowRPM(keyID, 5000); !ok {
			t.Fatalf("高配额灌入第 %d 次不应被限流", i)
		}
	}
	shard := &svc.rpmShards[rpmShardIndex(keyID)]
	shard.mu.Lock()
	ring := shard.windows[keyID]
	capBefore := len(ring.buf)
	// 将历史窗口内时间戳拨回 2 分钟前模拟冷却后改低配额再次使用
	oldNano := time.Now().Add(-2 * time.Minute).UnixNano()
	for i := range ring.buf {
		ring.buf[i] = oldNano
	}
	shard.mu.Unlock()
	if capBefore < 2048 {
		t.Fatalf("前置条件失败：预期 buf 容量 >= 2048，实际 %d", capBefore)
	}

	// 将限额下调为 10 后再次调用 allowRPM，应自动缩容释放多余切片内存
	if ok, _ := svc.allowRPM(keyID, 10); !ok {
		t.Fatalf("过期后调低配额调用应放行")
	}
	shard.mu.Lock()
	capAfter := len(shard.windows[keyID].buf)
	shard.mu.Unlock()
	if capAfter > 64 {
		t.Fatalf("高 RPM 密钥调低上限后 rpmRingBuffer 未缩容：capBefore=%d capAfter=%d", capBefore, capAfter)
	}

	// 验证异步后台日志协程周期自动调用 SweepExpiredRPMWindows 清理冷分片过期桶
	t.Run("异步日志后台周期清理冷分片过期RPM桶", func(t *testing.T) {
		ctx := t.Context()
		asyncSvc := NewService(svc.store, WithDefaultMode(core.ModeSimulation))
		runCtx, cancel := context.WithCancel(context.Background())
		asyncSvc.logWriter = &requestLogWriter{
			ch:            make(chan GatewayRequestLog, 16),
			done:          make(chan struct{}),
			stop:          make(chan struct{}),
			ctx:           runCtx,
			cancel:        cancel,
			rpmSweepEvery: 40 * time.Millisecond,
		}
		go asyncSvc.logWriter.run(asyncSvc)
		t.Cleanup(func() { asyncSvc.FlushRequestLogs(time.Second) })
		_ = ctx

		coldKey := "key-cold-shard-cl64"
		sh := &asyncSvc.rpmShards[rpmShardIndex(coldKey)]
		sh.mu.Lock()
		sh.windows[coldKey] = &rpmRingBuffer{
			buf:   []int64{time.Now().Add(-2 * time.Minute).UnixNano()},
			head:  0,
			count: 1,
		}
		sh.mu.Unlock()

		deadline := time.Now().Add(800 * time.Millisecond)
		for time.Now().Before(deadline) {
			sh.mu.Lock()
			_, stillThere := sh.windows[coldKey]
			sh.mu.Unlock()
			if !stillThere {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("异步日志后台协程未在预期周期内自动清理冷分片过期 RPM 桶 %s", coldKey)
	})
}

func TestCL64_B05_F10_MultimodalErrorLogAlwaysRecordsSampledMode(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeSimulation)

	// 1) 单次采样快照锁定：在上下文中写入 sampledMode 后，即便底层 DB 模式切换，同请求读取模式绝不漂移
	lockedCtx := withSampledMode(t.Context(), core.ModeSimulation)
	_, err := svc.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key, value_json, updated_at) VALUES ('mode', '"live"', ?)`, core.UTCNowISO())
	if err != nil {
		t.Fatalf("切换数据库模式失败：%v", err)
	}
	if got := svc.RuntimeMode(lockedCtx); got != core.ModeSimulation {
		t.Fatalf("已锁定单次采样模式的请求上下文在 DB 模式切换后发生漂移：got=%q want=%q", got, core.ModeSimulation)
	}
	// 还原为 simulation 继续验证路由失败流水记录采样模式
	_, _ = svc.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key, value_json, updated_at) VALUES ('mode', '"simulation"', ?)`, core.UTCNowISO())

	// 2) 请求不存在的图像模型触发 404 路由失败，校验 gateway_requests.mode 不为空且准确记录采样模式
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"org/nonexistent-img","prompt":"test"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("预期 404，实际 %d", rec.Code)
	}
	var mode string
	err = svc.store.Reader().QueryRow(`SELECT mode FROM gateway_requests WHERE model = 'org/nonexistent-img' ORDER BY created_at DESC LIMIT 1`).Scan(&mode)
	if err != nil {
		t.Fatalf("查询网关流水失败：%v", err)
	}
	if mode != string(core.ModeSimulation) {
		t.Fatalf("路由失败流水未填充单次采样模式：got=%q want=%q", mode, core.ModeSimulation)
	}
}

func TestCL64_B05_F11_ListPlaygroundTasksIncludeArtifactsCapsLimitAndBytes(t *testing.T) {
	svc, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
	now := time.Now().UTC()
	// 写入 15 条各 4 MiB 的归档记录（总计 60 MiB > 32 MiB 预算且 15 > 10 条上限）
	bigDataURI := "data:image/png;base64," + strings.Repeat("A", 4*1024*1024)
	for i := 0; i < 15; i++ {
		ts := now.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
		_, err := svc.store.SQL.Exec(`
			INSERT INTO playground_tasks (id, task_type, model, prompt, params_json, status, output_text, artifact_meta_json, node_id, mode, created_at)
			VALUES (?, 'image', 'org/flux', 'p', '{}', 'ok', ?, '{}', 'node-1', 'simulation', ?)`,
			fmt.Sprintf("pgt-cl64-%02d", i), bigDataURI, ts)
		if err != nil {
			t.Fatalf("插入测试归档失败：%v", err)
		}
	}

	items, err := svc.ListPlaygroundTasks(t.Context(), "image", 200, true)
	if err != nil {
		t.Fatalf("查询试验场任务失败：%v", err)
	}
	if len(items) > 10 {
		t.Fatalf("include_artifacts=true 时 limit 未强制收窄至 <= 10，实际返回 %d 条", len(items))
	}
	var totalBytes int64
	truncatedCount := 0
	for _, it := range items {
		totalBytes += int64(len(it.OutputText))
		if v, ok := it.ArtifactMeta["artifact_truncated"].(bool); ok && v {
			truncatedCount++
		}
	}
	if totalBytes > 33*1024*1024 {
		t.Fatalf("include_artifacts=true 累计产物输出字节超出 32 MiB 预算：totalBytes=%d", totalBytes)
	}
	if truncatedCount == 0 {
		t.Fatalf("10 条 × 4 MiB 超过 32 MiB 预算时，尾部条目必须截断并标注 artifact_truncated=true")
	}
}
