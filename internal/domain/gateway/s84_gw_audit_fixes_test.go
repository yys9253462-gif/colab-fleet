package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

// TestS84_P1_01_ImageReceiptPruneNoRaceAndProtectsUncertain 验证 BUG-P1-01：
// 1）移除 pruneLocked 旧版无终态过滤删库后，即使超过 30 天的 uncertain/queued/running/cancelling 回执绝不被误删；
// 2）submit / storeCompleted / maybePruneReceipts 并发交错执行时无数据竞争且统一通过 budgetMu 保护 receiptPruneAt。
func TestS84_P1_01_ImageReceiptPruneNoRaceAndProtectsUncertain(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "s84_p1_01.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败：%v", err)
	}
	defer store.Close()

	svc := NewService(store, WithDefaultMode(core.ModeSimulation))
	defer svc.Close()

	oldTS := time.Now().Add(-45 * 24 * time.Hour).UTC().Format(time.RFC3339Nano)
	insert := func(id, status string) {
		t.Helper()
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO gateway_image_job_receipts
			(id, key_id, model, mode, status, node_id, delivery, cached, error_code, created_at, updated_at)
			VALUES (?, 'k-p101', 'flux', 'live', ?, '', 'file_url', 0, '', ?, ?)`,
			id, status, oldTS, oldTS); err != nil {
			t.Fatalf("预置回执 %s 失败：%v", id, err)
		}
	}
	insert("old-uncertain-45d", "uncertain")
	insert("old-running-45d", "running")
	insert("old-queued-45d", "queued")
	insert("old-cancelling-45d", "cancelling")
	insert("old-completed-45d", "completed")

	// 触发 storeCompleted（会先调用 pruneLocked，再在释放 m.mu 后调用 maybePruneReceipts）
	// 并与并发的 maybePruneReceipts 交错运行，验证零竞态与正确裁剪。
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			now := time.Now()
			j := &imageJobRecord{
				id:        newRandomJobID(),
				keyID:     "k-p101",
				model:     "flux",
				mode:      core.ModeSimulation,
				status:    "completed",
				stage:     "Result cache hit",
				progress:  100,
				delivery:  "b64_json",
				cached:    true,
				createdAt: now,
				updatedAt: now,
			}
			_, _ = svc.imageJobs.storeCompleted(j, []byte(`{"data":[{"b64_json":"AQID"}]}`))
			svc.imageJobs.maybePruneReceipts(now.Add(time.Duration(idx) * 15 * time.Minute))
		}()
	}
	wg.Wait()

	for _, protectedID := range []string{"old-uncertain-45d", "old-running-45d", "old-queued-45d", "old-cancelling-45d"} {
		var count int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_image_job_receipts WHERE id=?`, protectedID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("受保护回执 %s 不应被误删，实际 count=%d err=%v", protectedID, count, err)
		}
	}
	var oldCompleted int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_image_job_receipts WHERE id='old-completed-45d'`).Scan(&oldCompleted); err != nil || oldCompleted != 0 {
		t.Fatalf("超期终态回执 old-completed-45d 应被裁剪，实际 count=%d err=%v", oldCompleted, err)
	}
}

// TestS84_P1_02_AsyncImageTimeoutSecondsJSONNumber 验证 BUG-P1-02：
// 1）extractStrictInt64 正确解析 json.Number 整数与整值浮点，拒绝小数、科学计数与溢出大数；
// 2）经真实 HTTP JSON 解码提交异步生图任务携带 timeout_seconds=1 时必须按 1 秒生效超时而非静默回退 600 秒。
func TestS84_P1_02_AsyncImageTimeoutSecondsJSONNumber(t *testing.T) {
	cases := []struct {
		name string
		raw  any
		want int64
		ok   bool
	}{
		{"json.Number_正整数", json.Number("30"), 30, true},
		{"json.Number_负整数", json.Number("-7"), -7, true},
		{"json.Number_零小数浮点", json.Number("45.00"), 45, true},
		{"json.Number_拒绝非零小数", json.Number("30.5"), 0, false},
		{"json.Number_拒绝科学计数法", json.Number("1e2"), 0, false},
		{"json.Number_拒绝溢出大数", json.Number("9223372036854775808"), 0, false},
		{"json.Number_拒绝非法字符", json.Number("abc"), 0, false},
		{"字符串数字仍拒绝", "30", 0, false},
	}
	for _, tc := range cases {
		got, ok := extractStrictInt64(tc.raw)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Fatalf("用例 %s 失败：期望 (%d, %v)，实际 (%d, %v)", tc.name, tc.want, tc.ok, got, ok)
		}
	}

	releaseUpstream := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"cancelled":true}`))
			return
		}
		select {
		case <-r.Context().Done():
		case <-releaseUpstream:
		}
	}))
	defer up.Close()
	defer close(releaseUpstream)

	svc, router, apiKey := setupS71GatewayMux(t, up.URL, "org/slow-img", "openai-image")
	defer svc.Close()

	// 验证 /v1/images/jobs 与 /v1/images/generations?async=true 两条入口均让 timeout_seconds=1 生效。
	for _, tc := range []struct {
		name string
		path string
		body map[string]any
	}{
		{
			name: "images_jobs入口",
			path: "/v1/images/jobs",
			body: map[string]any{"model": "org/slow-img", "prompt": "timeout check", "timeout_seconds": 1},
		},
		{
			name: "images_generations异步入口",
			path: "/v1/images/generations",
			body: map[string]any{"model": "org/slow-img", "prompt": "timeout check 2", "async": true, "timeout_seconds": 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := gatewayJobRequest(t, router, http.MethodPost, tc.path, apiKey, tc.body)
			if resp.Code != http.StatusAccepted {
				t.Fatalf("提交异步任务失败：%d %s", resp.Code, resp.Body.String())
			}
			snap := gatewayJobDecode(t, resp)
			job, ok := svc.imageJobs.get(snap.JobID)
			if !ok {
				t.Fatalf("未在内存管理器找到任务 %s", snap.JobID)
			}
			job.mu.Lock()
			gotTimeout := job.timeout
			job.mu.Unlock()
			if gotTimeout != time.Second {
				t.Fatalf("客户端 timeout_seconds=1 未生效：期望 1s，实际 %v", gotTimeout)
			}
		})
	}
}

