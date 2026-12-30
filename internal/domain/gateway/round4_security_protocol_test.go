package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func openRound4GatewayStore(t *testing.T, name string) *db.Store {
	t.Helper()
	store, err := db.Open(context.Background(), filepath.Join(t.TempDir(), name), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// TestGatewayOutboundRedirectBlockedAgainstSSRF 验证网关出站 httpClient 严格拒绝 302/307 重定向，防止异常上游诱导探测内网或云元数据。
func TestGatewayOutboundRedirectBlockedAgainstSSRF(t *testing.T) {
	ctx := context.Background()
	store := openRound4GatewayStore(t, "gw_r4_ssrf.db")

	var trapHits atomic.Int32
	internalTrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trapHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"SECRET_METADATA_LEAK"}}]}`))
	}))
	defer internalTrap.Close()

	maliciousUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internalTrap.URL+"/latest/meta-data/", http.StatusFound)
	}))
	defer maliciousUp.Close()

	seedGatewayTestNodeAndDeployment(t, store, "n-redir", maliciousUp.URL, "org/RedirectModel", "openai-chat")

	// 刻意不注入外部测试客户端，直接走 NewService 默认出站客户端（含 Transport.Proxy=nil 与 CheckRedirect 拦截）
	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))
	keyRes, err := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "SSRF 防护测试密钥", Scopes: []string{"chat"}})
	if err != nil {
		t.Fatalf("签发测试密钥失败: %v", err)
	}

	router := chi.NewRouter()
	gateway.MountV1Routes(router, svc)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/RedirectModel","messages":[{"role":"user","content":"ping"}]}`))
	req.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if trapHits.Load() != 0 {
		t.Fatalf("网关出站非法跟随了上游 302 重定向！内网陷阱被命中 %d 次", trapHits.Load())
	}
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("拦截重定向后应返回 502，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "SECRET_METADATA_LEAK") {
		t.Fatalf("响应中泄露了重定向目标内容: %s", rec.Body.String())
	}
}

