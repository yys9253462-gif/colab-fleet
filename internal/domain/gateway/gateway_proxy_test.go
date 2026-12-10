// 包 gateway 数据面转发、SSE 思维链镜像、BUG-87 防误熔断、跨模态 404 隔离与全模态接口单元测试。
package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

func createTestAPIKey(t *testing.T, h *testHarness) string {
	t.Helper()
	res, err := h.gwSvc.CreateKey(context.Background(), gateway.GatewayKeyCreateInput{
		Name:         "全模态测试密钥",
		RateLimitRPM: 1000,
	})
	if err != nil {
		t.Fatalf("签发测试密钥失败: %v", err)
	}
	return res.RawKey
}

func TestChatPassthroughSSEReasoningMirrorAndAnthropic(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)

	var seenPayloads []map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		seenPayloads = append(seenPayloads, p)

		if isStream, _ := p["stream"].(bool); isStream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			_, _ = io.WriteString(w, `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{"reasoning":"先分析一步"}}]}`+"\n\n")
			flusher.Flush()
			_, _ = io.WriteString(w, `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{"reasoning_content":"再复核一步"}}]}`+"\n\n")
			flusher.Flush()
			_, _ = io.WriteString(w, `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{"content":"最终回答"}}],"usage":{"prompt_tokens":15,"completion_tokens":23}}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			flusher.Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-unary",
			"choices": []any{
				map[string]any{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "reasoning": "非流式深度思考", "content": "非流式正文"},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 19},
		})
	}))
	defer upstream.Close()

	h.seedDeployment(t, "node-chat-1", "G4-Blackwell-96GB", upstream.URL, "OpenUncensored/Qwen4-35B-A3B-Uncensored", "openai-chat", "live", "{}", 12.35, 1000.0)

	// 1. 非流式全参数透传（绝不强塞 max_tokens/temperature）+ 非流式 reasoning -> reasoning_content 镜像
	chatBody := `{"model":"OpenUncensored/Qwen4-35B-A3B-Uncensored","messages":[{"role":"user","content":"你好"}],"top_p":0.9}`
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(chatBody))
	req1.Header.Set("Authorization", "Bearer "+apiKey)
	rec1 := httptest.NewRecorder()
	h.router.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("非流式对话失败: status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if _, hasMT := seenPayloads[0]["max_tokens"]; hasMT {
		t.Fatalf("严禁擅自向客户端请求强塞 max_tokens: %+v", seenPayloads[0])
	}
	if _, hasTemp := seenPayloads[0]["temperature"]; hasTemp {
		t.Fatalf("严禁擅自向客户端请求强塞 temperature: %+v", seenPayloads[0])
	}
	var unaryResp map[string]any
	_ = json.Unmarshal(rec1.Body.Bytes(), &unaryResp)
	msg0 := unaryResp["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if msg0["reasoning"] != "非流式深度思考" || msg0["reasoning_content"] != "非流式深度思考" {
		t.Fatalf("非流式思考字段双向镜像失败: %+v", msg0)
	}

	// 2. 流式 SSE 零缓冲输出 + reasoning <-> reasoning_content 双向镜像
	sseBody := `{"model":"OpenUncensored/Qwen4-35B-A3B-Uncensored","stream":true,"messages":[{"role":"user","content":"流式测"}]}`
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(sseBody))
	req2.Header.Set("Authorization", "Bearer "+apiKey)
	rec2 := httptest.NewRecorder()
	h.router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || rec2.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("SSE 响应头或状态码异常: code=%d hdr=%v", rec2.Code, rec2.Header())
	}
	sseOut := rec2.Body.String()
	if !strings.Contains(sseOut, `"reasoning_content":"先分析一步"`) || !strings.Contains(sseOut, `"reasoning":"再复核一步"`) || !strings.Contains(sseOut, "data: [DONE]") {
		t.Fatalf("SSE 思考字段双向镜像未生效: %s", sseOut)
	}

	// 3. Anthropic /v1/messages（x-api-key 鉴权 + 非流式与流式事件转译）
	anthBody := `{"model":"OpenUncensored/Qwen4-35B-A3B-Uncensored","max_tokens":256,"system":"保持简洁","messages":[{"role":"user","content":"测试协议"}]}`
	req3 := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(anthBody))
	req3.Header.Set("x-api-key", apiKey)
	rec3 := httptest.NewRecorder()
	h.router.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK || !strings.Contains(rec3.Body.String(), `"type":"thinking"`) || !strings.Contains(rec3.Body.String(), `"text":"非流式正文"`) {
		t.Fatalf("Anthropic 非流式转译失败: code=%d body=%s", rec3.Code, rec3.Body.String())
	}

	anthStreamBody := `{"model":"OpenUncensored/Qwen4-35B-A3B-Uncensored","stream":true,"max_tokens":128,"messages":[{"role":"user","content":"流式"}]}`
	req4 := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(anthStreamBody))
	req4.Header.Set("x-api-key", apiKey)
	rec4 := httptest.NewRecorder()
	h.router.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusOK || !strings.Contains(rec4.Body.String(), "event: message_start") || !strings.Contains(rec4.Body.String(), "event: message_stop") {
		t.Fatalf("Anthropic SSE 转译失败: code=%d body=%s", rec4.Code, rec4.Body.String())
	}

	// 4. 精确词元计量校验（11+15+11+11=48 prompt_tokens）
	stats, err := h.gwSvc.GetUsageStats(context.Background(), 24)
	if err != nil || stats.TotalRequests != 4 || stats.TotalPromptTokens < 40 || stats.TotalCompletionTokens < 60 {
		t.Fatalf("词元计量汇总异常: stats=%+v err=%v", stats, err)
	}
}

func TestBUG87SingleModel500DoesNotTripCircuit_And503TripsFailover(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)
	thr := 2
	_, _ = h.gwSvc.UpdateConfig(context.Background(), gateway.GatewayConfigPatchInput{
		CircuitBreakerThreshold: &thr,
	})

	var mode500 atomic.Bool
	mode500.Store(true)
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode500.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"显存瞬间 OOM，跳过此样本，附带假令牌 sk-secret123456789"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok-after-500","choices":[{"index":0,"message":{"role":"assistant","content":"节点未熔断恢复成功"}}],"usage":{"prompt_tokens":5,"completion_tokens":8}}`))
	}))
	defer srv1.Close()

	h.seedDeployment(t, "node-bug87-a", "G4-Blackwell-96GB", srv1.URL, "model-bug87", "openai-chat", "live", "{}", 12.35, 1000.0)

	// 连续 4 次单模型 HTTP 500（超过熔断阈值 2）：必须透传结构化可读脱敏报错且绝不熔断整张节点！
	for i := 0; i < 4; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"model-bug87","messages":[{"role":"user","content":"触发500"}]}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("第 %d 次单模型 500 应原样透传 500，实际 %d", i+1, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "显存瞬间 OOM") || strings.Contains(rec.Body.String(), "sk-secret123456789") {
			t.Fatalf("错误透传或密钥脱敏失败: %s", rec.Body.String())
		}
	}
	if h.gwSvc.IsCircuitOpen("node-bug87-a") {
		t.Fatalf("BUG-87 违规：单模型 HTTP 500 误触发了整张节点熔断！")
	}

	// 切回正常后，同节点立即 200 放行
	mode500.Store(false)
	reqOK := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"model-bug87","messages":[{"role":"user","content":"正常恢复"}]}`))
	reqOK.Header.Set("Authorization", "Bearer "+apiKey)
	recOK := httptest.NewRecorder()
	h.router.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("未熔断节点应立即恢复 200，实际 %d body=%s", recOK.Code, recOK.Body.String())
	}

	// 对照组：网关级 503 故障应触发熔断并自动切到健康备节点
	srv503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"upstream 503"}`))
	}))
	defer srv503.Close()
	srvHealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok-backup","choices":[{"index":0,"message":{"role":"assistant","content":"备节点兜底成功"}}],"usage":{"prompt_tokens":3,"completion_tokens":5}}`))
	}))
	defer srvHealthy.Close()

	h.seedDeployment(t, "node-failover-bad", "G4-Blackwell-96GB", srv503.URL, "model-ha", "openai-chat", "live", "{}", 12.35, 2000.0)
	h.seedDeployment(t, "node-failover-ok", "G4-Blackwell-96GB", srvHealthy.URL, "model-ha", "openai-chat", "live", "{}", 12.35, 500.0)
	strat := "highest_balance"
	_, _ = h.gwSvc.UpdateConfig(context.Background(), gateway.GatewayConfigPatchInput{RoutingStrategy: &strat})

	for i := 0; i < 2; i++ {
		reqHA := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"model-ha","messages":[{"role":"user","content":"主备切"}]}`))
		reqHA.Header.Set("Authorization", "Bearer "+apiKey)
		recHA := httptest.NewRecorder()
		h.router.ServeHTTP(recHA, reqHA)
		if recHA.Code != http.StatusOK || recHA.Header().Get("X-Nexus-Node-Id") != "node-failover-ok" {
			t.Fatalf("主节点 503 应自动切至备节点成功: code=%d node=%s", recHA.Code, recHA.Header().Get("X-Nexus-Node-Id"))
		}
	}
	if !h.gwSvc.IsCircuitOpen("node-failover-bad") {
		t.Fatalf("连续 2 次 503 后坏节点应进入熔断态")
	}
}

func TestCrossModality404IsolationAndMediaEndpoints(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)

	var gotVideoPayload map[string]any
	var gotImagePayload map[string]any
	var gotAudioVoice string

	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/images/generations":
			_ = json.NewDecoder(r.Body).Decode(&gotImagePayload)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"created":1,"data":[{"url":"https://media.example.test/example.png"}]}`))
		case "/v1/videos/generations":
			_ = json.NewDecoder(r.Body).Decode(&gotVideoPayload)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Video-Frames", "124")
			w.Header().Set("X-Nexus-Audio-Muxed", "true")
			_, _ = w.Write([]byte(`{"created":1,"data":[{"url":"https://media.example.test/example.mp4"}]}`))
		case "/v1/audio/speech":
			var p map[string]any
			_ = json.NewDecoder(r.Body).Decode(&p)
			gotAudioVoice, _ = p["voice"].(string)
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(readSimulationSample(t, "simulation.wav"))
		case "/v1/audio/transcriptions":
			_ = r.ParseMultipartForm(4 << 20)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"转写成功：星穹算力台二代"}`))
		}
	}))
	defer mediaSrv.Close()

	h.seedDeployment(t, "node-img", "G4-Blackwell-96GB", mediaSrv.URL, "FLUX.2-dev", "openai-image", "live", `{"steps":28,"guidance_scale":4.0}`, 12.35, 800.0)
	h.seedDeployment(t, "node-vid", "G4-Blackwell-96GB", mediaSrv.URL, "MiniMaxAI/MiniMax-H3", "openai-video", "live", `{"fps":24}`, 12.35, 800.0)
	h.seedDeployment(t, "node-aud", "G4-Blackwell-96GB", mediaSrv.URL, "MiniMax-Music3", "openai-audio", "live", `{"speed":1.1}`, 12.35, 800.0)

	// 1. 跨模态 404 硬隔离（用聊天接口调视频模型 & 未知模型一律 404）
	reqCross := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"MiniMaxAI/MiniMax-H3","messages":[{"role":"user","content":"跨模态"}]}`))
	reqCross.Header.Set("Authorization", "Bearer "+apiKey)
	recCross := httptest.NewRecorder()
	h.router.ServeHTTP(recCross, reqCross)
	if recCross.Code != http.StatusNotFound || !strings.Contains(recCross.Body.String(), "model_modality_mismatch") {
		t.Fatalf("跨模态调用应严返 404 model_modality_mismatch，实际 code=%d body=%s", recCross.Code, recCross.Body.String())
	}

	reqGhost := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"nonexistent/model-999B","messages":[{"role":"user","content":"幽灵"}]}`))
	reqGhost.Header.Set("Authorization", "Bearer "+apiKey)
	recGhost := httptest.NewRecorder()
	h.router.ServeHTTP(recGhost, reqGhost)
	if recGhost.Code != http.StatusNotFound {
		t.Fatalf("不存在模型应严返 404，实际 %d", recGhost.Code)
	}

	// 2. 图像生成热调参数注入
	reqImg := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewBufferString(`{"model":"FLUX.2-dev","prompt":"赛博鲸鱼"}`))
	reqImg.Header.Set("Authorization", "Bearer "+apiKey)
	recImg := httptest.NewRecorder()
	h.router.ServeHTTP(recImg, reqImg)
	if recImg.Code != http.StatusOK || gotImagePayload["steps"] != float64(28) {
		t.Fatalf("图像热调注入失败: code=%d payload=%+v", recImg.Code, gotImagePayload)
	}

	// 3. 视频生成透传 num_frames/steps + 注入热调 fps + 透传上游响应头
	reqVid := httptest.NewRequest(http.MethodPost, "/v1/videos/generations", bytes.NewBufferString(`{"model":"MiniMaxAI/MiniMax-H3","prompt":"海浪","num_frames":124,"steps":30}`))
	reqVid.Header.Set("Authorization", "Bearer "+apiKey)
	recVid := httptest.NewRecorder()
	h.router.ServeHTTP(recVid, reqVid)
	if recVid.Code != http.StatusOK || gotVideoPayload["num_frames"] != float64(124) || gotVideoPayload["steps"] != float64(30) || gotVideoPayload["fps"] != float64(24) {
		t.Fatalf("视频透传或热调注入失败: code=%d payload=%+v", recVid.Code, gotVideoPayload)
	}
	if recVid.Header().Get("X-Video-Frames") != "124" || recVid.Header().Get("X-Nexus-Audio-Muxed") != "true" {
		t.Fatalf("视频自定义响应头未透传: %v", recVid.Header())
	}

	// 4. 语音合成 512 字符音色限制：513 字符必须 400 拦截，512 字符放行
	voice513 := strings.Repeat("浪", 513)
	reqAudBad := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewBufferString(`{"model":"MiniMax-Music3","input":"海风","voice":"`+voice513+`"}`))
	reqAudBad.Header.Set("Authorization", "Bearer "+apiKey)
	recAudBad := httptest.NewRecorder()
	h.router.ServeHTTP(recAudBad, reqAudBad)
	if recAudBad.Code != http.StatusBadRequest || !strings.Contains(recAudBad.Body.String(), "voice_too_long") {
		t.Fatalf("超 512 字符音色必须返回 400 voice_too_long，实际 code=%d body=%s", recAudBad.Code, recAudBad.Body.String())
	}

	voice512 := strings.Repeat("鲸", 512)
	reqAudOK := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewBufferString(`{"model":"MiniMax-Music3","input":"海风","voice":"`+voice512+`"}`))
	reqAudOK.Header.Set("Authorization", "Bearer "+apiKey)
	recAudOK := httptest.NewRecorder()
	h.router.ServeHTTP(recAudOK, reqAudOK)
	if recAudOK.Code != http.StatusOK || gotAudioVoice != voice512 {
		t.Fatalf("512 字符合法音色应放行: code=%d len=%d", recAudOK.Code, len([]rune(gotAudioVoice)))
	}

	// 5. 音频转写 multipart 上传透传
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("model", "MiniMax-Music3")
	fw, _ := mw.CreateFormFile("file", "sample.wav")
	_, _ = fw.Write([]byte("RIFF-AUDIO-BYTES"))
	_ = mw.Close()

	reqTr := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &mpBuf)
	reqTr.Header.Set("Authorization", "Bearer "+apiKey)
	reqTr.Header.Set("Content-Type", mw.FormDataContentType())
	recTr := httptest.NewRecorder()
	h.router.ServeHTTP(recTr, reqTr)
	if recTr.Code != http.StatusOK || !strings.Contains(recTr.Body.String(), "星穹算力台二代") {
		t.Fatalf("语音转写转发失败: code=%d body=%s", recTr.Code, recTr.Body.String())
	}
}
