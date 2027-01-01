// 本文件对 r29 统一推理网关安全与稳定性修复（G-01/G-02/G-03/G-04/G-06/G-07/VER-P2-09 及全部网关 P2）执行行为回归验证。
package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func seedR29NodeAndDep(t *testing.T, svc *Service, nodeID, endpointURL, modelName, protocol, mode, tuningJSON string, createdAt string, builtinAudio bool) {
	t.Helper()
	now := createdAt
	if now == "" {
		now = core.UTCNowISO()
	}
	if tuningJSON == "" {
		tuningJSON = "{}"
	}
	if _, err := svc.store.SQL.Exec(`INSERT INTO pool_nodes (
		id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
		gpu_util_percent, cu_per_hour, status, mode, verified_stopped, endpoint_url, last_heartbeat_at, created_at, updated_at
	) VALUES (?, ?, 'colab', 'L4-24GB', 24, 6, 195, 20, 10, 1.9, 'running', ?, 0, ?, ?, ?, ?)`,
		nodeID, "节点-"+nodeID, mode, endpointURL, now, now, now); err != nil {
		t.Fatalf("写入测试节点 %s 失败: %v", nodeID, err)
	}
	recipeID := "rcp-r29-" + nodeID
	if builtinAudio {
		if _, err := svc.store.SQL.Exec(`INSERT OR IGNORE INTO recipes (
			id, name, category, description, builtin, workflow_json, extracted_params_json, created_at, updated_at
		) VALUES (?, ?, 'audio', '', 1, '{}', '[]', ?, ?)`, recipeID, modelName, now, now); err != nil {
			t.Fatalf("写入内置音频配方失败: %v", err)
		}
	}
	if _, err := svc.store.SQL.Exec(`INSERT INTO recipe_deployments (
		id, recipe_id, recipe_name, node_id, node_name, status, params_json, access_url, logs_json,
		model_name, gateway_base_url, gateway_endpoint_url, gateway_protocol, runtime_tuning_json, mode, created_at
	) VALUES (?, ?, ?, ?, ?, 'running', '{}', ?, '[]', ?, ?, ?, ?, ?, ?, ?)`,
		"dep-"+nodeID, recipeID, modelName, nodeID, "节点-"+nodeID, endpointURL,
		modelName, endpointURL, endpointURL, protocol, tuningJSON, mode, now); err != nil {
		t.Fatalf("写入测试部署 %s 失败: %v", nodeID, err)
	}
}

func makeR29TestWAV(seconds, sampleRate int) []byte {
	samples := seconds * sampleRate
	dataSize := samples * 2
	buf := make([]byte, 44+dataSize)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataSize))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 1)
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sampleRate*2))
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataSize))
	for i := 0; i < samples; i++ {
		binary.LittleEndian.PutUint16(buf[44+i*2:], uint16(1000))
	}
	return buf
}

