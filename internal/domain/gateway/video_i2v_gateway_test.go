// 本文件覆盖阶段二「路 C：网关层图生视频校验、同仓多配方路由消歧、32 MiB/64 MiB 预算与异步快照元数据贯通」全链路回归单测。
package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// makeTestVideoImageDataURI 构造带真实二进制文件头魔数与唯一哨兵字节的内联图片 data URI，便于验证转发与零泄漏。
func makeTestVideoImageDataURI(declaredMIME string, magic []byte, payloadSize int, sentinel string) (string, string) {
	body := make([]byte, max(len(magic)+len(sentinel), payloadSize))
	copy(body, magic)
	if sentinel != "" {
		copy(body[len(magic):], []byte(sentinel))
	}
	b64 := base64.StdEncoding.EncodeToString(body)
	return "data:" + declaredMIME + ";base64," + b64, b64
}

var (
	testPNGMagic  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	testJPEGMagic = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}
	testWebPMagic = []byte{'R', 'I', 'F', 'F', 0x24, 0x00, 0x00, 0x00, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' '}
)

// TestVideoI2VSyncAndAsyncNormalizationAndRewritePassthrough 验证同步与异步接口首尾帧别名归一化、冲突拦截、L2VA 尾帧与改写字段透传。
func TestVideoI2VSyncAndAsyncNormalizationAndRewritePassthrough(t *testing.T) {
	mp4B64 := base64.StdEncoding.EncodeToString(simulationVideo)
	var mu sync.Mutex
	var capturedPayloads []map[string]any

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		mu.Lock()
		capturedPayloads = append(capturedPayloads, req)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"created":             time.Now().Unix(),
			"original_prompt":     req["prompt"],
			"enhanced_prompt":     "integrated_multimodal_description: A golden sailboat gliding across misty waves at dawn.",
			"prompt_rewrite_mode": "builtin_h3_qwen3vl",
			// 刻意模拟上游意外回显客户端参考图，验证异步快照纵深剥离零泄漏。
			"image_url":      req["image_url"],
			"last_image_url": req["last_image_url"],
			"data": []any{
				map[string]any{
					"b64_json":  mp4B64,
					"mime_type": "video/mp4",
					"frames":    124,
					"fps":       24,
				},
			},
		})
	}))
	defer up.Close()

	svc, router, apiKey := setupS90GatewayMux(t, core.ModeLive)
	seedS90Deployment(
		t, svc, "node-h3-i2v", up.URL, "model-minimax-h3", "video", 1,
		`{"engine":"diffusers-video","pipeline_kind":"modular_minimax_h3"}`, `{}`,
		"MiniMaxAI/MiniMax-H3", "openai-video", core.ModeLive,
	)

	firstURI, firstB64 := makeTestVideoImageDataURI("image/jpg", testJPEGMagic, 64, "FIRST_SENTINEL_JPEG_9911")
	firstCanonical := strings.Replace(firstURI, "data:image/jpg;base64,", "data:image/jpeg;base64,", 1)
	lastURI, lastB64 := makeTestVideoImageDataURI("image/webp", testWebPMagic, 64, "LAST_SENTINEL_WEBP_8822")
	secondFirstURI, secondFirstB64 := makeTestVideoImageDataURI("image/png", testPNGMagic, 64, "CONFLICT_PNG_7733")

	postJSON := func(path string, body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 同步接口：传别名 image(image/jpg) + last_image(image/webp) -> 归一化为 image_url(image/jpeg) + last_image_url 且删旧别名，
	//    同时剥离客户端伪造的内部键 nexus_job_id / nexus_timeout_seconds，并透传改写三字段。
	recSync := postJSON("/v1/videos/generations", map[string]any{
		"model":                 "MiniMaxAI/MiniMax-H3",
		"prompt":                "黎明薄雾中的金色帆船",
		"image":                 firstURI,
		"last_image":            lastURI,
		"enhance_prompt":        true,
		"nexus_job_id":          "forged-client-job-id",
		"nexus_timeout_seconds": 99999,
		"Nexus_Job_Id":          "forged-mixed-case-id",
	})
	if recSync.Code != http.StatusOK {
		t.Fatalf("同步首尾帧别名归一化应返 200，实际 %d body=%s", recSync.Code, recSync.Body.String())
	}
	var syncResp map[string]any
	if err := json.Unmarshal(recSync.Body.Bytes(), &syncResp); err != nil {
		t.Fatalf("解析同步响应 JSON 失败: %v", err)
	}
	if syncResp["original_prompt"] != "黎明薄雾中的金色帆船" ||
		syncResp["prompt_rewrite_mode"] != "builtin_h3_qwen3vl" ||
		!strings.Contains(asString(syncResp["enhanced_prompt"]), "integrated_multimodal_description:") {
		t.Fatalf("同步响应未完整保留提示词改写三字段: %+v", syncResp)
	}

	mu.Lock()
	if len(capturedPayloads) != 1 {
		mu.Unlock()
		t.Fatalf("预期上游收到 1 次同步调用，实际 %d", len(capturedPayloads))
	}
	firstCaptured := capturedPayloads[0]
	mu.Unlock()
	if firstCaptured["image_url"] != firstCanonical {
		t.Fatalf("首帧未归一化为规范 image_url（image/jpeg）：got=%v", firstCaptured["image_url"])
	}
	if firstCaptured["last_image_url"] != lastURI {
		t.Fatalf("尾帧未归一化为规范 last_image_url：got=%v", firstCaptured["last_image_url"])
	}
	if _, hasAlias := firstCaptured["image"]; hasAlias {
		t.Fatalf("转发上游载荷仍残留首帧别名 image")
	}
	if _, hasAlias := firstCaptured["last_image"]; hasAlias {
		t.Fatalf("转发上游载荷仍残留尾帧别名 last_image")
	}
	if firstCaptured["enhance_prompt"] != true {
		t.Fatalf("enhance_prompt=true 未透传上游: %v", firstCaptured["enhance_prompt"])
	}
	for k, v := range firstCaptured {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "nexus_job_id" {
			// 同步视频必须先剥离客户端伪造值，再由网关生成受控 24 位十六进制内部作业标识供中断核实使用。
			if k != "nexus_job_id" {
				t.Fatalf("同步视频转发残留大小写变体伪造键 %q: val=%v", k, v)
			}
			gotID, ok := v.(string)
			if !ok || len(gotID) != 24 || gotID == "forged-client-job-id" || gotID == "forged-mixed-case-id" {
				t.Fatalf("同步视频 nexus_job_id 未替换为网关受控 24 位十六进制标识: val=%v", v)
			}
			for _, ch := range gotID {
				if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
					t.Fatalf("同步视频 nexus_job_id 含非法字符: val=%q", gotID)
				}
			}
		}
		if lk == "nexus_timeout_seconds" {
			if k != "nexus_timeout_seconds" {
				t.Fatalf("同步视频转发残留大小写变体超时键 %q: val=%v", k, v)
			}
			if gotSec, ok := v.(float64); !ok || gotSec <= 0 || gotSec == 99999 || gotSec > 3600 {
				t.Fatalf("同步视频 nexus_timeout_seconds 未替换为网关受控预算值: val=%v", v)
			}
		}
	}

	// 2. 同步仅传尾帧（L2VA）且同传相同 image_url/image 去重场景均合法放行。
	recL2VA := postJSON("/v1/videos/generations", map[string]any{
		"model":          "MiniMaxAI/MiniMax-H3",
		"prompt":         "镜头缓缓拉远至海港",
		"last_image_url": lastURI,
		"last_image":     lastURI,
		"enhance_prompt": false,
	})
	if recL2VA.Code != http.StatusOK {
		t.Fatalf("MiniMax-H3 仅传一致尾帧双键应返 200，实际 %d body=%s", recL2VA.Code, recL2VA.Body.String())
	}

	// 3. 首帧/尾帧规范键与别名键同时存在且值不同 -> 返 400 且不泄露原始图片 Base64。
	for _, tc := range []struct {
		name string
		body map[string]any
		b64  string
	}{
		{
			name: "首帧冲突",
			body: map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "测试", "image_url": firstURI, "image": secondFirstURI},
			b64:  secondFirstB64,
		},
		{
			name: "尾帧冲突",
			body: map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "测试", "last_image_url": lastURI, "last_image": secondFirstURI},
			b64:  lastB64,
		},
	} {
		recConflict := postJSON("/v1/videos/generations", tc.body)
		if recConflict.Code != http.StatusBadRequest {
			t.Fatalf("%s 应返 400，实际 %d body=%s", tc.name, recConflict.Code, recConflict.Body.String())
		}
		if strings.Contains(recConflict.Body.String(), tc.b64) || strings.Contains(recConflict.Body.String(), firstB64) {
			t.Fatalf("%s 错误体泄露了原始图片 Base64", tc.name)
		}
		recConflictAsync := postJSON("/v1/videos/jobs", tc.body)
		if recConflictAsync.Code != http.StatusBadRequest {
			t.Fatalf("异步 %s 应返 400，实际 %d body=%s", tc.name, recConflictAsync.Code, recConflictAsync.Body.String())
		}
	}

	// 3b. 验证 POST /v1/videos/generations 带 async:true 走异步分支时同样完成别名归一化并返 202（快照零 Base64）。
	recAsyncViaGen := postJSON("/v1/videos/generations", map[string]any{
		"model":      "MiniMaxAI/MiniMax-H3",
		"prompt":     "经同步端点 async=true 分流的异步任务",
		"async":      true,
		"image":      firstURI,
		"last_image": lastURI,
	})
	if recAsyncViaGen.Code != http.StatusAccepted {
		t.Fatalf("POST /v1/videos/generations?async=true 应返 202，实际 %d body=%s", recAsyncViaGen.Code, recAsyncViaGen.Body.String())
	}
	if strings.Contains(recAsyncViaGen.Body.String(), firstB64) || strings.Contains(recAsyncViaGen.Body.String(), lastB64) {
		t.Fatalf("async=true 分流建单快照泄露原始图片 Base64")
	}

	// 4. 异步 /v1/videos/jobs 完整验证：
	//    建单快照 + SSE 实时流 + GET 轮询快照均保留 original_prompt / enhanced_prompt / prompt_rewrite_mode 且零图片 Base64 泄漏。
	ts := httptest.NewServer(router)
	defer ts.Close()

	createReqBody, _ := json.Marshal(map[string]any{
		"model":      "MiniMaxAI/MiniMax-H3",
		"prompt":     "雨夜霓虹街道慢镜头",
		"image":      firstURI,
		"last_image": lastURI,
	})
	createReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/videos/jobs", bytes.NewReader(createReqBody))
	createReq.Header.Set("Authorization", "Bearer "+apiKey)
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := ts.Client().Do(createReq)
	if err != nil {
		t.Fatalf("提交异步视频任务失败: %v", err)
	}
	createRaw, _ := io.ReadAll(createResp.Body)
	_ = createResp.Body.Close()
	if createResp.StatusCode != http.StatusAccepted {
		t.Fatalf("异步视频建单应返 202，实际 %d body=%s", createResp.StatusCode, string(createRaw))
	}
	if strings.Contains(string(createRaw), firstB64) || strings.Contains(string(createRaw), lastB64) {
		t.Fatalf("建单 202 快照泄露了客户端图片 Base64")
	}
	var createdSnap VideoJobSnapshot
	if err := json.Unmarshal(createRaw, &createdSnap); err != nil || createdSnap.JobID == "" {
		t.Fatalf("解析建单快照失败: err=%v raw=%s", err, string(createRaw))
	}

	// 订阅 SSE 直至完成终态，同时验证每一帧 SSE 零图片 Base64 泄漏且终态帧携带改写三字段。
	sseReq, _ := http.NewRequest(http.MethodGet, ts.URL+createdSnap.EventsURL, nil)
	sseReq.Header.Set("Authorization", "Bearer "+apiKey)
	sseResp, err := ts.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("订阅视频任务 SSE 失败: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE 订阅应返 200，实际 %d", sseResp.StatusCode)
	}
	var finalSSESnap VideoJobSnapshot
	var rawSSEAll strings.Builder
	scanner := bufio.NewScanner(sseResp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		rawSSEAll.WriteString(line)
		rawSSEAll.WriteByte('\n')
		if strings.HasPrefix(line, "data:") {
			payloadStr := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			var snap VideoJobSnapshot
			if err := json.Unmarshal([]byte(payloadStr), &snap); err == nil {
				finalSSESnap = snap
				if videoJobTerminalStatus(snap.Status) {
					break
				}
			}
		}
	}
	if finalSSESnap.Status != "completed" {
		t.Fatalf("SSE 终态应为 completed，实际 %+v", finalSSESnap)
	}
	if finalSSESnap.OriginalPrompt != "雨夜霓虹街道慢镜头" ||
		finalSSESnap.PromptRewriteMode != "builtin_h3_qwen3vl" ||
		!strings.Contains(finalSSESnap.EnhancedPrompt, "integrated_multimodal_description:") {
		t.Fatalf("SSE 终态快照缺少提示词改写三字段: %+v", finalSSESnap)
	}
	if strings.Contains(rawSSEAll.String(), firstB64) || strings.Contains(rawSSEAll.String(), lastB64) || strings.Contains(rawSSEAll.String(), mp4B64) {
		t.Fatalf("SSE 事件流泄露了图片或视频 Base64 原文")
	}

	// 轮询 GET /v1/videos/jobs/{id} 同样验证三字段与零 Base64 泄漏。
	getReq, _ := http.NewRequest(http.MethodGet, ts.URL+createdSnap.StatusURL, nil)
	getReq.Header.Set("Authorization", "Bearer "+apiKey)
	getResp, err := ts.Client().Do(getReq)
	if err != nil {
		t.Fatalf("轮询视频任务状态失败: %v", err)
	}
	getRaw, _ := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("轮询视频任务应返 200，实际 %d", getResp.StatusCode)
	}
	if strings.Contains(string(getRaw), firstB64) || strings.Contains(string(getRaw), lastB64) || strings.Contains(string(getRaw), mp4B64) {
		t.Fatalf("轮询 GET 快照泄露了图片或视频 Base64 原文")
	}
	var polledSnap VideoJobSnapshot
	if err := json.Unmarshal(getRaw, &polledSnap); err != nil {
		t.Fatalf("解析轮询快照失败: %v", err)
	}
	if polledSnap.OriginalPrompt != "雨夜霓虹街道慢镜头" ||
		polledSnap.PromptRewriteMode != "builtin_h3_qwen3vl" ||
		!strings.Contains(polledSnap.EnhancedPrompt, "integrated_multimodal_description:") ||
		!strings.HasPrefix(polledSnap.VideoURL, "/v1/videos/files/") {
		t.Fatalf("轮询快照字段不完整: %+v", polledSnap)
	}
	var resultObj map[string]any
	if err := json.Unmarshal(polledSnap.Result, &resultObj); err != nil {
		t.Fatalf("解析快照 result 失败: %v", err)
	}
	if resultObj["original_prompt"] != "雨夜霓虹街道慢镜头" || resultObj["prompt_rewrite_mode"] != "builtin_h3_qwen3vl" {
		t.Fatalf("快照 result 未保留提示词改写元数据: %+v", resultObj)
	}
	if _, leaked := resultObj["image_url"]; leaked {
		t.Fatalf("快照 result 仍残留上游回显的 image_url 字段")
	}

	// 验证异步转发给上游的载荷也已归一化删除别名。
	mu.Lock()
	lastCaptured := capturedPayloads[len(capturedPayloads)-1]
	mu.Unlock()
	if lastCaptured["image_url"] != firstCanonical || lastCaptured["last_image_url"] != lastURI {
		t.Fatalf("异步任务转发上游未归一化首尾帧: image_url=%v last_image_url=%v", lastCaptured["image_url"], lastCaptured["last_image_url"])
	}
	if _, ok := lastCaptured["image"]; ok {
		t.Fatalf("异步任务转发上游仍残留首帧别名 image")
	}
	if _, ok := lastCaptured["last_image"]; ok {
		t.Fatalf("异步任务转发上游仍残留尾帧别名 last_image")
	}

	// 核查审计日志无任何原始图片 Base64 泄漏。
	logs, err := svc.ListRequests(context.Background(), 50)
	if err != nil {
		t.Fatalf("查询审计流水失败: %v", err)
	}
	for _, lg := range logs {
		if strings.Contains(lg.ErrorMessage, firstB64) || strings.Contains(lg.ErrorMessage, lastB64) || strings.Contains(lg.ErrorMessage, secondFirstB64) {
			t.Fatalf("审计流水泄露了图片 Base64: %+v", lg)
		}
	}
}

