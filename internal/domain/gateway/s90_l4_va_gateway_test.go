// 本文件为第二阶段视频异步队列、SGLang Omni 全模型克隆协议、原生真流式与动态并发护栏回归单测。
package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func setupS90GatewayMux(t *testing.T, mode core.RuntimeMode) (*Service, http.Handler, string) {
	t.Helper()
	ctx := context.Background()
	store, err := db.Open(ctx, t.TempDir()+"/s90_gw.db", "")
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	svc := NewService(store, WithDefaultMode(mode))
	t.Cleanup(func() { svc.Close() })

	now := core.UTCNowISO()
	_, err = store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO accounts (
		id, alias, email, tier, role, status, cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at
	) VALUES ('acc-s90', 'S90测试账号', 's90@example.test', 'pro_plus', 'compute', 'active', 500, 500, 1.0, ?, ?)`, now, now)
	if err != nil {
		t.Fatalf("写入测试账号失败: %v", err)
	}

	created, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
		Name:         "s90-main-key",
		Scopes:       []string{"images", "videos", "audio", "chat"},
		RateLimitRPM: 1000,
	})
	if err != nil {
		t.Fatalf("创建测试网关密钥失败: %v", err)
	}
	r := chi.NewRouter()
	MountV1Routes(r, svc)
	return svc, r, created.RawKey
}

func seedS90Deployment(
	t *testing.T,
	svc *Service,
	nodeID, endpointURL, recipeID, category string,
	builtin int,
	workflowJSON, paramsJSON, modelName, protocol string,
	mode core.RuntimeMode,
) {
	t.Helper()
	now := core.UTCNowISO()
	if workflowJSON == "" {
		workflowJSON = "{}"
	}
	if paramsJSON == "" {
		paramsJSON = "{}"
	}
	if _, err := svc.store.SQL.Exec(`INSERT OR REPLACE INTO pool_nodes (
		id, name, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb,
		disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
		endpoint_url, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
	) VALUES (?, ?, 'colab', 'acc-s90', 'L4-24GB', 22.49, 8.0, 200.0, 20.0, 15.0, 1.0, 'running', ?, ?, 0, ?, ?, ?)`,
		nodeID, "L4节点-"+nodeID, endpointURL, string(mode), now, now, now); err != nil {
		t.Fatalf("写入测试节点 %s 失败: %v", nodeID, err)
	}
	if _, err := svc.store.SQL.Exec(`INSERT OR REPLACE INTO recipes (
		id, name, category, description, builtin, workflow_json, extracted_params_json, created_at, updated_at
	) VALUES (?, ?, ?, '', ?, ?, '[]', ?, ?)`,
		recipeID, modelName, category, builtin, workflowJSON, now, now); err != nil {
		t.Fatalf("写入测试配方 %s 失败: %v", recipeID, err)
	}
	if _, err := svc.store.SQL.Exec(`INSERT OR REPLACE INTO recipe_deployments (
		id, recipe_id, recipe_name, node_id, node_name, status, params_json, access_url, logs_json,
		model_name, gateway_base_url, gateway_endpoint_url, gateway_protocol, runtime_tuning_json, mode, created_at
	) VALUES (?, ?, ?, ?, ?, 'running', ?, ?, '[]', ?, ?, ?, ?, '{}', ?, ?)`,
		"dep-"+nodeID, recipeID, modelName, nodeID, "L4节点-"+nodeID, paramsJSON, endpointURL,
		modelName, endpointURL, endpointURL, protocol, string(mode), now); err != nil {
		t.Fatalf("写入测试部署 %s 失败: %v", nodeID, err)
	}
}

// TestS90VideoAsyncLifecycleSSECancelAndMP4Files 全链路验证视频异步 5 接口 + 同步兼容 + async:true 分流：
// 建单 202、SSE 进度推送、MP4 落盘直链（零 Base64 膨胀与 Range 支持）、路径穿越拦截、TTL 清理、远端取消转发、跨密钥 403。
func TestS90VideoAsyncLifecycleSSECancelAndMP4Files(t *testing.T) {
	mp4B64 := base64.StdEncoding.EncodeToString(simulationVideo)
	var cancelMu sync.Mutex
	var canceledRemoteIDs []string
	var lastGenJobID atomic.Value
	holdGate := make(chan struct{})
	var releaseHoldOnce sync.Once
	releaseHold := func() { releaseHoldOnce.Do(func() { close(holdGate) }) }
	defer releaseHold()

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/videos/jobs/") && strings.HasSuffix(r.URL.Path, "/cancel") {
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/videos/jobs/"), "/cancel")
			cancelMu.Lock()
			canceledRemoteIDs = append(canceledRemoteIDs, id)
			cancelMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"job_id": id, "status": "cancelled", "stopped": true})
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if jid, ok := req["nexus_job_id"].(string); ok && jid != "" {
			lastGenJobID.Store(jid)
		}
		prompt, _ := req["prompt"].(string)
		if strings.Contains(prompt, "HOLD_VIDEO_CANCEL") {
			select {
			case <-r.Context().Done():
				return
			case <-holdGate:
			}
		}
		if strings.Contains(prompt, "RAW_BINARY_MP4") {
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(simulationVideo)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"created": time.Now().Unix(),
			"data": []any{
				map[string]any{
					"b64_json":  mp4B64,
					"mime_type": "video/mp4",
					"frames":    49,
					"fps":       24,
				},
			},
		})
	}))
	defer up.Close()

	svc, router, apiKey := setupS90GatewayMux(t, core.ModeLive)
	seedS90Deployment(
		t, svc, "node-vid-1", up.URL, "model-wan22-ti2v-5b", "video", 1,
		`{"engine":"diffusers-video","pipeline_kind":"comfy_wan22_5b"}`, `{}`,
		"Wan-AI/Wan2.2-TI2V-5B-Diffusers", "openai-video", core.ModeLive,
	)
	otherKeyRes, err := svc.CreateKey(context.Background(), GatewayKeyCreateInput{
		Name: "other-video-key", Scopes: []string{"videos"}, RateLimitRPM: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	noScopeKeyRes, err := svc.CreateKey(context.Background(), GatewayKeyCreateInput{
		Name: "chat-only-key", Scopes: []string{"chat"}, RateLimitRPM: 100,
	})
	if err != nil {
		t.Fatal(err)
	}

	gwSrv := httptest.NewServer(router)
	defer gwSrv.Close()

	doReq := func(method, path, token string, body map[string]any) *http.Response {
		t.Helper()
		var reader io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			reader = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, gwSrv.URL+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s 请求失败: %v", method, path, err)
		}
		return resp
	}

	// 1. 缺少 videos 作用域的密钥被 403 拒绝
	deniedResp := doReq(http.MethodPost, "/v1/videos/jobs", noScopeKeyRes.RawKey, map[string]any{
		"model": "Wan-AI/Wan2.2-TI2V-5B-Diffusers", "prompt": "无权提交",
	})
	deniedResp.Body.Close()
	if deniedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("缺少 videos 作用域应返 403，实际 %d", deniedResp.StatusCode)
	}

	// 2. 同步接口 POST /v1/videos/generations 保持向后兼容（200 直接返回）
	syncResp := doReq(http.MethodPost, "/v1/videos/generations", apiKey, map[string]any{
		"model": "Wan-AI/Wan2.2-TI2V-5B-Diffusers", "prompt": "同步兼容测试",
	})
	syncRaw, _ := io.ReadAll(syncResp.Body)
	syncResp.Body.Close()
	if syncResp.StatusCode != http.StatusOK || !strings.Contains(string(syncRaw), mp4B64) {
		t.Fatalf("同步视频接口兼容性受损: code=%d body=%s", syncResp.StatusCode, string(syncRaw))
	}

	// 3. POST /v1/videos/jobs 提交异步任务 -> 202 + SSE 推送 + 轮询 + MP4 直链（零 Base64）
	jobResp := doReq(http.MethodPost, "/v1/videos/jobs", apiKey, map[string]any{
		"model": "Wan-AI/Wan2.2-TI2V-5B-Diffusers", "prompt": "海浪日出航拍",
	})
	var createdSnap VideoJobSnapshot
	_ = json.NewDecoder(jobResp.Body).Decode(&createdSnap)
	jobResp.Body.Close()
	if jobResp.StatusCode != http.StatusAccepted || !strings.HasPrefix(createdSnap.JobID, "vidjob-") {
		t.Fatalf("POST /v1/videos/jobs 应返 202 与 vidjob-* 标识，实际 code=%d snap=%+v", jobResp.StatusCode, createdSnap)
	}

	// 订阅 SSE 直至完成事件
	sseResp := doReq(http.MethodGet, createdSnap.EventsURL, apiKey, nil)
	sseRaw, _ := io.ReadAll(sseResp.Body)
	sseResp.Body.Close()
	sseText := string(sseRaw)
	if sseResp.StatusCode != http.StatusOK || !strings.Contains(sseText, `"status":"completed"`) || !strings.Contains(sseText, `/v1/videos/files/`) {
		t.Fatalf("SSE 未推送完成状态与 MP4 文件链接: code=%d body=%s", sseResp.StatusCode, sseText)
	}
	if strings.Contains(sseText, `"b64_json"`) {
		t.Fatalf("SSE 异步结果严禁回传 Base64 膨胀载荷: %s", sseText)
	}

	// 轮询 GET /v1/videos/jobs/{id} 核对 video_url 与轻量 result
	getResp := doReq(http.MethodGet, createdSnap.StatusURL, apiKey, nil)
	var doneSnap VideoJobSnapshot
	_ = json.NewDecoder(getResp.Body).Decode(&doneSnap)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || doneSnap.Status != "completed" || !strings.HasPrefix(doneSnap.VideoURL, "/v1/videos/files/") || !strings.HasSuffix(doneSnap.VideoURL, ".mp4") {
		t.Fatalf("GET 视频任务状态异常: code=%d snap=%+v", getResp.StatusCode, doneSnap)
	}
	if strings.Contains(string(doneSnap.Result), "b64_json") {
		t.Fatalf("完成后的任务结果不应残留 b64_json: %s", string(doneSnap.Result))
	}

	// 跨密钥访问与取消均应被 403 拒绝
	for _, check := range []struct{ method, path string }{
		{http.MethodGet, createdSnap.StatusURL},
		{http.MethodGet, createdSnap.EventsURL},
		{http.MethodPost, createdSnap.CancelURL},
	} {
		fResp := doReq(check.method, check.path, otherKeyRes.RawKey, nil)
		fResp.Body.Close()
		if fResp.StatusCode != http.StatusForbidden {
			t.Fatalf("跨密钥 %s %s 应返 403，实际 %d", check.method, check.path, fResp.StatusCode)
		}
	}

	// GET /v1/videos/files/{filename} 直出 MP4 流（含字节比对与 Range 拖动校验）
	fileResp := doReq(http.MethodGet, doneSnap.VideoURL, "", nil)
	fileBytes, _ := io.ReadAll(fileResp.Body)
	fileResp.Body.Close()
	if fileResp.StatusCode != http.StatusOK || fileResp.Header.Get("Content-Type") != "video/mp4" ||
		fileResp.Header.Get("X-Content-Type-Options") != "nosniff" || !bytes.Equal(fileBytes, simulationVideo) {
		t.Fatalf("MP4 文件直出异常: code=%d ct=%q len=%d want=%d", fileResp.StatusCode, fileResp.Header.Get("Content-Type"), len(fileBytes), len(simulationVideo))
	}

	// Range 分段直出验证
	rangeReq, _ := http.NewRequest(http.MethodGet, gwSrv.URL+doneSnap.VideoURL, nil)
	rangeReq.Header.Set("Range", "bytes=0-15")
	rangeResp, err := http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	rangeBytes, _ := io.ReadAll(rangeResp.Body)
	rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent || len(rangeBytes) != 16 || !bytes.Equal(rangeBytes, simulationVideo[:16]) {
		t.Fatalf("MP4 Range 拖动播放响应异常: code=%d len=%d", rangeResp.StatusCode, len(rangeBytes))
	}

	// 4. 路径穿越与非法文件名彻底拦截
	for _, evilPath := range []string{
		"/v1/videos/files/..%2f..%2fetc%2fpasswd.mp4",
		"/v1/videos/files/not-a-valid-hex.mp4",
		"/v1/videos/files/0123456789abcdef0123456789abcdef.html",
		"/v1/videos/files/0123456789abcdef0123456789abcdef.svg",
	} {
		badResp := doReq(http.MethodGet, evilPath, "", nil)
		badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest && badResp.StatusCode != http.StatusNotFound {
			t.Fatalf("非法视频文件请求 %s 未被拦截，实际 %d", evilPath, badResp.StatusCode)
		}
	}

	// 5. POST /v1/videos/generations 带 async: true 自动转入异步队列返 202（且支持上游直接返回裸二进制 MP4）
	asyncGenResp := doReq(http.MethodPost, "/v1/videos/generations", apiKey, map[string]any{
		"model": "Wan-AI/Wan2.2-TI2V-5B-Diffusers", "prompt": "RAW_BINARY_MP4 裸流测试", "async": true,
	})
	var asyncGenSnap VideoJobSnapshot
	_ = json.NewDecoder(asyncGenResp.Body).Decode(&asyncGenSnap)
	asyncGenResp.Body.Close()
	if asyncGenResp.StatusCode != http.StatusAccepted || asyncGenSnap.JobID == "" {
		t.Fatalf("POST /v1/videos/generations async:true 应返 202，实际 code=%d snap=%+v", asyncGenResp.StatusCode, asyncGenSnap)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r2 := doReq(http.MethodGet, asyncGenSnap.StatusURL, apiKey, nil)
		_ = json.NewDecoder(r2.Body).Decode(&asyncGenSnap)
		r2.Body.Close()
		if videoJobTerminalStatus(asyncGenSnap.Status) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if asyncGenSnap.Status != "completed" || !strings.HasPrefix(asyncGenSnap.VideoURL, "/v1/videos/files/") {
		t.Fatalf("async:true 裸 MP4 任务未正常完成: %+v", asyncGenSnap)
	}

	// 6. POST /v1/videos/jobs/{id}/cancel 取消运行中视频任务并异步转发远端中断显卡推理
	cancelJobResp := doReq(http.MethodPost, "/v1/videos/jobs", apiKey, map[string]any{
		"model": "Wan-AI/Wan2.2-TI2V-5B-Diffusers", "prompt": "HOLD_VIDEO_CANCEL 阻塞测试",
	})
	var cancelInitSnap VideoJobSnapshot
	_ = json.NewDecoder(cancelJobResp.Body).Decode(&cancelInitSnap)
	cancelJobResp.Body.Close()
	expectedRemoteID := strings.TrimPrefix(cancelInitSnap.JobID, "vidjob-")

	// 等待任务进入 running 且已派发到远端
	waitDispatch := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDispatch) {
		if v, _ := lastGenJobID.Load().(string); v == expectedRemoteID {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cResp := doReq(http.MethodPost, cancelInitSnap.CancelURL, apiKey, map[string]any{})
	var cSnap VideoJobSnapshot
	_ = json.NewDecoder(cResp.Body).Decode(&cSnap)
	cResp.Body.Close()
	if cResp.StatusCode != http.StatusOK || (cSnap.Status != "cancelling" && cSnap.Status != "cancelled") {
		t.Fatalf("取消视频任务失败: code=%d snap=%+v", cResp.StatusCode, cSnap)
	}
	waitCancel := time.Now().Add(5 * time.Second)
	for cSnap.Status != "cancelled" && time.Now().Before(waitCancel) {
		r3 := doReq(http.MethodGet, cancelInitSnap.StatusURL, apiKey, nil)
		_ = json.NewDecoder(r3.Body).Decode(&cSnap)
		r3.Body.Close()
		time.Sleep(15 * time.Millisecond)
	}
	if cSnap.Status != "cancelled" {
		t.Fatalf("视频取消终态未收敛为 cancelled: %+v", cSnap)
	}
	cancelMu.Lock()
	foundRemoteCancel := false
	for _, rid := range canceledRemoteIDs {
		if rid == expectedRemoteID {
			foundRemoteCancel = true
			break
		}
	}
	cancelMu.Unlock()
	if !foundRemoteCancel {
		t.Fatalf("网关取消视频任务后未转发远端 POST /v1/videos/jobs/%s/cancel，实际收到=%v", expectedRemoteID, canceledRemoteIDs)
	}

	// 7. TTL 过期自动清理验证
	svc.videoFiles.mu.Lock()
	svc.videoFiles.ttl = time.Nanosecond
	svc.videoFiles.mu.Unlock()
	time.Sleep(2 * time.Millisecond)
	expiredResp := doReq(http.MethodGet, doneSnap.VideoURL, "", nil)
	expiredResp.Body.Close()
	if expiredResp.StatusCode != http.StatusNotFound {
		t.Fatalf("超过 TTL 的视频文件应自动清理并返回 404，实际 %d", expiredResp.StatusCode)
	}
	// 8. 演练模式异步建单也可生成合法 MP4 直链播放
	simSvc, simRouter, simKey := setupS90GatewayMux(t, core.ModeSimulation)
	seedS90Deployment(
		t, simSvc, "node-vid-sim", "http://sim.example.test", "model-wan22-ti2v-5b", "video", 1,
		`{"engine":"diffusers-video","pipeline_kind":"comfy_wan22_5b"}`, `{}`,
		"Wan-AI/Wan2.2-TI2V-5B-Diffusers", "openai-video", core.ModeSimulation,
	)
	simSrv := httptest.NewServer(simRouter)
	defer simSrv.Close()
	simBody, _ := json.Marshal(map[string]any{"model": "Wan-AI/Wan2.2-TI2V-5B-Diffusers", "prompt": "演练异步视频"})
	simReq, _ := http.NewRequest(http.MethodPost, simSrv.URL+"/v1/videos/jobs", bytes.NewReader(simBody))
	simReq.Header.Set("Authorization", "Bearer "+simKey)
	simReq.Header.Set("Content-Type", "application/json")
	simResp, err := http.DefaultClient.Do(simReq)
	if err != nil {
		t.Fatal(err)
	}
	var simSnap VideoJobSnapshot
	_ = json.NewDecoder(simResp.Body).Decode(&simSnap)
	simResp.Body.Close()
	if simResp.StatusCode != http.StatusAccepted || simSnap.JobID == "" {
		t.Fatalf("演练模式异步视频提交失败: code=%d snap=%+v", simResp.StatusCode, simSnap)
	}
	simWait := time.Now().Add(5 * time.Second)
	for time.Now().Before(simWait) {
		gr, _ := http.NewRequest(http.MethodGet, simSrv.URL+simSnap.StatusURL, nil)
		gr.Header.Set("Authorization", "Bearer "+simKey)
		gResp, err := http.DefaultClient.Do(gr)
		if err != nil {
			t.Fatal(err)
		}
		_ = json.NewDecoder(gResp.Body).Decode(&simSnap)
		gResp.Body.Close()
		if videoJobTerminalStatus(simSnap.Status) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if simSnap.Status != "completed" || !strings.HasPrefix(simSnap.VideoURL, "/v1/videos/files/") {
		t.Fatalf("演练模式异步视频未完成: %+v", simSnap)
	}
}

// TestS90SGLangOmniAllModelsCloneReferencesAndRejectLoraID 验证 SGLang Omni 全部语音路由：
// 1）全部 SGLang Omni 模型克隆统一发 references（有参考文本才加 text，严禁发 ref_audio / reference_audio_b64 / reference_text / lora_id）；
// 2）向 SGLang Omni 部署传 lora_id（显式字段或经 voice 选训练音色）返回 HTTP 400 中文提示且零上游调用；
// 3）原生单路档（VoxCPM2 原生）仍保持原有 reference_audio_b64 与 lora_id 兼容。
func TestS90SGLangOmniAllModelsCloneReferencesAndRejectLoraID(t *testing.T) {
	refWAV := makeR29TestWAV(4, 24000)
	refB64 := base64.StdEncoding.EncodeToString(refWAV)
	respWAV := makeTestPCM16WAV(120)

	var mu sync.Mutex
	var lastPayload map[string]any
	var upstreamHits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		lastPayload = body
		mu.Unlock()
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(respWAV)
	}))
	defer up.Close()

	svc, router, apiKey := setupS90GatewayMux(t, core.ModeLive)
	ctx := context.Background()

	if _, err := svc.CreateVoice(ctx, VoiceCreateInput{
		Name:     "带文本克隆音",
		RefText:  "这是一句中文参考对白",
		AudioB64: refB64,
	}); err != nil {
		t.Fatalf("创建带文本克隆音色失败: %v", err)
	}
	if _, err := svc.CreateVoice(ctx, VoiceCreateInput{
		Name:     "无文本克隆音",
		RefText:  "",
		AudioB64: refB64,
	}); err != nil {
		t.Fatalf("创建无文本克隆音色失败: %v", err)
	}
	loraID := NewVoiceID()
	if _, err := svc.RegisterTrainedVoice(ctx, loraID, "专属训练音色", "", "voxcpm2", nil); err != nil {
		t.Fatalf("注册训练音色失败: %v", err)
	}

	sglangModels := []struct {
		nodeID   string
		recipeID string
		wf       string
		model    string
	}{
		{"n-drama3", "model-drama-3-int4", `{"engine":"tts-server","pipeline_kind":"drama3_sglang_omni","audio_backend":"sglang-omni"}`, "fishaudio/drama-3-int4"},
		{"n-zonos3", "model-zonos3-mini", `{"engine":"tts-server","pipeline_kind":"zonos3_mini","audio_backend":"sglang-omni"}`, "Zyphra/ZONOS3-Mini"},
		{"n-ming3", "model-ming-30-tts", `{"engine":"tts-server","pipeline_kind":"ming3_tts","audio_backend":"sglang-omni"}`, "inclusionAI/Ming-3.0-tts-0.5B"},
		{"n-fishs2", "model-fish-s2-pro", `{"engine":"tts-server","pipeline_kind":"fish_s2_pro","audio_backend":"sglang-omni"}`, "fishaudio/s2-pro"},
		{"n-vox-l4", "model-voxcpm2-l4", `{"engine":"tts-server","pipeline_kind":"voxcpm2_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":8}`, "openbmb/VoxCPM2"},
		{"n-qwen06", "model-qwen3-tts-06b-l4", `{"engine":"tts-server","pipeline_kind":"qwen3_tts_06b_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":16}`, "Qwen/Qwen3-TTS-12Hz-0.6B-Base"},
		{"n-cosy-l4", "model-cosyvoice3-l4", `{"engine":"tts-server","pipeline_kind":"cosyvoice3_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":12}`, "FunAudioLLM/Fun-CosyVoice3-0.5B-2512"},
		{"n-dots", "model-dots-tts-mf", `{"engine":"tts-server","pipeline_kind":"dots_tts_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":8}`, "dots-studio/dots.tts-mf"},
	}
	for _, m := range sglangModels {
		seedS90Deployment(t, svc, m.nodeID, up.URL, m.recipeID, "audio", 1, m.wf, `{}`, m.model, "audio-speech", core.ModeLive)
	}

	postSpeech := func(body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	wantURI := "data:audio/wav;base64," + refB64
	for _, m := range sglangModels {
		t.Run("带文本克隆-"+m.nodeID, func(t *testing.T) {
			rec := postSpeech(map[string]any{"model": m.model, "input": "你好世界", "voice": "带文本克隆音"})
			if rec.Code != http.StatusOK {
				t.Fatalf("%s 克隆失败: code=%d body=%s", m.model, rec.Code, rec.Body.String())
			}
			mu.Lock()
			got := lastPayload
			mu.Unlock()
			for _, forbidden := range []string{"ref_audio", "ref_text", "reference_audio_b64", "reference_text", "lora_id"} {
				if _, exists := got[forbidden]; exists {
					t.Fatalf("%s 严禁发送 %s 字段", m.model, forbidden)
				}
			}
			refs, ok := got["references"].([]any)
			if !ok || len(refs) != 1 {
				t.Fatalf("%s 必须发送单元素 references 数组，实际=%#v", m.model, got["references"])
			}
			entry, _ := refs[0].(map[string]any)
			if entry["audio_path"] != wantURI || entry["text"] != "这是一句中文参考对白" {
				t.Fatalf("%s references 载荷不符: text=%v", m.model, entry["text"])
			}
		})

		t.Run("无文本克隆不带text键-"+m.nodeID, func(t *testing.T) {
			rec := postSpeech(map[string]any{"model": m.model, "input": "你好世界", "voice": "无文本克隆音"})
			// dots.tts-mf 强制要求同时提供参考录音与参考文本（RequiresRefText=true），必须在网关前置拦截返 422
			if m.recipeID == "model-dots-tts-mf" {
				if rec.Code != http.StatusUnprocessableEntity {
					t.Fatalf("%s 缺参考文本应前置返 422，实际 code=%d body=%s", m.model, rec.Code, rec.Body.String())
				}
				if !strings.Contains(rec.Body.String(), "补填参考文本") {
					t.Fatalf("%s 422 提示应明确要求补填参考文本，实际 body=%s", m.model, rec.Body.String())
				}
				return
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("%s 无文本克隆失败: code=%d body=%s", m.model, rec.Code, rec.Body.String())
			}
			mu.Lock()
			got := lastPayload
			mu.Unlock()
			refs, ok := got["references"].([]any)
			if !ok || len(refs) != 1 {
				t.Fatalf("%s 无文本克隆必须发送单元素 references 数组，实际=%#v", m.model, got["references"])
			}
			entry, _ := refs[0].(map[string]any)
			if entry["audio_path"] != wantURI {
				t.Fatalf("%s 无文本克隆 audio_path 不符", m.model)
			}
			if _, hasText := entry["text"]; hasText {
				t.Fatalf("%s 无参考文本时严禁附加 text 字段: text=%v", m.model, entry["text"])
			}
		})
	}

	// 补充验证 qwen3_tts_sglang_omni CustomVoice 检查点同样拒绝 lora_id 返 400
	seedS90Deployment(t, svc, "n-qwen17-sgl", up.URL, "model-qwen3-tts-l4", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"qwen3_tts_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":12}`, `{}`,
		"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", "audio-speech", core.ModeLive)
	beforeHits := upstreamHits.Load()
	for _, body := range []map[string]any{
		{"model": "openbmb/VoxCPM2", "input": "你好", "lora_id": loraID},
		{"model": "openbmb/VoxCPM2", "input": "你好", "voice": "专属训练音色"},
		{"model": "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", "input": "你好", "lora_id": "qwen_lora_1"},
		{"model": "Zyphra/ZONOS3-Mini", "input": "你好", "lora_id": "custom_lora"},
	} {
		rec := postSpeech(body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("向 SGLang Omni 传训练音色/lora_id 应返 400，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "当前高并发 SGLang Omni 引擎暂不支持专属训练音色热加载") {
			t.Fatalf("400 提示文案不符合中文契约: %s", rec.Body.String())
		}
	}
	if upstreamHits.Load() != beforeHits {
		t.Fatalf("被拦截的 SGLang Omni lora_id 请求不得触达上游，多发 %d 次", upstreamHits.Load()-beforeHits)
	}

	// 反向对照：原生单路档 openbmb/VoxCPM2（非 SGLang Omni）仍发送 reference_audio_b64 与 lora_id，不被误判
	natSvc, natRouter, natKey := setupS90GatewayMux(t, core.ModeLive)
	if _, err := natSvc.CreateVoice(ctx, VoiceCreateInput{Name: "原生克隆音", RefText: "原生参考", AudioB64: refB64}); err != nil {
		t.Fatal(err)
	}
	seedS90Deployment(t, natSvc, "n-vox-native", up.URL, "model-voxcpm2", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"voxcpm"}`, `{}`,
		"openbmb/VoxCPM2", "audio-speech", core.ModeLive)
	natRaw, _ := json.Marshal(map[string]any{"model": "openbmb/VoxCPM2", "input": "你好原生", "voice": "原生克隆音"})
	natReq := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewReader(natRaw))
	natReq.Header.Set("Authorization", "Bearer "+natKey)
	natReq.Header.Set("Content-Type", "application/json")
	natRec := httptest.NewRecorder()
	natRouter.ServeHTTP(natRec, natReq)
	if natRec.Code != http.StatusOK {
		t.Fatalf("原生 VoxCPM2 克隆应返 200，实际 %d body=%s", natRec.Code, natRec.Body.String())
	}
	mu.Lock()
	gotNat := lastPayload
	mu.Unlock()
	if gotNat["reference_audio_b64"] != refB64 || gotNat["references"] != nil {
		t.Fatalf("原生 VoxCPM2 不应被误判为 SGLang Omni，期望 reference_audio_b64，实际=%+v", gotNat)
	}
}

// TestS90AudioNativeTrueStreamingVsLongTextSegmented 验证原生字节级真流式与长文本/非流式分句流式：
// 1）SGLang Omni 流式 TTS 与内置 Kokoro 短中文本（<=180 字符）透传 stream=true + stream_format=audio + wav/pcm，边读边刷亚秒级首包；
// 2）超长文本（>180 字符）与整句声码/非流式模型（cosyvoice3 / indextts / chatterbox / omnivoice）保留既有句级切分流式。
func TestS90AudioNativeTrueStreamingVsLongTextSegmented(t *testing.T) {
	chunk2Gate := make(chan struct{})
	var mu sync.Mutex
	var gotPayloads []map[string]any

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		gotPayloads = append(gotPayloads, body)
		mu.Unlock()

		streamFlag, _ := body["stream"].(bool)
		if streamFlag {
			fl, _ := w.(http.Flusher)
			fmtName, _ := body["response_format"].(string)
			if fmtName == "pcm" {
				w.Header().Set("Content-Type", "audio/pcm")
			} else {
				w.Header().Set("Content-Type", "audio/wav")
			}
			w.WriteHeader(http.StatusOK)
			// 先刷第 1 块，阻塞等待门闩后再刷第 2 块，实证网关真正边读边 Flush 而非整包缓冲！
			if fmtName == "pcm" {
				_, _ = w.Write([]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08})
			} else {
				meta := parsedWAVPCM{audioFormat: 1, numChannels: 1, sampleRate: 24000, byteRate: 48000, blockAlign: 2, bitsPerSample: 16}
				_, _ = w.Write(buildWAVHeader(meta, 0xffffffff))
				_, _ = w.Write([]byte{0x11, 0x22, 0x33, 0x44})
			}
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-chunk2Gate:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte{0x55, 0x66, 0x77, 0x88})
			if fl != nil {
				fl.Flush()
			}
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(makeTestPCM16WAV(100))
	}))
	defer up.Close()

	svc, router, apiKey := setupS90GatewayMux(t, core.ModeLive)
	seedS90Deployment(t, svc, "n-vox-stream", up.URL, "model-voxcpm2-l4", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"voxcpm2_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":8}`, `{}`,
		"openbmb/VoxCPM2", "audio-speech", core.ModeLive)
	seedS90Deployment(t, svc, "n-kokoro-stream", up.URL, "model-kokoro-82m", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"kokoro"}`, `{}`,
		"hexgrad/Kokoro-82M", "audio-speech", core.ModeLive)
	seedS90Deployment(t, svc, "n-cosy-seg", up.URL, "model-cosyvoice3-l4", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"cosyvoice3_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":12}`, `{}`,
		"FunAudioLLM/Fun-CosyVoice3-0.5B-2512", "audio-speech", core.ModeLive)

	gwSrv := httptest.NewServer(router)
	defer gwSrv.Close()

	// 1. SGLang Omni VoxCPM2 短文本真流式（chunk2Gate 关闭期间客户端必须立刻读到首块字节！）
	reqBody, _ := json.Marshal(map[string]any{
		"model": "openbmb/VoxCPM2", "input": "真流式亚秒首包测试。", "stream": true,
	})
	req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/audio/speech", bytes.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("真流式请求失败: %v", err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Nexus-Audio-Stream-Mode") != "native" {
		resp.Body.Close()
		t.Fatalf("期望真流式 native 模式，实际 code=%d mode=%q", resp.StatusCode, resp.Header.Get("X-Nexus-Audio-Stream-Mode"))
	}
	// 在上游 chunk2Gate 未放行前，必须能立刻读出第 1 块 48 字节（证明非整包缓冲！）
	firstBuf := make([]byte, 48)
	readDone := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(resp.Body, firstBuf)
		readDone <- err
	}()
	select {
	case err := <-readDone:
		if err != nil {
			resp.Body.Close()
			t.Fatalf("读取真流式首块失败: %v", err)
		}
		if !bytes.Equal(firstBuf[:4], []byte("RIFF")) {
			resp.Body.Close()
			t.Fatalf("真流式 WAV 首块应以 RIFF 开头")
		}
	case <-time.After(2 * time.Second):
		close(chunk2Gate)
		resp.Body.Close()
		t.Fatal("网关阻塞等待整包完成，未能边读边 Flush 实时吐出首块（退化为伪流式）")
	}
	close(chunk2Gate)
	rest, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(rest, []byte{0x55, 0x66, 0x77, 0x88}) {
		t.Fatalf("真流式后续分块字节不符: %x", rest)
	}

	mu.Lock()
	firstPayload := gotPayloads[0]
	mu.Unlock()
	if firstPayload["stream"] != true || firstPayload["stream_format"] != "audio" || firstPayload["response_format"] != "wav" {
		t.Fatalf("真流式透传上游字段不符契约: %#v", firstPayload)
	}

	// 2. 内置 Kokoro 短文本传 response_format=pcm 走原生真流式
	pcmReqBody, _ := json.Marshal(map[string]any{
		"model": "hexgrad/Kokoro-82M", "input": "Kokoro 原生流式测试。", "stream": true, "response_format": "pcm",
	})
	pcmReq, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/audio/speech", bytes.NewReader(pcmReqBody))
	pcmReq.Header.Set("Authorization", "Bearer "+apiKey)
	pcmReq.Header.Set("Content-Type", "application/json")
	pcmResp, err := http.DefaultClient.Do(pcmReq)
	if err != nil {
		t.Fatal(err)
	}
	pcmBytes, _ := io.ReadAll(pcmResp.Body)
	pcmResp.Body.Close()
	if pcmResp.StatusCode != http.StatusOK || pcmResp.Header.Get("X-Nexus-Audio-Stream-Mode") != "native" || len(pcmBytes) != 12 {
		t.Fatalf("Kokoro 原生 PCM 真流式异常: code=%d mode=%q len=%d", pcmResp.StatusCode, pcmResp.Header.Get("X-Nexus-Audio-Stream-Mode"), len(pcmBytes))
	}
	mu.Lock()
	pcmPayload := gotPayloads[len(gotPayloads)-1]
	mu.Unlock()
	if pcmPayload["stream"] != true || pcmPayload["stream_format"] != "audio" || pcmPayload["response_format"] != "pcm" {
		t.Fatalf("Kokoro PCM 真流式上游载荷不符: %#v", pcmPayload)
	}

	// 3. 超长文本（>180 字符）即使发往 SGLang Omni 也回退句级切分流式（segmented）
	mu.Lock()
	gotPayloads = nil
	mu.Unlock()
	longText := strings.Repeat("这是用于验证超长文本自动切分流式播报的完整中文测试句子。", 12)
	longReqBody, _ := json.Marshal(map[string]any{
		"model": "openbmb/VoxCPM2", "input": longText, "stream": true,
	})
	longReq, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/audio/speech", bytes.NewReader(longReqBody))
	longReq.Header.Set("Authorization", "Bearer "+apiKey)
	longReq.Header.Set("Content-Type", "application/json")
	longResp, err := http.DefaultClient.Do(longReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(longResp.Body)
	longResp.Body.Close()
	if longResp.StatusCode != http.StatusOK || longResp.Header.Get("X-Nexus-Audio-Stream-Mode") != "segmented" {
		t.Fatalf("超长文本应回退句级流式 segmented，实际 code=%d mode=%q", longResp.StatusCode, longResp.Header.Get("X-Nexus-Audio-Stream-Mode"))
	}
	mu.Lock()
	if len(gotPayloads) < 2 {
		mu.Unlock()
		t.Fatalf("超长文本应拆分为多句请求上游，实际仅 %d 次", len(gotPayloads))
	}
	if _, hasStream := gotPayloads[0]["stream"]; hasStream {
		mu.Unlock()
		t.Fatalf("句级切分回退分支应剥离单段 stream 标记: %#v", gotPayloads[0])
	}
	mu.Unlock()

	// 4. 整句声码模型 CosyVoice3 短文本依然走句级流式 segmented（绝不发 stream=true）
	mu.Lock()
	gotPayloads = nil
	mu.Unlock()
	cosyReqBody, _ := json.Marshal(map[string]any{
		"model": "FunAudioLLM/Fun-CosyVoice3-0.5B-2512", "input": "整句声码测试。", "stream": true,
	})
	cosyReq, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/audio/speech", bytes.NewReader(cosyReqBody))
	cosyReq.Header.Set("Authorization", "Bearer "+apiKey)
	cosyReq.Header.Set("Content-Type", "application/json")
	cosyResp, err := http.DefaultClient.Do(cosyReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(cosyResp.Body)
	cosyResp.Body.Close()
	if cosyResp.StatusCode != http.StatusOK || cosyResp.Header.Get("X-Nexus-Audio-Stream-Mode") != "segmented" {
		t.Fatalf("CosyVoice3 整句声码模型应走句级流式 segmented，实际 code=%d mode=%q", cosyResp.StatusCode, cosyResp.Header.Get("X-Nexus-Audio-Stream-Mode"))
	}
	mu.Lock()
	if len(gotPayloads) != 1 || gotPayloads[0]["stream"] != nil {
		mu.Unlock()
		t.Fatalf("CosyVoice3 句级流式不应透传 stream=true: %#v", gotPayloads)
	}
	mu.Unlock()
}

// TestS90AudioDynamicMaxNumSeqsAndCoresidentHalfReduction 验证动态并发上限（缺省 4、按 max_num_seqs 扩至 8~16、封顶 16、共卡半折减与 TTS 优先防饿死）。
func TestS90AudioDynamicMaxNumSeqsAndCoresidentHalfReduction(t *testing.T) {
	// 1. 缺省未配置：回退 4 路并发
	sched := newAudioScheduler(0, 0, 16)
	var rels []func()
	for i := 0; i < 4; i++ {
		rel, _, err := sched.acquireWithLimit(context.Background(), "node-default", "tts", 20, 0)
		if err != nil {
			t.Fatalf("缺省第 %d 路应成功拿槽: %v", i+1, err)
		}
		rels = append(rels, rel)
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	_, _, err := sched.acquireWithLimit(shortCtx, "node-default", "tts", 20, 0)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("缺省 4 路占满后第 5 路应排队超时，实际 err=%v", err)
	}
	for _, r := range rels {
		r()
	}

	// 2. SGLang L4 并发档 max_num_seqs=12：单卡放行 12 路不阻塞，第 13 路才排队
	rels = nil
	for i := 0; i < 12; i++ {
		rel, _, err := sched.acquireWithLimit(context.Background(), "node-sglang-12", "tts", 20, 12)
		if err != nil {
			t.Fatalf("max_num_seqs=12 第 %d 路应放行: %v", i+1, err)
		}
		rels = append(rels, rel)
	}
	shortCtx2, cancel2 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	_, _, err = sched.acquireWithLimit(shortCtx2, "node-sglang-12", "tts", 20, 12)
	cancel2()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("12 路占满后第 13 路应排队，实际 err=%v", err)
	}
	for _, r := range rels {
		r()
	}

	// 3. 超大 max_num_seqs=64 受硬上限 16 保护
	if got := resolveAudioTargetMaxConcurrent(RouteTarget{MaxNumSeqs: 64}); got != 16 {
		t.Fatalf("max_num_seqs=64 应受上限 16 保护，实际 %d", got)
	}

	// 4. 共卡（ASR + TTS）按半折减（12 -> 6），且 TTS 首包（priority=20）优先于 ASR（priority=10）抢占空闲槽
	rels = nil
	for i := 0; i < 6; i++ {
		kind := "tts"
		if i == 0 {
			kind = "asr" // 触发同卡 ASR+TTS 共存，上限自动从 12 半折减为 6
		}
		rel, _, err := sched.acquireWithLimit(context.Background(), "node-co-12", kind, 15, 12)
		if err != nil {
			t.Fatalf("共卡第 %d 路应放行: %v", i+1, err)
		}
		rels = append(rels, rel)
	}
	// 第 7 路应进入等待：先排入 1 个低优先级 ASR，再排入 1 个高优先级 TTS 首包，释放 1 槽时 TTS 必须先醒！
	orderCh := make(chan string, 2)
	asrReady := make(chan struct{})
	go func() {
		close(asrReady)
		rel, co, err := sched.acquireWithLimit(context.Background(), "node-co-12", "asr", 10, 0)
		if err == nil && co {
			orderCh <- "asr"
			rel()
		}
	}()
	<-asrReady
	time.Sleep(25 * time.Millisecond)
	go func() {
		rel, co, err := sched.acquireWithLimit(context.Background(), "node-co-12", "tts", 20, 12)
		if err == nil && co {
			orderCh <- "tts"
			rel()
		}
	}()
	time.Sleep(25 * time.Millisecond)
	rels[0]() // 仅释放 1 槽，高优先 TTS 必须先唤醒
	first := <-orderCh
	if first != "tts" {
		t.Fatalf("共卡半折减争用时 TTS 首包必须优先于 ASR 唤醒防饿死，实际先唤醒=%q", first)
	}
	for _, r := range rels[1:] {
		r()
	}

	// 5. 验证 loadActiveDeployments 从 params_json / workflow_json 准确加载 MaxNumSeqs、PipelineKind 与 AudioBackend
	svc, _, _ := setupS90GatewayMux(t, core.ModeLive)
	seedS90Deployment(t, svc, "n-meta", "http://127.0.0.1:8090", "model-qwen3-tts-l4", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"qwen3_tts_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":12}`,
		`{"max_num_seqs":10}`,
		"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", "audio-speech", core.ModeLive)
	targets, err := svc.loadActiveDeployments(context.Background())
	if err != nil || len(targets) != 1 {
		t.Fatalf("加载在线部署失败: len=%d err=%v", len(targets), err)
	}
	if targets[0].PipelineKind != "qwen3_tts_sglang_omni" || targets[0].AudioBackend != "sglang-omni" || targets[0].MaxNumSeqs != 10 {
		t.Fatalf("部署音频运行时元数据解析异常: %+v", targets[0])
	}
}

// TestS90AudioTimeoutFloor300Seconds 验证音频模态（audio / audio-speech / audio-transcriptions）保底 300s 超时且不破坏其他模态。
func TestS90AudioTimeoutFloor300Seconds(t *testing.T) {
	if MinAudioTimeoutSeconds != 300 {
		t.Fatalf("MinAudioTimeoutSeconds 必须为 300，实际 %d", MinAudioTimeoutSeconds)
	}
	for _, mod := range []string{"audio", "audio-speech", "audio-transcriptions", " AUDIO "} {
		if got := EffectiveUpstreamTimeout(60, mod); got != 300*time.Second {
			t.Fatalf("模态 %q 在 60s 配置下应保底 300s，实际 %v", mod, got)
		}
		if got := EffectiveUpstreamTimeout(450, mod); got != 450*time.Second {
			t.Fatalf("模态 %q 在 450s 配置下应保留 450s，实际 %v", mod, got)
		}
	}
	if got := EffectiveUpstreamTimeout(60, "chat"); got != 60*time.Second {
		t.Fatalf("对话模态不应受音频保底影响，实际 %v", got)
	}
	if got := EffectiveUpstreamTimeout(60, "video"); got != 600*time.Second {
		t.Fatalf("视频模态仍保持 600s 保底，实际 %v", got)
	}
	if got := EffectiveUpstreamTimeout(60, "image"); got != 600*time.Second {
		t.Fatalf("图像模态仍保持 600s 保底，实际 %v", got)
	}
	_ = fmt.Sprintf("audio=%ds", MinAudioTimeoutSeconds)
}

// TestS90GatewaySGLangControlsRefTextAndSimulationVideoModeHeader 验证独立验收闭环核心接缝：
// 1）dots.tts-mf 缺参考文本的克隆音色前置返 422 且零上游触达，补填参考文本后放行并组装 references[0].text；
// 2）SGLang Omni 后端（voxcpm2_sglang_omni）传入 steps: 8 被数据面按后端能力矩阵拦截（HTTP 422，零上游触达）；
// 3）qwen3_tts_sglang_omni（CustomVoice）在本地音色库存在同名 "Vivian" 训练音色时，发内置 "Vivian" 正常 200 放行不被同名劫持；
// 4）演练模式（ModeSimulation）下异步视频建单/查单/SSE/取消四接口均带 X-Nexus-Mode: simulation 响应头。
func TestS90GatewaySGLangControlsRefTextAndSimulationVideoModeHeader(t *testing.T) {
	ctx := context.Background()
	var upstreamHits atomic.Int32
	var mu sync.Mutex
	var lastPayload map[string]any

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		lastPayload = body
		mu.Unlock()
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(simulationAudio)
	}))
	defer up.Close()

	svc, router, apiKey := setupS90GatewayMux(t, core.ModeLive)
	refB64 := base64.StdEncoding.EncodeToString(simulationAudio)
	if _, err := svc.CreateVoice(ctx, VoiceCreateInput{Name: "缺文克隆音", RefText: "", AudioB64: refB64}); err != nil {
		t.Fatalf("创建缺文克隆音失败: %v", err)
	}
	if _, err := svc.CreateVoice(ctx, VoiceCreateInput{Name: "齐文克隆音", RefText: "这段参考录音与文字完全一致", AudioB64: refB64}); err != nil {
		t.Fatalf("创建齐文克隆音失败: %v", err)
	}
	// 在本地音色库植入名为 "Vivian" 的历史 qwen3tts 训练音色，模拟与 Qwen3-TTS CustomVoice 内置说话人同名碰撞
	now := core.UTCNowISO()
	if _, err := svc.store.SQL.ExecContext(ctx, `INSERT INTO voice_profiles (
		id, name, name_key, kind, train_model, ref_text, ref_audio, sample_rate, duration_sec, size_bytes, note, created_at, updated_at
	) VALUES (?, 'Vivian', 'vivian', 'lora', 'qwen3tts', '', ?, 0, 0, 0, '', ?, ?)`,
		NewVoiceID(), []byte{}, now, now); err != nil {
		t.Fatalf("植入同名训练音色 Vivian 失败: %v", err)
	}

	seedS90Deployment(t, svc, "n-dots-chk", up.URL, "model-dots-tts-mf", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"dots_tts_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":8}`, `{}`,
		"dots-studio/dots.tts-mf", "audio-speech", core.ModeLive)
	seedS90Deployment(t, svc, "n-vox-chk", up.URL, "model-voxcpm2-l4", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"voxcpm2_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":8}`, `{}`,
		"openbmb/VoxCPM2", "audio-speech", core.ModeLive)
	seedS90Deployment(t, svc, "n-qwen-cv", up.URL, "model-qwen3-tts-l4", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"qwen3_tts_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":12}`, `{}`,
		"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", "audio-speech", core.ModeLive)

	postSpeech := func(body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. dots.tts-mf 缺参考文本 -> 前置 422 且上游 0 次调用
	before := upstreamHits.Load()
	recDotsNoText := postSpeech(map[string]any{"model": "dots-studio/dots.tts-mf", "input": "你好点点", "voice": "缺文克隆音"})
	if recDotsNoText.Code != http.StatusUnprocessableEntity {
		t.Fatalf("dots.tts-mf 缺参考文本克隆应返 422，实际 %d body=%s", recDotsNoText.Code, recDotsNoText.Body.String())
	}
	if !strings.Contains(recDotsNoText.Body.String(), "补填参考文本") {
		t.Fatalf("dots.tts-mf 缺参考文本提示不清晰: %s", recDotsNoText.Body.String())
	}
	if upstreamHits.Load() != before {
		t.Fatalf("dots.tts-mf 缺参考文本前置拦截不应触达上游，多发 %d 次", upstreamHits.Load()-before)
	}
	// 补齐参考文本 -> 200 放行且携带 references[0].text
	recDotsOK := postSpeech(map[string]any{"model": "dots-studio/dots.tts-mf", "input": "你好点点", "voice": "齐文克隆音"})
	if recDotsOK.Code != http.StatusOK {
		t.Fatalf("dots.tts-mf 补齐参考文本应返 200，实际 %d body=%s", recDotsOK.Code, recDotsOK.Body.String())
	}
	mu.Lock()
	refs, _ := lastPayload["references"].([]any)
	mu.Unlock()
	if len(refs) != 1 || refs[0].(map[string]any)["text"] != "这段参考录音与文字完全一致" {
		t.Fatalf("dots.tts-mf 放行载荷 references 异常: %#v", refs)
	}

	// 2. voxcpm2_sglang_omni 带 steps: 8 -> 按 SGLang 后端能力矩阵前置 422 拦截且零上游触达
	beforeSteps := upstreamHits.Load()
	recSteps := postSpeech(map[string]any{"model": "openbmb/VoxCPM2", "input": "你好世界", "steps": 8})
	if recSteps.Code != http.StatusUnprocessableEntity {
		t.Fatalf("SGLang Omni VoxCPM2 传 steps: 8 应被数据面拦截返 422，实际 %d body=%s", recSteps.Code, recSteps.Body.String())
	}
	if !strings.Contains(recSteps.Body.String(), "步数") {
		t.Fatalf("steps 拦截提示应说明不支持推理步数: %s", recSteps.Body.String())
	}
	if upstreamHits.Load() != beforeSteps {
		t.Fatalf("被拦截的 steps 请求不得触达上游，多发 %d 次", upstreamHits.Load()-beforeSteps)
	}

	// 3. qwen3_tts_sglang_omni (CustomVoice) 传内置 "Vivian" -> 不被同名本地训练音色劫持，直接 200 放行
	recVivian := postSpeech(map[string]any{"model": "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", "input": "欢迎来到星穹算力台", "voice": "Vivian"})
	if recVivian.Code != http.StatusOK {
		t.Fatalf("Qwen3-TTS CustomVoice 使用内置音色 Vivian 不应被本地同名训练音色劫持，实际 %d body=%s", recVivian.Code, recVivian.Body.String())
	}
	mu.Lock()
	gotVivianVoice := lastPayload["voice"]
	mu.Unlock()
	if gotVivianVoice != "Vivian" {
		t.Fatalf("内置音色 Vivian 应原样透传给上游，实际 voice=%v", gotVivianVoice)
	}

	// 4. 演练模式（ModeSimulation）异步视频建单 / 查单 / SSE / 取消全部携带 X-Nexus-Mode: simulation
	simSvc, simRouter, simKey := setupS90GatewayMux(t, core.ModeSimulation)
	seedS90Deployment(t, simSvc, "n-sim-vid", "http://127.0.0.1:18200", "model-wan22-t2v-a14b-l4-4step", "video", 1,
		`{"engine":"diffusers-video","pipeline_kind":"comfy_wan22_a14b_4step"}`, `{}`,
		"Comfy-Org/Wan_2.2_ComfyUI_Repackaged", "openai-video", core.ModeSimulation)
	simSrv := httptest.NewServer(simRouter)
	defer simSrv.Close()

	createBody, _ := json.Marshal(map[string]any{"model": "Comfy-Org/Wan_2.2_ComfyUI_Repackaged", "prompt": "演练模式测试视频"})
	createReq, _ := http.NewRequest(http.MethodPost, simSrv.URL+"/v1/videos/jobs", bytes.NewReader(createBody))
	createReq.Header.Set("Authorization", "Bearer "+simKey)
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := http.DefaultClient.Do(createReq)
	if err != nil {
		t.Fatalf("演练模式建单请求失败: %v", err)
	}
	var simSnap VideoJobSnapshot
	_ = json.NewDecoder(createResp.Body).Decode(&simSnap)
	createResp.Body.Close()
	if createResp.StatusCode != http.StatusAccepted || createResp.Header.Get("X-Nexus-Mode") != string(core.ModeSimulation) {
		t.Fatalf("演练模式 POST /v1/videos/jobs 必须返 202 且携带 X-Nexus-Mode=simulation，实际 code=%d mode=%q", createResp.StatusCode, createResp.Header.Get("X-Nexus-Mode"))
	}
	if simSnap.JobID == "" {
		t.Fatalf("演练模式建单缺少 job_id: %+v", simSnap)
	}

	getReq, _ := http.NewRequest(http.MethodGet, simSrv.URL+"/v1/videos/jobs/"+simSnap.JobID, nil)
	getReq.Header.Set("Authorization", "Bearer "+simKey)
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatalf("演练模式查单失败: %v", err)
	}
	_, _ = io.ReadAll(getResp.Body)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || getResp.Header.Get("X-Nexus-Mode") != string(core.ModeSimulation) {
		t.Fatalf("演练模式 GET /v1/videos/jobs/{id} 必须携带 X-Nexus-Mode=simulation，实际 code=%d mode=%q", getResp.StatusCode, getResp.Header.Get("X-Nexus-Mode"))
	}

	sseCtx, sseCancel := context.WithTimeout(ctx, 5*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, simSrv.URL+"/v1/videos/jobs/"+simSnap.JobID+"/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+simKey)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("演练模式 SSE 订阅失败: %v", err)
	}
	_, _ = io.ReadAll(sseResp.Body)
	sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK || sseResp.Header.Get("X-Nexus-Mode") != string(core.ModeSimulation) {
		t.Fatalf("演练模式 GET /v1/videos/jobs/{id}/events 必须携带 X-Nexus-Mode=simulation，实际 code=%d mode=%q", sseResp.StatusCode, sseResp.Header.Get("X-Nexus-Mode"))
	}

	cancelReq, _ := http.NewRequest(http.MethodPost, simSrv.URL+"/v1/videos/jobs/"+simSnap.JobID+"/cancel", nil)
	cancelReq.Header.Set("Authorization", "Bearer "+simKey)
	cancelResp, err := http.DefaultClient.Do(cancelReq)
	if err != nil {
		t.Fatalf("演练模式取消任务失败: %v", err)
	}
	_, _ = io.ReadAll(cancelResp.Body)
	cancelResp.Body.Close()
	if cancelResp.StatusCode != http.StatusOK || cancelResp.Header.Get("X-Nexus-Mode") != string(core.ModeSimulation) {
		t.Fatalf("演练模式 POST /v1/videos/jobs/{id}/cancel 必须携带 X-Nexus-Mode=simulation，实际 code=%d mode=%q", cancelResp.StatusCode, cancelResp.Header.Get("X-Nexus-Mode"))
	}
}