// TestR29G01G02MediaSSEBypassPolyglotAndForbiddenMarkup 验证 G-01 事件流早退封堵与 G-02 MP4/Ogg 多态载荷及可执行标记全面拦截。
func TestR29G01G02MediaSSEBypassPolyglotAndForbiddenMarkup(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString

	// 1. G-01：全部非对话媒体/向量端点收到 text/event-stream 与合法 JSON 事件帧必须一律判 502 并置 ShouldTripCircuit=true。
	sseBody := []byte("data: {\"data\":[{\"b64_json\":\"abc\"}]}\n\ndata: [DONE]\n\n")
	for _, tc := range []struct {
		path   string
		format string
	}{
		{"/v1/images/generations", ""},
		{"/v1/videos/generations", ""},
		{"/v1/audio/speech", "mp3"},
		{"/v1/audio/speech", "pcm"},
		{"/v1/audio/speech", "wav"},
		{"/v1/audio/transcriptions", "json"},
		{"/v1/audio/transcriptions", "text"},
		{"/v1/embeddings", ""},
	} {
		err := validateModelResponse(tc.path, "text/event-stream", tc.format, sseBody)
		var upErr *UpstreamStatusError
		if !errors.As(err, &upErr) || upErr.StatusCode != http.StatusBadGateway || !upErr.ShouldTripCircuit {
			t.Fatalf("G-01 失败：%s(format=%s) 收到 text/event-stream 必须返 502 且触发熔断，实际 err=%v", tc.path, tc.format, err)
		}
	}

	// 2. G-02 ①：MP4 ftyp 盒长校验彻底拦截 <!--ftypmp42--> / <svgftypmp42> 多态载荷及非法盒长/图像品牌，合法 MP4 正常放行。
	mp4Sample, err := os.ReadFile(filepath.Join("samples", "simulation.mp4"))
	if err != nil {
		t.Fatalf("读取样例 simulation.mp4 失败: %v", err)
	}
	if err := validateModelResponse("/v1/videos/generations", "video/mp4", "", mp4Sample); err != nil {
		t.Fatalf("合法 MP4 样例被误拦: %v", err)
	}

	htmlPolyglotMP4 := []byte(`<!--ftypmp42--><script>alert(1)</script>`)
	svgPolyglotMP4 := []byte(`<svgftypmp42><script>alert(1)</script></svg>`)
	tooSmallBoxMP4 := []byte{0x00, 0x00, 0x00, 0x0c, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0}
	unalignedBoxMP4 := []byte{0x00, 0x00, 0x00, 0x15, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0, 0, 0, 0, 0, 0}
	hugeBoxMP4 := []byte{0x00, 0x10, 0x00, 0x00, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0}
	avifBrandMP4 := []byte{0x00, 0x00, 0x00, 0x10, 'f', 't', 'y', 'p', 'a', 'v', 'i', 'f', 0, 0, 0, 0}

	for name, raw := range map[string][]byte{
		"HTML注释多态MP4": htmlPolyglotMP4,
		"SVG前缀多态MP4":  svgPolyglotMP4,
		"过小盒长MP4":     tooSmallBoxMP4,
		"非4对齐盒长MP4":   unalignedBoxMP4,
		"超大盒长MP4":     hugeBoxMP4,
		"AVIF图像品牌MP4": avifBrandMP4,
	} {
		// 裸二进制路径
		if err := validateModelResponse("/v1/videos/generations", "video/mp4", "", raw); err == nil {
			t.Fatalf("G-02 裸视频路径未拦截 %s", name)
		}
		// JSON b64_json 内嵌路径
		jsonPayload := []byte(`{"data":[{"b64_json":"` + b64(raw) + `","mime_type":"video/mp4"}]}`)
		if err := validateModelResponse("/v1/videos/generations", "application/json", "", jsonPayload); err == nil {
			t.Fatalf("G-02 Base64 内嵌路径未拦截 %s", name)
		}
		// data URI 内嵌路径
		dataURIPayload := []byte(`{"data":[{"url":"data:video/mp4;base64,` + b64(raw) + `"}]}`)
		if err := validateModelResponse("/v1/videos/generations", "application/json", "", dataURIPayload); err == nil {
			t.Fatalf("G-02 data URI 路径未拦截 %s", name)
		}
	}

	// 3. G-02 ②：Ogg 页头边界与续页位校验。
	validOgg := make([]byte, 32)
	copy(validOgg[0:4], "OggS")
	validOgg[4] = 0x00
	validOgg[5] = 0x02 // BOS，无续页标志
	validOgg[26] = 1
	validOgg[27] = 4
	copy(validOgg[28:32], []byte{0x80, 't', 'h', 'e'})
	if err := validateModelResponse("/v1/videos/generations", "video/ogg", "", validOgg); err != nil {
		t.Fatalf("合法 Ogg 起始页被误拦: %v", err)
	}

	oggOverflowSegments := append([]byte(nil), validOgg...)
	oggOverflowSegments[26] = 255 // 声明 255 段但仅有 32 字节
	oggContinuedBOS := append([]byte(nil), validOgg...)
	oggContinuedBOS[5] = 0x03 // BOS + 续页位并存
	oggZeroPayload := append([]byte(nil), validOgg...)
	oggZeroPayload[27] = 0 // 分段声明总长为 0
	oggTruncatedPayload := append([]byte(nil), validOgg...)
	oggTruncatedPayload[27] = 200 // 声明 200 字节但实际只有 4 字节

	for name, raw := range map[string][]byte{
		"Ogg分段表越界":   oggOverflowSegments,
		"Ogg起始页带续页位": oggContinuedBOS,
		"Ogg分段总长为0":  oggZeroPayload,
		"Ogg载荷截断不匹配": oggTruncatedPayload,
	} {
		if err := validateModelResponse("/v1/videos/generations", "video/ogg", "", raw); err == nil {
			t.Fatalf("G-02 Ogg 校验未拦截 %s", name)
		}
	}

	// 4. G-02 ③：全部媒体/音频（含 pcm）/转写（含 text）/向量端点全局拒绝可执行标记类型。
	forbiddenTypes := []string{"image/svg+xml", "text/html", "application/xhtml+xml", "text/xml", "application/xml"}
	svgPayload := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	for _, mt := range forbiddenTypes {
		for _, ep := range []struct{ path, format string }{
			{"/v1/images/generations", ""},
			{"/v1/videos/generations", ""},
			{"/v1/audio/speech", "pcm"},
			{"/v1/audio/speech", "mp3"},
			{"/v1/audio/transcriptions", "text"},
			{"/v1/audio/transcriptions", "json"},
			{"/v1/embeddings", ""},
		} {
			if err := validateModelResponse(ep.path, mt, ep.format, svgPayload); err == nil {
				t.Fatalf("G-02 全局标记拒绝失败：端点 %s(format=%s) 放行了 Content-Type=%s", ep.path, ep.format, mt)
			}
		}
	}
	// 无显式 Content-Type 但正文为 SVG 时，pcm 语音与裸媒体端点同样拒绝。
	if err := validateModelResponse("/v1/audio/speech", "", "pcm", svgPayload); err == nil {
		t.Fatal("G-02 失败：pcm 音频端点放行了正文为 SVG 的无类型响应")
	}
}

