// 包 gateway S87 回归测试：覆盖 Strata 关思考 reasoning_effort="none" 不发 0 预算、非关思考预算/档位语义，
// 以及流式熔断器半开探针首有效词元即解锁与超长租约封顶护栏。
package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS87StrataThinkingDisableUsesEffortNoneWithoutZeroBudget 验证 Strata 引擎思考控制归一化：
// 1）所有显式关闭思考入口均必须映射为 reasoning_effort="none" 且绝不下发 reasoning_budget_tokens=0；
// 2）非关闭思考时仅保留正整数 reasoning_budget_tokens，自动清理 <=0（如 -1）避免误传，并保留有效 reasoning_effort；
// 3）继续裁剪 vLLM 专属字段，且空白请求保持零干预；
// 4）端到端 OpenAI /v1/chat/completions 与 Anthropic /v1/messages 发往 Strata 上游校验真实请求体。
func TestS87StrataThinkingDisableUsesEffortNoneWithoutZeroBudget(t *testing.T) {
	const model = "AtomicChat/DeepSeek-V4.1-Flash-1214-Uncensored-GSQ-RCO-GGUF"

	disableCases := []struct {
		name    string
		payload map[string]any
		tuning  *RuntimeTuning
	}{
		{
			name:    "Anthropic风格thinking.disabled",
			payload: map[string]any{"model": model, "thinking": map[string]any{"type": "disabled"}, "messages": []any{map[string]any{"role": "user", "content": "你好"}}},
		},
		{
			name:    "顶层enable_thinking=false",
			payload: map[string]any{"model": model, "enable_thinking": false, "messages": []any{map[string]any{"role": "user", "content": "你好"}}},
		},
		{
			name:    "ctk.enable_thinking=false",
			payload: map[string]any{"model": model, "chat_template_kwargs": map[string]any{"enable_thinking": false}, "messages": []any{map[string]any{"role": "user", "content": "你好"}}},
		},
		{
			name:    "reasoning_budget_tokens=0",
			payload: map[string]any{"model": model, "reasoning_budget_tokens": 0, "messages": []any{map[string]any{"role": "user", "content": "你好"}}},
		},
		{
			name:    "reasoning_budget=0",
			payload: map[string]any{"model": model, "reasoning_budget": 0, "messages": []any{map[string]any{"role": "user", "content": "你好"}}},
		},
		{
			name:    "顶层reasoning_effort=none",
			payload: map[string]any{"model": model, "reasoning_effort": "none", "messages": []any{map[string]any{"role": "user", "content": "你好"}}},
		},
		{
			name:    "顶层reasoning_effort=off同时带0预算",
			payload: map[string]any{"model": model, "reasoning_effort": "off", "reasoning_budget_tokens": 0, "messages": []any{map[string]any{"role": "user", "content": "你好"}}},
		},
		{
			name:    "热调thinking_mode=off",
			payload: map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "你好"}}},
			tuning:  &RuntimeTuning{ThinkingMode: "off"},
		},
	}

	for _, tc := range disableCases {
		t.Run(tc.name, func(t *testing.T) {
			ApplyTuningToChatPayloadWithEngine(tc.payload, tc.tuning, "strata")
			if got, _ := tc.payload["reasoning_effort"].(string); got != "none" {
				t.Fatalf("%s 必须下发 reasoning_effort=\"none\"，实际=%#v", tc.name, tc.payload["reasoning_effort"])
			}
			if v, exists := tc.payload["reasoning_budget_tokens"]; exists {
				t.Fatalf("%s 严禁向 Strata 下发 reasoning_budget_tokens（0 会反向触发不限预算思考），实际=%#v", tc.name, v)
			}
			for _, stripped := range []string{"chat_template_kwargs", "enable_thinking", "reasoning_budget", "thinking"} {
				if _, exists := tc.payload[stripped]; exists {
					t.Fatalf("%s 未裁剪非 Strata 字段 %q: %+v", tc.name, stripped, tc.payload)
				}
			}
		})
	}

	t.Run("非关闭思考保留正预算并清理负一或零预算且保留有效档位", func(t *testing.T) {
		// 1. 仅传正整数 reasoning_budget -> 映射为 reasoning_budget_tokens
		pPos := map[string]any{"model": model, "reasoning_budget": 1024, "messages": []any{map[string]any{"role": "user", "content": "推理"}}}
		ApplyTuningToChatPayloadWithEngine(pPos, nil, "strata")
		if got, ok := pPos["reasoning_budget_tokens"].(int); !ok || got != 1024 {
			t.Fatalf("正整数预算应透传为 reasoning_budget_tokens=1024，实际=%#v", pPos["reasoning_budget_tokens"])
		}
		if _, exists := pPos["reasoning_budget"]; exists {
			t.Fatalf("应裁剪冗余 reasoning_budget")
		}

		// 2. 传 reasoning_budget_tokens=-1（不限预算）-> Strata 省略字段即不限，不误传 -1
		pUnlim := map[string]any{"model": model, "reasoning_budget_tokens": -1, "messages": []any{map[string]any{"role": "user", "content": "推理"}}}
		ApplyTuningToChatPayloadWithEngine(pUnlim, nil, "strata")
		if _, exists := pUnlim["reasoning_budget_tokens"]; exists {
			t.Fatalf("Strata 未关闭思考时不应误传 reasoning_budget_tokens=-1: %+v", pUnlim)
		}
		if _, exists := pUnlim["reasoning_effort"]; exists {
			t.Fatalf("未传 reasoning_effort 且未关思考时不应凭空注入 reasoning_effort: %+v", pUnlim)
		}

		// 3. 传有效 reasoning_effort（low/medium/high）完整保留透传
		for _, effort := range []string{"low", "medium", "high"} {
			pEff := map[string]any{"model": model, "reasoning_effort": effort, "messages": []any{map[string]any{"role": "user", "content": "推理"}}}
			ApplyTuningToChatPayloadWithEngine(pEff, nil, "strata")
			if got, _ := pEff["reasoning_effort"].(string); got != effort {
				t.Fatalf("有效 reasoning_effort=%q 应原样保留，实际=%#v", effort, pEff["reasoning_effort"])
			}
			if _, exists := pEff["reasoning_budget_tokens"]; exists {
				t.Fatalf("仅传 reasoning_effort=%q 不应凭空注入 reasoning_budget_tokens", effort)
			}
		}

		// 4. 空白普通请求严格零干预
		pPlain := map[string]any{"model": model, "messages": []any{map[string]any{"role": "user", "content": "你好"}}}
		ApplyTuningToChatPayloadWithEngine(pPlain, nil, "strata")
		if _, hasEff := pPlain["reasoning_effort"]; hasEff {
			t.Fatalf("空白普通请求不应凭空注入 reasoning_effort: %+v", pPlain)
		}
		if _, hasBud := pPlain["reasoning_budget_tokens"]; hasBud {
			t.Fatalf("空白普通请求不应凭空注入 reasoning_budget_tokens: %+v", pPlain)
		}
	})

	t.Run("端到端OpenAI与Anthropic关闭思考发往Strata上游", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		var captured map[string]any
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			captured = nil
			_ = json.Unmarshal(raw, &captured)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"cmpl-st","choices":[{"index":0,"message":{"role":"assistant","content":"2"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":1}}`)
		}))
		defer up.Close()

		seedS68NodeAndDep(t, svc, "node-strata-s87", up.URL, "dep-strata-s87", model, "openai-chat",
			`{"ctx_size":32768,"parallel_slots":"2"}`, `{"engine":"strata","strata_family":"dsv41"}`, `{}`, 100, "")

		// 1. OpenAI 入口 enable_thinking=false
		reqOAI := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","enable_thinking":false,"max_tokens":16,"messages":[{"role":"user","content":"1+1=?"}]}`))
		reqOAI.Header.Set("Authorization", "Bearer "+apiKey)
		recOAI := httptest.NewRecorder()
		router.ServeHTTP(recOAI, reqOAI)
		if recOAI.Code != http.StatusOK {
			t.Fatalf("OpenAI 发往 Strata 失败: %d %s", recOAI.Code, recOAI.Body.String())
		}
		if captured["reasoning_effort"] != "none" {
			t.Fatalf("OpenAI 关思考发往 Strata 必须传 reasoning_effort=none，实际=%+v", captured)
		}
		if _, exists := captured["reasoning_budget_tokens"]; exists {
			t.Fatalf("OpenAI 关思考发往 Strata 绝不能发 reasoning_budget_tokens，实际=%+v", captured)
		}

		// 2. Anthropic 入口 thinking.type=disabled
		reqAnth := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+model+`","max_tokens":16,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"1+1=?"}]}`))
		reqAnth.Header.Set("x-api-key", apiKey)
		recAnth := httptest.NewRecorder()
		router.ServeHTTP(recAnth, reqAnth)
		if recAnth.Code != http.StatusOK {
			t.Fatalf("Anthropic 发往 Strata 失败: %d %s", recAnth.Code, recAnth.Body.String())
		}
		if captured["reasoning_effort"] != "none" {
			t.Fatalf("Anthropic 关思考发往 Strata 必须传 reasoning_effort=none，实际=%+v", captured)
		}
		if _, exists := captured["reasoning_budget_tokens"]; exists {
			t.Fatalf("Anthropic 关思考发往 Strata 绝不能发 reasoning_budget_tokens，实际=%+v", captured)
		}
	})
}