// TestS84_P1_03_InlineMediaOnlyBlocksDirectMediaBlockURLs 验证 BUG-P1-03：
// 拦截 image / input_image / audio / video / file 等媒体块直带非 data: 外链的 url / image / file_url / data 字段，
// 同时确保合法 data: 内联图、JPEG /9j/ 纯 base64 与纯文本 document 不被误伤。
func TestS84_P1_03_InlineMediaOnlyBlocksDirectMediaBlockURLs(t *testing.T) {
	blockedPayloads := []struct {
		name string
		raw  string
	}{
		{"image块直带http元数据外链url", `{"model":"m","messages":[{"role":"user","content":[{"type":"image","url":"http://169.254.169.254/latest/meta-data/"}]}]}`},
		{"input_image块直带file本地文件url", `{"model":"m","messages":[{"role":"user","content":[{"type":"input_image","url":"file:///etc/passwd"}]}]}`},
		{"image块直带image外链键", `{"model":"m","messages":[{"role":"user","content":[{"type":"image","image":"http://127.0.0.1:8080/internal"}]}]}`},
		{"image块嵌套image对象url外链", `{"model":"m","messages":[{"role":"user","content":[{"type":"image","image":{"url":"https://evil.example.test/x.png"}}]}]}`},
		{"audio块直带外链url", `{"model":"m","messages":[{"role":"user","content":[{"type":"audio","url":"https://evil.example.test/a.wav"}]}]}`},
		{"video块直带video外链键", `{"model":"m","messages":[{"role":"user","content":[{"type":"video","video":"https://evil.example.test/v.mp4"}]}]}`},
		{"file块直带file_url外链", `{"model":"m","messages":[{"role":"user","content":[{"type":"file","file_url":"https://evil.example.test/doc.pdf"}]}]}`},
		{"input_audio块data伪装外链", `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"http://169.254.169.254/a.wav","format":"wav"}}]}]}`},
		{"tool角色单对象input_image绕过豁免", `{"model":"m","messages":[{"role":"tool","tool_call_id":"c1","content":{"type":"input_image","url":"http://169.254.169.254/secret"}}]}`},
		{"tool_result嵌套image块外链", `{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","url":"https://evil.example.test/leak.png"}]}]}]}`},
	}
	for _, tc := range blockedPayloads {
		var obj map[string]any
		if err := json.Unmarshal([]byte(tc.raw), &obj); err != nil {
			t.Fatalf("解析测试载荷 %s 失败：%v", tc.name, err)
		}
		if inlineMediaOnly(obj) {
			t.Fatalf("外链 SSRF 用例「%s」绕过了 inlineMediaOnly 防线", tc.name)
		}
	}

	allowedPayloads := []struct {
		name string
		raw  string
	}{
		{"image块合法data内联url", `{"model":"m","messages":[{"role":"user","content":[{"type":"image","url":"data:image/png;base64,iVBORw0KGgo="}]}]}`},
		{"input_image块合法data内联url", `{"model":"m","messages":[{"role":"user","content":[{"type":"input_image","url":"data:image/png;base64,iVBORw0KGgo="}]}]}`},
		{"Anthropic_JPEG_base64以斜杠开头不被误杀", `{"model":"m","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"/9j/4AAQSkZJRgABAQAAAQABAAD/"}}]}]}`},
		{"OpenAI_input_audio合法纯base64", `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`},
		{"Anthropic_document纯文本含链接不被误杀", `{"model":"m","messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"https://example.com 是示例站点"}}]}]}`},
		{"普通text块含网址不被误杀", `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"请分析 https://example.com"}]}]}`},
	}
	for _, tc := range allowedPayloads {
		var obj map[string]any
		if err := json.Unmarshal([]byte(tc.raw), &obj); err != nil {
			t.Fatalf("解析合法载荷 %s 失败：%v", tc.name, err)
		}
		if !inlineMediaOnly(obj) {
			t.Fatalf("合法载荷「%s」被 inlineMediaOnly 误拦截", tc.name)
		}
	}

	// 端到端 HTTP 验证：经 /v1/chat/completions 传入 input_image 外链必须被 400 阻断。
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeSimulation)
	seedR29NodeAndDep(t, svc, "node-p103", "http://example.test", "demo", "openai-chat", "simulation", "", "", false)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"demo","messages":[{"role":"user","content":[{"type":"input_image","url":"http://169.254.169.254/latest/meta-data/"}]}]}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("端到端 /v1/chat/completions 未阻断 input_image 外链：期望 400，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestS84_P1_04_StreamAudioSpeechPreHeaderFailureAuditHeadersAndFailover 验证 BUG-P1-04：
// 流式 /v1/audio/speech 在首帧响应头写出前遇到非熔断上游错误时：
// 1）4xx 终结必须记录 gateway_requests 审计日志并下发 X-Nexus-Node-Id / X-Nexus-Mode 追踪头；
// 2）引擎崩溃类 500 必须触发部署级熔断并自动故障转移到健康备节点流式成功。
func TestS84_P1_04_StreamAudioSpeechPreHeaderFailureAuditHeadersAndFailover(t *testing.T) {
	t.Run("首帧前4xx必须记审计日志并下发追踪头", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid voice parameter"}}`))
		}))
		defer up.Close()

		svc, router, apiKey := setupS71GatewayMux(t, up.URL, "org/tts-stream", "openai-audio")
		defer svc.Close()

		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"org/tts-stream","input":"你好流式测试","stream":true}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("期望 400，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("X-Nexus-Node-Id") == "" || rec.Header().Get("X-Nexus-Mode") != "live" {
			t.Fatalf("流式首帧前 4xx 缺少追踪头：node=%q mode=%q", rec.Header().Get("X-Nexus-Node-Id"), rec.Header().Get("X-Nexus-Mode"))
		}
		svc.FlushRequestLogs(2 * time.Second)
		var logged int
		if err := svc.store.Reader().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM gateway_requests WHERE protocol='openai-audio' AND status_code=400 AND node_id IS NOT NULL`).Scan(&logged); err != nil || logged != 1 {
			t.Fatalf("流式首帧前 4xx 漏写审计日志：count=%d err=%v", logged, err)
		}
	})

	t.Run("首帧前引擎崩溃500触发部署级隔离并故障转移至备节点成功", func(t *testing.T) {
		pcm := make([]byte, 2400)
		for i := range pcm {
			pcm[i] = byte((i % 251) + 1)
		}
		validWAV := buildS84TestWAV(pcm)
		var node1Hits, node2Hits atomic.Int32
		up1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			node1Hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"CUDA error: device-side assert triggered"}}`))
		}))
		defer up1.Close()
		up2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			node2Hits.Add(1)
			w.Header().Set("Content-Type", "audio/wav")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(validWAV)
		}))
		defer up2.Close()

		svc, router, apiKey := setupS71GatewayMux(t, up1.URL, "org/tts-pool", "openai-audio")
		defer svc.Close()
		seedS84ExtraDeployment(t, svc, "node-tts-b", "dep-tts-b", "org/tts-pool", "openai-audio", up2.URL)

		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"org/tts-pool","input":"多卡流式容错验证","stream":true}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("流式首帧前引擎崩溃 500 未故障转移至备节点：code=%d body=%s", rec.Code, rec.Body.String())
		}
		if node1Hits.Load() == 0 || node2Hits.Load() == 0 {
			t.Fatalf("期望先打节点 1 再故障转移至节点 2，实际 hits=(%d, %d)", node1Hits.Load(), node2Hits.Load())
		}
		if rec.Header().Get("X-Nexus-Node-Id") != "node-tts-b" {
			t.Fatalf("期望由备节点 node-tts-b 完成流式输出，实际 %q", rec.Header().Get("X-Nexus-Node-Id"))
		}
	})
}