// TestR29G06FiveModalities502FailoverAndCircuitTrip 验证五模态收到上游 200 脏响应/SSE 旁路时均切备节点且熔断主节点。
func TestR29G06FiveModalities502FailoverAndCircuitTrip(t *testing.T) {
	ctx := context.Background()
	store := openGatewayInternalTestStore(t, "gw_r29_g06.db")
	svc := NewService(store, WithDefaultMode(core.ModeLive))

	strat, threshold, retries := "failover", 1, 1
	if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{
		RoutingStrategy:         &strat,
		CircuitBreakerThreshold: &threshold,
		MaxRetries:              &retries,
	}); err != nil {
		t.Fatalf("初始化熔断与故障切换配置失败: %v", err)
	}
	keyRes, err := svc.CreateKey(ctx, GatewayKeyCreateInput{Name: "五模态故障切换密钥", RateLimitRPM: 1000})
	if err != nil {
		t.Fatalf("创建测试密钥失败: %v", err)
	}

	pngSample, _ := os.ReadFile(filepath.Join("samples", "simulation.png"))
	mp4Sample, _ := os.ReadFile(filepath.Join("samples", "simulation.mp4"))
	wavSample := makeR29TestWAV(1, 16000)

	// 主节点对所有请求均返回 HTTP 200 + 恶意 text/event-stream 旁路载荷（触发 validateModelResponse 502 + ShouldTripCircuit）。
	var primaryHits atomic.Int32
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"ok\":true}\n\n"))
	}))
	defer primarySrv.Close()

	// 备节点按端点返回健康合规响应。
	var backupHits atomic.Int32
	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/v1/images/generations":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngSample)
		case "/v1/videos/generations":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(mp4Sample)
		case "/v1/audio/speech":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wavSample)
		case "/v1/audio/transcriptions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"备用节点转写成功"}`))
		case "/v1/embeddings":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[0.5,-0.5]}]}`))
		}
	}))
	defer backupSrv.Close()

	modalities := []struct {
		tag      string
		model    string
		protocol string
		path     string
		body     string
		isASR    bool
	}{
		{"image", "r29/img", "openai-image", "/v1/images/generations", `{"model":"r29/img","prompt":"cat"}`, false},
		{"video", "r29/vid", "openai-video", "/v1/videos/generations", `{"model":"r29/vid","prompt":"sea"}`, false},
		{"speech", "r29/tts", "audio-speech", "/v1/audio/speech", `{"model":"r29/tts","input":"hello","response_format":"wav"}`, false},
		{"asr", "r29/asr", "audio-transcriptions", "/v1/audio/transcriptions", "", true},
		{"embed", "r29/emb", "openai-chat", "/v1/embeddings", `{"model":"r29/emb","input":"hello"}`, false},
	}

	for _, m := range modalities {
		seedR29NodeAndDep(t, svc, "backup-"+m.tag, backupSrv.URL, m.model, m.protocol, "live", "{}", "2026-12-13T10:00:00Z", false)
		seedR29NodeAndDep(t, svc, "primary-"+m.tag, primarySrv.URL, m.model, m.protocol, "live", "{}", "2026-12-13T11:00:00Z", false)
	}

	router := chi.NewRouter()
	MountV1Routes(router, svc)

	for _, m := range modalities {
		t.Run(m.tag, func(t *testing.T) {
			var req *http.Request
			if m.isASR {
				var mp bytes.Buffer
				mw := multipart.NewWriter(&mp)
				_ = mw.WriteField("model", m.model)
				part, _ := mw.CreateFormFile("file", "clip.wav")
				_, _ = part.Write(wavSample)
				_ = mw.Close()
				req = httptest.NewRequest(http.MethodPost, m.path, &mp)
				req.Header.Set("Content-Type", mw.FormDataContentType())
			} else {
				req = httptest.NewRequest(http.MethodPost, m.path, strings.NewReader(m.body))
				req.Header.Set("Content-Type", "application/json")
			}
			req.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("模态 %s 应自动故障切换至备节点成功，实际 status=%d body=%s", m.tag, rec.Code, rec.Body.String())
			}
			if rec.Header().Get("X-Nexus-Node-Id") != "backup-"+m.tag {
				t.Fatalf("模态 %s 未命中备节点，实际 X-Nexus-Node-Id=%q", m.tag, rec.Header().Get("X-Nexus-Node-Id"))
			}
			if !svc.IsCircuitOpen("primary-" + m.tag) {
				t.Fatalf("模态 %s 主节点返回脏响应后必须被熔断", m.tag)
			}
		})
	}
	if primaryHits.Load() != 5 || backupHits.Load() != 5 {
		t.Fatalf("预期主备节点各命中 5 次，实际 primary=%d backup=%d", primaryHits.Load(), backupHits.Load())
	}
}

// TestR29G03ModelLengthLimitNULStripAndBatchFallback 验证 G-03 模型名限长、NUL 清洗与批写遇单条坏行降级逐条写入。
func TestR29G03ModelLengthLimitNULStripAndBatchFallback(t *testing.T) {
	ctx := context.Background()
	store := openGatewayInternalTestStore(t, "gw_r29_g03.db")
	svc := NewService(store, WithDefaultMode(core.ModeSimulation))
	keyRes, err := svc.CreateKey(ctx, GatewayKeyCreateInput{Name: "G03测试密钥", RateLimitRPM: 1000})
	if err != nil {
		t.Fatalf("创建测试密钥失败: %v", err)
	}
	router := chi.NewRouter()
	MountV1Routes(router, svc)

	oversizeModel := strings.Repeat("M", MaxRequestModelBytes+1)
	nulModel := "gpt-4\x00evil"

	jsonEndpoints := []struct {
		path      string
		anthropic bool
		extra     string
	}{
		{"/v1/chat/completions", false, `,"messages":[{"role":"user","content":"hi"}]`},
		{"/v1/messages", true, `,"messages":[{"role":"user","content":"hi"}]`},
		{"/v1/embeddings", false, `,"input":"hi"`},
		{"/v1/images/generations", false, `,"prompt":"hi"`},
		{"/v1/videos/generations", false, `,"prompt":"hi"`},
		{"/v1/audio/speech", false, `,"input":"hi"`},
	}

	for _, ep := range jsonEndpoints {
		for tag, badModel := range map[string]string{"超256字节": oversizeModel, "含空字节": nulModel} {
			body, _ := json.Marshal(badModel)
			req := httptest.NewRequest(http.MethodPost, ep.path, strings.NewReader(`{"model":`+string(body)+ep.extra+`}`))
			req.Header.Set("Content-Type", "application/json")
			if ep.anthropic {
				req.Header.Set("x-api-key", keyRes.RawKey)
			} else {
				req.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("G-03 失败：%s 传入 %s model 应返 400，实际 %d body=%s", ep.path, tag, rec.Code, rec.Body.String())
			}
		}
	}

	// multipart /v1/audio/transcriptions 超长与含 NUL 的 model 同样拒收 400。
	for tag, badModel := range map[string]string{"超256字节": oversizeModel, "含空字节": nulModel} {
		var mp bytes.Buffer
		mw := multipart.NewWriter(&mp)
		_ = mw.WriteField("model", badModel)
		part, _ := mw.CreateFormFile("file", "a.wav")
		_, _ = part.Write(makeR29TestWAV(1, 16000))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &mp)
		req.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("G-03 失败：/v1/audio/transcriptions 传入 %s model 应返 400，实际 %d", tag, rec.Code)
		}
	}

	// 验证所有日志字段空字节剥离与长度上限兜底。
	sanitized := sanitizeRequestLogEntry(GatewayRequestLog{
		ID:           "gwr-nul\x001",
		Protocol:     "openai-\x00chat",
		Model:        "m\x00" + strings.Repeat("鲸", 120),
		ErrorMessage: "err\x00secret sk-nexus-fake12345678",
	})
	if strings.ContainsRune(sanitized.ID, 0) || strings.ContainsRune(sanitized.Protocol, 0) ||
		strings.ContainsRune(sanitized.Model, 0) || strings.ContainsRune(sanitized.ErrorMessage, 0) {
		t.Fatalf("日志清洗后仍残留空字节: %+v", sanitized)
	}
	if len(sanitized.Model) > MaxRequestModelBytes {
		t.Fatalf("日志 Model 字节长度未兜底截断: len=%d", len(sanitized.Model))
	}

	// 验证批写遇单条坏行报错时，自动降级逐条写入跳过坏行，保留同批次其余正常计量流水。
	now := core.UTCNowISO()
	// 先预插入一条记录，使批内第 3 条出现主键冲突错误触发整批事务回滚。
	if _, err := store.SQL.ExecContext(ctx, insertRequestLogSQL, GatewayRequestLog{
		ID: "gwr-dup-conflict", Protocol: "openai-chat", Model: "seed", RoutingStrategy: DefaultRoutingStrategy,
		StatusCode: 200, Mode: string(core.ModeLive), CreatedAt: now,
	}.insertArgs()...); err != nil {
		t.Fatalf("写入主键冲突种子失败: %v", err)
	}
	batch := []GatewayRequestLog{
		{ID: "gwr-batch-ok-1", Protocol: "openai-chat", Model: "m1\x00clean", RoutingStrategy: DefaultRoutingStrategy, StatusCode: 200, PromptTokens: 11, Mode: string(core.ModeLive), CreatedAt: now},
		{ID: "gwr-batch-ok-2", Protocol: "openai-chat", Model: "m2", RoutingStrategy: DefaultRoutingStrategy, StatusCode: 200, PromptTokens: 22, Mode: string(core.ModeLive), CreatedAt: now},
		{ID: "gwr-dup-conflict", Protocol: "openai-chat", Model: "bad-dup", RoutingStrategy: DefaultRoutingStrategy, StatusCode: 500, Mode: string(core.ModeLive), CreatedAt: now},
		{ID: "gwr-batch-ok-3", Protocol: "mcp", Model: "tools/call:ping", RoutingStrategy: "mcp_direct", StatusCode: 200, Mode: string(core.ModeLive), CreatedAt: now},
		{ID: "gwr-batch-ok-4", Protocol: "openai-image", Model: "m4", RoutingStrategy: DefaultRoutingStrategy, StatusCode: 200, Mode: string(core.ModeLive), CreatedAt: now},
	}
	svc.insertRequestLogs(ctx, batch)

	var okSaved int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE id LIKE 'gwr-batch-ok-%'`).Scan(&okSaved); err != nil {
		t.Fatal(err)
	}
	if okSaved != 4 {
		t.Fatalf("批写遇单条坏行应降级逐条写入保留其余 4 条正常流水，实际落库 %d 条", okSaved)
	}
	var m1Stored string
	if err := store.Reader().QueryRowContext(ctx, `SELECT model FROM gateway_requests WHERE id='gwr-batch-ok-1'`).Scan(&m1Stored); err != nil || m1Stored != "m1clean" {
		t.Fatalf("空字节清洗结果不符: model=%q err=%v", m1Stored, err)
	}
}

