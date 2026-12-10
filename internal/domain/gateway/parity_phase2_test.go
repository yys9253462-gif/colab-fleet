package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func f64p(v float64) *float64 { return &v }
func intp(v int) *int         { return &v }
func i64p(v int64) *int64     { return &v }

func TestAllFourModalitiesRuntimeTuningDirectCoverage(t *testing.T) {
	// 1. 对话模态：中性零干预、兜底补全、强覆写与 thinking_mode 开关
	neutral := map[string]any{"model": "Qwen/Qwen3-14B", "messages": []any{}}
	gateway.ApplyTuningToChatPayload(neutral, &gateway.RuntimeTuning{ThinkingMode: "auto"})
	if _, hasTemp := neutral["temperature"]; hasTemp {
		t.Fatalf("中性 auto 调优不应写入未配置的 temperature: %+v", neutral)
	}

	chatPayload := map[string]any{"model": "Qwen/Qwen3-14B", "temperature": 0.9}
	gateway.ApplyTuningToChatPayload(chatPayload, &gateway.RuntimeTuning{
		ThinkingMode: "off",
		Temperature:  f64p(0.2),
		TopP:         f64p(0.85),
		TopK:         intp(32),
		MaxTokens:    intp(1024),
	})
	// 未开 override_client：已传 temperature 保留 0.9，未传 top_p/top_k/max_tokens 自动兜底补全
	if chatPayload["temperature"] != 0.9 || chatPayload["top_p"] != 0.85 || chatPayload["top_k"] != 32 || chatPayload["max_tokens"] != 1024 {
		t.Fatalf("对话兜底补全行为不符预期: %+v", chatPayload)
	}
	ctk, _ := chatPayload["chat_template_kwargs"].(map[string]any)
	if ctk == nil || ctk["enable_thinking"] != false {
		t.Fatalf("thinking_mode=off 未注入 chat_template_kwargs.enable_thinking=false: %+v", chatPayload)
	}

	// 开启 override_client 强覆写客户端参数
	gateway.ApplyTuningToChatPayload(chatPayload, &gateway.RuntimeTuning{
		OverrideClient: true,
		ThinkingMode:   "on",
		Temperature:    f64p(0.3),
	})
	if chatPayload["temperature"] != 0.3 {
		t.Fatalf("override_client=true 未强覆写 temperature: %+v", chatPayload)
	}

	// 2. 图像模态：兜底与强覆写
	imgPayload := map[string]any{"prompt": "cyberpunk cat", "steps": 12}
	gateway.ApplyTuningToImagePayload(imgPayload, &gateway.RuntimeTuning{
		Steps:         intp(28),
		GuidanceScale: f64p(4.5),
		Seed:          i64p(42),
		Resolution:    "1024x1024",
		N:             intp(2),
	})
	if imgPayload["steps"] != 12 || imgPayload["guidance_scale"] != 4.5 || imgPayload["seed"] != int64(42) || imgPayload["size"] != "1024x1024" || imgPayload["n"] != 2 {
		t.Fatalf("图像模态兜底热调不符预期: %+v", imgPayload)
	}
	gateway.ApplyTuningToImagePayload(imgPayload, &gateway.RuntimeTuning{OverrideClient: true, Steps: intp(30)})
	if imgPayload["steps"] != 30 {
		t.Fatalf("图像模态 override_client 未覆写 steps: %+v", imgPayload)
	}

	// 3. 视频模态：steps/frames/fps/guidance_scale/seed/resolution 全覆盖
	vidPayload := map[string]any{"prompt": "ocean waves", "fps": 16}
	gateway.ApplyTuningToVideoPayload(vidPayload, &gateway.RuntimeTuning{
		Steps:         intp(24),
		Frames:        intp(124),
		FPS:           intp(24),
		GuidanceScale: f64p(5.0),
		Seed:          i64p(777),
		Resolution:    "1280x720",
	})
	if vidPayload["fps"] != 16 || vidPayload["steps"] != 24 || vidPayload["frames"] != 124 || vidPayload["resolution"] != "1280x720" || vidPayload["width"] != 1280 || vidPayload["height"] != 720 || vidPayload["seed"] != int64(777) {
		t.Fatalf("视频模态兜底热调不符预期: %+v", vidPayload)
	}
	gateway.ApplyTuningToVideoPayload(vidPayload, &gateway.RuntimeTuning{OverrideClient: true, FPS: intp(24)})
	if vidPayload["fps"] != 24 {
		t.Fatalf("视频模态 override_client 未覆写 fps: %+v", vidPayload)
	}

	// 4. 音频模态：voice/speed/response_format 兜底与强覆写
	audPayload := map[string]any{"input": "你好星穹", "speed": 1.2}
	gateway.ApplyTuningToAudioPayload(audPayload, &gateway.RuntimeTuning{
		Voice:          "zf_xiaoxiao",
		Speed:          f64p(1.0),
		ResponseFormat: "mp3",
	})
	if audPayload["speed"] != 1.2 || audPayload["voice"] != "zf_xiaoxiao" || audPayload["response_format"] != "mp3" {
		t.Fatalf("音频模态兜底热调不符预期: %+v", audPayload)
	}
	gateway.ApplyTuningToAudioPayload(audPayload, &gateway.RuntimeTuning{OverrideClient: true, Speed: f64p(0.95)})
	if audPayload["speed"] != 0.95 {
		t.Fatalf("音频模态 override_client 未覆写 speed: %+v", audPayload)
	}
}