// TestModelsRetrieveEncodedSlashScopeIsolationAndNoRPMConsume 走真实 HTTP 网络栈验证 %2F 单模型查询、作用域过滤、隐藏 node_id 与免扣 RPM。
func TestModelsRetrieveEncodedSlashScopeIsolationAndNoRPMConsume(t *testing.T) {
	ctx := context.Background()
	store := openRound4GatewayStore(t, "gw_r4_models.db")

	seedGatewayTestNodeAndDeployment(t, store, "n-chat", "http://127.0.0.1:18001", "deepseek-ai/DeepSeek-R1-0528-Qwen3-8B", "openai-chat")
	seedGatewayTestNodeAndDeployment(t, store, "n-img", "http://127.0.0.1:18002", "black-forest-labs/FLUX.1-schnell", "openai-image")
	seedGatewayTestNodeAndDeployment(t, store, "n-vid", "http://127.0.0.1:18003", "MiniMaxAI/MiniMax-H3", "openai-video")
	seedGatewayTestNodeAndDeployment(t, store, "n-aud", "http://127.0.0.1:18004", "openai/whisper-large-v3-turbo", "audio-transcriptions")

	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))
	chatKey, err := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "仅对话限流2密钥", Scopes: []string{"chat"}, RateLimitRPM: 2})
	if err != nil {
		t.Fatalf("签发对话密钥失败: %v", err)
	}
	imgKey, err := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "仅图像密钥", Scopes: []string{"images"}, RateLimitRPM: 10})
	if err != nil {
		t.Fatalf("签发图像密钥失败: %v", err)
	}

	router := chi.NewRouter()
	gateway.MountV1Routes(router, svc)
	ts := httptest.NewServer(router)
	defer ts.Close()

	httpGet := func(rawPath, apiKey string) (int, []byte) {
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/", nil)
		if err != nil {
			t.Fatalf("构造基础请求失败: %v", err)
		}
		// 显式保留 Opaque 原始路径以模拟官方 OpenAI Python/Node SDK 发送 %2F 编码路径及畸形编码探针
		req.URL.Opaque = rawPath
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("发送请求 %s 失败: %v", rawPath, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	// 1. 标准 OpenAI SDK 编码路径（%2F）与裸斜杠路径均必须返回 200，且隐藏 x_nexus_node_id
	codeEnc, bodyEnc := httpGet("/v1/models/deepseek-ai%2FDeepSeek-R1-0528-Qwen3-8B", chatKey.RawKey)
	if codeEnc != http.StatusOK {
		t.Fatalf("URL 编码路径 GET /v1/models/deepseek-ai%%2FDeepSeek-R1-0528-Qwen3-8B 应返 200，实际 %d body=%s", codeEnc, string(bodyEnc))
	}
	if strings.Contains(string(bodyEnc), "x_nexus_node_id") {
		t.Fatalf("/v1/models/{id} 响应不得泄露内部拓扑字段 x_nexus_node_id: %s", string(bodyEnc))
	}
	codeRaw, _ := httpGet("/v1/models/deepseek-ai/DeepSeek-R1-0528-Qwen3-8B", chatKey.RawKey)
	if codeRaw != http.StatusOK {
		t.Fatalf("裸斜杠路径 GET /v1/models/deepseek-ai/DeepSeek-R1-0528-Qwen3-8B 应返 200，实际 %d", codeRaw)
	}
	codeBadEsc, _ := httpGet("/v1/models/bad%ZZmodel", chatKey.RawKey)
	if codeBadEsc != http.StatusBadRequest {
		t.Fatalf("畸形 URL 编码应返 400，实际 %d", codeBadEsc)
	}

	// 2. 作用域严格隔离：仅 chat 密钥只看到 chat 模型，单查 image/video/audio 严返 404；仅 images 密钥只看到 image 模型
	codeListChat, bodyListChat := httpGet("/v1/models", chatKey.RawKey)
	if codeListChat != http.StatusOK {
		t.Fatalf("GET /v1/models 应返 200，实际 %d", codeListChat)
	}
	if strings.Contains(string(bodyListChat), "x_nexus_node_id") {
		t.Fatalf("GET /v1/models 响应不得泄露 x_nexus_node_id: %s", string(bodyListChat))
	}
	var listResp struct {
		Data []gateway.OpenAIModelObject `json:"data"`
	}
	_ = json.Unmarshal(bodyListChat, &listResp)
	if len(listResp.Data) != 1 || listResp.Data[0].ID != "deepseek-ai/DeepSeek-R1-0528-Qwen3-8B" {
		t.Fatalf("仅 chat 密钥只能看到对话模型，实际返回: %+v", listResp.Data)
	}
	for _, forbiddenPath := range []string{
		"/v1/models/black-forest-labs%2FFLUX.1-schnell",
		"/v1/models/MiniMaxAI%2FMiniMax-H3",
		"/v1/models/openai%2Fwhisper-large-v3-turbo",
	} {
		c, b := httpGet(forbiddenPath, chatKey.RawKey)
		if c != http.StatusNotFound {
			t.Fatalf("仅 chat 密钥单查未授权模态 %s 应返 404，实际 %d body=%s", forbiddenPath, c, string(b))
		}
	}

	codeListImg, bodyListImg := httpGet("/v1/models", imgKey.RawKey)
	if codeListImg != http.StatusOK {
		t.Fatalf("图像密钥调 GET /v1/models 应返 200，实际 %d", codeListImg)
	}
	listResp.Data = nil
	_ = json.Unmarshal(bodyListImg, &listResp)
	if len(listResp.Data) != 1 || listResp.Data[0].ID != "black-forest-labs/FLUX.1-schnell" {
		t.Fatalf("仅 images 密钥只能看到图像模型，实际返回: %+v", listResp.Data)
	}

	// 3. 免扣 RPM 校验：刚才对 rate_limit_rpm=2 的 chatKey 已发起多次 /v1/models 探测，现再连查 3 次，随后仍可完成满额 2 次推理
	for i := 0; i < 3; i++ {
		if c, _ := httpGet("/v1/models", chatKey.RawKey); c != http.StatusOK {
			t.Fatalf("第 %d 次元数据查询不应触发限流，实际 %d", i+1, c)
		}
	}
	if svc.RPMWindowCountForTest() != 0 {
		t.Fatalf("元数据只读探测不得消耗推理限流桶，实际桶数 %d", svc.RPMWindowCountForTest())
	}
	for i := 0; i < 2; i++ {
		if _, err := svc.VerifyGatewayKey(ctx, chatKey.RawKey, "chat"); err != nil {
			t.Fatalf("未消耗配额情况下第 %d 次推理鉴权应放行，实际 err=%v", i+1, err)
		}
	}
}

// TestRateLimit429RetryAfterHeaderAndKeyIDAudit 验证 OpenAI 与 Anthropic 数据面触发 429 时均回写标准 Retry-After 并记录真实 key_id。
func TestRateLimit429RetryAfterHeaderAndKeyIDAudit(t *testing.T) {
	ctx := context.Background()
	store := openRound4GatewayStore(t, "gw_r4_429.db")

	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeSimulation))
	keyRes, err := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{
		Name:         "单次限流测试密钥",
		Scopes:       []string{"chat", "messages"},
		RateLimitRPM: 1,
	})
	if err != nil {
		t.Fatalf("创建限流测试密钥失败: %v", err)
	}

	// 先消耗唯一 1 次额度
	if _, err := svc.VerifyGatewayKey(ctx, keyRes.RawKey, "chat"); err != nil {
		t.Fatalf("第 1 次推理额度应放行: %v", err)
	}

	router := chi.NewRouter()
	gateway.MountV1Routes(router, svc)

	// 1. OpenAI /v1/chat/completions 触发 429
	reqOAI := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"any","messages":[{"role":"user","content":"hi"}]}`))
	reqOAI.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	recOAI := httptest.NewRecorder()
	router.ServeHTTP(recOAI, reqOAI)
	if recOAI.Code != http.StatusTooManyRequests {
		t.Fatalf("OpenAI 超过 RPM=1 应返 429，实际 %d", recOAI.Code)
	}
	raOAI, err := strconv.Atoi(recOAI.Header().Get("Retry-After"))
	if err != nil || raOAI < 1 || raOAI > 60 {
		t.Fatalf("OpenAI 429 缺少合法 Retry-After 秒数头（1~60），实际 %q", recOAI.Header().Get("Retry-After"))
	}

	// 2. Anthropic /v1/messages 触发 429
	reqAnth := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"any","messages":[{"role":"user","content":"hi"}]}`))
	reqAnth.Header.Set("x-api-key", keyRes.RawKey)
	recAnth := httptest.NewRecorder()
	router.ServeHTTP(recAnth, reqAnth)
	if recAnth.Code != http.StatusTooManyRequests {
		t.Fatalf("Anthropic 超过 RPM=1 应返 429，实际 %d", recAnth.Code)
	}
	raAnth, err := strconv.Atoi(recAnth.Header().Get("Retry-After"))
	if err != nil || raAnth < 1 || raAnth > 60 {
		t.Fatalf("Anthropic 429 缺少合法 Retry-After 秒数头（1~60），实际 %q", recAnth.Header().Get("Retry-After"))
	}

	// 3. 核验 gateway_requests 流水两条 429 均精确归因到真实 key_id
	logs, err := svc.ListRequests(ctx, 10)
	if err != nil || len(logs) < 2 {
		t.Fatalf("查询限流审计流水失败: err=%v len=%d", err, len(logs))
	}
	matched429 := 0
	for _, lg := range logs {
		if lg.StatusCode == http.StatusTooManyRequests {
			if lg.KeyID != keyRes.Key.ID {
				t.Fatalf("429 流水丢失真实 key_id 归因: got=%q want=%q (proto=%s)", lg.KeyID, keyRes.Key.ID, lg.Protocol)
			}
			matched429++
		}
	}
	if matched429 < 2 {
		t.Fatalf("预期至少记录 2 条带 key_id 的 429 流水，实际 %d", matched429)
	}
}

