package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestS85StrataGatewaySingleSlotDefaultAndRouting 验证核心逻辑④：
// 1. Strata 部署未显式声明多槽时，parseDeploymentRuntimeHints 默认返回 engineType="strata", parallelSlots=1；
// 2. 即使 params 传 parallel_slots="auto"，仍收敛为单槽 1（防止并发打穿热专家缓存与触发 #12038）；
// 3. cache_aware 路由在单槽 Strata 节点已有 1 个在途请求时自动溢出到空闲备卡。
func TestS85StrataGatewaySingleSlotDefaultAndRouting(t *testing.T) {
	eng, slots := parseDeploymentRuntimeHints(
		"ISTA-DASLab/NemoChonk-Nano-95B-A7B-Preview-GSQ-RCO-GGUF",
		`{"ctx_size":32768,"low_ram_mode":"auto"}`,
		`{"engine":"strata","strata_family":"nemochonk"}`,
		nil,
	)
	if eng != "strata" || slots != 1 {
		t.Fatalf("Strata 部署默认必须识别为 engine=strata 且 parallelSlots=1，实际 engine=%q slots=%d", eng, slots)
	}

	// parallel_slots="auto" 也必须收敛为单槽 1
	eng2, slots2 := parseDeploymentRuntimeHints(
		"ISTA-DASLab/Qwen3.8-Flash-Next-GSQ-RCO-GGUF",
		`{"parallel_slots":"auto"}`,
		`{"engine":"strata","strata_family":"qwen38"}`,
		nil,
	)
	if eng2 != "strata" || slots2 != 1 {
		t.Fatalf("Strata parallel_slots=auto 应收敛为单槽 1，实际 engine=%q slots=%d", eng2, slots2)
	}

	// 仅靠 strata_family 也能识别为 strata 单槽
	eng3, slots3 := parseDeploymentRuntimeHints("org/custom-strata", `{}`, `{"strata_family":"nemochonk"}`, nil)
	if eng3 != "strata" || slots3 != 1 {
		t.Fatalf("含 strata_family 的工作流应推断为 strata 单槽，实际 engine=%q slots=%d", eng3, slots3)
	}

	// 验证 cache_aware 在单槽 Strata 满载（inflight==1）时自动溢出至空闲备卡
	svc := NewService(nil)
	candidates := []RouteTarget{
		{DeploymentID: "dep-a", NodeID: "node-strata-a", ModelName: "ISTA-DASLab/NemoChonk-Nano-95B-A7B-Preview-GSQ-RCO-GGUF", EngineType: "strata", ParallelSlots: 1},
		{DeploymentID: "dep-b", NodeID: "node-strata-b", ModelName: "ISTA-DASLab/NemoChonk-Nano-95B-A7B-Preview-GSQ-RCO-GGUF", EngineType: "strata", ParallelSlots: 1},
	}
	// 先找出该亲和键原本命中的主卡，将其置为在途 1（单槽满载）后验证立刻溢出至另一张空闲备卡
	firstPick := svc.orderTargetsWithAffinity(candidates, "cache_aware", "affinity-key-fixed")[0].NodeID
	release := svc.beginNodeInFlight(firstPick)
	defer release()
	ordered := svc.orderTargetsWithAffinity(candidates, "cache_aware", "affinity-key-fixed")
	if len(ordered) != 2 || ordered[0].NodeID == firstPick {
		t.Fatalf("单槽 Strata 亲和主卡 %s 已满载(1/1)，cache_aware 应立即溢出首选空闲备卡，实际首位=%v", firstPick, ordered[0].NodeID)
	}
	if targetOverflowDelta(candidates[0]) != 1 {
		t.Fatalf("Strata 单槽部署 targetOverflowDelta 必须为 1，实际=%d", targetOverflowDelta(candidates[0]))
	}
}