// TestR29G04AsyncLogRequestZeroWriterContention 验证 G-04 异步入队与 RuntimeMode/GetConfig 彻底脱离主写连接零锁争用。
func TestR29G04AsyncLogRequestZeroWriterContention(t *testing.T) {
	ctx := context.Background()
	store := openGatewayInternalTestStore(t, "gw_r29_g04.db")
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO system_settings (key, value_json, updated_at) VALUES ('runtime_mode', '"live"', ?)`, core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}

	svc := NewService(store, WithDefaultMode(core.ModeSimulation), WithAsyncRequestLog())
	defer svc.FlushRequestLogs(2 * time.Second)

	// 独占 SQLite 唯一主写连接（store.SQL MaxOpenConns=1），模拟写锁长期被占满。
	writeTx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("开启独占写事务失败: %v", err)
	}
	if _, err := writeTx.ExecContext(ctx, `UPDATE system_settings SET value_json='"simulation"' WHERE key='runtime_mode'`); err != nil {
		_ = writeTx.Rollback()
		t.Fatal(err)
	}

	// 1. 异步 LogRequest 留空 Mode 时必须纯内存入队、立即返回（绝不阻塞在主写连接上）。
	t0 := time.Now()
	svc.LogRequest(ctx, GatewayRequestLog{
		ID:              "gwr-g04-zero-lock",
		Protocol:        "mcp",
		Model:           "tools/call:pool_overview",
		RoutingStrategy: "mcp_direct",
		StatusCode:      http.StatusOK,
	})
	if elapsed := time.Since(t0); elapsed > 100*time.Millisecond {
		_ = writeTx.Rollback()
		t.Fatalf("G-04 失败：主写连接被占用时异步 LogRequest 仍阻塞 %v", elapsed)
	}

	// 2. RuntimeMode 与 GetConfig 均走只读连接 Reader()，在主写连接被占用期间也能瞬间返回。
	readCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if got := svc.RuntimeMode(readCtx); got != core.ModeLive {
		_ = writeTx.Rollback()
		t.Fatalf("RuntimeMode 应无阻塞经读侧返回已提交模式 live，实际 %s (err=%v)", got, readCtx.Err())
	}
	if _, err := svc.GetConfig(readCtx); err != nil {
		_ = writeTx.Rollback()
		t.Fatalf("GetConfig 应无阻塞经读侧返回，实际 err=%v", err)
	}

	// 释放写事务并回滚未提交变更，刷盘后核验后台协程正确回填 mode='live' 并落盘。
	_ = writeTx.Rollback()
	svc.FlushRequestLogs(2 * time.Second)

	var savedMode string
	if err := store.Reader().QueryRowContext(ctx, `SELECT mode FROM gateway_requests WHERE id='gwr-g04-zero-lock'`).Scan(&savedMode); err != nil || savedMode != string(core.ModeLive) {
		t.Fatalf("后台刷盘未正确回填 mode=live: got=%q err=%v", savedMode, err)
	}
}

// TestR29G07SpeechOverrideClientAndNonStringVoiceReject 验证 G-07 先应用部署级调优覆写再校验及非字符串 voice 显式拒 422。
func TestR29G07SpeechOverrideClientAndNonStringVoiceReject(t *testing.T) {
	ctx := context.Background()
	store := openGatewayInternalTestStore(t, "gw_r29_g07.db")
	svc := NewService(store, WithDefaultMode(core.ModeLive))
	keyRes, err := svc.CreateKey(ctx, GatewayKeyCreateInput{Name: "G07语音覆写密钥", RateLimitRPM: 1000})
	if err != nil {
		t.Fatal(err)
	}

	var gotPayload map[string]any
	var upstreamHits atomic.Int32
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		_ = json.NewDecoder(r.Body).Decode(&gotPayload)
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(makeR29TestWAV(1, 16000))
	}))
	defer upSrv.Close()

	// 部署内置 Qwen3-TTS-CustomVoice，开启 OverrideClient=true 强制覆盖音色为 vivian、格式为 wav。
	seedR29NodeAndDep(
		t, svc, "node-g07-qwen", upSrv.URL,
		"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", "audio-speech", "live",
		`{"override_client":true,"voice":"vivian","response_format":"wav"}`,
		core.UTCNowISO(), true,
	)
	// 部署内置 Kokoro-82M，开启 OverrideClient=true 强制覆盖音色、格式与语速。
	seedR29NodeAndDep(
		t, svc, "node-g07-kokoro", upSrv.URL,
		"hexgrad/Kokoro-82M", "audio-speech", "live",
		`{"override_client":true,"voice":"af_heart","response_format":"wav","speed":1.25}`,
		core.UTCNowISO(), true,
	)

	router := chi.NewRouter()
	MountV1Routes(router, svc)

	// 1. 客户端传不兼容音色 custom_x 与格式 mp3 -> OverrideClient=true 先覆写为 vivian/wav 再校验，必须放行 200。
	req1 := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice","input":"测试覆写","voice":"custom_x","response_format":"mp3"}`))
	req1.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	router.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("G-07 OverrideClient=true 应先覆写再校验并返回 200，实际 %d body=%s", rec1.Code, rec1.Body.String())
	}
	if gotPayload["voice"] != "vivian" || gotPayload["response_format"] != "wav" {
		t.Fatalf("上游未收到覆写后的合法音色与格式: %+v", gotPayload)
	}

	// 2. 客户端传越界语速 9.9 与非法格式 mp3 -> Kokoro OverrideClient=true 覆写为 1.25/wav 后通过校验返 200。
	gotPayload = nil
	req2 := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"hexgrad/Kokoro-82M","input":"测试语速覆写","voice":"bad_voice","speed":9.9,"response_format":"mp3"}`))
	req2.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("G-07 Kokoro OverrideClient=true 覆写后应返 200，实际 %d body=%s", rec2.Code, rec2.Body.String())
	}
	if gotPayload["voice"] != "af_heart" || gotPayload["speed"] != 1.25 || gotPayload["response_format"] != "wav" {
		t.Fatalf("Kokoro 上游未收到覆写后的合法参数: %+v", gotPayload)
	}

	// 3. 非字符串 voice（数组/对象/数字）必须显式拒收 422 且绝不触达上游。
	hitsBefore := upstreamHits.Load()
	for name, rawBody := range map[string]string{
		"数组voice": `{"model":"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice","input":"hi","voice":["` + strings.Repeat("x", 1000) + `"]}`,
		"对象voice": `{"model":"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice","input":"hi","voice":{"name":"vivian"}}`,
		"数字voice": `{"model":"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice","input":"hi","voice":12345}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(rawBody))
		req.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("G-07 %s 应显式拒收 422，实际 %d body=%s", name, rec.Code, rec.Body.String())
		}
	}
	if upstreamHits.Load() != hitsBefore {
		t.Fatalf("非字符串 voice 竟穿透到上游: hits %d -> %d", hitsBefore, upstreamHits.Load())
	}
}

