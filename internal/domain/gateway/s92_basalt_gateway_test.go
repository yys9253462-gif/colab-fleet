// 包 gateway S92 回归测试：覆盖 EngineBasalt 引擎识别、默认并发槽位、热调与思考链规范化、
// OpenAI / Anthropic 兼容端到端转发（含流式与原生 timings）以及引擎级致命 500 故障分类。
package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestS92BasaltRoutingHintsThinkingNormalizationAndTuning(t *testing.T) {
	const model = "jesdga/Qwen4-35B-A3B-Basalt"

	// 1. 引擎类型归一化与运行时提示解析（默认 4 路并发，兼容 parallel_slots / max_running）
	if got := normalizeEngineType("basalt"); got != "basalt" {
		t.Fatalf("normalizeEngineType(basalt) 应返回 basalt，实际=%q", got)
	}
	eng, slots := parseDeploymentRuntimeHints(model, `{}`, `{"engine":"basalt","basalt_variant":"NVFP4"}`, nil)
	if eng != "basalt" || slots != 4 {
		t.Fatalf("Basalt 默认运行时提示应为 engine=basalt slots=4，实际 engine=%q slots=%d", eng, slots)
	}
	eng2, slots2 := parseDeploymentRuntimeHints(model, `{"max_running":8}`, `{"basalt_drafter":"dflash2"}`, nil)
	if eng2 != "basalt" || slots2 != 8 {
		t.Fatalf("Basalt 显式 max_running=8 解析异常: engine=%q slots=%d", eng2, slots2)
	}

	// 2. isManagedSpeechTargetWithWF 不得将 Basalt 误判为音频托管引擎
	if isManagedSpeechTargetWithWF(RouteTarget{ModelName: model, GatewayProtocol: "openai-audio"}, "custom", 0, "audio", map[string]any{"engine": string(catalog.EngineBasalt)}) {
		t.Fatal("EngineBasalt 不应被归类为托管语音合成引擎")
	}

	// 3. 热调注入与思考链归一化（保留 top_k / temperature / 思考开关与预算透传）
	temp := 0.65
	topK := 40
	budget := 2048
	tuning := &RuntimeTuning{
		Temperature:     &temp,
		TopK:            &topK,
		ThinkingMode:    "on",
		ReasoningEffort: "medium",
		ReasoningBudget: &budget,
	}
	payload := map[string]any{
		"model":    model,
		"messages": []any{map[string]any{"role": "user", "content": "请分析架构"}},
	}
	ApplyTuningToChatPayloadWithEngine(payload, tuning, "basalt")
	if payload["temperature"] != 0.65 || payload["top_k"] != 40 {
		t.Fatalf("Basalt 应支持 temperature 与 top_k 热调注入，实际=%+v", payload)
	}
	if payload["reasoning_budget_tokens"] != 2048 {
		t.Fatalf("Basalt 应透传 reasoning_budget_tokens=2048，实际=%#v", payload["reasoning_budget_tokens"])
	}
	ctk, _ := payload["chat_template_kwargs"].(map[string]any)
	if ctk == nil || ctk["enable_thinking"] != true {
		t.Fatalf("Basalt 开启思考应写入 chat_template_kwargs.enable_thinking=true，实际=%+v", payload)
	}

	// 关闭思考（Anthropic thinking.disabled）在 Basalt 上正确归一化
	disablePayload := map[string]any{
		"model":    model,
		"thinking": map[string]any{"type": "disabled"},
		"messages": []any{map[string]any{"role": "user", "content": "直接给答案"}},
	}
	ApplyTuningToChatPayloadWithEngine(disablePayload, nil, "basalt")
	if _, hasThinking := disablePayload["thinking"]; hasThinking {
		t.Fatal("归一化后应移除顶层 thinking 对象")
	}
	ctkOff, _ := disablePayload["chat_template_kwargs"].(map[string]any)
	if ctkOff == nil || ctkOff["enable_thinking"] != false || ctkOff["reasoning_effort"] != "none" {
		t.Fatalf("Basalt 关闭思考归一化异常: %+v", disablePayload)
	}

	// 4. 致命 500 识别（basalt_engine / libcublas.so.13 触发部署级熔断与故障转移）
	stErr := ClassifyUpstreamHTTPStatus("对话服务", http.StatusInternalServerError, []byte(`{"error":{"message":"basalt_engine panicked: libcublas.so.13 init failed"}}`))
	if !stErr.ShouldFailover || !stErr.ShouldTripDeployment || stErr.ShouldTripCircuit {
		t.Fatalf("Basalt 致命 500 应触发部署级故障转移与隔离熔断（不连坐节点），实际=%+v", stErr)
	}
}