// TestPostV1EndpointsPayloadTooLarge413 验证非视频 JSON 接口严守 4 MiB 413 上限、视频双接口放行 >4 MiB 且 <=32 MiB 并拦截 >32 MiB 返 413，以及 multipart 音频转写超限返 413。
func TestPostV1EndpointsPayloadTooLarge413(t *testing.T) {
	ctx := context.Background()
	store := openRound4GatewayStore(t, "gw_r4_413.db")
	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeSimulation))
	t.Cleanup(func() { svc.Close() })
	keyRes, err := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{
		Name:         "超大包 413 压测密钥",
		Scopes:       []string{"chat", "messages", "embeddings", "images", "videos", "audio"},
		RateLimitRPM: 100,
	})
	if err != nil {
		t.Fatalf("签发测试密钥失败: %v", err)
	}

	// 种一条演练模式视频部署，验证合法 >4 MiB 且 <=32 MiB 的图生视频载荷能够放行。
	now := core.UTCNowISO()
	if _, err := store.SQL.Exec(`INSERT INTO pool_nodes (
		id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
		gpu_util_percent, cu_per_hour, status, mode, verified_stopped, endpoint_url, last_heartbeat_at, created_at, updated_at
	) VALUES ('n-r4-vid-sim', '演练视频节点', 'colab', 'G4-Blackwell-96GB', 96, 10, 195, 20, 10, 12.35, 'running', 'simulation', 0, 'http://127.0.0.1:18099', ?, ?, ?)`,
		now, now, now); err != nil {
		t.Fatalf("写入演练视频节点失败: %v", err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO recipe_deployments (
		id, recipe_id, recipe_name, node_id, node_name, status, access_url, model_name,
		gateway_base_url, gateway_endpoint_url, gateway_protocol, mode, created_at
	) VALUES ('dep-r4-vid-sim', 'model-minimax-h3', 'MiniMax-H3', 'n-r4-vid-sim', '演练视频节点', 'running', 'http://127.0.0.1:18099', 'MiniMaxAI/MiniMax-H3', 'http://127.0.0.1:18099', 'http://127.0.0.1:18099', 'openai-video', 'simulation', ?)`,
		now); err != nil {
		t.Fatalf("写入演练视频部署失败: %v", err)
	}

	router := chi.NewRouter()
	gateway.MountV1Routes(router, svc)

	// 1. 构造 4 MiB + 128 KiB 超限 JSON，确认全部 5 个非视频接口仍严守 4 MiB 上限返回 413。
	oversizedPad := strings.Repeat("a", 4*1024*1024+128*1024)
	bigJSON := []byte(`{"model":"test","pad":"` + oversizedPad + `"}`)

	jsonEndpoints := []struct {
		path      string
		anthropic bool
	}{
		{"/v1/chat/completions", false},
		{"/v1/messages", true},
		{"/v1/embeddings", false},
		{"/v1/images/generations", false},
		{"/v1/audio/speech", false},
	}
	for _, ep := range jsonEndpoints {
		req := httptest.NewRequest(http.MethodPost, ep.path, bytes.NewReader(bigJSON))
		req.Header.Set("Content-Type", "application/json")
		if ep.anthropic {
			req.Header.Set("x-api-key", keyRes.RawKey)
		} else {
			req.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("POST %s 超大包应返 413 Payload Too Large，实际 %d body=%s", ep.path, rec.Code, rec.Body.String())
		}
		var errObj map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &errObj); err != nil {
			t.Fatalf("POST %s 的 413 响应不是合法 JSON: %v", ep.path, err)
		}
		if ep.anthropic {
			if errObj["type"] != "error" {
				t.Fatalf("Anthropic 413 响应应符合 type=error 结构，实际 %+v", errObj)
			}
		} else {
			inner, _ := errObj["error"].(map[string]any)
			if inner["code"] != "payload_too_large" {
				t.Fatalf("OpenAI %s 413 错误码应为 payload_too_large，实际 %+v", ep.path, errObj)
			}
		}
	}

	// 2. 验证视频同步与异步接口放行合法 >4 MiB 且 <=32 MiB 请求体（约 4.7 MiB 内联 PNG 参考图）。
	rawPNG := make([]byte, 3500*1024)
	copy(rawPNG, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	validMediumVideoBody, err := json.Marshal(map[string]any{
		"model":     "MiniMaxAI/MiniMax-H3",
		"prompt":    "海面日出航拍",
		"image_url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(rawPNG),
	})
	if err != nil || len(validMediumVideoBody) <= 4*1024*1024 || len(validMediumVideoBody) > 32*1024*1024 {
		t.Fatalf("测试视频载荷体积应位于 (4 MiB, 32 MiB]，实际 %d 字节 err=%v", len(validMediumVideoBody), err)
	}
	for _, tc := range []struct {
		path     string
		wantCode int
	}{
		{"/v1/videos/generations", http.StatusOK},
		{"/v1/videos/jobs", http.StatusAccepted},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(validMediumVideoBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != tc.wantCode {
			t.Fatalf("POST %s 合法 >4 MiB 且 <=32 MiB 视频载荷应返 %d，实际 %d body=%s", tc.path, tc.wantCode, rec.Code, rec.Body.String())
		}
	}

	// 3. 验证视频同步与异步接口拦截 >32 MiB（32 MiB + 128 KiB）超限载荷返回 413。
	oversizedVideoPad := strings.Repeat("b", 32*1024*1024+128*1024)
	bigVideoJSON := []byte(`{"model":"MiniMaxAI/MiniMax-H3","pad":"` + oversizedVideoPad + `"}`)
	for _, path := range []string{"/v1/videos/generations", "/v1/videos/jobs"} {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(bigVideoJSON))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("POST %s 超 32 MiB 载荷应返 413 Payload Too Large，实际 %d body=%s", path, rec.Code, rec.Body.String())
		}
		var errObj map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &errObj); err != nil {
			t.Fatalf("POST %s 的 413 响应不是合法 JSON: %v", path, err)
		}
		inner, _ := errObj["error"].(map[string]any)
		if inner["code"] != "payload_too_large" {
			t.Fatalf("POST %s 413 错误码应为 payload_too_large，实际 %+v", path, errObj)
		}
	}

	// 同步验证 /v1/audio/transcriptions 在 multipart 超限（> 32 MiB 文件）时优雅返回 413
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("model", "openai/whisper-large-v3-turbo")
	fw, _ := mw.CreateFormFile("file", "oversized.wav")
	_, _ = fw.Write(bytes.Repeat([]byte{0x01}, 32*1024*1024+1024))
	_ = mw.Close()

	reqAud := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &mpBuf)
	reqAud.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	reqAud.Header.Set("Content-Type", mw.FormDataContentType())
	recAud := httptest.NewRecorder()
	router.ServeHTTP(recAud, reqAud)
	if recAud.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("POST /v1/audio/transcriptions 超 32MiB 文件应返 413，实际 %d body=%s", recAud.Code, recAud.Body.String())
	}
}

// TestAnthropicProtocolComplianceAuthImageAndMultiToolStream 验证 Anthropic 头优先级、空 messages 拦 400、图像块转译与流式多工具索引追踪。
func TestAnthropicProtocolComplianceAuthImageAndMultiToolStream(t *testing.T) {
	ctx := context.Background()
	store := openRound4GatewayStore(t, "gw_r4_anthropic.db")

	var capturedUpstreamBody map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedUpstreamBody)

		if streamFlag, _ := capturedUpstreamBody["stream"].(bool); !streamFlag {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"chatcmpl-img-1","object":"chat.completion","model":"Qwen/Qwen3-VL",
				"choices":[{"index":0,"message":{"role":"assistant","content":"已识别两张图片"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":20,"completion_tokens":8,"total_tokens":28}
			}`))
			return
		}

		// 流式返回两个工具调用：包含同一 index 重复携带 id/name、以及 index=0 与 index=1 交错分片！
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		frames := []string{
			`{"id":"cmpl-1","choices":[{"index":0,"delta":{"role":"assistant","content":"先查询天气与时间"},"finish_reason":null}]}`,
			`{"id":"cmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_weather","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]},"finish_reason":null}]}`,
			`{"id":"cmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_clock","type":"function","function":{"name":"get_time","arguments":"{\"tz\":"}}]},"finish_reason":null}]}`,
			// 同一 index=0 重复带 id/name 且与 index=1 交错续传：不得重复开块、不得串写进 index=1
			`{"id":"cmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_weather","type":"function","function":{"name":"get_weather","arguments":"\"Tokyo\"}"}}]},"finish_reason":null}]}`,
			`{"id":"cmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"UTC+9\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":30,"completion_tokens":24,"total_tokens":54}}`,
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, "data: "+f+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer upstream.Close()

	seedGatewayTestNodeAndDeployment(t, store, "n-anth", upstream.URL, "Qwen/Qwen3-VL", "openai-chat")

	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))
	keyRes, err := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "Anthropic 全合规测试密钥", Scopes: []string{"messages"}, RateLimitRPM: 60})
	if err != nil {
		t.Fatalf("创建 Anthropic 密钥失败: %v", err)
	}

	router := chi.NewRouter()
	gateway.MountV1Routes(router, svc)

	// 1. 认证头优先级：同时带有效 x-api-key 与无效 Authorization: Bearer 时，Anthropic 必须优先采用 x-api-key 放行！
	//    同时校验空 messages 返回标准 400 Anthropic 错误体
	reqEmpty := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"Qwen/Qwen3-VL","messages":[]}`))
	reqEmpty.Header.Set("x-api-key", keyRes.RawKey)
	reqEmpty.Header.Set("Authorization", "Bearer sk-nexus-invalid-should-not-shadow-x-api-key")
	recEmpty := httptest.NewRecorder()
	router.ServeHTTP(recEmpty, reqEmpty)
	if recEmpty.Code != http.StatusBadRequest {
		t.Fatalf("优先 x-api-key 且空 messages 应返 400（而非 401），实际 %d body=%s", recEmpty.Code, recEmpty.Body.String())
	}
	if !strings.Contains(recEmpty.Body.String(), `"invalid_request_error"`) {
		t.Fatalf("空 messages 错误响应未符合 Anthropic 格式: %s", recEmpty.Body.String())
	}

	// 2. 图像内容块转译（base64 + url 双形态）+ 兼容纯 Bearer 头
	imgReqJSON := `{
		"model":"Qwen/Qwen3-VL",
		"messages":[{
			"role":"user",
			"content":[
				{"type":"text","text":"对比这两张图"},
				{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"AQID"}},
				{"type":"image","source":{"type":"url","url":"data:image/png;base64,AQID"}}
			]
		}]
	}`
	reqImg := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(imgReqJSON))
	reqImg.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	recImg := httptest.NewRecorder()
	router.ServeHTTP(recImg, reqImg)
	if recImg.Code != http.StatusOK {
		t.Fatalf("Anthropic 多模态图块请求应返 200，实际 %d body=%s", recImg.Code, recImg.Body.String())
	}
	upMsgs, _ := capturedUpstreamBody["messages"].([]any)
	if len(upMsgs) != 1 {
		t.Fatalf("上游应收到 1 条多模态消息，实际 %+v", capturedUpstreamBody["messages"])
	}
	parts, ok := upMsgs[0].(map[string]any)["content"].([]any)
	if !ok || len(parts) != 3 {
		t.Fatalf("Anthropic image 块未被正确转译为 3 段 OpenAI 多模态 content 数组: %+v", upMsgs[0])
	}
	p1Img, _ := parts[1].(map[string]any)["image_url"].(map[string]any)
	p2Img, _ := parts[2].(map[string]any)["image_url"].(map[string]any)
	if p1Img["url"] != "data:image/jpeg;base64,AQID" || p2Img["url"] != "data:image/png;base64,AQID" {
		t.Fatalf("图像块转译 URL 不匹配: p1=%+v p2=%+v", p1Img, p2Img)
	}

	// 3. 流式多 tool_use 交错索引追踪 + stop_sequence: null 合规
	reqStream := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"Qwen/Qwen3-VL","stream":true,"messages":[{"role":"user","content":"查东京天气和当前时间"}]}`))
	reqStream.Header.Set("x-api-key", keyRes.RawKey)
	recStream := httptest.NewRecorder()
	router.ServeHTTP(recStream, reqStream)
	if recStream.Code != http.StatusOK {
		t.Fatalf("Anthropic 流式多工具请求应返 200，实际 %d body=%s", recStream.Code, recStream.Body.String())
	}

	// 逐帧解析 Anthropic SSE 事件流并验证每个块严格 1 start + 完整不串写 JSON + 1 stop
	type sseBlockState struct {
		kind   string
		id     string
		name   string
		starts int
		stops  int
		json   strings.Builder
		text   strings.Builder
	}
	blocks := make(map[int]*sseBlockState)
	hasStopSeqKey := false
	stopSeqIsNil := false

	scanner := bufio.NewScanner(strings.NewReader(recStream.Body.String()))
	var curEvent string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "event:") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &ev); err != nil {
			t.Fatalf("Anthropic SSE data 不是合法 JSON: %v", err)
		}
		switch curEvent {
		case "message_start":
			msg, _ := ev["message"].(map[string]any)
			v, exists := msg["stop_sequence"]
			hasStopSeqKey = exists
			stopSeqIsNil = v == nil
		case "content_block_start":
			idx := int(ev["index"].(float64))
			cb, _ := ev["content_block"].(map[string]any)
			st := blocks[idx]
			if st == nil {
				st = &sseBlockState{}
				blocks[idx] = st
			}
			st.starts++
			st.kind, _ = cb["type"].(string)
			st.id, _ = cb["id"].(string)
			st.name, _ = cb["name"].(string)
		case "content_block_delta":
			idx := int(ev["index"].(float64))
			delta, _ := ev["delta"].(map[string]any)
			st := blocks[idx]
			if st == nil {
				t.Fatalf("块 index=%d 未先发送 content_block_start 即收到 delta", idx)
			}
			if pj, ok := delta["partial_json"].(string); ok {
				st.json.WriteString(pj)
			}
			if tx, ok := delta["text"].(string); ok {
				st.text.WriteString(tx)
			}
		case "content_block_stop":
			idx := int(ev["index"].(float64))
			if st := blocks[idx]; st != nil {
				st.stops++
			}
		}
	}

	if !hasStopSeqKey || !stopSeqIsNil {
		t.Fatalf("message_start.message 必须包含 stop_sequence: null（hasKey=%v isNil=%v）", hasStopSeqKey, stopSeqIsNil)
	}
	if len(blocks) != 3 {
		t.Fatalf("预期精确产生 3 个内容块（1 text + 2 tool_use），实际 %d 个: %+v", len(blocks), blocks)
	}
	// block 0: text
	if blocks[0].kind != "text" || blocks[0].starts != 1 || blocks[0].stops != 1 || blocks[0].text.String() != "先查询天气与时间" {
		t.Fatalf("文本块状态异常: %+v", blocks[0])
	}
	// block 1: get_weather（重复 id/name 与交错续片必须完整拼成 {"city":"Tokyo"}）
	if blocks[1].kind != "tool_use" || blocks[1].id != "call_weather" || blocks[1].name != "get_weather" || blocks[1].starts != 1 || blocks[1].stops != 1 {
		t.Fatalf("工具块 1 生命周期异常（重复开块或未闭合）: %+v", blocks[1])
	}
	var weatherArgs map[string]string
	if err := json.Unmarshal([]byte(blocks[1].json.String()), &weatherArgs); err != nil || weatherArgs["city"] != "Tokyo" {
		t.Fatalf("工具块 1 参数 JSON 发生串写或损坏: raw=%q err=%v", blocks[1].json.String(), err)
	}
	// block 2: get_time（完整拼成 {"tz":"UTC+9"}）
	if blocks[2].kind != "tool_use" || blocks[2].id != "call_clock" || blocks[2].name != "get_time" || blocks[2].starts != 1 || blocks[2].stops != 1 {
		t.Fatalf("工具块 2 生命周期异常: %+v", blocks[2])
	}
	var clockArgs map[string]string
	if err := json.Unmarshal([]byte(blocks[2].json.String()), &clockArgs); err != nil || clockArgs["tz"] != "UTC+9" {
		t.Fatalf("工具块 2 参数 JSON 发生串写或损坏: raw=%q err=%v", blocks[2].json.String(), err)
	}
}