// TestVideoI2VSameRepoMultiInstanceRoutingDisambiguation 验证同仓 Comfy-Org/Wan-2.2 同时在线 5B（图生）与 A14B（纯文生）时的精准路由筛选。
func TestVideoI2VSameRepoMultiInstanceRoutingDisambiguation(t *testing.T) {
	mp4B64 := base64.StdEncoding.EncodeToString(simulationVideo)
	var a14bHits, wan5bHits atomic.Int32

	makeUp := func(counter *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			counter.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"created": time.Now().Unix(),
				"data":    []any{map[string]any{"b64_json": mp4B64, "mime_type": "video/mp4"}},
			})
		}))
	}
	upA14B := makeUp(&a14bHits)
	defer upA14B.Close()
	up5B := makeUp(&wan5bHits)
	defer up5B.Close()

	svc, router, apiKey := setupS90GatewayMux(t, core.ModeLive)
	// 先种 5B，再种 A14B（按 created_at DESC 默认让纯文生 A14B 排在最前，强验证 compatibleVideoTargets 筛掉 A14B 并切到 5B）。
	seedS90Deployment(
		t, svc, "node-wan-5b", up5B.URL, "model-wan22-ti2v-5b", "video", 1,
		`{"engine":"diffusers-video","pipeline_kind":"comfy_wan22_5b"}`, `{}`,
		"Comfy-Org/Wan-2.2", "openai-video", core.ModeLive,
	)
	if _, err := svc.store.SQL.Exec(`UPDATE recipe_deployments SET created_at='2026-01-01T00:00:01Z' WHERE node_id='node-wan-5b'`); err != nil {
		t.Fatalf("调整 5B 创建时间失败: %v", err)
	}
	seedS90Deployment(
		t, svc, "node-wan-a14b", upA14B.URL, "model-wan22-t2v-a14b-l4-4step", "video", 1,
		`{"engine":"diffusers-video","pipeline_kind":"comfy_wan22_a14b_4step"}`, `{}`,
		"Comfy-Org/Wan-2.2", "openai-video", core.ModeLive,
	)
	if _, err := svc.store.SQL.Exec(`UPDATE recipe_deployments SET created_at='2026-01-01T00:00:09Z' WHERE node_id='node-wan-a14b'`); err != nil {
		t.Fatalf("调整 A14B 创建时间失败: %v", err)
	}

	firstPNG, _ := makeTestVideoImageDataURI("image/png", testPNGMagic, 48, "WAN5B_FIRST")
	lastPNG, _ := makeTestVideoImageDataURI("image/png", testPNGMagic, 48, "WAN5B_LAST")

	postJSON := func(path string, body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 同步带首帧请求 Comfy-Org/Wan-2.2 -> 必须绕开 A14B 精准命中 node-wan-5b。
	recSync := postJSON("/v1/videos/generations", map[string]any{
		"model":     "Comfy-Org/Wan-2.2",
		"prompt":    "风吹麦浪",
		"image_url": firstPNG,
	})
	if recSync.Code != http.StatusOK {
		t.Fatalf("同仓多实例带首帧同步请求应路由至 5B 并返 200，实际 %d body=%s", recSync.Code, recSync.Body.String())
	}
	if recSync.Header().Get("X-Nexus-Node-Id") != "node-wan-5b" {
		t.Fatalf("带首帧请求应命中 node-wan-5b，实际命中 %q", recSync.Header().Get("X-Nexus-Node-Id"))
	}
	if a14bHits.Load() != 0 || wan5bHits.Load() != 1 {
		t.Fatalf("预期 A14B 0 命中、5B 1 命中，实际 A14B=%d 5B=%d", a14bHits.Load(), wan5bHits.Load())
	}

	// 2. 异步带首帧请求 Comfy-Org/Wan-2.2 -> 建单与后台执行均必须精准命中 node-wan-5b。
	recAsync := postJSON("/v1/videos/jobs", map[string]any{
		"model":  "Comfy-Org/Wan-2.2",
		"prompt": "风吹麦浪异步",
		"image":  firstPNG,
	})
	if recAsync.Code != http.StatusAccepted {
		t.Fatalf("同仓多实例带首帧异步建单应返 202，实际 %d body=%s", recAsync.Code, recAsync.Body.String())
	}
	var snap VideoJobSnapshot
	_ = json.Unmarshal(recAsync.Body.Bytes(), &snap)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		getReq := httptest.NewRequest(http.MethodGet, snap.StatusURL, nil)
		getReq.Header.Set("Authorization", "Bearer "+apiKey)
		getRec := httptest.NewRecorder()
		router.ServeHTTP(getRec, getReq)
		_ = json.Unmarshal(getRec.Body.Bytes(), &snap)
		if videoJobTerminalStatus(snap.Status) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if snap.Status != "completed" || snap.NodeID != "node-wan-5b" {
		t.Fatalf("异步带首帧任务应由 node-wan-5b 完成，实际 status=%s node=%s err=%s", snap.Status, snap.NodeID, snap.Error)
	}
	if a14bHits.Load() != 0 || wan5bHits.Load() != 2 {
		t.Fatalf("异步执行后预期 A14B 0 命中、5B 2 命中，实际 A14B=%d 5B=%d", a14bHits.Load(), wan5bHits.Load())
	}

	// 3. 传尾帧给 Comfy-Org/Wan-2.2（5B 仅支持首帧，A14B 纯文生）-> 同步与异步均必须前置 422 拦截，上游 0 新增命中。
	for _, path := range []string{"/v1/videos/generations", "/v1/videos/jobs"} {
		recLast := postJSON(path, map[string]any{
			"model":          "Comfy-Org/Wan-2.2",
			"prompt":         "尾帧拦截验证",
			"image_url":      firstPNG,
			"last_image_url": lastPNG,
		})
		if recLast.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s 传入 5B/A14B 均不支持的尾帧应返 422，实际 %d body=%s", path, recLast.Code, recLast.Body.String())
		}
		if !strings.Contains(recLast.Body.String(), "video_last_image_unsupported") || !strings.Contains(recLast.Body.String(), "尾帧") {
			t.Fatalf("%s 尾帧 422 响应缺少清晰中文指引或错误码: %s", path, recLast.Body.String())
		}
	}
	if a14bHits.Load() != 0 || wan5bHits.Load() != 2 {
		t.Fatalf("前置 422 拦截后不得触发上游请求，实际 A14B=%d 5B=%d", a14bHits.Load(), wan5bHits.Load())
	}

	// 4. 去除 workflow_json 中的 pipeline_kind，单独验证 RouteTarget.RecipeID 消歧同样能将带首帧请求精准路由至 5B。
	if _, err := svc.store.SQL.Exec(`UPDATE recipes SET workflow_json='{"engine":"diffusers-video"}' WHERE id IN ('model-wan22-ti2v-5b','model-wan22-t2v-a14b-l4-4step')`); err != nil {
		t.Fatalf("清空配方 pipeline_kind 失败: %v", err)
	}
	recRecipeOnly := postJSON("/v1/videos/generations", map[string]any{
		"model":     "Comfy-Org/Wan-2.2",
		"prompt":    "仅凭 RecipeID 消歧测试",
		"image_url": firstPNG,
	})
	if recRecipeOnly.Code != http.StatusOK || recRecipeOnly.Header().Get("X-Nexus-Node-Id") != "node-wan-5b" {
		t.Fatalf("仅凭 RouteTarget.RecipeID 消歧应命中 node-wan-5b 并返 200，实际 code=%d node=%q body=%s",
			recRecipeOnly.Code, recRecipeOnly.Header().Get("X-Nexus-Node-Id"), recRecipeOnly.Body.String())
	}
	if a14bHits.Load() != 0 || wan5bHits.Load() != 3 {
		t.Fatalf("仅凭 RecipeID 消歧后预期 A14B 0 命中、5B 3 命中，实际 A14B=%d 5B=%d", a14bHits.Load(), wan5bHits.Load())
	}
}

