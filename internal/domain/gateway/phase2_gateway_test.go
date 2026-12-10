// 包 gateway 阶段二核心修复正反向单元测试：策略归一化、600s 视频超时保底、连接池、严格 2xx 探活、
// 短名覆写、/v1/embeddings、真流式 Anthropic + 工具调用、音频转写故障切换、超限拦截与试验场裁剪。
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func openPhase2GatewayEnv(t *testing.T, mode core.RuntimeMode) (*Service, *db.Store, chi.Router, string, string) {
	t.Helper()
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_p2.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	authSvc := auth.NewService(store, 24)
	adminTok, _, err := authSvc.SetupAdmin(ctx, "FAKE-GW-P2-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}

	svc := NewService(store, WithDefaultMode(mode))
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("网关阶段二单测", "2.0.0"))
	RegisterRoutes(api, svc, authSvc)
	MountV1Routes(r, svc)

	keyRes, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
		Name:   "全权限阶段二密钥",
		Scopes: []string{"chat", "messages", "embeddings", "images", "videos", "audio"},
	})
	if err != nil {
		t.Fatalf("创建网关密钥失败: %v", err)
	}
	return svc, store, r, adminTok, keyRes.RawKey
}

func seedPhase2NodeAndDep(t *testing.T, store *db.Store, nodeID, endpoint, depID, model, proto string) {
	t.Helper()
	now := core.UTCNowISO()
	_, err := store.SQL.Exec(`
INSERT INTO pool_nodes (
	id, name, source_type, gpu_type, vram_total_gb, vram_used_gb,
	disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
	endpoint_url, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
) VALUES (?, ?, 'colab', 'G4-Blackwell-96GB', 96.0, 20.0, 195.0, 30.0, 20.0, 12.35, 'running', ?, 'live', 0, ?, ?, ?)`,
		nodeID, "节点-"+nodeID, endpoint, now, now, now)
	if err != nil {
		t.Fatalf("写入测试节点失败: %v", err)
	}
	_, err = store.SQL.Exec(`
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol, mode, created_at
) VALUES (?, 'rec-p2', '测试配方', ?, ?, 'running', ?, ?, ?, ?, 'live', ?)`,
		depID, nodeID, "节点-"+nodeID, model, endpoint, endpoint, proto, now)
	if err != nil {
		t.Fatalf("写入测试部署失败: %v", err)
	}
}

func TestPhase2RoutingStrategyNormalizationTransportAndPingStrict2xx(t *testing.T) {
	svc, store, _, _, _ := openPhase2GatewayEnv(t, core.ModeLive)
	ctx := context.Background()

	// 1. 验证专用高并发连接池配置（脱离 Go 默认 2 连接瓶颈）
	tr, ok := svc.httpClient.Transport.(*http.Transport)
	if !ok || tr.MaxIdleConns < 128 || tr.MaxIdleConnsPerHost < 32 {
		t.Fatalf("网关专用连接池参数未达标: %+v", svc.httpClient.Transport)
	}

	// 2. 线上库遗留策略 health_first 读出自动平滑归一化为 lowest_latency
	_, err := store.SQL.Exec(`
INSERT INTO system_settings (key, value_json, updated_at)
VALUES ('gateway_config', '{"routing_strategy":"health_first","timeout_seconds":90,"max_retries":2}', ?)
ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`, core.UTCNowISO())
	if err != nil {
		t.Fatalf("写入遗留网关配置失败: %v", err)
	}
	cfg, err := svc.GetConfig(ctx)
	if err != nil || cfg.RoutingStrategy != "lowest_latency" {
		t.Fatalf("遗留 health_first 读取未归一化为 lowest_latency: cfg=%+v err=%v", cfg, err)
	}

	// 3. 写入 health_first 平滑落库为 lowest_latency；写入非法策略严拒 ErrInvalidConfig
	legacy := "health_first"
	updated, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{RoutingStrategy: &legacy})
	if err != nil || updated.RoutingStrategy != "lowest_latency" {
		t.Fatalf("写入 health_first 应归一化落库为 lowest_latency: cfg=%+v err=%v", updated, err)
	}
	bad := "not_a_real_strategy"
	if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{RoutingStrategy: &bad}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("非法路由策略应返回 ErrInvalidConfig，实际 %v", err)
	}

	// 4. 运行模式统一走 core.ResolveRuntimeMode（优先 runtime_mode）
	_, _ = store.SQL.Exec(`INSERT INTO system_settings (key, value_json, updated_at) VALUES ('runtime_mode', '"simulation"', ?)`, core.UTCNowISO())
	if got := svc.RuntimeMode(ctx); got != core.ModeSimulation {
		t.Fatalf("设置 runtime_mode=simulation 后应返回 simulation，实际 %s", got)
	}
	_, _ = store.SQL.Exec(`DELETE FROM system_settings WHERE key = 'runtime_mode'`)

	// 5. PingGateway 严格 2xx 才判健康：401/403/404 均必须判 OK=false
	var codeToReturn atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(codeToReturn.Load()))
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer up.Close()
	seedPhase2NodeAndDep(t, store, "node-ping", up.URL, "dep-ping", "org/ping-model", "openai-chat")

	for _, badStatus := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		codeToReturn.Store(int32(badStatus))
		res, pErr := svc.PingGateway(ctx, "org/ping-model", "auto")
		if pErr != nil {
			t.Fatalf("PingGateway 返回意外错误: %v", pErr)
		}
		if res.OK {
			t.Fatalf("上游返回 HTTP %d 时 PingGateway 严禁误判健康: %+v", badStatus, res)
		}
	}
	codeToReturn.Store(http.StatusOK)
	resOK, err := svc.PingGateway(ctx, "org/ping-model", "auto")
	if err != nil || !resOK.OK || resOK.Status != "ok" {
		t.Fatalf("上游返回 200 时 PingGateway 应判健康: res=%+v err=%v", resOK, err)
	}
}

