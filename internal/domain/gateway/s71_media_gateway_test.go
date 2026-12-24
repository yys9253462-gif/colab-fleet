package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 1x1 合法 PNG 字节，供生图文件回传与缓存单测使用
var testTinyPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func makeTestPCM16WAV(samples int) []byte {
	dataSize := uint32(samples * 2)
	meta := parsedWAVPCM{
		audioFormat:   1,
		numChannels:   1,
		sampleRate:    24000,
		byteRate:      48000,
		blockAlign:    2,
		bitsPerSample: 16,
	}
	buf := bytes.NewBuffer(make([]byte, 0, 44+int(dataSize)))
	buf.Write(buildWAVHeader(meta, dataSize))
	for i := 0; i < samples; i++ {
		_ = binary.Write(buf, binary.LittleEndian, int16(i%1000))
	}
	return buf.Bytes()
}

func setupS71GatewayMux(t *testing.T, upstreamURL, modelName, protocol string) (*Service, http.Handler, string) {
	t.Helper()
	ctx := context.Background()
	store, err := db.Open(ctx, t.TempDir()+"/s71_gw.db", "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	svc := NewService(store, WithDefaultMode(core.ModeLive))
	t.Cleanup(func() { svc.Close() })

	now := core.UTCNowISO()
	_, err = store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO accounts (
		id, alias, email, tier, role, status, cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at
	) VALUES ('acc-s71', 'S71测试账号', 's71@example.test', 'pro_plus', 'compute', 'active', 500, 500, 1.0, ?, ?)`, now, now)
	if err != nil {
		t.Fatalf("写入测试账号失败: %v", err)
	}
	_, err = store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO pool_nodes (
		id, name, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb,
		disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
		endpoint_url, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
	) VALUES ('node-s71', 'L4-S71测试节点', 'colab', 'acc-s71', 'L4-24GB', 22.49, 10.0, 200.0, 20.0, 20.0, 1.0, 'running', ?, 'live', 0, ?, ?, ?)`,
		upstreamURL, now, now, now)
	if err != nil {
		t.Fatalf("写入测试节点失败: %v", err)
	}
	_, err = store.SQL.ExecContext(ctx, `INSERT INTO recipe_deployments (
		id, recipe_id, recipe_name, node_id, node_name, status,
		model_name, gateway_base_url, gateway_endpoint_url, gateway_protocol,
		runtime_tuning_json, mode, created_at
	) VALUES ('dep-s71', 'rcp-s71', ?, 'node-s71', 'L4-S71测试节点', 'running', ?, ?, ?, ?, '{}', 'live', ?)`,
		modelName, modelName, upstreamURL, upstreamURL, protocol, now)
	if err != nil {
		t.Fatalf("写入测试部署失败: %v", err)
	}
	created, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
		Name:         "s71-test-key",
		Scopes:       []string{"images", "audio", "chat"},
		RateLimitRPM: 1000,
	})
	if err != nil {
		t.Fatalf("创建测试网关密钥失败: %v", err)
	}
	r := chi.NewRouter()
	MountV1Routes(r, svc)
	return svc, r, created.RawKey
}