func TestStreamUsageTrailingChunkMultimodalModelsScopeAndParallelPing(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_parity.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	// 上游模拟 vLLM：流式输出一条正文帧 + 一条不含 choices（choices=null）的纯 usage 统计尾帧 + [DONE]
	fastChatUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"Qwen/Qwen3-14B"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"cmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"你好\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"cmpl-1\",\"choices\":null,\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":34}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer fastChatUp.Close()

	// 慢视频节点故意阻塞 3 秒，用于验证全池并行探活绝不被慢卡拖死
	slowVidUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer slowVidUp.Close()

	now := core.UTCNowISO()
	if _, err := store.SQL.Exec(`INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status, mode, verified_stopped, endpoint_url, last_heartbeat_at, created_at, updated_at)
		VALUES ('n-slow', '慢视频卡', 'colab', 'G4-Blackwell-96GB', 96, 10, 195, 20, 10, 12.35, 'running', 'live', 0, ?, ?, ?, ?),
		       ('n-fast', '快对话卡', 'colab', 'L4', 24, 10, 195, 20, 10, 4.82, 'running', 'live', 0, ?, ?, ?, ?)`,
		slowVidUp.URL, now, now, now, fastChatUp.URL, now, now, now); err != nil {
		t.Fatalf("插入节点失败: %v", err)
	}
	// 慢卡先建（ORDER BY created_at DESC 排在前面，如果串行必卡 3 秒）
	if _, err := store.SQL.Exec(`INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, access_url, model_name, gateway_base_url, gateway_endpoint_url, gateway_protocol, mode, created_at)
		VALUES ('dep-slow', 'r-v', '视频模型', 'n-slow', '慢视频卡', 'running', ?, 'MiniMaxAI/MiniMax-H3', ?, ?, 'openai-video', 'live', '2026-12-09T12:00:02Z'),
		       ('dep-fast', 'r-c', '千问模型', 'n-fast', '快对话卡', 'running', ?, 'Qwen/Qwen3-14B', ?, ?, 'openai-chat', 'live', '2026-12-09T12:00:01Z')`,
		slowVidUp.URL, slowVidUp.URL, slowVidUp.URL, fastChatUp.URL, fastChatUp.URL, fastChatUp.URL); err != nil {
		t.Fatalf("插入部署失败: %v", err)
	}

	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))
	r := chi.NewRouter()
	gateway.MountV1Routes(r, svc)

	chatKey, _ := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "对话钥匙", Scopes: []string{"chat", "messages"}})
	videoOnlyKey, _ := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "视频专属钥匙", Scopes: []string{"videos"}})
	mcpOnlyKey, _ := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "纯MCP钥匙", Scopes: []string{"mcp"}})

	// 1. 纯视频作用域密钥访问 GET /v1/models 必须放行 200；纯 MCP 密钥仍应拦截 403
	reqVidMod := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqVidMod.Header.Set("Authorization", "Bearer "+videoOnlyKey.RawKey)
	recVidMod := httptest.NewRecorder()
	r.ServeHTTP(recVidMod, reqVidMod)
	if recVidMod.Code != http.StatusOK || !strings.Contains(recVidMod.Body.String(), "MiniMaxAI/MiniMax-H3") {
		t.Fatalf("纯视频作用域密钥访问 /v1/models 应返 200，实际 code=%d body=%s", recVidMod.Code, recVidMod.Body.String())
	}

	reqMCPMod := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqMCPMod.Header.Set("Authorization", "Bearer "+mcpOnlyKey.RawKey)
	recMCPMod := httptest.NewRecorder()
	r.ServeHTTP(recMCPMod, reqMCPMod)
	if recMCPMod.Code != http.StatusForbidden {
		t.Fatalf("纯 MCP 作用域密钥访问 /v1/models 应拒 403，实际 %d", recMCPMod.Code)
	}

	// 2. OpenAI 流式对话收到纯 usage 尾帧（choices=null）必须正常 200 且记录精确词元且不触发熔断
	reqChat := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"Qwen/Qwen3-14B","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`))
	reqChat.Header.Set("Authorization", "Bearer "+chatKey.RawKey)
	recChat := httptest.NewRecorder()
	r.ServeHTTP(recChat, reqChat)
	if recChat.Code != http.StatusOK || !strings.Contains(recChat.Body.String(), `"prompt_tokens":12`) || !strings.Contains(recChat.Body.String(), "[DONE]") {
		t.Fatalf("流式纯 usage 尾帧应正常透传，实际 code=%d body=%s", recChat.Code, recChat.Body.String())
	}
	if svc.IsCircuitOpen("n-fast") {
		t.Fatal("正常纯 usage 尾帧绝不应触发节点熔断")
	}
	logs, _ := svc.ListRequests(ctx, 5)
	if len(logs) == 0 || logs[0].StatusCode != 200 || logs[0].PromptTokens != 12 || logs[0].CompletionTokens != 34 {
		t.Fatalf("流式纯 usage 尾帧词元未准确落库: %+v", logs)
	}

	// 3. Anthropic /v1/messages 流式同样平滑放行纯 usage 尾帧
	reqAnth := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"Qwen/Qwen3-14B","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	reqAnth.Header.Set("x-api-key", chatKey.RawKey)
	recAnth := httptest.NewRecorder()
	r.ServeHTTP(recAnth, reqAnth)
	if recAnth.Code != http.StatusOK || !strings.Contains(recAnth.Body.String(), "message_stop") || !strings.Contains(recAnth.Body.String(), `"output_tokens":34`) {
		t.Fatalf("Anthropic 流式转译遇纯 usage 尾帧应正常完成，实际 code=%d body=%s", recAnth.Code, recAnth.Body.String())
	}

	// 4. 全池并行探活：尽管排在首位的慢视频卡卡 3 秒，并行探测应在 <1s 内迅速命中快对话卡
	t0 := time.Now()
	pingRes, err := svc.PingGateway(ctx, "", "auto")
	elapsed := time.Since(t0)
	if err != nil || !pingRes.OK || pingRes.MatchedNodeID != "n-fast" {
		t.Fatalf("并行探活应命中快节点 n-fast，实际 err=%v res=%+v", err, pingRes)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("全池并行探活耗时 %v 过长，疑似仍串行被慢节点阻塞", elapsed)
	}

	// 5. 指定协议过滤：传 protocol=openai-image 但无图像模型应返 no_matching_protocol
	imgPing, err := svc.PingGateway(ctx, "", "openai-image")
	if err != nil || imgPing.OK || imgPing.Status != "no_matching_protocol" {
		t.Fatalf("按无在线部署的协议探测应返 no_matching_protocol，实际 err=%v res=%+v", err, imgPing)
	}

	// 6. 停用专属密钥后调 GET /v1/models 必须立刻返回 401（对应停服/替换停密门禁）
	f := false
	if _, err := svc.UpdateKey(ctx, videoOnlyKey.Key.ID, gateway.GatewayKeyPatchInput{Enabled: &f}); err != nil {
		t.Fatalf("停用视频密钥失败: %v", err)
	}
	reqDisabled := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqDisabled.Header.Set("Authorization", "Bearer "+videoOnlyKey.RawKey)
	recDisabled := httptest.NewRecorder()
	r.ServeHTTP(recDisabled, reqDisabled)
	if recDisabled.Code != http.StatusUnauthorized {
		t.Fatalf("已停用密钥调用 GET /v1/models 应返 401，实际 %d", recDisabled.Code)
	}
}