func TestPhase2ShortNameRewriteEmbeddingsAnthropicRealStreamAndBodyLimit(t *testing.T) {
	svc, store, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	ctx := context.Background()

	// 反向校验 readBodyWithLimit：超限 1 字节必须报错绝不静默截断
	if _, err := readBodyWithLimit(bytes.NewReader(bytes.Repeat([]byte("a"), 17)), 16); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("超限响应读取必须返回 ErrResponseTooLarge，实际 %v", err)
	}
	if b, err := readBodyWithLimit(bytes.NewReader(bytes.Repeat([]byte("a"), 16)), 16); err != nil || len(b) != 16 {
		t.Fatalf("刚好等于上限的响应不应报错: len=%d err=%v", len(b), err)
	}

	const fullModel = "OpenUncensored/Qwen4-35B-A3B-Uncensored"
	const shortModel = "Qwen4-35B-A3B-Uncensored"

	var lastChatBody, lastEmbedBody map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)

		switch r.URL.Path {
		case "/v1/embeddings":
			lastEmbedBody = body
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.12,0.34]}],"model":"` + fullModel + `","usage":{"prompt_tokens":3,"total_tokens":3}}`))
		case "/v1/chat/completions":
			lastChatBody = body
			if stream, _ := body["stream"].(bool); stream {
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				chunks := []string{
					`{"id":"c1","choices":[{"index":0,"delta":{"reasoning_content":"先分析问题"}}]}`,
					`{"id":"c2","choices":[{"index":0,"delta":{"content":"准备调用天气工具"}}]}`,
					`{"id":"c3","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`,
					`{"id":"c4","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"东京\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":15,"completion_tokens":9}}`,
				}
				for _, ch := range chunks {
					_, _ = io.WriteString(w, "data: "+ch+"\n\n")
					if flusher != nil {
						flusher.Flush()
					}
				}
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chat-1","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"","reasoning_content":"思考调用工具","tool_calls":[{"id":"call_unary","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"上海\"}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":8}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer up.Close()
	seedPhase2NodeAndDep(t, store, "node-q4", up.URL, "dep-q4", fullModel, "openai-chat")

	// 1. /v1/embeddings 反向作用域拦截 + 正向短名覆写
	chatOnlyKey, err := svc.CreateKey(ctx, GatewayKeyCreateInput{Name: "仅对话密钥", Scopes: []string{"chat"}})
	if err != nil {
		t.Fatalf("创建仅对话密钥失败: %v", err)
	}
	reqDenied := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewBufferString(`{"model":"`+shortModel+`","input":"测试向量"}`))
	reqDenied.Header.Set("Authorization", "Bearer "+chatOnlyKey.RawKey)
	recDenied := httptest.NewRecorder()
	router.ServeHTTP(recDenied, reqDenied)
	if recDenied.Code != http.StatusForbidden {
		t.Fatalf("无 embeddings 作用域应返 403，实际 %d", recDenied.Code)
	}

	reqEmbed := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewBufferString(`{"model":"`+shortModel+`","input":"测试向量"}`))
	reqEmbed.Header.Set("Authorization", "Bearer "+apiKey)
	recEmbed := httptest.NewRecorder()
	router.ServeHTTP(recEmbed, reqEmbed)
	if recEmbed.Code != http.StatusOK || !strings.Contains(recEmbed.Body.String(), "0.12") {
		t.Fatalf("POST /v1/embeddings 失败: code=%d body=%s", recEmbed.Code, recEmbed.Body.String())
	}
	if lastEmbedBody["model"] != fullModel {
		t.Fatalf("embeddings 短名未覆写为完整模型名: got=%v want=%s", lastEmbedBody["model"], fullModel)
	}

	// 2. Anthropic /v1/messages 非流式：tools/tool_choice/tool_result 互转 + 短名覆写
	antReqBody := `{
		"model": "` + shortModel + `",
		"max_tokens": 256,
		"tools": [{"name":"get_weather","description":"查天气","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}],
		"tool_choice": {"type":"any"},
		"messages": [
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_prev","content":"晴 22C"},{"type":"text","content":"再查上海","text":"再查上海"}]}
		]
	}`
	reqAnt := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(antReqBody))
	reqAnt.Header.Set("x-api-key", apiKey)
	recAnt := httptest.NewRecorder()
	router.ServeHTTP(recAnt, reqAnt)
	if recAnt.Code != http.StatusOK {
		t.Fatalf("Anthropic 非流式工具调用失败: code=%d body=%s", recAnt.Code, recAnt.Body.String())
	}
	if lastChatBody["model"] != fullModel || lastChatBody["tool_choice"] != "required" {
		t.Fatalf("Anthropic 请求转译 OpenAI 异常: model=%v tool_choice=%v", lastChatBody["model"], lastChatBody["tool_choice"])
	}
	if !strings.Contains(recAnt.Body.String(), `"type":"tool_use"`) || !strings.Contains(recAnt.Body.String(), `"stop_reason":"tool_use"`) {
		t.Fatalf("Anthropic 非流式响应未正确转译 tool_use: %s", recAnt.Body.String())
	}

	// 3. Anthropic /v1/messages 真流式 SSE（thinking_delta + text_delta + tool_use/input_json_delta + stop_reason=tool_use）
	reqStream := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"`+shortModel+`","stream":true,"messages":[{"role":"user","content":"查东京天气"}]}`))
	reqStream.Header.Set("x-api-key", apiKey)
	recStream := httptest.NewRecorder()
	router.ServeHTTP(recStream, reqStream)
	sBody := recStream.Body.String()
	if recStream.Code != http.StatusOK {
		t.Fatalf("Anthropic 流式请求失败: code=%d body=%s", recStream.Code, sBody)
	}
	for _, needle := range []string{"event: message_start", "thinking_delta", "先分析问题", "text_delta", "准备调用天气工具", `"type":"tool_use"`, "input_json_delta", `"stop_reason":"tool_use"`, "event: message_stop"} {
		if !strings.Contains(sBody, needle) {
			t.Fatalf("Anthropic 真流式 SSE 缺少关键事件 %s，实际:\n%s", needle, sBody)
		}
	}
}

func TestPhase2VideoTimeoutFloorAudioFailoverAndPlaygroundTrim(t *testing.T) {
	svc, store, router, adminTok, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	ctx := context.Background()

	// 1. 验证视频超时保底 >= 600 秒（即使全局 timeout_seconds 仅配置为 45 秒）
	shortTimeout := 45
	if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{TimeoutSeconds: &shortTimeout}); err != nil {
		t.Fatalf("更新超时配置失败: %v", err)
	}
	var seenVideoDeadline time.Duration
	svc.httpClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if dl, ok := req.Context().Deadline(); ok {
				seenVideoDeadline = time.Until(dl)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"data":[{"url":"https://media.example.test/example.mp4"}]}`)),
			}, nil
		}),
	}
	seedPhase2NodeAndDep(t, store, "node-vid", "http://127.0.0.1:19999", "dep-vid", "MiniMaxAI/MiniMax-H3", "openai-video")
	reqVid := httptest.NewRequest(http.MethodPost, "/v1/videos/generations", bytes.NewBufferString(`{"model":"MiniMax-H3","prompt":"海浪拍岸"}`))
	reqVid.Header.Set("Authorization", "Bearer "+apiKey)
	recVid := httptest.NewRecorder()
	router.ServeHTTP(recVid, reqVid)
	if recVid.Code != http.StatusOK {
		t.Fatalf("视频转发失败: code=%d body=%s", recVid.Code, recVid.Body.String())
	}
	if seenVideoDeadline < 590*time.Second {
		t.Fatalf("视频转发超时未保底 600s，实际剩余 deadline=%v", seenVideoDeadline)
	}

	// 2. 验证 /v1/audio/transcriptions 多节点故障切换 + 短名覆写 + 透传真实 Content-Type
	svc.httpClient = &http.Client{Transport: http.DefaultTransport}
	badUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("busy"))
	}))
	defer badUp.Close()

	var seenAudioModel string
	goodUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(4 << 20)
		seenAudioModel = r.FormValue("model")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("你好世界转写正文"))
	}))
	defer goodUp.Close()

	seedPhase2NodeAndDep(t, store, "node-aud-1", badUp.URL, "dep-aud-1", "org/Whisper-Large", "openai-audio")
	seedPhase2NodeAndDep(t, store, "node-aud-2", goodUp.URL, "dep-aud-2", "org/Whisper-Large", "openai-audio")

	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("model", "Whisper-Large")
	fw, _ := mw.CreateFormFile("file", "sample.wav")
	_, _ = fw.Write([]byte("RIFF0000WAVE"))
	_ = mw.Close()

	reqAud := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &mpBuf)
	reqAud.Header.Set("Authorization", "Bearer "+apiKey)
	reqAud.Header.Set("Content-Type", mw.FormDataContentType())
	recAud := httptest.NewRecorder()
	router.ServeHTTP(recAud, reqAud)
	if recAud.Code != http.StatusOK || strings.TrimSpace(recAud.Body.String()) != "你好世界转写正文" {
		t.Fatalf("音频转写故障切换失败: code=%d body=%s", recAud.Code, recAud.Body.String())
	}
	if !strings.HasPrefix(recAud.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("未透传上游真实 Content-Type: %s", recAud.Header().Get("Content-Type"))
	}
	if seenAudioModel != "org/Whisper-Large" {
		t.Fatalf("音频转写未将短名覆写为完整模型名: got=%q", seenAudioModel)
	}

	// 3. 验证试验场任务列表默认裁剪超 4KB data: URI，带 include_artifacts=true 返回完整体
	bigURI := "data:image/png;base64," + strings.Repeat("A", 5000)
	if _, err := svc.CreatePlaygroundTask(ctx, PlaygroundTaskCreateInput{
		TaskType:     "image",
		Model:        "org/img",
		Prompt:       "画一座灯塔",
		OutputText:   bigURI,
		ArtifactMeta: map[string]any{"preview_data_url": bigURI},
		NodeID:       "node-vid",
	}); err != nil {
		t.Fatalf("插入大产物试验场记录失败: %v", err)
	}

	reqTrim := httptest.NewRequest(http.MethodGet, "/api/gateway/playground/tasks", nil)
	reqTrim.Header.Set("Authorization", "Bearer "+adminTok)
	recTrim := httptest.NewRecorder()
	router.ServeHTTP(recTrim, reqTrim)
	if recTrim.Code != http.StatusOK || strings.Contains(recTrim.Body.String(), strings.Repeat("A", 200)) || !strings.Contains(recTrim.Body.String(), `"artifact_truncated":true`) {
		t.Fatalf("默认列表未正确裁剪超大 data URI: code=%d len=%d", recTrim.Code, recTrim.Body.Len())
	}

	reqFull := httptest.NewRequest(http.MethodGet, "/api/gateway/playground/tasks?include_artifacts=true", nil)
	reqFull.Header.Set("Authorization", "Bearer "+adminTok)
	recFull := httptest.NewRecorder()
	router.ServeHTTP(recFull, reqFull)
	if recFull.Code != http.StatusOK || !strings.Contains(recFull.Body.String(), strings.Repeat("A", 4500)) {
		t.Fatalf("include_artifacts=true 应完整回传大产物: code=%d len=%d", recFull.Code, recFull.Body.Len())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