// TestS71ImageAsyncQueueSSEWSCacheCancelAndFileURL 端到端验证生图网关全部新能力：
// 异步排队、SSE 推送、WebSocket 推送、结果缓存命中、任务取消/超时、文件链接回传防 base64 大包与路径穿越拦截，
// 同时验证原有同步 b64_json 100% 兼容。
func TestS71ImageAsyncQueueSSEWSCacheCancelAndFileURL(t *testing.T) {
	var upstreamHits atomic.Int32
	slowGate := make(chan struct{})
	var releaseSlowOnce sync.Once
	releaseSlow := func() { releaseSlowOnce.Do(func() { close(slowGate) }) }
	defer releaseSlow()

	pngB64 := base64.StdEncoding.EncodeToString(testTinyPNG)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/images/jobs/"), "/cancel")
			_ = json.NewEncoder(w).Encode(map[string]any{"job_id": id, "status": "cancelled", "stopped": true})
			return
		}
		bodyBytes, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(bodyBytes, &req)
		prompt, _ := req["prompt"].(string)
		if strings.Contains(prompt, "HOLD_FOR_CANCEL") {
			select {
			case <-r.Context().Done():
				return
			case <-slowGate:
			}
		}
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"created": time.Now().Unix(),
			"data":    []any{map[string]any{"b64_json": pngB64, "revised_prompt": prompt}},
		})
	}))
	defer up.Close()

	_, handler, apiKey := setupS71GatewayMux(t, up.URL, "Tongyi-MAI/Z-Image-Turbo", "openai-image")
	gwSrv := httptest.NewServer(handler)
	defer gwSrv.Close()

	doPost := func(path string, body map[string]any) *http.Response {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s 失败: %v", path, err)
		}
		return resp
	}

	// 1. 兼容旧客户端：同步默认 b64_json 原样回传
	respCompat := doPost("/v1/images/generations", map[string]any{
		"model": "Tongyi-MAI/Z-Image-Turbo", "prompt": "compat test",
	})
	defer respCompat.Body.Close()
	if respCompat.StatusCode != http.StatusOK {
		t.Fatalf("同步 b64_json 兼容请求失败: %d", respCompat.StatusCode)
	}
	var compatDoc map[string]any
	_ = json.NewDecoder(respCompat.Body).Decode(&compatDoc)
	firstItem := compatDoc["data"].([]any)[0].(map[string]any)
	if firstItem["b64_json"] != pngB64 {
		t.Fatalf("默认同步请求必须保持 b64_json 向后兼容")
	}

	// 2. 同步 url 模式：走文件链接回传且去掉 b64_json + 携带 seed 二次命中结果缓存
	beforeHits := upstreamHits.Load()
	respURL1 := doPost("/v1/images/generations", map[string]any{
		"model": "Tongyi-MAI/Z-Image-Turbo", "prompt": "file url cache test", "seed": 42, "response_format": "url",
	})
	defer respURL1.Body.Close()
	if respURL1.Header.Get("X-Nexus-Image-Delivery") != "file_url" || respURL1.Header.Get("X-Nexus-Cache") != "MISS" {
		t.Fatalf("首次 url 请求头异常: delivery=%q cache=%q", respURL1.Header.Get("X-Nexus-Image-Delivery"), respURL1.Header.Get("X-Nexus-Cache"))
	}
	var urlDoc map[string]any
	_ = json.NewDecoder(respURL1.Body).Decode(&urlDoc)
	item1 := urlDoc["data"].([]any)[0].(map[string]any)
	fileURL, _ := item1["url"].(string)
	if !strings.HasPrefix(fileURL, "/v1/images/files/") || item1["b64_json"] != nil {
		t.Fatalf("url 模式应回传轻量文件链接并剥离 base64，实际=%+v", item1)
	}
	// 直接拉取图片文件链接验证内容与安全响应头
	fileResp, err := http.Get(gwSrv.URL + fileURL)
	if err != nil {
		t.Fatalf("GET 图片文件失败: %v", err)
	}
	fileBytes, _ := io.ReadAll(fileResp.Body)
	fileResp.Body.Close()
	if fileResp.StatusCode != http.StatusOK || fileResp.Header.Get("Content-Type") != "image/png" || !bytes.Equal(fileBytes, testTinyPNG) {
		t.Fatalf("图片文件回传异常: code=%d ct=%q len=%d", fileResp.StatusCode, fileResp.Header.Get("Content-Type"), len(fileBytes))
	}
	// 非法路径穿越 token 必须 400 拦截
	badFileResp, _ := http.Get(gwSrv.URL + "/v1/images/files/..%2f..%2fetc.png")
	if badFileResp != nil {
		badFileResp.Body.Close()
		if badFileResp.StatusCode != http.StatusBadRequest && badFileResp.StatusCode != http.StatusNotFound {
			t.Fatalf("非法图片文件名未被拦截: %d", badFileResp.StatusCode)
		}
	}

	// 同 seed 再次请求必须命中缓存，不增加上游调用次数
	respURL2 := doPost("/v1/images/generations", map[string]any{
		"model": "Tongyi-MAI/Z-Image-Turbo", "prompt": "file url cache test", "seed": 42, "response_format": "url",
	})
	respURL2.Body.Close()
	if respURL2.Header.Get("X-Nexus-Cache") != "HIT" || upstreamHits.Load() != beforeHits+1 {
		t.Fatalf("确定性 seed 结果缓存未生效: cache=%q hits=%d", respURL2.Header.Get("X-Nexus-Cache"), upstreamHits.Load())
	}

	// 3. 异步任务提交 + SSE 推送 + 结果为文件链接
	respJob := doPost("/v1/images/jobs", map[string]any{
		"model": "Tongyi-MAI/Z-Image-Turbo", "prompt": "async sse job", "seed": 77,
	})
	var jobSnap ImageJobSnapshot
	_ = json.NewDecoder(respJob.Body).Decode(&jobSnap)
	respJob.Body.Close()
	if respJob.StatusCode != http.StatusAccepted || jobSnap.JobID == "" {
		t.Fatalf("异步生图提交失败: code=%d snap=%+v", respJob.StatusCode, jobSnap)
	}
	sseReq, _ := http.NewRequest(http.MethodGet, gwSrv.URL+jobSnap.EventsURL, nil)
	sseReq.Header.Set("Authorization", "Bearer "+apiKey)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("订阅 SSE 失败: %v", err)
	}
	sseBody, _ := io.ReadAll(sseResp.Body)
	sseResp.Body.Close()
	if !strings.Contains(string(sseBody), `"status":"completed"`) || !strings.Contains(string(sseBody), "/v1/images/files/") {
		t.Fatalf("SSE 未推送完成事件与文件链接: %s", string(sseBody))
	}

	// 4. WebSocket 订阅（使用同 seed 缓存任务或新任务）
	wsURL := "ws" + strings.TrimPrefix(gwSrv.URL, "http") + jobSnap.WSURL + "?token=" + apiKey
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wsCancel()
	wsConn, _, err := websocket.Dial(wsCtx, wsURL, nil)
	if err != nil {
		t.Fatalf("连接生图 WebSocket 失败: %v", err)
	}
	_, msg, err := wsConn.Read(wsCtx)
	_ = wsConn.Close(websocket.StatusNormalClosure, "ok")
	if err != nil || !strings.Contains(string(msg), `"status":"completed"`) {
		t.Fatalf("WebSocket 未收到完成进度帧: err=%v msg=%s", err, string(msg))
	}

	// 5. 异步任务主动取消
	respCancelJob := doPost("/v1/images/jobs", map[string]any{
		"model": "Tongyi-MAI/Z-Image-Turbo", "prompt": "HOLD_FOR_CANCEL job",
	})
	var cancelTarget ImageJobSnapshot
	_ = json.NewDecoder(respCancelJob.Body).Decode(&cancelTarget)
	respCancelJob.Body.Close()

	cancelResp := doPost(cancelTarget.CancelURL, map[string]any{})
	var canceledSnap ImageJobSnapshot
	_ = json.NewDecoder(cancelResp.Body).Decode(&canceledSnap)
	cancelResp.Body.Close()
	if cancelResp.StatusCode != http.StatusOK || (canceledSnap.Status != "cancelled" && canceledSnap.Status != "cancelling") {
		t.Fatalf("取消生图任务失败: code=%d snap=%+v", cancelResp.StatusCode, canceledSnap)
	}
	deadline := time.Now().Add(5 * time.Second)
	for canceledSnap.Status == "cancelling" && time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, gwSrv.URL+cancelTarget.StatusURL, nil)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = json.NewDecoder(resp.Body).Decode(&canceledSnap)
		resp.Body.Close()
		if canceledSnap.Status == "cancelling" {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if canceledSnap.Status != "cancelled" {
		t.Fatalf("cancel terminal state not confirmed: %+v", canceledSnap)
	}

}