func TestVideo128MBResponseLimitAllows65MiBVideoPayload(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_vid128.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	// 构造含合法 MP4 ftyp 文件头且整体体积约 66 MiB 的二进制 MP4 流（突破旧 64 MiB 限制但低于 128 MiB 上限）
	mp4Header := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0x00, 0x00, 0x00, 0x00, 'm', 'p', '4', '2', 'i', 's', 'o', 'm'}
	bigMP4 := make([]byte, 66*1024*1024)
	copy(bigMP4, mp4Header)

	vidUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bigMP4)
	}))
	defer vidUp.Close()

	now := core.UTCNowISO()
	_, _ = store.SQL.Exec(`INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status, mode, verified_stopped, endpoint_url, last_heartbeat_at, created_at, updated_at)
		VALUES ('n-vid128', '视频大包卡', 'colab', 'G4-Blackwell-96GB', 96, 10, 195, 20, 10, 12.35, 'running', 'live', 0, ?, ?, ?, ?)`, vidUp.URL, now, now, now)
	_, _ = store.SQL.Exec(`INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, access_url, model_name, gateway_base_url, gateway_endpoint_url, gateway_protocol, mode, created_at)
		VALUES ('dep-vid128', 'r-v', '视频模型', 'n-vid128', '视频大包卡', 'running', ?, 'MiniMaxAI/MiniMax-H3', ?, ?, 'openai-video', 'live', ?)`,
		vidUp.URL, vidUp.URL, vidUp.URL, now)

	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))
	vidKey, _ := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "视频大包钥匙", Scopes: []string{"videos"}})
	r := chi.NewRouter()
	gateway.MountV1Routes(r, svc)

	req := httptest.NewRequest(http.MethodPost, "/v1/videos/generations", bytes.NewBufferString(`{"model":"MiniMaxAI/MiniMax-H3","prompt":"sea","steps":2}`))
	req.Header.Set("Authorization", "Bearer "+vidKey.RawKey)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != len(bigMP4) {
		t.Fatalf("66 MiB 视频响应应顺利通过 128 MiB 上限，实际 code=%d len=%d", rec.Code, rec.Body.Len())
	}
}