// TestVideoI2VModelCapabilityPrecheck422 验证纯文生模型、仅首帧模型与未知自定义模型的 422 前置拦截与透传策略。
func TestVideoI2VModelCapabilityPrecheck422(t *testing.T) {
	mp4B64 := base64.StdEncoding.EncodeToString(simulationVideo)
	var upHits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"created": time.Now().Unix(),
			"data":    []any{map[string]any{"b64_json": mp4B64, "mime_type": "video/mp4"}},
		})
	}))
	defer up.Close()

	svc, router, apiKey := setupS90GatewayMux(t, core.ModeLive)
	// 纯文生内置模型：Wan2.2 T2V A14B
	seedS90Deployment(
		t, svc, "node-t2v-a14b", up.URL, "model-wan22-t2v-a14b", "video", 1,
		`{"engine":"diffusers-video"}`, `{}`,
		"Wan-AI/Wan2.2-T2V-A14B-Diffusers", "openai-video", core.ModeLive,
	)
	// 仅首帧内置模型：LTX-2.5 FP8
	seedS90Deployment(
		t, svc, "node-i2v-ltx25", up.URL, "model-ltx25-diffusers", "video", 1,
		`{"engine":"diffusers-video"}`, `{}`,
		"unsloth/LTX-2.5-FP8", "openai-video", core.ModeLive,
	)
	// 未知自定义视频模型：应放行透传首尾帧
	seedS90Deployment(
		t, svc, "node-custom-vid", up.URL, "custom-video-recipe", "video", 0,
		`{"engine":"diffusers-video"}`, `{}`,
		"custom-org/Private-Video-Model", "openai-video", core.ModeLive,
	)

	firstPNG, firstB64 := makeTestVideoImageDataURI("image/png", testPNGMagic, 48, "PRECHECK_FIRST")
	lastPNG, _ := makeTestVideoImageDataURI("image/png", testPNGMagic, 48, "PRECHECK_LAST")

	postJSON := func(path string, body map[string]any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 纯文生模型传首帧 -> 同步与异步均 422 前置拦截，不打上游且不泄 Base64。
	for _, path := range []string{"/v1/videos/generations", "/v1/videos/jobs"} {
		rec := postJSON(path, map[string]any{
			"model":     "Wan-AI/Wan2.2-T2V-A14B-Diffusers",
			"prompt":    "日落海滩",
			"image_url": firstPNG,
		})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s 纯文生模型传首帧应返 422，实际 %d body=%s", path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "video_image_unsupported") || !strings.Contains(rec.Body.String(), "纯文生视频") {
			t.Fatalf("%s 纯文生模型 422 错误不符合预期: %s", path, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), firstB64) {
			t.Fatalf("%s 错误体泄露图片 Base64", path)
		}
	}
	if upHits.Load() != 0 {
		t.Fatalf("纯文生模型 422 前置拦截后上游命中应为 0，实际 %d", upHits.Load())
	}

	// 2. 仅首帧模型（LTX-2.5）传尾帧 -> 同步与异步均 422 前置拦截。
	for _, path := range []string{"/v1/videos/generations", "/v1/videos/jobs"} {
		rec := postJSON(path, map[string]any{
			"model":          "unsloth/LTX-2.5-FP8",
			"prompt":         "山谷延时",
			"image_url":      firstPNG,
			"last_image_url": lastPNG,
		})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s 仅首帧模型传尾帧应返 422，实际 %d body=%s", path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "video_last_image_unsupported") {
			t.Fatalf("%s 仅首帧模型尾帧拦截错误码应为 video_last_image_unsupported: %s", path, rec.Body.String())
		}
	}
	if upHits.Load() != 0 {
		t.Fatalf("仅首帧模型尾帧 422 拦截后上游命中应为 0，实际 %d", upHits.Load())
	}

	// 3. 仅首帧模型（LTX-2.5）仅传首帧 + 未知自定义模型传首尾帧 -> 均正常放行。
	recLTX := postJSON("/v1/videos/generations", map[string]any{
		"model":     "unsloth/LTX-2.5-FP8",
		"prompt":    "山谷延时",
		"image_url": firstPNG,
	})
	if recLTX.Code != http.StatusOK {
		t.Fatalf("LTX-2.5 传首帧应返 200，实际 %d body=%s", recLTX.Code, recLTX.Body.String())
	}
	recCustom := postJSON("/v1/videos/generations", map[string]any{
		"model":          "custom-org/Private-Video-Model",
		"prompt":         "自定义图生视频",
		"image_url":      firstPNG,
		"last_image_url": lastPNG,
	})
	if recCustom.Code != http.StatusOK {
		t.Fatalf("未知自定义视频模型传首尾帧应透传放行 200，实际 %d body=%s", recCustom.Code, recCustom.Body.String())
	}
	if upHits.Load() != 2 {
		t.Fatalf("预期上游仅放行 2 次合法调用，实际 %d", upHits.Load())
	}
}