func TestS92BasaltEndToEndOpenAIAndAnthropicForwarding(t *testing.T) {
	const model = "jesdga/Qwen4-35B-A3B-Basalt"
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)

	var lastReq map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lastReq = nil
		_ = json.Unmarshal(raw, &lastReq)
		if stream, _ := lastReq["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"cmpl-b-sse\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"你好，Basalt 就绪\"},\"finish_reason\":null}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"cmpl-b-sse\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5},\"timings\":{\"prompt_per_second\":1850.0,\"predicted_per_second\":224.5}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"cmpl-b-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"42"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":2},"timings":{"prompt_per_second":1900.0,"predicted_per_second":230.0}}`)
	}))
	defer up.Close()

	seedS68NodeAndDep(t, svc, "node-g4-gw-s92", up.URL, "dep-basalt-gw-s92", model, "openai-chat",
		`{"ctx_size":131072,"parallel_slots":"4","basalt_variant":"NVFP4","basalt_drafter":"dflash2","basalt_ple_io":"ram"}`,
		`{"engine":"basalt","basalt_variant":"NVFP4","basalt_drafter":"dflash2","basalt_ple_io":"ram"}`,
		`{"temperature":0.5,"top_k":32,"thinking_mode":"off"}`, 100, "")

	// 1. OpenAI 非流式转发 + 热调注入核验
	reqOAI := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"答案是多少"}]}`))
	reqOAI.Header.Set("Authorization", "Bearer "+apiKey)
	recOAI := httptest.NewRecorder()
	router.ServeHTTP(recOAI, reqOAI)
	if recOAI.Code != http.StatusOK || !strings.Contains(recOAI.Body.String(), `"42"`) {
		t.Fatalf("OpenAI 非流式发往 Basalt 失败: code=%d body=%s", recOAI.Code, recOAI.Body.String())
	}
	if lastReq["temperature"] != 0.5 || lastReq["top_k"] != float64(32) {
		t.Fatalf("OpenAI 发往 Basalt 未应用热调参数: %+v", lastReq)
	}
	if ctk, _ := lastReq["chat_template_kwargs"].(map[string]any); ctk == nil || ctk["enable_thinking"] != false {
		t.Fatalf("OpenAI 热调关闭思考未透传至 Basalt 上游: %+v", lastReq)
	}

	// 2. OpenAI 流式 SSE 转发
	reqSSE := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"`+model+`","stream":true,"messages":[{"role":"user","content":"流式测试"}]}`))
	reqSSE.Header.Set("Authorization", "Bearer "+apiKey)
	recSSE := httptest.NewRecorder()
	router.ServeHTTP(recSSE, reqSSE)
	if recSSE.Code != http.StatusOK || !strings.Contains(recSSE.Body.String(), "Basalt 就绪") || !strings.Contains(recSSE.Body.String(), "[DONE]") {
		t.Fatalf("OpenAI 流式发往 Basalt 失败: code=%d body=%s", recSSE.Code, recSSE.Body.String())
	}

	// 3. Anthropic /v1/messages 协议兼容转发
	reqAnth := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"`+model+`","max_tokens":64,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"Anthropic 兼容测试"}]}`))
	reqAnth.Header.Set("x-api-key", apiKey)
	recAnth := httptest.NewRecorder()
	router.ServeHTTP(recAnth, reqAnth)
	if recAnth.Code != http.StatusOK || !strings.Contains(recAnth.Body.String(), "42") {
		t.Fatalf("Anthropic /v1/messages 发往 Basalt 失败: code=%d body=%s", recAnth.Code, recAnth.Body.String())
	}
	if ctk, _ := lastReq["chat_template_kwargs"].(map[string]any); ctk == nil || ctk["enable_thinking"] != false {
		t.Fatalf("Anthropic 关思考发往 Basalt 归一化异常: %+v", lastReq)
	}
}