// TestR29P2RedactionSSECircuitAndKeyPolicy 验证 VER-P2-09 脱敏扩展、流式 SSE 脱敏与状态机、熔断复位/流中熔断、空白白名单与 DB 错隐藏。
func TestR29P2RedactionSSECircuitAndKeyPolicy(t *testing.T) {
	// 1. VER-P2-09：脱敏正则覆盖 sk-nexus-*、hf_*、nxs_*、nxt_*、代理账密（含冒号密码/单凭据）及谷歌/JWT 令牌。
	rawSecrets := "k1=sk-nexus-FAKE00001111 k2=hf_FAKEHUGGINGFACE99 s=nxs_FAKESESSION88 t=nxt_FAKETICKET77 " +
		"p1=http://alice:p@ss:extra@proxy.example:8080 p2=socks5h://bob:pass:sess:1@10.0.0.1:1080 p3=http://tokonly@proxy.test:80 " +
		"g1=ya29.FAKEGOOGLETOKEN12345 g2=1//FAKEREFRESHTOKEN67890 jwt=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ0ZXN0In0.FAKESIG12345"
	redacted := RedactSecretText(rawSecrets)
	for _, leaked := range []string{
		"sk-nexus-FAKE00001111", "hf_FAKEHUGGINGFACE99", "nxs_FAKESESSION88", "nxt_FAKETICKET77",
		"bob:pass:sess:1", "tokonly@", "ya29.FAKEGOOGLETOKEN12345", "1//FAKEREFRESHTOKEN67890", "FAKESIG12345",
	} {
		if strings.Contains(redacted, leaked) {
			t.Fatalf("VER-P2-09 脱敏遗漏敏感片段 %q，脱敏结果=%q", leaked, redacted)
		}
	}
	if !strings.Contains(redacted, "socks5h://[已脱敏]@10.0.0.1:1080") {
		t.Fatalf("代理链接脱敏未保留协议主机或未遮蔽账密: %q", redacted)
	}

	ctx := context.Background()
	store := openGatewayInternalTestStore(t, "gw_r29_p2.db")
	svc := NewService(store, WithDefaultMode(core.ModeLive))

	// 2. allowed_models 全空白数组在 CreateKey 与 UpdateKey 均必须拒收 400（绝不静默提权，也不洗白损坏记录）。
	if _, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
		Name:          "全空白白名单测试",
		Scopes:        []string{"chat"},
		AllowedModels: []string{"   ", ""},
	}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("CreateKey 全空白 allowed_models 应报 ErrInvalidRequest，实际 %v", err)
	}
	goodKey, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
		Name:          "受限模型密钥",
		Scopes:        []string{"chat", "messages"},
		AllowedModels: []string{"org/model-a"},
		RateLimitRPM:  1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	blankSlice := []string{" ", "\t"}
	if _, err := svc.UpdateKey(ctx, goodKey.Key.ID, GatewayKeyPatchInput{AllowedModels: &blankSlice}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("UpdateKey 全空白 allowed_models 应报 ErrInvalidRequest，实际 %v", err)
	}
	// 确认原白名单未被洗白。
	storedKey, _ := svc.GetKey(ctx, goodKey.Key.ID)
	if len(storedKey.AllowedModels) != 1 || storedKey.AllowedModels[0] != "org/model-a" {
		t.Fatalf("全空白更新失败后原白名单被破坏: %+v", storedKey.AllowedModels)
	}

	// 3. 熔断计数随冷却恢复复位：阈值=2，冷却恢复后单次失败不得立即二次熔断。
	threshold, cooldown := 2, 5
	if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{
		CircuitBreakerThreshold:       &threshold,
		CircuitBreakerCooldownSeconds: &cooldown,
	}); err != nil {
		t.Fatal(err)
	}
	svc.RecordNodeFailure(ctx, "node-cb-reset", "fail-1")
	svc.RecordNodeFailure(ctx, "node-cb-reset", "fail-2")
	if !svc.IsCircuitOpen("node-cb-reset") {
		t.Fatal("连续 2 次失败应熔断")
	}
	// 模拟冷却到期（将 openUntil 设为过去时刻）。
	svc.circuitMu.Lock()
	svc.circuits["node-cb-reset"].openUntil = time.Now().Add(-time.Second)
	svc.circuitMu.Unlock()
	if svc.IsCircuitOpen("node-cb-reset") {
		t.Fatal("冷却期满后应自动恢复")
	}
	svc.RecordNodeFailure(ctx, "node-cb-reset", "fail-after-recover-1")
	if svc.IsCircuitOpen("node-cb-reset") {
		t.Fatal("冷却期满恢复后单次抖动不应立即二次熔断，失败计数应已复位")
	}
	svc.RecordNodeFailure(ctx, "node-cb-reset", "fail-after-recover-2")
	if !svc.IsCircuitOpen("node-cb-reset") {
		t.Fatal("恢复后再次连续失败达阈值 2 应正常重新熔断")
	}

	// 4. 流式 SSE 错误脱敏、Anthropic 429 分类与工具块切文本先闭块，以及流中 502 计入熔断。
	var streamCase atomic.Int32
	streamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		switch streamCase.Load() {
		case 1:
			// 内嵌 429 限流错携带敏感令牌，校验脱敏与 rate_limit_error 分类且不熔断。
			_, _ = io.WriteString(w, "data: {\"error\":{\"type\":\"rate_limit_error\",\"message\":\"upstream failed with sk-nexus-LEAKED999999 and hf_LEAKED888888\"}}\n\n")
			flusher.Flush()
		case 2:
			// 工具调用块后切回文本块，校验先输出 content_block_stop 再开启 text 块。
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"get_time\",\"arguments\":\"{}\"}}]}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"完成文本\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			flusher.Flush()
		default:
			// 发完响应头即断流（流中 502），校验连续 2 次触发熔断。
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"half\"}}]}\n\n")
			flusher.Flush()
		}
	}))
	defer streamSrv.Close()

	seedR29NodeAndDep(t, svc, "node-stream-p2", streamSrv.URL, "org/model-a", "openai-chat", "live", "{}", core.UTCNowISO(), false)
	router := chi.NewRouter()
	MountV1Routes(router, svc)

	// 4.1 Anthropic 流式内嵌 429 错误脱敏 + 保留 rate_limit_error 类型且不误熔断。
	streamCase.Store(1)
	reqA1 := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/model-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqA1.Header.Set("x-api-key", goodKey.RawKey)
	recA1 := httptest.NewRecorder()
	router.ServeHTTP(recA1, reqA1)
	bodyA1 := recA1.Body.String()
	if strings.Contains(bodyA1, "sk-nexus-LEAKED999999") || strings.Contains(bodyA1, "hf_LEAKED888888") {
		t.Fatalf("Anthropic 流式错误帧未脱敏凭据: %s", bodyA1)
	}
	if !strings.Contains(bodyA1, `"rate_limit_error"`) {
		t.Fatalf("Anthropic 流式 429 错误未映射为 rate_limit_error: %s", bodyA1)
	}
	if svc.IsCircuitOpen("node-stream-p2") {
		t.Fatal("上游内嵌 429 业务错不应触发节点熔断")
	}

	// 4.2 OpenAI 流式错误帧同样对凭据强制脱敏并保留 rate_limit_error 分类。
	streamCase.Store(1)
	reqO1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/model-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqO1.Header.Set("Authorization", "Bearer "+goodKey.RawKey)
	recO1 := httptest.NewRecorder()
	router.ServeHTTP(recO1, reqO1)
	bodyO1 := recO1.Body.String()
	if strings.Contains(bodyO1, "sk-nexus-LEAKED999999") || strings.Contains(bodyO1, "hf_LEAKED888888") {
		t.Fatalf("OpenAI 流式错误帧未脱敏凭据: %s", bodyO1)
	}
	if !strings.Contains(bodyO1, `"rate_limit_error"`) {
		t.Fatalf("OpenAI 流式 429 错误未映射为 rate_limit_error: %s", bodyO1)
	}
	if svc.IsCircuitOpen("node-stream-p2") {
		t.Fatal("OpenAI 上游内嵌 429 业务错不应触发节点熔断")
	}

	streamCase.Store(2)
	for _, path := range []string{"/v1/messages", "/v1/chat/completions"} {
		rec := &r33DeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"org/model-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+goodKey.RawKey)
		router.ServeHTTP(rec, req)
		if rec.set == 0 {
			t.Error("未设置流写入截止时间", path)
		}
		if path == "/v1/messages" {
			body := rec.Body.String()
			stop := strings.Index(body, "event: content_block_stop")
			text := strings.LastIndex(body, "event: content_block_start")
			if !strings.Contains(body, "完成文本") || stop < 0 || stop > text {
				t.Error("工具块未在文本之前结束", body)
			}
		}
	}
	// 4.3 流中 502 断流计入熔断：连续 2 次（阈值=2）后必须熔断 node-stream-p2。
	streamCase.Store(3)
	svc.ResetCircuitBreakers("node-stream-p2")
	for i := 0; i < 2; i++ {
		reqS := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/model-a","stream":true,"messages":[{"role":"user","content":"cut"}]}`))
		reqS.Header.Set("Authorization", "Bearer "+goodKey.RawKey)
		recS := httptest.NewRecorder()
		router.ServeHTTP(recS, reqS)
	}
	if !svc.IsCircuitOpen("node-stream-p2") {
		t.Fatal("流中连续 2 次 502 断流未触发节点熔断")
	}

	// 5. 鉴权查库故障返回 503 且绝不透出底层 SQLite/SQL 原始报错。
	if _, err := store.SQL.ExecContext(ctx, `ALTER TABLE gateway_keys RENAME TO gateway_keys_broken_r29`); err != nil {
		t.Fatal(err)
	}
	reqDBErr := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/model-a","messages":[{"role":"user","content":"hi"}]}`))
	reqDBErr.Header.Set("Authorization", "Bearer "+goodKey.RawKey)
	recDBErr := httptest.NewRecorder()
	router.ServeHTTP(recDBErr, reqDBErr)
	if recDBErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("鉴权查库异常应返回 503 而非伪装 401，实际 %d body=%s", recDBErr.Code, recDBErr.Body.String())
	}
	lowBody := strings.ToLower(recDBErr.Body.String())
	if strings.Contains(lowBody, "no such table") || strings.Contains(lowBody, "sqlite") || strings.Contains(lowBody, "gateway_keys") {
		t.Fatalf("503 响应体泄露了底层数据库报错原文: %s", recDBErr.Body.String())
	}
}