// TestVideoI2VSecurityGuardsSSRFMagicSizeAndEnhancePrompt 验证全部安全防线与 enhance_prompt 类型校验。
func TestVideoI2VSecurityGuardsSSRFMagicSizeAndEnhancePrompt(t *testing.T) {
	var upHits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(simulationVideo) + `","mime_type":"video/mp4"}]}`))
	}))
	defer up.Close()

	svc, router, apiKey := setupS90GatewayMux(t, core.ModeLive)
	seedS90Deployment(
		t, svc, "node-sec-h3", up.URL, "model-minimax-h3", "video", 1,
		`{"engine":"diffusers-video","pipeline_kind":"modular_minimax_h3"}`, `{}`,
		"MiniMaxAI/MiniMax-H3", "openai-video", core.ModeLive,
	)

	// 构造各类恶意与越界载荷
	svgDataURI := "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
	gifDataURI := "data:image/gif;base64," + base64.StdEncoding.EncodeToString([]byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"))
	htmlDataURI := "data:text/html;base64," + base64.StdEncoding.EncodeToString([]byte("<html><body>xss</body></html>"))
	pngClaimedAsSVG := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(`<svg onload="alert(1)"></svg>`))
	pngClaimedAsXML := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(`<?xml version="1.0"?><root/>`))
	pngPolyglotScript := "data:image/png;base64," + base64.StdEncoding.EncodeToString(append(append([]byte{}, testPNGMagic...), []byte("<script>alert(1)</script>")...))
	pngWithJPEGBytes, _ := makeTestVideoImageDataURI("image/png", testJPEGMagic, 64, "FAKE_PNG_IS_JPEG")
	invalidB64 := "data:image/png;base64,!!!not-valid-base64!!!"

	// 超 10 MiB 解码上限（10 MiB + 64 字节，Base64 约 13.33 MiB <= 14 MiB，精准触发 10 MiB 解码校验）
	over10MiBURI, over10MiBB64 := makeTestVideoImageDataURI("image/png", testPNGMagic, 10*1024*1024+64, "OVER10M_SENTINEL")
	// 超 14 MiB Base64 上限（约 14 MiB + 128 KiB Base64，整包仍 <= 32 MiB，精准触发 14 MiB Base64 快速熔断）
	over14MiBB64URI := "data:image/png;base64," + strings.Repeat("A", 14*1024*1024+128*1024)

	blockedCases := []struct {
		name      string
		payload   map[string]any
		wantCodes []int
		errCode   string
	}{
		{"SSRF_image_url_http", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "image_url": "http://169.254.169.254/latest/meta-data/"}, []int{400, 422}, ""},
		{"SSRF_image_https", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "image": "https://evil.example.test/a.png"}, []int{400, 422}, ""},
		{"SSRF_last_image_url_file", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "last_image_url": "file:///etc/passwd"}, []int{400, 422}, ""},
		{"SSRF_last_image_local_path", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "last_image": "/etc/shadow"}, []int{400, 422}, ""},
		{"XSS_svg_mime", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "image_url": svgDataURI}, []int{422}, "invalid_video_image"},
		{"不支持_gif_mime", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "image_url": gifDataURI}, []int{422}, "invalid_video_image"},
		{"XSS_html_mime", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "last_image_url": htmlDataURI}, []int{422}, "invalid_video_image"},
		{"伪造魔数_svg冒充png", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "image_url": pngClaimedAsSVG}, []int{422}, "invalid_video_image"},
		{"伪造魔数_xml冒充png", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "image_url": pngClaimedAsXML}, []int{422}, "invalid_video_image"},
		{"多态伪装_png魔数加script", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "image_url": pngPolyglotScript}, []int{422}, "invalid_video_image"},
		{"魔数不匹配_jpeg冒充png", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "image_url": pngWithJPEGBytes}, []int{422}, "invalid_video_image"},
		{"非法Base64编码", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "image_url": invalidB64}, []int{422}, "invalid_video_image"},
		{"解码字节超10MiB", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "image_url": over10MiBURI}, []int{422}, "invalid_video_image"},
		{"Base64载荷超14MiB", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "image_url": over14MiBB64URI}, []int{422}, "invalid_video_image"},
		{"enhance_prompt字符串非法类型", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "enhance_prompt": "true"}, []int{422}, "invalid_enhance_prompt"},
		{"enhance_prompt数字非法类型", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "enhance_prompt": 1}, []int{422}, "invalid_enhance_prompt"},
		{"enhance_prompt对象非法类型", map[string]any{"model": "MiniMaxAI/MiniMax-H3", "prompt": "p", "enhance_prompt": map[string]any{"on": true}}, []int{422}, "invalid_enhance_prompt"},
	}

	for _, path := range []string{"/v1/videos/generations", "/v1/videos/jobs"} {
		for _, tc := range blockedCases {
			t.Run(path+"_"+tc.name, func(t *testing.T) {
				raw, _ := json.Marshal(tc.payload)
				req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
				req.Header.Set("Authorization", "Bearer "+apiKey)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)

				matchedStatus := false
				for _, want := range tc.wantCodes {
					if rec.Code == want {
						matchedStatus = true
						break
					}
				}
				if !matchedStatus {
					t.Fatalf("用例 %s 期望状态码 %v，实际 %d body=%s", tc.name, tc.wantCodes, rec.Code, rec.Body.String())
				}
				if tc.errCode != "" && !strings.Contains(rec.Body.String(), tc.errCode) {
					t.Fatalf("用例 %s 期望错误码 %q，实际 body=%s", tc.name, tc.errCode, rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), over10MiBB64[:64]) {
					t.Fatalf("用例 %s 错误响应泄露了图片 Base64 原文", tc.name)
				}
			})
		}
	}
	if upHits.Load() != 0 {
		t.Fatalf("全部非法安全用例均应在网关侧拦断，上游实际命中 %d 次", upHits.Load())
	}

	// 直接单测 inlineMediaOnly 对 last_image_url 与顶层 image/last_image 外链的纵深拦截。
	for _, bad := range []map[string]any{
		{"model": "m", "last_image_url": "http://127.0.0.1/a.png"},
		{"model": "m", "image": "https://evil.example/a.png"},
		{"model": "m", "last_image": "file:///etc/passwd"},
	} {
		if inlineMediaOnly(bad) {
			t.Fatalf("inlineMediaOnly 未能拦截顶层视频外链字段: %+v", bad)
		}
	}
}