// TestS87HalfOpenStreamProbeUnlocksOnFirstValidToken 验证熔断器半开探针修复：
// 1）OpenAI 与 Anthropic 流式半开探针收到首个实质有效词元即立刻闭合解锁熔断器，
//    不再在 60~300 秒长流式输出期间锁死同节点并发请求返回 503 no_healthy_nodes；
// 2）流式半开探针已吐出有效词元后若客户端中途取消（499），节点保持健康闭合态不再跌回半开；
// 3）超长 probeTTL 封顶为 5 分钟，防止异常长超时把半开单探针锁死数十分钟。
func TestS87HalfOpenStreamProbeUnlocksOnFirstValidToken(t *testing.T) {
	for _, tc := range []struct {
		name    string
		path    string
		hdrName string
		body    string
	}{
		{
			name:    "OpenAI流式半开首字解锁",
			path:    "/v1/chat/completions",
			hdrName: "Authorization",
			body:    `{"model":"org/strata-ho","stream":true,"messages":[{"role":"user","content":"长回答"}]}`,
		},
		{
			name:    "Anthropic流式半开首字解锁",
			path:    "/v1/messages",
			hdrName: "x-api-key",
			body:    `{"model":"org/strata-ho","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"长回答"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
			th := 1
			cd := 60
			_, _ = svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{
				CircuitBreakerThreshold:       &th,
				CircuitBreakerCooldownSeconds: &cd,
			})

			firstTokenSent := make(chan struct{}, 1)
			releaseFirstStream := make(chan struct{})
			var reqSeq atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := reqSeq.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				if n == 1 {
					// 第 1 路（半开探针）：立即发出首有效词元，然后模拟长思考持续输出等待放行
					_, _ = io.WriteString(w, "data: {\"id\":\"s1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"首字已出\"},\"finish_reason\":null}]}\n\n")
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					select {
					case firstTokenSent <- struct{}{}:
					default:
					}
					select {
					case <-releaseFirstStream:
						_, _ = io.WriteString(w, "data: {\"id\":\"s1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"尾字\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					case <-r.Context().Done():
					}
					return
				}
				// 第 2 路并发请求（例如客户端后台标题生成或双槽并行对话）：应立即可通
				_, _ = io.WriteString(w, "data: {\"id\":\"s2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"并发放行\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer srv.Close()

			seedS68NodeAndDep(t, svc, "node-ho-stream", srv.URL, "dep-ho-stream", "org/strata-ho",
				"openai-chat", `{"parallel_slots":"2"}`, `{"engine":"strata","strata_family":"dsv41"}`, `{}`, 100, "")

			// 先令节点进入熔断并把冷却截止时间拨到过去，模拟 60s 冷却刚到期进入半开态
			svc.RecordNodeFailure(context.Background(), "node-ho-stream", "上游长预填充超时")
			svc.circuitMu.Lock()
			svc.circuits["node-ho-stream"].openUntil = time.Now().Add(-time.Second)
			svc.circuitMu.Unlock()

			// 发起第 1 路半开探针长流
			firstDone := make(chan int, 1)
			go func() {
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
				if tc.hdrName == "Authorization" {
					req.Header.Set("Authorization", "Bearer "+apiKey)
				} else {
					req.Header.Set(tc.hdrName, apiKey)
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				firstDone <- rec.Code
			}()

			// 等待第 1 路发出首有效词元并稍等其提交响应头
			select {
			case <-firstTokenSent:
			case <-time.After(3 * time.Second):
				close(releaseFirstStream)
				t.Fatalf("%s 未收到首有效词元", tc.name)
			}
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) && svc.IsCircuitOpen("node-ho-stream") {
				time.Sleep(10 * time.Millisecond)
			}
			if svc.IsCircuitOpen("node-ho-stream") {
				close(releaseFirstStream)
				t.Fatalf("%s 首有效词元已送达但熔断器仍处于半开锁定状态，将导致并发请求全吃 503 no_healthy_nodes", tc.name)
			}

			// 在第 1 路长流尚未结束时发起第 2 路并发请求：必须立即返回 200 而非 503 no_healthy_nodes！
			req2 := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			if tc.hdrName == "Authorization" {
				req2.Header.Set("Authorization", "Bearer "+apiKey)
			} else {
				req2.Header.Set(tc.hdrName, apiKey)
			}
			rec2 := httptest.NewRecorder()
			router.ServeHTTP(rec2, req2)
			close(releaseFirstStream)
			firstCode := <-firstDone

			if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "并发放行") {
				t.Fatalf("%s 在探针吐出首字后的并发请求被误拦：code=%d body=%s", tc.name, rec2.Code, rec2.Body.String())
			}
			if firstCode != http.StatusOK {
				t.Fatalf("%s 半开探针本身响应状态异常：code=%d", tc.name, firstCode)
			}
		})
	}

	t.Run("半开探针首字后客户端中途取消保持健康闭合且probeTTL不超5分钟上限", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		th := 1
		_, _ = svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{CircuitBreakerThreshold: &th})

		// 1. 验证 probeTTL 超长封顶（30 分钟请求不会锁死探针 30 分钟）
		svc.RecordNodeFailure(context.Background(), "node-ttl-cap", "502")
		svc.circuitMu.Lock()
		svc.circuits["node-ttl-cap"].openUntil = time.Now().Add(-time.Second)
		svc.circuitMu.Unlock()
		before := time.Now()
		tok, ok := svc.tryAcquireCircuitAttempt("node-ttl-cap", 30*time.Minute)
		if !ok || !tok.isHalfOpenProbe {
			t.Fatalf("冷却到期应认领半开探针")
		}
		svc.circuitMu.RLock()
		dl := svc.circuits["node-ttl-cap"].probeDeadline
		svc.circuitMu.RUnlock()
		if dl.Sub(before) > 5*time.Minute+5*time.Second {
			t.Fatalf("半开探针租约未封顶在 5 分钟内，实际租约=%v", dl.Sub(before))
		}

		// 2. 流式半开探针首字写出后客户端主动取消（499），节点应保持闭合健康而非留滞半开
		cancelCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"先回首字\"},\"finish_reason\":null}]}\n\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
		}))
		defer srv.Close()

		seedS68NodeAndDep(t, svc, "node-ho-cancel", srv.URL, "dep-ho-cancel", "org/ho-cancel",
			"openai-chat", `{}`, `{"engine":"strata","strata_family":"dsv41"}`, `{}`, 100, "")
		svc.RecordNodeFailure(context.Background(), "node-ho-cancel", "502")
		svc.circuitMu.Lock()
		svc.circuits["node-ho-cancel"].openUntil = time.Now().Add(-time.Second)
		svc.circuitMu.Unlock()

		// 使用自定义 recorder 在 WriteHeader(200) 后主动取消客户端上下文，模拟用户中途点停止
		rec := &s87CancelOnHeaderRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/ho-cancel","stream":true,"messages":[{"role":"user","content":"中途停"}]}`)).WithContext(cancelCtx)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		router.ServeHTTP(rec, req)

		svc.circuitMu.RLock()
		_, stillInCircuitMap := svc.circuits["node-ho-cancel"]
		svc.circuitMu.RUnlock()
		if stillInCircuitMap || svc.IsCircuitOpen("node-ho-cancel") {
			t.Fatalf("半开探针已吐出首字，客户端中途取消后节点应已恢复闭合健康，不应继续残留半开状态")
		}
	})
}

type s87CancelOnHeaderRecorder struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (r *s87CancelOnHeaderRecorder) WriteHeader(code int) {
	r.ResponseRecorder.WriteHeader(code)
	if code == http.StatusOK && r.cancel != nil {
		r.cancel()
	}
}