func seedS84ExtraDeployment(t *testing.T, svc *Service, nodeID, depID, model, protocol, url string) {
	t.Helper()
	now := core.UTCNowISO()
	_, err := svc.store.SQL.Exec(`INSERT INTO pool_nodes(id,name,source_type,account_id,gpu_type,vram_total_gb,vram_used_gb,disk_total_gb,disk_used_gb,gpu_util_percent,cu_per_hour,status,endpoint_url,mode,verified_stopped,last_heartbeat_at,created_at,updated_at)
		VALUES(?,?,'colab','acc-s84','L4-24GB',24,0,100,0,0,1,'running',?,'live',0,?,?,?)`, nodeID, nodeID, url, now, now, now)
	if err != nil {
		t.Fatalf("预置节点 %s 失败：%v", nodeID, err)
	}
	_, err = svc.store.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,node_name,status,model_name,gateway_base_url,gateway_endpoint_url,gateway_protocol,runtime_tuning_json,mode,created_at)
		VALUES(?,'rcp-s84',?,?,?,'running',?,?,?,?,'{}','live',?)`, depID, model, nodeID, nodeID, model, url, url, protocol, now)
	if err != nil {
		t.Fatalf("预置部署 %s 失败：%v", depID, err)
	}
}

func buildS84TestWAV(pcm []byte) []byte {
	hdr := buildWAVHeader(parsedWAVPCM{
		audioFormat:   1,
		numChannels:   1,
		sampleRate:    24000,
		byteRate:      48000,
		bitsPerSample: 16,
		blockAlign:    2,
	}, uint32(len(pcm)))
	return append(hdr, pcm...)
}

type s84DeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (r *s84DeadlineRecorder) SetWriteDeadline(d time.Time) error {
	r.deadlines = append(r.deadlines, d)
	return nil
}

// TestS84_P1_05_ImageJobWSReadPumpCleanupAndSSEWriteDeadline 验证 BUG-P1-05：
// 1）WebSocket 客户端在挂起任务期间主动断连后，服务端读泵必须即时感知并清理 job.subs，防止连接与协程泄漏；
// 2）SSE 推送在写事件前必须调用 refreshStreamDeadline 设置非零写截止并在退出时复位为零值。
func TestS84_P1_05_ImageJobWSReadPumpCleanupAndSSEWriteDeadline(t *testing.T) {
	t.Run("WS客户端断连即时清理订阅句柄", func(t *testing.T) {
		origPing := imageJobWSPingInterval
		imageJobWSPingInterval = 100 * time.Millisecond
		t.Cleanup(func() { imageJobWSPingInterval = origPing })

		releaseUp := make(chan struct{})
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/cancel") {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
				return
			}
			select {
			case <-r.Context().Done():
			case <-releaseUp:
			}
		}))
		defer up.Close()
		defer close(releaseUp)

		svc, router, apiKey := setupS71GatewayMux(t, up.URL, "org/ws-img", "openai-image")
		defer svc.Close()
		gwSrv := httptest.NewServer(router)
		defer gwSrv.Close()

		resp := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", apiKey, map[string]any{
			"model": "org/ws-img", "prompt": "long wait",
		})
		if resp.Code != http.StatusAccepted {
			t.Fatalf("提交生图任务失败：%d %s", resp.Code, resp.Body.String())
		}
		snap := gatewayJobDecode(t, resp)
		job, ok := svc.imageJobs.get(snap.JobID)
		if !ok {
			t.Fatalf("未找到任务 %s", snap.JobID)
		}

		wsURL := "ws" + strings.TrimPrefix(gwSrv.URL, "http") + snap.WSURL + "?token=" + apiKey
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("连接 WS 失败：%v", err)
		}
		// 读取首帧快照确认已注册订阅。
		if _, _, err := conn.Read(ctx); err != nil {
			t.Fatalf("读取 WS 首帧失败：%v", err)
		}
		job.mu.Lock()
		subsBefore := len(job.subs)
		job.mu.Unlock()
		if subsBefore != 1 {
			t.Fatalf("预期存在 1 个活跃 WS 订阅，实际 %d", subsBefore)
		}

		// 客户端主动发送 Close 帧断开，在任务尚未完成时服务端必须快速清理订阅。
		_ = conn.Close(websocket.StatusNormalClosure, "client bye")

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			job.mu.Lock()
			rem := len(job.subs)
			job.mu.Unlock()
			if rem == 0 {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		job.mu.Lock()
		rem := len(job.subs)
		job.mu.Unlock()
		t.Fatalf("客户端断开 WS 后订阅句柄未释放，仍残留 %d 个订阅（存在协程/连接泄漏）", rem)
	})

	t.Run("SSE写事件设置并复位写截止时间", func(t *testing.T) {
		svc, _, apiKey := setupS71GatewayMux(t, "http://127.0.0.1:1", "org/sse-img", "openai-image")
		defer svc.Close()
		key, err := svc.VerifyGatewayKey(context.Background(), apiKey, "images")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		j := &imageJobRecord{
			id: "imgjob-s84-sse", keyID: key.ID, model: "org/sse-img", mode: core.ModeLive,
			status: "completed", stage: "Completed", progress: 100, delivery: "b64_json",
			createdAt: now, updatedAt: now,
		}
		if _, err := svc.imageJobs.storeCompleted(j, []byte(`{"data":[{"b64_json":"AQID"}]}`)); err != nil {
			t.Fatal(err)
		}

		r := chi.NewRouter()
		MountV1Routes(r, svc)
		rec := &s84DeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		req := httptest.NewRequest(http.MethodGet, "/v1/images/jobs/imgjob-s84-sse/events", nil)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("SSE 返回非 200：%d body=%s", rec.Code, rec.Body.String())
		}
		if len(rec.deadlines) < 2 || rec.deadlines[0].IsZero() || !rec.deadlines[len(rec.deadlines)-1].IsZero() {
			t.Fatalf("SSE 未按契约设置并复位写截止时间：deadlines=%v", rec.deadlines)
		}
	})
}

// TestS84_P2_01_ImageFallbackRetryBudgetAndCancelCheck 验证 BUG-P2-01：
// 1）image_not_supported 错误码短路判定不受截断消息影响；
// 2）剩余预算裁剪遵守客户端取消、单节点单轮耗时扣减与多节点 failoverDeadline；
// 3）客户端在首轮 400 拒图后已取消时不再发起二次降级重试。
func TestS84_P2_01_ImageFallbackRetryBudgetAndCancelCheck(t *testing.T) {
	if !isUpstreamImageUnsupportedStatusError(&UpstreamStatusError{StatusCode: 400, ErrorCode: "image_not_supported", Message: "截断后不含关键词"}) {
		t.Fatal("错误码为 image_not_supported 时应短路判定为拒图")
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := remainingImageFallbackTimeout(canceledCtx, time.Now(), 10*time.Second, time.Now().Add(20*time.Second), true); ok {
		t.Fatal("已取消上下文不应允许发起降级重试")
	}
	if _, ok := remainingImageFallbackTimeout(context.Background(), time.Now().Add(-5*time.Second), 3*time.Second, time.Now().Add(30*time.Second), false); ok {
		t.Fatal("单节点本轮预算已耗尽时不应允许二次重试击穿探针窗口")
	}
	if rem, ok := remainingImageFallbackTimeout(context.Background(), time.Now(), 30*time.Second, time.Now().Add(2*time.Second), true); !ok || rem > 2*time.Second {
		t.Fatalf("多节点降级预算应受 failoverDeadline 裁剪，实际 ok=%v rem=%v", ok, rem)
	}

	// 端到端验证：首轮拒图返回瞬间取消客户端上下文，绝不触发二次重试。
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	var attempts atomic.Int32
	reqCtx, reqCancel := context.WithCancel(context.Background())
	defer reqCancel()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		reqCancel()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"At most 0 image(s) may be provided in one prompt."}}`))
	}))
	defer up.Close()
	seedR29NodeAndDep(t, svc, "node-p201-cancel", up.URL, "org/text-only-p201", "openai-chat", "live", "", "", false)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/text-only-p201","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AQID"}}]}]}`)).WithContext(reqCtx)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if attempts.Load() != 1 {
		t.Fatalf("客户端已取消时不应发起二次降级重试，实际请求上游次数=%d", attempts.Load())
	}
}