// TestS71AudioStreamingSplittingQueueAndCoresident 验证语音网关：
// 长文本智能分句（保护音乐/歌词标签）、流式首包边生成边播、非流式 WAV 无损拼接、并发排队 429 与 ASR/TTS 共卡优先调度。
func TestS71AudioStreamingSplittingQueueAndCoresident(t *testing.T) {
	// 1. 分句单测：长文本首短句拆分 + 歌词/停顿标签保护（总长度 > 260 字，确保超过非流式 220 字单段上限）
	longText := "你好，这是第一句短播报。第二句包含更详细的星穹算力台 L4 显卡语音优化说明，用于验证流式首包与长文本分句合成能力！第三句确认中英文标点混合切分稳定；第四句验证收尾完整性。第五句继续扩充文本总长度，让整段文本可靠超过默认分句门槛与单段上限两百二十个字符，从而在非流式调用中自动触发多段合成并无损拼接为单段合法音频文件。第六句补充验证声学边界连续性与统一采样率头校验，确保多段语音在客户端无缝连播无爆音，同时也防止超长单次请求在单张 L4 显卡上占用过长推理槽位导致其他并发请求饥饿！第七句完成全部校验。"
	chunksStream := splitTTSSentences(longText, "openbmb/VoxCPM2", true)
	if len(chunksStream) < 2 || len([]rune(chunksStream[0])) > defaultTTSFirstChunkMaxRunes {
		t.Fatalf("流式分句首句应保持短小优先首包，实际=%v", chunksStream)
	}
	chunksNonStream := splitTTSSentences(longText, "openbmb/VoxCPM2", false)
	if len(chunksNonStream) < 2 {
		t.Fatalf("超长非流式文本应自动分句合成，实际=%v", chunksNonStream)
	}
	lyrics := "[verse]\n月光洒在海岸线，海浪轻轻拍打着礁石。\n[chorus]\n星穹闪耀在夜空，歌声传向远方！" + strings.Repeat("啦啦啦。", 60)
	if got := splitTTSSentences(lyrics, "openbmb/VoxCPM2", true); len(got) != 1 {
		t.Fatalf("含 [verse]/[chorus] 歌词标签的文本禁止拆句，实际=%d 段", len(got))
	}
	if got := splitTTSSentences(longText, "ACE-Music/acestep-v15-xl-turbo", true); len(got) != 1 {
		t.Fatalf("音乐生成模型禁止拆句，实际=%d 段", len(got))
	}

	// 2. 端到端语音流式边生成边播 + 非流式 WAV 拼接
	var segCount atomic.Int32
	wavSeg := makeTestPCM16WAV(400)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		segCount.Add(1)
		w.Header().Set("Content-Type", "audio/wav")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(wavSeg)
	}))
	defer up.Close()

	svc, handler, apiKey := setupS71GatewayMux(t, up.URL, "openbmb/VoxCPM2", "audio-speech")
	gwSrv := httptest.NewServer(handler)
	defer gwSrv.Close()

	// 流式边生成边播
	streamPayload, _ := json.Marshal(map[string]any{
		"model": "openbmb/VoxCPM2", "input": longText, "stream": true,
	})
	reqStream, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/audio/speech", bytes.NewReader(streamPayload))
	reqStream.Header.Set("Authorization", "Bearer "+apiKey)
	reqStream.Header.Set("Content-Type", "application/json")
	respStream, err := http.DefaultClient.Do(reqStream)
	if err != nil {
		t.Fatalf("流式语音请求失败: %v", err)
	}
	streamBytes, _ := io.ReadAll(respStream.Body)
	respStream.Body.Close()
	if respStream.StatusCode != http.StatusOK || respStream.Header.Get("X-Nexus-Audio-Stream") != "1" || respStream.Header.Get("X-Nexus-TTFA-Ms") == "" {
		t.Fatalf("流式语音响应头异常: code=%d stream=%q ttfa=%q", respStream.StatusCode, respStream.Header.Get("X-Nexus-Audio-Stream"), respStream.Header.Get("X-Nexus-TTFA-Ms"))
	}
	if len(streamBytes) <= len(wavSeg) || !bytes.Equal(streamBytes[:4], []byte("RIFF")) {
		t.Fatalf("流式语音应拼接输出多段合法 WAV 帧，实际 len=%d", len(streamBytes))
	}

	// 非流式长文本分句无损拼接为标准 RIFF WAV
	segCount.Store(0)
	fullPayload, _ := json.Marshal(map[string]any{
		"model": "openbmb/VoxCPM2", "input": longText,
	})
	reqFull, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/audio/speech", bytes.NewReader(fullPayload))
	reqFull.Header.Set("Authorization", "Bearer "+apiKey)
	reqFull.Header.Set("Content-Type", "application/json")
	respFull, err := http.DefaultClient.Do(reqFull)
	if err != nil {
		t.Fatalf("非流式长文本语音请求失败: %v", err)
	}
	fullBytes, _ := io.ReadAll(respFull.Body)
	respFull.Body.Close()
	if respFull.StatusCode != http.StatusOK || !validWAV(fullBytes) || segCount.Load() < 2 {
		t.Fatalf("非流式长文本应分句合成并拼接为合法 WAV: code=%d valid=%v segs=%d", respFull.StatusCode, validWAV(fullBytes), segCount.Load())
	}

	// 3. 音频调度器并发限流、满队拒绝与 ASR/TTS 共卡优先级（TTS 优先于长 ASR）
	sched := newAudioScheduler(2, 1, 1)
	rel1, co1, err := sched.acquire(context.Background(), "node-l4", "asr", 10)
	if err != nil || co1 {
		t.Fatalf("首次 ASR 拿槽失败: err=%v co=%v", err, co1)
	}
	// 此时注册同卡 TTS：进入共卡状态，并发上限从 2 自动收紧至 1，故 TTS 进入队列（队列满=1），再来一个请求必须立刻返回 ErrAudioQueueFull
	ttsGot := make(chan bool, 1)
	go func() {
		relTTS, coTTS, errTTS := sched.acquire(context.Background(), "node-l4", "tts", 20)
		if errTTS == nil {
			defer relTTS()
			ttsGot <- coTTS
		}
	}()
	// 等待 TTS 入队
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sched.mu.Lock()
		waiters := len(sched.getOrCreateLocked("node-l4").waiters)
		sched.mu.Unlock()
		if waiters == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, _, qErr := sched.acquire(context.Background(), "node-l4", "asr", 10); qErr != ErrAudioQueueFull {
		t.Fatalf("共卡排队已满时必须立即返回 ErrAudioQueueFull，实际=%v", qErr)
	}
	rel1()
	select {
	case isCo := <-ttsGot:
		if !isCo {
			t.Fatal("共卡唤醒后必须标记 coresident=true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("释放 ASR 槽位后排队 TTS 未被唤醒")
	}
	_ = svc
}