func TestGatewayControlOpsEndpoints(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_ops.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	authSvc := auth.NewService(store, 24)
	adminToken, _, err := authSvc.SetupAdmin(ctx, "FAKE-GW-OPS-PASS-2026-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}
	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("网关运维单测", "test"))
	gateway.RegisterRoutes(api, svc, authSvc)

	// 1. 密钥原地轮换（POST /api/gateway/keys/{id}/rotate）
	created, err := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "轮换主钥匙", Scopes: []string{"chat", "videos"}, RateLimitRPM: 90})
	if err != nil {
		t.Fatalf("创建钥匙失败: %v", err)
	}
	disabledRes, _ := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "已废弃钥匙", Scopes: []string{"chat"}})
	f := false
	_, _ = svc.UpdateKey(ctx, disabledRes.Key.ID, gateway.GatewayKeyPatchInput{Enabled: &f})

	reqRot := httptest.NewRequest(http.MethodPost, "/api/gateway/keys/"+created.Key.ID+"/rotate", nil)
	reqRot.Header.Set("Authorization", "Bearer "+adminToken)
	recRot := httptest.NewRecorder()
	r.ServeHTTP(recRot, reqRot)
	if recRot.Code != http.StatusOK {
		t.Fatalf("密钥轮换应返 200，实际 %d body=%s", recRot.Code, recRot.Body.String())
	}
	var rotOut gateway.GatewayKeyCreateResult
	_ = json.Unmarshal(recRot.Body.Bytes(), &rotOut)
	if rotOut.RawKey == "" || rotOut.RawKey == created.RawKey || rotOut.Key.Name != "轮换主钥匙" || rotOut.Key.RateLimitRPM != 90 {
		t.Fatalf("轮换结果未保留原属性或未生成新密钥: %+v", rotOut)
	}
	// 旧明文立即失效，新明文可过检
	if _, err := svc.VerifyGatewayKey(ctx, created.RawKey, "chat"); err == nil {
		t.Fatal("轮换后旧密钥明文必须立即失效")
	}
	if _, err := svc.VerifyGatewayKey(ctx, rotOut.RawKey, "videos"); err != nil {
		t.Fatalf("轮换后新密钥必须保留原作用域并校验通过: %v", err)
	}

	// 2. 清理已停用密钥（DELETE /api/gateway/keys/disabled）：只删 disabled，保留启用钥匙
	reqPurge := httptest.NewRequest(http.MethodDelete, "/api/gateway/keys/disabled", nil)
	reqPurge.Header.Set("Authorization", "Bearer "+adminToken)
	recPurge := httptest.NewRecorder()
	r.ServeHTTP(recPurge, reqPurge)
	if recPurge.Code != http.StatusOK || !strings.Contains(recPurge.Body.String(), `"deleted_count":1`) {
		t.Fatalf("清理停用密钥失败: code=%d body=%s", recPurge.Code, recPurge.Body.String())
	}
	remKeys, _ := svc.ListKeys(ctx)
	if len(remKeys) != 1 || remKeys[0].ID != created.Key.ID {
		t.Fatalf("清理停用密钥后应仅余启用密钥，实际 %+v", remKeys)
	}

	// 3. 写入多维度请求流水（含 40 天前旧记录 + 近期 200/429/400/502），验证筛选、清理、模型指标与状态码分布
	oldTS := time.Now().UTC().Add(-40 * 24 * time.Hour).Format("2006-01-02T15:04:05Z")
	nowTS := core.UTCNowISO()
	_, _ = store.SQL.Exec(`INSERT INTO gateway_requests (id, protocol, model, node_id, key_id, routing_strategy, status_code, prompt_tokens, completion_tokens, latency_ms, mode, error_message, created_at) VALUES
		('req-old', 'openai-chat', 'Qwen3', 'n1', ?, 'lowest_latency', 200, 10, 20, 100, 'live', NULL, ?),
		('req-ok1', 'openai-chat', 'Qwen3', 'n1', ?, 'lowest_latency', 200, 100, 50, 200, 'live', NULL, ?),
		('req-429', 'openai-chat', 'Qwen3', 'n1', ?, 'lowest_latency', 429, 0, 0, 5, 'live', 'rate limited', ?),
		('req-400', 'openai-video', 'MiniMax-H3', 'n2', ?, 'lowest_latency', 400, 0, 0, 12, 'live', 'bad steps', ?),
		('req-502', 'openai-video', 'MiniMax-H3', 'n2', ?, 'lowest_latency', 502, 0, 0, 800, 'live', 'upstream down', ?)`,
		created.Key.ID, oldTS, created.Key.ID, nowTS, created.Key.ID, nowTS, created.Key.ID, nowTS, created.Key.ID, nowTS)

	reqFilter := httptest.NewRequest(http.MethodGet, "/api/gateway/requests?protocol=openai-video&status_group=5xx&limit=10", nil)
	reqFilter.Header.Set("Authorization", "Bearer "+adminToken)
	recFilter := httptest.NewRecorder()
	r.ServeHTTP(recFilter, reqFilter)
	if recFilter.Code != http.StatusOK || !strings.Contains(recFilter.Body.String(), "req-502") || !strings.Contains(recFilter.Body.String(), `"total_matched":1`) {
		t.Fatalf("多维流水筛选失败: code=%d body=%s", recFilter.Code, recFilter.Body.String())
	}

	reqPrune := httptest.NewRequest(http.MethodDelete, "/api/gateway/requests/prune?older_than_days=30", nil)
	reqPrune.Header.Set("Authorization", "Bearer "+adminToken)
	recPrune := httptest.NewRecorder()
	r.ServeHTTP(recPrune, reqPrune)
	if recPrune.Code != http.StatusOK || !strings.Contains(recPrune.Body.String(), `"deleted_count":1`) {
		t.Fatalf("清理超期流水失败: code=%d body=%s", recPrune.Code, recPrune.Body.String())
	}

	reqMetrics := httptest.NewRequest(http.MethodGet, "/api/gateway/models/metrics?hours=24&limit=10", nil)
	reqMetrics.Header.Set("Authorization", "Bearer "+adminToken)
	recMetrics := httptest.NewRecorder()
	r.ServeHTTP(recMetrics, reqMetrics)
	if recMetrics.Code != http.StatusOK || !strings.Contains(recMetrics.Body.String(), "Qwen3") || !strings.Contains(recMetrics.Body.String(), "MiniMax-H3") {
		t.Fatalf("按模型聚合指标失败: code=%d body=%s", recMetrics.Code, recMetrics.Body.String())
	}

	reqBreak := httptest.NewRequest(http.MethodGet, "/api/gateway/status-breakdown?hours=24", nil)
	reqBreak.Header.Set("Authorization", "Bearer "+adminToken)
	recBreak := httptest.NewRecorder()
	r.ServeHTTP(recBreak, reqBreak)
	var br gateway.GatewayStatusBreakdown
	_ = json.Unmarshal(recBreak.Body.Bytes(), &br)
	if recBreak.Code != http.StatusOK || br.Status2xx != 1 || br.Status429 != 1 || br.Status4xx != 1 || br.Status5xx != 1 {
		t.Fatalf("状态码分布统计不准: code=%d br=%+v", recBreak.Code, br)
	}

	// 4. 手动熔断器复位（POST /api/gateway/circuit-breakers/reset）
	for i := 0; i < 3; i++ {
		svc.RecordNodeFailure(ctx, "n-trip", "connection refused")
	}
	if !svc.IsCircuitOpen("n-trip") {
		t.Fatal("连续 3 次网络故障应触发熔断")
	}
	reqReset := httptest.NewRequest(http.MethodPost, "/api/gateway/circuit-breakers/reset", bytes.NewBufferString(`{"node_id":"n-trip"}`))
	reqReset.Header.Set("Authorization", "Bearer "+adminToken)
	reqReset.Header.Set("Content-Type", "application/json")
	recReset := httptest.NewRecorder()
	r.ServeHTTP(recReset, reqReset)
	if recReset.Code != http.StatusOK || !strings.Contains(recReset.Body.String(), `"cleared_count":1`) || svc.IsCircuitOpen("n-trip") {
		t.Fatalf("复位熔断器失败: code=%d body=%s stillOpen=%v", recReset.Code, recReset.Body.String(), svc.IsCircuitOpen("n-trip"))
	}
}