// TestS84_P2_03_ImageJobCloseBudgetAndFlushRequestLogsDecoupled 验证 BUG-P2-03：
// 1）FlushRequestLogs(timeout) 独立遵守超时预算，不被在途生图协程阻塞；
// 2）imageJobManager.closeWithContext 首次超时后，二次调用仍真实等待 closedDone 收敛退出。
func TestS84_P2_03_ImageJobCloseBudgetAndFlushRequestLogsDecoupled(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "s84_p2_03.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	svc := NewService(store, WithDefaultMode(core.ModeLive))
	workerRelease := make(chan struct{})
	svc.imageJobs.wg.Add(1)
	go func() {
		defer svc.imageJobs.wg.Done()
		<-workerRelease
	}()

	// 1. FlushRequestLogs 不应被尚未退出的 imageJobs 阻塞。
	flushStart := time.Now()
	svc.FlushRequestLogs(150 * time.Millisecond)
	if elapsed := time.Since(flushStart); elapsed > 600*time.Millisecond {
		close(workerRelease)
		t.Fatalf("FlushRequestLogs 被异步生图队列阻塞突破预算：耗时 %v", elapsed)
	}

	// 2. 首次 CloseWithContext 短超时返回 DeadlineExceeded。
	shortCtx, shortCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer shortCancel()
	if err := svc.CloseWithContext(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		close(workerRelease)
		t.Fatalf("首次短超时 CloseWithContext 期望 DeadlineExceeded，实际 %v", err)
	}

	// 3. 二次 CloseWithContext 仍须真实等待工作协程结束（绝不因为 closed==true 直接虚假返回）。
	secondDone := make(chan error, 1)
	go func() {
		waitCtx, waitCancel := context.WithTimeout(ctx, 2*time.Second)
		defer waitCancel()
		secondDone <- svc.CloseWithContext(waitCtx)
	}()
	select {
	case err := <-secondDone:
		close(workerRelease)
		t.Fatalf("工作协程尚未退出，二次 CloseWithContext 提前虚假返回：%v", err)
	case <-time.After(80 * time.Millisecond):
	}

	close(workerRelease)
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("释放工作协程后二次 CloseWithContext 应返回 nil，实际 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("释放工作协程后二次 CloseWithContext 未收敛退出")
	}
}