// TestVideoI2VBodyLimit32MiBQueueBudget64MiBAndNonVideo4MiB 验证视频 32 MiB 请求体、64 MiB 异步排队预算及非视频 4 MiB 守卫不回归。
func TestVideoI2VBodyLimit32MiBQueueBudget64MiBAndNonVideo4MiB(t *testing.T) {
	svc, router, apiKey := setupS90GatewayMux(t, core.ModeSimulation)
	seedS90Deployment(
		t, svc, "node-budget-h3", "http://127.0.0.1:18101", "model-minimax-h3", "video", 1,
		`{"engine":"diffusers-video","pipeline_kind":"modular_minimax_h3"}`, `{}`,
		"MiniMaxAI/MiniMax-H3", "openai-video", core.ModeSimulation,
	)

	// 1. 构造双帧高清内联参考图（每张解码 6.5 MiB <= 10 MiB，Base64 约 8.67 MiB，总 JSON 约 17.4 MiB > 原 16 MiB 排队上限且 <= 32 MiB）。
	firstLarge, _ := makeTestVideoImageDataURI("image/png", testPNGMagic, 6500*1024, "BIG_FIRST")
	lastLarge, _ := makeTestVideoImageDataURI("image/jpeg", testJPEGMagic, 6500*1024, "BIG_LAST")
	dualFrameBody, err := json.Marshal(map[string]any{
		"model":          "MiniMaxAI/MiniMax-H3",
		"prompt":         "双帧高清大图异步入队测试",
		"image_url":      firstLarge,
		"last_image_url": lastLarge,
	})
	if err != nil {
		t.Fatalf("序列化双帧大图失败: %v", err)
	}
	if len(dualFrameBody) <= 16*1024*1024 || len(dualFrameBody) > 32*1024*1024 {
		t.Fatalf("双帧测试包体积应在 (16 MiB, 32 MiB]，实际 %d 字节", len(dualFrameBody))
	}

	// 同步接口放行 >16 MiB 且 <=32 MiB 双帧包。
	reqSync := httptest.NewRequest(http.MethodPost, "/v1/videos/generations", bytes.NewReader(dualFrameBody))
	reqSync.Header.Set("Authorization", "Bearer "+apiKey)
	reqSync.Header.Set("Content-Type", "application/json")
	recSync := httptest.NewRecorder()
	router.ServeHTTP(recSync, reqSync)
	if recSync.Code != http.StatusOK {
		t.Fatalf("同步视频接口应放行 17.4 MiB 双帧合法包，实际 %d body=%s", recSync.Code, recSync.Body.String())
	}

	// 异步接口放行 17.4 MiB 双帧包（证明 defaultVideoQueuedBytes 已提升至 64 MiB，不再在 16 MiB 误报 429）。
	reqAsync := httptest.NewRequest(http.MethodPost, "/v1/videos/jobs", bytes.NewReader(dualFrameBody))
	reqAsync.Header.Set("Authorization", "Bearer "+apiKey)
	reqAsync.Header.Set("Content-Type", "application/json")
	recAsync := httptest.NewRecorder()
	router.ServeHTTP(recAsync, reqAsync)
	if recAsync.Code != http.StatusAccepted {
		t.Fatalf("异步视频接口应放行 17.4 MiB 双帧包（64 MiB 队列预算），实际 %d body=%s", recAsync.Code, recAsync.Body.String())
	}

	// 2. 视频接口 >32 MiB 返回 413。
	over32 := []byte(`{"model":"MiniMaxAI/MiniMax-H3","pad":"` + strings.Repeat("x", 32*1024*1024+64*1024) + `"}`)
	for _, path := range []string{"/v1/videos/generations", "/v1/videos/jobs"} {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(over32))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("%s 超 32 MiB 应返 413，实际 %d body=%s", path, rec.Code, rec.Body.String())
		}
	}

	// 3. 非视频接口严守 4 MiB 返回 413，绝不回归放宽。
	over4 := []byte(`{"model":"demo","pad":"` + strings.Repeat("y", 4*1024*1024+64*1024) + `"}`)
	for _, path := range []string{"/v1/chat/completions", "/v1/images/generations", "/v1/audio/speech"} {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(over4))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("非视频接口 %s 超 4 MiB 必须保持 413，实际 %d body=%s", path, rec.Code, rec.Body.String())
		}
	}
}