// TestPlaygroundTaskArchiveAllows16MiBBody 验证 POST /api/gateway/playground/tasks 显式放宽至 16 MiB，超过 1 MiB 的大图归档可正常 201 入库。
func TestPlaygroundTaskArchiveAllows16MiBBody(t *testing.T) {
	ctx := context.Background()
	store := openRound4GatewayStore(t, "gw_r4_pg_16m.db")
	authSvc := auth.NewService(store, 24)
	adminTok, _, err := authSvc.SetupAdmin(ctx, "FAKE-GW-PG16M-PASS-2026-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}

	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeSimulation))
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("网关试验场归档容量测试", "test"))
	gateway.RegisterRoutes(api, svc, authSvc)

	// 1.5 MiB（超过 Huma 默认 1 MiB 限制但处于 16 MiB 放宽窗口内）应成功 201 归档
	largeDataURI := "data:image/png;base64," + strings.Repeat("A", 1536*1024)
	bodyBytes, _ := json.Marshal(map[string]any{
		"task_type":     "image",
		"model":         "Qwen/Qwen-Image-2.1-Turbo",
		"prompt":        "大图归档测试",
		"artifact_meta": map[string]any{"preview": largeDataURI},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/gateway/playground/tasks", bytes.NewReader(bodyBytes))
	req.Header.Set("Authorization", "Bearer "+adminTok)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("1.5 MiB 试验场产物归档应返 201（已放宽至 16 MiB），实际 %d body=%s", rec.Code, rec.Body.String())
	}
}