// TestS90ExternalAPIBareReferencesAndCustomRepoHintsOrder 验证终极收尾两项精益网关优化：
// 1）外部 API 直接传 references: [{"audio"|"audio_path":"data:audio/...","text":"..."}] 访问 SGLang Omni 克隆模型时，
//    audio 自动规范映射为 audio_path 并保留 text 透传，严守 RequiresRefText 缺 text 返 422、lora_id 返 400、非克隆检查点返 422、非音频 data URI 返 422，且「我的音色」优先级高于裸传 references；
// 2）routing.go 先解析 PipelineKind/AudioBackend 再判 isManagedSpeechTargetWithWF，使自定义镜像仓库也能精准命中后端能力矩阵（如 dots_tts_sglang_omni 拦截 steps 与缺 text）。
func TestS90ExternalAPIBareReferencesAndCustomRepoHintsOrder(t *testing.T) {
	ctx := context.Background()
	refWAV := makeR29TestWAV(4, 24000)
	refDataURI := "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(refWAV)
	savedWAV := makeR29TestWAV(5, 24000)
	savedDataURI := "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(savedWAV)

	var upstreamHits atomic.Int32
	var mu sync.Mutex
	var lastPayload map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		lastPayload = body
		mu.Unlock()
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(simulationAudio)
	}))
	defer up.Close()

	svc, router, apiKey := setupS90GatewayMux(t, core.ModeLive)
	if _, err := svc.CreateVoice(ctx, VoiceCreateInput{
		Name:     "我的音色优先样本",
		RefText:  "音色库内置参考词",
		AudioB64: base64.StdEncoding.EncodeToString(savedWAV),
	}); err != nil {
		t.Fatalf("创建测试音色失败: %v", err)
	}

	// 覆盖 dots.tts-mf、Qwen3-TTS 0.6B Base、VoxCPM2 L4、CosyVoice3 L4、Qwen3-TTS 1.7B CustomVoice，以及自定义镜像仓名走 dots_tts_sglang_omni
	seedS90Deployment(t, svc, "n-ext-dots", up.URL, "model-dots-tts-mf", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"dots_tts_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":8}`, `{}`,
		"dots-studio/dots.tts-mf", "audio-speech", core.ModeLive)
	seedS90Deployment(t, svc, "n-ext-q06", up.URL, "model-qwen3-tts-06b-l4", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"qwen3_tts_06b_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":12}`, `{}`,
		"Qwen/Qwen3-TTS-12Hz-0.6B-Base", "audio-speech", core.ModeLive)
	seedS90Deployment(t, svc, "n-ext-vox", up.URL, "model-voxcpm2-l4", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"voxcpm2_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":8}`, `{}`,
		"openbmb/VoxCPM2", "audio-speech", core.ModeLive)
	seedS90Deployment(t, svc, "n-ext-cosy", up.URL, "model-cosyvoice3-l4", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"cosyvoice3_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":8}`, `{}`,
		"FunAudioLLM/Fun-CosyVoice3-0.5B-2512", "audio-speech", core.ModeLive)
	seedS90Deployment(t, svc, "n-ext-q17-cv", up.URL, "model-qwen3-tts-l4", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"qwen3_tts_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":8}`, `{}`,
		"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", "audio-speech", core.ModeLive)
	seedS90Deployment(t, svc, "n-ext-mirror", up.URL, "custom-mirror-dots", "audio", 0,
		`{"engine":"tts-server","pipeline_kind":"dots_tts_sglang_omni","audio_backend":"sglang-omni","max_num_seqs":8}`, `{}`,
		"my-org/internal-tts-mirror", "audio-speech", core.ModeLive)

	postSpeech := func(body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 裸传 references[].audio 规范映射为 audio_path 并保留 text 透传（四款 L4 SGLang 克隆旗舰全覆盖）
	for _, model := range []string{
		"dots-studio/dots.tts-mf",
		"Qwen/Qwen3-TTS-12Hz-0.6B-Base",
		"openbmb/VoxCPM2",
		"FunAudioLLM/Fun-CosyVoice3-0.5B-2512",
	} {
		rec := postSpeech(map[string]any{
			"model": model,
			"input": "外部接口裸传参考音频测试",
			"references": []map[string]any{
				{"audio": refDataURI, "text": "标准参考对白"},
			},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 外部裸传 references.audio 应返 200，实际 %d body=%s", model, rec.Code, rec.Body.String())
		}
		mu.Lock()
		got := lastPayload
		mu.Unlock()
		refs, ok := got["references"].([]any)
		if !ok || len(refs) != 1 {
			t.Fatalf("%s 上游未收到单元素 references，实际=%#v", model, got["references"])
		}
		entry, _ := refs[0].(map[string]any)
		if entry["audio_path"] != refDataURI || entry["text"] != "标准参考对白" {
			t.Fatalf("%s audio 未映射为标准 audio_path 或丢失 text: %#v", model, entry)
		}
		if _, leakedAudioKey := entry["audio"]; leakedAudioKey {
			t.Fatalf("%s 映射后不应残留裸 audio 键: %#v", model, entry)
		}
	}

	// 2. dots.tts-mf 裸传 references 缺少 text -> 前置返 422 且零上游调用
	before := upstreamHits.Load()
	recDotsNoText := postSpeech(map[string]any{
		"model":      "dots-studio/dots.tts-mf",
		"input":      "缺参考文本拦截",
		"references": []map[string]any{{"audio": refDataURI}},
	})
	if recDotsNoText.Code != http.StatusUnprocessableEntity || !strings.Contains(recDotsNoText.Body.String(), "参考文本") {
		t.Fatalf("dots.tts-mf 裸传 references 缺 text 应返 422，实际 %d body=%s", recDotsNoText.Code, recDotsNoText.Body.String())
	}
	if upstreamHits.Load() != before {
		t.Fatalf("缺 text 拦截不应触达上游，多发 %d 次", upstreamHits.Load()-before)
	}

	// 3. 裸传 references 携带 lora_id -> 仍前置返 400 且零上游调用
	beforeLora := upstreamHits.Load()
	recLora := postSpeech(map[string]any{
		"model":      "openbmb/VoxCPM2",
		"input":      "禁止热加载训练音色",
		"lora_id":    "bad_lora_1",
		"references": []map[string]any{{"audio": refDataURI}},
	})
	if recLora.Code != http.StatusBadRequest || upstreamHits.Load() != beforeLora {
		t.Fatalf("SGLang Omni 传 lora_id 必须返 400 且零上游调用，实际 code=%d hits=%d", recLora.Code, upstreamHits.Load()-beforeLora)
	}

	// 4. 命中「我的音色」时音色库优先，不被请求体裸传 references 覆盖
	recPrio := postSpeech(map[string]any{
		"model":      "dots-studio/dots.tts-mf",
		"input":      "音色库优先校验",
		"voice":      "我的音色优先样本",
		"references": []map[string]any{{"audio": refDataURI, "text": "应被忽略的外部参考"}},
	})
	if recPrio.Code != http.StatusOK {
		t.Fatalf("命中我的音色时应返 200，实际 %d body=%s", recPrio.Code, recPrio.Body.String())
	}
	mu.Lock()
	prioRefs, _ := lastPayload["references"].([]any)
	mu.Unlock()
	prioEntry, _ := prioRefs[0].(map[string]any)
	if prioEntry["audio_path"] != savedDataURI || prioEntry["text"] != "音色库内置参考词" {
		t.Fatalf("命中我的音色时必须以音色库优先，实际=%#v", prioEntry)
	}

	// 5. 非克隆检查点（CustomVoice）与非音频 data:text/html 均被 422 拦截且零上游触达
	beforeBlock := upstreamHits.Load()
	recCV := postSpeech(map[string]any{
		"model":      "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice",
		"input":      "非克隆模型禁裸传",
		"references": []map[string]any{{"audio": refDataURI}},
	})
	if recCV.Code != http.StatusUnprocessableEntity {
		t.Fatalf("Qwen3-TTS CustomVoice 应拒绝裸传 references 返 422，实际 %d body=%s", recCV.Code, recCV.Body.String())
	}
	recHTML := postSpeech(map[string]any{
		"model":      "openbmb/VoxCPM2",
		"input":      "非法 MIME 拦截",
		"references": []map[string]any{{"audio": "data:text/html;base64,PGh0bWw+"}},
	})
	if recHTML.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非音频 data:text/html 应被拦截返 422，实际 %d body=%s", recHTML.Code, recHTML.Body.String())
	}
	if upstreamHits.Load() != beforeBlock {
		t.Fatalf("被拒请求不得触达上游，多发 %d 次", upstreamHits.Load()-beforeBlock)
	}

	// 6. routing.go 顺序微优化实证：自定义仓库名 my-org/internal-tts-mirror 挂 dots_tts_sglang_omni 时，
	//    loadActiveDeployments 必须识别 builtinAudio=true，并使该镜像仓精准触发 SGLang 能力矩阵拦截（如传 steps: 8 返 422）
	targets, err := svc.loadActiveDeployments(ctx)
	if err != nil {
		t.Fatalf("loadActiveDeployments 失败: %v", err)
	}
	foundMirror := false
	for _, tg := range targets {
		if tg.ModelName == "my-org/internal-tts-mirror" {
			foundMirror = true
			if !tg.builtinAudio || tg.PipelineKind != "dots_tts_sglang_omni" || tg.AudioBackend != "sglang-omni" {
				t.Fatalf("自定义仓库挂 dots_tts_sglang_omni 必须被识别为 builtinAudio=true，实际=%+v", tg)
			}
		}
	}
	if !foundMirror {
		t.Fatal("未查到自定义镜像仓部署 my-org/internal-tts-mirror")
	}
	beforeMirror := upstreamHits.Load()
	recMirrorSteps := postSpeech(map[string]any{
		"model": "my-org/internal-tts-mirror",
		"input": "自定义仓库验证能力矩阵",
		"steps": 8,
	})
	if recMirrorSteps.Code != http.StatusUnprocessableEntity || upstreamHits.Load() != beforeMirror {
		t.Fatalf("自定义镜像仓挂 dots_tts_sglang_omni 传非法 steps 应被前置拦截 422 且零上游调用，实际 code=%d hits=%d body=%s",
			recMirrorSteps.Code, upstreamHits.Load()-beforeMirror, recMirrorSteps.Body.String())
	}
}