// TestS85StrataUpstreamPayloadSanitizationAndReasoningPreservation 验证 Strata 转发载荷：
// 1. 覆写 model 为 Strata /v1/models 实际注册的全名别名；
// 2. 裁剪会被严格校验拒收的 chat_template_kwargs / enable_thinking / reasoning_budget / top_k；
// 3. 完整保留原生 reasoning_budget_tokens（含关思考置 0）与响应 reasoning_content。
func TestS85StrataUpstreamPayloadSanitizationAndReasoningPreservation(t *testing.T) {
	topK := 40
	budget := 2048
	temp := 0.6

	// 场景 A：开启思考 + 指定预算 + 热调带 top_k
	payloadOn := map[string]any{
		"model":    "NemoChonk-Nano-95B",
		"messages": []any{map[string]any{"role": "user", "content": "你好"}},
	}
	ApplyTuningToChatPayloadWithEngine(payloadOn, &RuntimeTuning{
		Temperature:     &temp,
		TopK:            &topK,
		ThinkingMode:    "on",
		ReasoningBudget: &budget,
	}, "strata")
	if _, exists := payloadOn["chat_template_kwargs"]; exists {
		t.Errorf("Strata 载荷不应携带 vLLM 专属 chat_template_kwargs: %+v", payloadOn)
	}
	if _, exists := payloadOn["enable_thinking"]; exists {
		t.Errorf("Strata 载荷不应携带 enable_thinking: %+v", payloadOn)
	}
	if _, exists := payloadOn["reasoning_budget"]; exists {
		t.Errorf("Strata 载荷不应携带冗余 reasoning_budget 别名: %+v", payloadOn)
	}
	if _, exists := payloadOn["top_k"]; exists {
		t.Errorf("Strata 载荷不应由热调注入非标准 top_k: %+v", payloadOn)
	}
	if got, ok := payloadOn["reasoning_budget_tokens"].(int); !ok || got != 2048 {
		t.Errorf("Strata 必须保留原生 reasoning_budget_tokens=2048，实际=%#v", payloadOn["reasoning_budget_tokens"])
	}
	if gotTemp, ok := payloadOn["temperature"].(float64); !ok || gotTemp != 0.6 {
		t.Errorf("标准 temperature 应保留 0.6，实际=%#v", payloadOn["temperature"])
	}

	// 场景 B：关闭思考 → reasoning_effort="none" 且绝不发 reasoning_budget_tokens=0（Strata 将 0 视为不限预算）
	payloadOff := map[string]any{
		"model":    "NemoChonk-Nano-95B",
		"messages": []any{map[string]any{"role": "user", "content": "你好"}},
		"thinking": map[string]any{"type": "disabled"},
	}
	ApplyTuningToChatPayloadWithEngine(payloadOff, nil, "strata")
	if got, ok := payloadOff["reasoning_effort"].(string); !ok || got != "none" {
		t.Errorf("Strata 关闭思考应映射为 reasoning_effort=\"none\"，实际=%#v", payloadOff["reasoning_effort"])
	}
	if _, exists := payloadOff["reasoning_budget_tokens"]; exists {
		t.Errorf("Strata 关闭思考严禁下发 reasoning_budget_tokens=0，实际=%#v", payloadOff["reasoning_budget_tokens"])
	}
	if _, exists := payloadOff["chat_template_kwargs"]; exists {
		t.Errorf("Strata 关闭思考不应携带 chat_template_kwargs")
	}

	// 场景 C：buildChatUpstreamRequest 对齐 model 为 target.ModelName
	var capturedBody map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"答案","reasoning_content":"思考过程"}}]}`)
	}))
	defer up.Close()

	svc := &Service{httpClient: up.Client()}
	req, err := svc.buildChatUpstreamRequest(context.Background(), RouteTarget{
		ModelName:   "ISTA-DASLab/NemoChonk-Nano-95B-A7B-Preview-GSQ-RCO-GGUF",
		EndpointURL: up.URL,
		EngineType:  "strata",
		Tuning:      &RuntimeTuning{TopK: &topK, ReasoningBudget: &budget},
	}, map[string]any{
		"model":    "NemoChonk-Nano-95B-A7B-Preview-GSQ-RCO-GGUF",
		"messages": []any{map[string]any{"role": "user", "content": "1+1?"}},
	})
	if err != nil {
		t.Fatalf("构建 Strata 上游请求失败: %v", err)
	}
	resp, err := up.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if capturedBody["model"] != "ISTA-DASLab/NemoChonk-Nano-95B-A7B-Preview-GSQ-RCO-GGUF" {
		t.Fatalf("Strata 上游 model 别名未对齐目标全名，实际=%v", capturedBody["model"])
	}
	if _, bad := capturedBody["top_k"]; bad {
		t.Errorf("buildChatUpstreamRequest 仍泄露了 top_k: %+v", capturedBody)
	}
	if capturedBody["reasoning_budget_tokens"] != float64(2048) {
		t.Errorf("buildChatUpstreamRequest 未透传 reasoning_budget_tokens=2048: %+v", capturedBody)
	}

	// 验证响应 reasoning_content 保留与镜像
	respObj := map[string]any{
		"choices": []any{
			map[string]any{
				"message": map[string]any{
					"role":              "assistant",
					"content":           "2",
					"reasoning_content": "心算 1+1=2",
				},
			},
		},
	}
	MirrorChatReasoningResponse(respObj)
	msg := respObj["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg["reasoning_content"] != "心算 1+1=2" || msg["reasoning"] != "心算 1+1=2" {
		t.Fatalf("Strata 原生 reasoning_content 应完整保留并镜像，实际=%+v", msg)
	}
}

// TestS85StrataNativeTimingsAndFatal500Classification 验证 Strata 完整/精简 timings 采集与底层崩溃部署级隔离。
func TestS85StrataNativeTimingsAndFatal500Classification(t *testing.T) {
	// 完整版 timings（含 _n/_ms 与 _per_second）
	ntFull := engineTimings("dep-strata-1", map[string]any{
		"timings": map[string]any{
			"prompt_n":             128.0,
			"prompt_ms":            250.0,
			"prompt_per_second":    512.0,
			"predicted_n":          64.0,
			"predicted_ms":         1000.0,
			"predicted_per_second": 64.0,
		},
	})
	if ntFull.deploymentID != "dep-strata-1" || ntFull.promptTPS == nil || *ntFull.promptTPS != 512.0 || ntFull.generationTPS == nil || *ntFull.generationTPS != 64.0 {
		t.Fatalf("完整版 Strata timings 采纳异常: %+v", ntFull)
	}

	// 精简版 timings（仅提供 prompt_per_second / predicted_per_second）
	ntRateOnly := engineTimings("dep-strata-2", map[string]any{
		"timings": map[string]any{
			"prompt_per_second":    480.5,
			"predicted_per_second": 62.3,
		},
	})
	if ntRateOnly.deploymentID != "dep-strata-2" || ntRateOnly.promptTPS == nil || *ntRateOnly.promptTPS != 480.5 || ntRateOnly.generationTPS == nil || *ntRateOnly.generationTPS != 62.3 {
		t.Fatalf("精简版 Strata timings（仅 *_per_second）采纳异常: %+v", ntRateOnly)
	}

	// 非法速率（0 或字符串）仍拒绝
	ntBad := engineTimings("dep-strata-bad", map[string]any{
		"timings": map[string]any{
			"prompt_per_second":    0.0,
			"predicted_per_second": "bad",
		},
	})
	if ntBad.deploymentID != "" {
		t.Fatalf("非法 timings 不应采纳: %+v", ntBad)
	}

	// Strata 底层崩溃 HTTP 500 触发部署级隔离而不连坐整张显卡
	upErr := ClassifyUpstreamHTTPStatus("对话推理引擎", 500, []byte(`{"error":{"message":"thread 'worker' panicked at strata_engine: no host memory"}}`))
	if upErr.ShouldTripCircuit || !upErr.ShouldFailover || !upErr.ShouldTripDeployment {
		t.Fatalf("Strata 底层崩溃 500 应触发部署级隔离与故障转移且不连坐整卡: %+v", upErr)
	}
	if !strings.Contains(upErr.Message, "HTTP 500") {
		t.Errorf("错误消息异常: %s", upErr.Message)
	}
}