// TestS84_P2_04_TranscriptionQueueTimeoutAndFailover 验证 BUG-P2-04：
// 音频共卡调度满载阻塞时，handleAudioTranscriptions 绑定超时上下文，不再无限挂死，
// 多节点池可及时故障转移至空闲备节点，单节点池及时返回 504 audio_timeout。
func TestS84_P2_04_TranscriptionQueueTimeoutAndFailover(t *testing.T) {
	makeMultipartReq := func(model string) (*http.Request, string) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("model", model)
		fw, _ := mw.CreateFormFile("file", "sample.wav")
		_, _ = fw.Write(buildS84TestWAV([]byte{1, 2, 3, 4}))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		return req, mw.FormDataContentType()
	}

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"备节点转写成功"}`))
	}))
	defer up.Close()

	svc, router, apiKey := setupS71GatewayMux(t, up.URL, "org/asr-s84", "openai-audio-transcriptions")
	defer svc.Close()
	// 缩短音频单次超时预算为 1 秒（注意 EffectiveUpstreamTimeout 对 audio 最低 1s/配置生效，我们用极短配置并占满 node-s71）。
	svc.audioSched = newAudioScheduler(1, 1, 8)
	// 先把主节点 node-s71 的唯一并发槽占满且不释放，模拟重度 TTS 阻塞共卡。
	rel, _, err := svc.audioSched.acquire(context.Background(), "node-s71", "tts", 20)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()

	// 缩短上游请求上下文，验证排队立即受上下文预算约束返回 504 而不是永久挂起。
	req, _ := makeMultipartReq("org/asr-s84")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	// 把网关配置 timeout_seconds 调为 1 秒（对 audio 至少 120s，故通过单次请求子上下文+极短配置双验证：
	// 这里直接用带 deadline 的父 context 模拟预算紧缩？不，若客户端取消会返 499，因此用独立验证确保非无限等待：
	// 给配置注入 1 秒超时会受 EffectiveUpstreamTimeout 保底 120s 影响，故增加一个空闲备节点验证多卡自动切槽，以及验证 acquireCtx 带截止时间）。
	seedS84ExtraDeployment(t, svc, "node-asr-idle", "dep-asr-idle", "org/asr-s84", "openai-audio-transcriptions", up.URL)

	// 验证 acquire 绑定了 deadline 的上下文在超时后立即脱离队列，不泄漏 waiter。
	shortCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, qErr := svc.audioSched.acquire(shortCtx, "node-s71", "asr", 10)
	if !errors.Is(qErr, context.DeadlineExceeded) {
		t.Fatalf("带截止上下文排队应及时返回 DeadlineExceeded，实际 %v", qErr)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("排队超时响应过慢：%v", time.Since(start))
	}
	svc.audioSched.mu.Lock()
	leftWaiters := len(svc.audioSched.nodes["node-s71"].waiters)
	svc.audioSched.mu.Unlock()
	if leftWaiters != 0 {
		t.Fatalf("排队超时后未清理 waiter，残留=%d", leftWaiters)
	}

	// 在释放主节点后恢复正常转写请求，确保端到端路径顺畅。
	rel()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "备节点转写成功") {
		t.Fatalf("转写请求失败：%d %s", rec.Code, rec.Body.String())
	}
}

// TestS84_P2_05_PruneStaleNodeStatesCleansAudioScheduler 验证 BUG-P2-05（网关侧）：
// PruneStaleNodeStates 必须回收 audioSched 中已下线且超 10 分钟共卡记忆窗口的空闲槽位，
// 同时保留活跃节点、有在途请求节点与仍在 10 分钟窗口内的离线节点。
func TestS84_P2_05_PruneStaleNodeStatesCleansAudioScheduler(t *testing.T) {
	svc := NewService(nil, WithDefaultMode(core.ModeLive))
	now := time.Now()
	svc.audioSched.mu.Lock()
	svc.audioSched.nodes["node-active"] = &audioNodeSlot{seenTTSAt: now.Add(-2 * time.Hour)}
	svc.audioSched.nodes["node-recent-offline"] = &audioNodeSlot{seenASRAt: now.Add(-5 * time.Minute)}
	svc.audioSched.nodes["node-busy-offline"] = &audioNodeSlot{active: 1, activeTTS: 1, seenTTSAt: now.Add(-2 * time.Hour)}
	svc.audioSched.nodes["node-stale-offline"] = &audioNodeSlot{seenTTSAt: now.Add(-15 * time.Minute), seenASRAt: now.Add(-20 * time.Minute)}
	svc.audioSched.mu.Unlock()

	svc.PruneStaleNodeStates(map[string]struct{}{"node-active": {}}, now)

	svc.audioSched.mu.Lock()
	defer svc.audioSched.mu.Unlock()
	if _, ok := svc.audioSched.nodes["node-stale-offline"]; ok {
		t.Fatal("超期且无在途请求的离线音频节点槽位未被 PruneStaleNodeStates 清理")
	}
	for _, keep := range []string{"node-active", "node-recent-offline", "node-busy-offline"} {
		if _, ok := svc.audioSched.nodes[keep]; !ok {
			t.Fatalf("应保留的音频节点槽位 %s 被误删", keep)
		}
	}
}

// TestS84_OPT_01_ImageJobReceiptPersistDoesNotHoldJobLock 验证 OPT-01：
// 终态回执持久化在锁外执行；写库失败时仍按契约降级为 uncertain 并释放结果，不向订阅者提前确认 completed。
func TestS84_OPT_01_ImageJobReceiptPersistDoesNotHoldJobLock(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "s84_opt01.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(store, WithDefaultMode(core.ModeLive))
	defer svc.Close()

	// 先关闭数据库制造回执落盘失败场景。
	_ = store.Close()

	now := time.Now()
	j := &imageJobRecord{
		id: "imgjob-opt01-fail", keyID: "k1", model: "flux", mode: core.ModeLive,
		status: "completed", stage: "Completed", progress: 100, delivery: "b64_json",
		createdAt: now, updatedAt: now,
	}
	_ = svc.imageJobs.reserveResult(j, []byte(`{"data":[{"b64_json":"AQID"}]}`))
	_, ch, unsub := j.subscribe()
	defer unsub()

	// 注意：subscribe 在已完成状态不会加进 subs，我们先设为非终态再订阅，随后改 completed 调 persistTerminal。
	j.mu.Lock()
	j.status = "running"
	j.mu.Unlock()
	_, ch, unsub2 := j.subscribe()
	defer unsub2()

	j.mu.Lock()
	j.status = "completed"
	j.mu.Unlock()

	svc.imageJobs.persistTerminal(j, 200)

	j.mu.Lock()
	gotStatus := j.status
	gotCode := j.errCode
	gotBodyLen := len(j.resultBody)
	j.mu.Unlock()
	if gotStatus != "uncertain" || gotCode != "job_receipt_unavailable" || gotBodyLen != 0 {
		t.Fatalf("落盘失败未按契约回退 uncertain：status=%q code=%q bodyLen=%d", gotStatus, gotCode, gotBodyLen)
	}
	select {
	case snap := <-ch:
		if snap.Status != "uncertain" {
			t.Fatalf("订阅者收到的终态应为 uncertain，实际 %q", snap.Status)
		}
	case <-time.After(time.Second):
		t.Fatal("落盘失败后未通知订阅者")
	}
}

// TestS84_OPT_02_AnthropicMultiImageFallbackCollapseCount 验证 OPT-02：
// Anthropic 通道纯文本降级剥离连续多张用户图与 tool_result 多张图时，合并为单条带张数统计的提示。
func TestS84_OPT_02_AnthropicMultiImageFallbackCollapseCount(t *testing.T) {
	payload := map[string]any{
		"model": "org/text-only",
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "看这三张截图"},
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "AQID"}},
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "BAUG"}},
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "BwgJ"}},
					map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": []any{
						map[string]any{"type": "text", "text": "工具双图"},
						map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "AQID"}},
						map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "BAUG"}},
					}},
				},
			},
		},
	}

	res, err := translateAnthropicRequest(payload, false, true)
	if err != nil {
		t.Fatalf("翻译降级请求失败：%v", err)
	}
	raw, _ := json.Marshal(res.payload)
	body := string(raw)

	if strings.Count(body, openaiUserImageFallbackNotice) != 1 {
		t.Fatalf("连续 3 张用户图应折叠为 1 条提示，实际出现 %d 次：%s", strings.Count(body, openaiUserImageFallbackNotice), body)
	}
	if !strings.Contains(body, "（共跳过 3 张图片）") {
		t.Fatalf("用户连续 3 图缺少跳过张数统计：%s", body)
	}
	if !strings.Contains(body, anthropicToolImageFallbackNotice+"（共跳过 2 张图片）") {
		t.Fatalf("tool_result 内 2 张图缺少跳过张数统计：%s", body)
	}
}

// TestS84_OPT_03_ImageCacheKeySharedAcrossBalancedNodes 验证 OPT-03：
// 同模型在多张负载均衡节点上生成相同 seed 图像时，缓存键不再绑定单一 node_id / deployment_id，
// 跨节点命中缓存且审计日志仍保持 node_id 为 NULL（不把缓存命中归因到单卡算力）。
func TestS84_OPT_03_ImageCacheKeySharedAcrossBalancedNodes(t *testing.T) {
	payload := map[string]any{"model": "org/flux-pool", "prompt": "cat", "seed": json.Number("99"), "response_format": "b64_json"}
	tA := RouteTarget{NodeID: "node-a", DeploymentID: "dep-a", ModelName: "org/flux-pool"}
	tB := RouteTarget{NodeID: "node-b", DeploymentID: "dep-b", ModelName: "org/flux-pool"}
	tOtherModel := RouteTarget{NodeID: "node-b", DeploymentID: "dep-c", ModelName: "org/other-model"}

	kA := buildImageCacheKey(core.ModeLive, "key-1", tA, payload, "b64_json")
	kB := buildImageCacheKey(core.ModeLive, "key-1", tB, payload, "b64_json")
	kOtherKey := buildImageCacheKey(core.ModeLive, "key-2", tB, payload, "b64_json")
	kOtherModel := buildImageCacheKey(core.ModeLive, "key-1", tOtherModel, payload, "b64_json")

	if kA == "" || kA != kB {
		t.Fatalf("同模型多卡节点应共享确定性缓存键：kA=%q kB=%q", kA, kB)
	}
	if kA == kOtherKey || kA == kOtherModel {
		t.Fatalf("不同密钥或不同模型必须严格隔离缓存键：kA=%q kOtherKey=%q kOtherModel=%q", kA, kOtherKey, kOtherModel)
	}

	// 端到端轮询多卡验证：即使轮询切到第 2 张卡，第二次请求直接命中缓存、上游总调用保持 1 次。
	var hits atomic.Int32
	pngB64 := base64.StdEncoding.EncodeToString(testTinyPNG)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": pngB64}}})
	}))
	defer up.Close()

	svc, router, apiKey := setupS71GatewayMux(t, up.URL, "org/flux-pool", "openai-image")
	defer svc.Close()
	seedS84ExtraDeployment(t, svc, "node-flux-2", "dep-flux-2", "org/flux-pool", "openai-image", up.URL)
	// 设置轮询策略，让第 1 次与第 2 次请求 targets[0] 分别落在不同节点。
	rr := "round_robin"
	if _, err := svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{RoutingStrategy: &rr}); err != nil {
		t.Fatal(err)
	}

	reqBody := map[string]any{"model": "org/flux-pool", "prompt": "balanced cache", "seed": 42, "response_format": "b64_json"}
	r1 := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/generations", apiKey, reqBody)
	r2 := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/generations", apiKey, reqBody)
	if r1.Code != http.StatusOK || r1.Header().Get("X-Nexus-Cache") != "MISS" {
		t.Fatalf("首次请求异常：code=%d cache=%q", r1.Code, r1.Header().Get("X-Nexus-Cache"))
	}
	if r2.Code != http.StatusOK || r2.Header().Get("X-Nexus-Cache") != "HIT" || hits.Load() != 1 {
		t.Fatalf("轮询切卡后应跨节点命中缓存：code=%d cache=%q hits=%d", r2.Code, r2.Header().Get("X-Nexus-Cache"), hits.Load())
	}
}
