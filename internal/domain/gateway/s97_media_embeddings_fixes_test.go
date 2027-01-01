package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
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

// 合法 1x1 JPEG 与 WebP 最小合成字节，供多栅格格式测试使用。
var (
	s97TinyJPEG = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0xff, 0xd9}
	s97TinyWebP = []byte{'R', 'I', 'F', 'F', 0x1a, 0x00, 0x00, 0x00, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' ', 0x0e, 0x00, 0x00, 0x00, 0x30, 0x01, 0x00, 0x9d, 0x01, 0x2a, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00}
)

type s97TestEnv struct {
	store      *db.Store
	authSvc    *auth.Service
	svc        *Service
	router     chi.Router
	adminToken string
	apiKey     string
	keyID      string
}

func newS97TestEnv(t *testing.T, mode core.RuntimeMode, opts ...Option) *s97TestEnv {
	t.Helper()
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "s97_gw.db"), "")
	if err != nil {
		t.Fatalf("打开测试数据库失败：%v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	authSvc := auth.NewService(store, 24)
	adminTok, _, err := authSvc.SetupAdmin(ctx, "FAKE-S97-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化测试管理员失败：%v", err)
	}

	allOpts := append([]Option{WithDefaultMode(mode)}, opts...)
	svc := NewService(store, allOpts...)
	t.Cleanup(func() {
		svc.Close()
		svc.FlushRequestLogs(2 * time.Second)
	})

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("S97 网关回归契约", "test"))
	RegisterRoutes(api, svc, authSvc)
	MountV1Routes(r, svc)

	created, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
		Name:         "s97-full-key",
		Scopes:       []string{"chat", "embeddings", "images", "videos", "audio"},
		RateLimitRPM: 1000,
	})
	if err != nil {
		t.Fatalf("创建测试网关密钥失败：%v", err)
	}
	return &s97TestEnv{
		store:      store,
		authSvc:    authSvc,
		svc:        svc,
		router:     r,
		adminToken: adminTok,
		apiKey:     created.RawKey,
		keyID:      created.Key.ID,
	}
}

func (e *s97TestEnv) seedNodeAndDep(t *testing.T, nodeID, endpointURL, modelName, protocol, mode, createdAt string) {
	t.Helper()
	if createdAt == "" {
		createdAt = core.UTCNowISO()
	}
	accID := "acc-" + nodeID
	if _, err := e.store.SQL.Exec(`INSERT OR REPLACE INTO accounts (
		id, alias, email, tier, role, status, cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at
	) VALUES (?, ?, ?, 'pro_plus', 'compute', 'active', 100, 100, 1.0, ?, ?)`,
		accID, "测试号-"+nodeID, nodeID+"@example.invalid", createdAt, createdAt); err != nil {
		t.Fatalf("写入测试账号失败：%v", err)
	}
	if _, err := e.store.SQL.Exec(`INSERT OR REPLACE INTO pool_nodes (
		id, name, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb,
		disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
		endpoint_url, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
	) VALUES (?, ?, 'colab', ?, 'L4-24GB', 24, 4, 195, 20, 10, 1.0, 'running', ?, ?, 0, ?, ?, ?)`,
		nodeID, "节点-"+nodeID, accID, endpointURL, mode, createdAt, createdAt, createdAt); err != nil {
		t.Fatalf("写入测试节点失败：%v", err)
	}
	if _, err := e.store.SQL.Exec(`INSERT OR REPLACE INTO recipe_deployments (
		id, recipe_id, recipe_name, node_id, node_name, status,
		model_name, gateway_base_url, gateway_endpoint_url, gateway_protocol,
		runtime_tuning_json, mode, created_at
	) VALUES (?, 'rcp-s97', ?, ?, ?, 'running', ?, ?, ?, ?, '{}', ?, ?)`,
		"dep-"+nodeID+"-"+protocol, modelName, nodeID, "节点-"+nodeID, modelName, endpointURL, endpointURL, protocol, mode, createdAt); err != nil {
		t.Fatalf("写入测试部署失败：%v", err)
	}
}

func (e *s97TestEnv) postJSON(t *testing.T, path, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	if key == "" {
		key = e.apiKey
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func (e *s97TestEnv) getReq(t *testing.T, path, bearer string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

// TestS97MediaIssue109_VideoQueuedShutdownLogs499 验证议题 #109：
// 1）网关正常停机取消 N 个已接受但仍在排队的视频任务时，pending 与内存字节归零，且为每个排队任务恰好落账 1 条 499（gateway_shutdown、node_id 为空）；
// 2）正在运行的任务仍由工作协程终态记账，已完成任务不追加第二条终态；
// 3）重复关闭、显式取消与停机并发时严格幂等（不重复记账）；
// 4）异步批写队列（WithAsyncRequestLog）下无锁竞争/阻塞并能正确刷盘；写库失败时明确统计 DroppedRequestLogs。
func TestS97MediaIssue109_VideoQueuedShutdownLogs499(t *testing.T) {
	t.Run("关机取消N个排队任务恰记N条499_在途任务不重复记账", func(t *testing.T) {
		headStarted := make(chan struct{})
		var startedOnce sync.Once
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/cancel") {
				id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/videos/jobs/"), "/cancel")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"job_id": id, "status": "cancelled", "stopped": true})
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			startedOnce.Do(func() { close(headStarted) })
			<-r.Context().Done()
		}))
		defer up.Close()

		env := newS97TestEnv(t, core.ModeLive)
		env.svc.videoJobs.maxWorkers = 1
		env.seedNodeAndDep(t, "node-vid-109", up.URL, "org/video-gen", "openai-video", "live", "")

		submitJob := func(prompt string) VideoJobSnapshot {
			t.Helper()
			rec := env.postJSON(t, "/v1/videos/jobs", "", `{"model":"video-gen","prompt":"`+prompt+`"}`)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("提交异步视频任务失败：code=%d body=%s", rec.Code, rec.Body.String())
			}
			var snap VideoJobSnapshot
			if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
				t.Fatalf("解析任务快照失败：%v", err)
			}
			return snap
		}

		// 1 个占位运行任务 + 3 个排队任务
		head := submitJob("head-running")
		select {
		case <-headStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("首个视频任务未进入上游执行")
		}
		q1 := submitJob("queued-1")
		q2 := submitJob("queued-2")
		q3 := submitJob("queued-3")

		env.svc.videoJobs.mu.Lock()
		pendingBefore := len(env.svc.videoJobs.pending)
		queuedBytesBefore := env.svc.videoJobs.queuedBytes
		env.svc.videoJobs.mu.Unlock()
		if pendingBefore != 3 || queuedBytesBefore <= 0 {
			t.Fatalf("关闭前队列状态异常：pending=%d queuedBytes=%d", pendingBefore, queuedBytesBefore)
		}

		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := env.svc.CloseWithContext(closeCtx); err != nil {
			t.Fatalf("CloseWithContext 返回错误：%v", err)
		}
		// 重复关闭必须幂等，不得追加日志
		if err := env.svc.CloseWithContext(closeCtx); err != nil {
			t.Fatalf("二次 CloseWithContext 返回错误：%v", err)
		}

		env.svc.videoJobs.mu.Lock()
		pendingAfter := len(env.svc.videoJobs.pending)
		queuedBytesAfter := env.svc.videoJobs.queuedBytes
		env.svc.videoJobs.mu.Unlock()
		if pendingAfter != 0 || queuedBytesAfter != 0 {
			t.Fatalf("关闭后待队与字节未归零：pending=%d queuedBytes=%d", pendingAfter, queuedBytesAfter)
		}

		for _, q := range []VideoJobSnapshot{q1, q2, q3} {
			rec := env.getReq(t, q.StatusURL, env.apiKey)
			if rec.Code != http.StatusOK {
				t.Fatalf("查询排队任务 %s 快照失败：%d", q.JobID, rec.Code)
			}
			var snap VideoJobSnapshot
			_ = json.Unmarshal(rec.Body.Bytes(), &snap)
			if snap.Status != "cancelled" || snap.ErrorCode != "gateway_shutdown" || snap.QueuePosition != 0 {
				t.Fatalf("排队任务终态异常：%+v", snap)
			}
		}

		// 检查数据库日志：3 条未派发排队取消（node_id 为空、model 为规范全名 org/video-gen、error_message=gateway_shutdown），
		// 加上 1 条已派发在途任务（node_id='node-vid-109'），总计恰好 4 条 499。
		var shutdownQueuedCnt, dispatchedCnt, total499Cnt int
		if err := env.store.Reader().QueryRow(`
			SELECT COUNT(*) FROM gateway_requests
			WHERE protocol='openai-video' AND status_code=499 AND error_message='gateway_shutdown'
			  AND COALESCE(node_id, '') = '' AND model='org/video-gen'`).Scan(&shutdownQueuedCnt); err != nil {
			t.Fatal(err)
		}
		if err := env.store.Reader().QueryRow(`
			SELECT COUNT(*) FROM gateway_requests
			WHERE protocol='openai-video' AND status_code=499 AND node_id='node-vid-109'`).Scan(&dispatchedCnt); err != nil {
			t.Fatal(err)
		}
		if err := env.store.Reader().QueryRow(`
			SELECT COUNT(*) FROM gateway_requests WHERE protocol='openai-video' AND status_code=499`).Scan(&total499Cnt); err != nil {
			t.Fatal(err)
		}
		if shutdownQueuedCnt != 3 || dispatchedCnt != 1 || total499Cnt != 4 {
			t.Fatalf("499 计量日志条数异常：shutdownQueued=%d(期望3) dispatched=%d(期望1) total499=%d(期望4) head=%s",
				shutdownQueuedCnt, dispatchedCnt, total499Cnt, head.JobID)
		}
	})

	t.Run("并发显式取消与关机_已完成任务_严格幂等且异步队列可刷盘", func(t *testing.T) {
		headStarted := make(chan struct{})
		var startedOnce sync.Once
		var hitNum atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/cancel") {
				id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/videos/jobs/"), "/cancel")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"job_id": id, "status": "cancelled", "stopped": true})
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			if hitNum.Add(1) == 1 {
				// 第 1 个任务快速完成（用于验证已完成任务关机时不追加 499）
				w.Header().Set("Content-Type", "video/mp4")
				_, _ = w.Write(simulationVideo)
				return
			}
			startedOnce.Do(func() { close(headStarted) })
			<-r.Context().Done()
		}))
		defer up.Close()

		env := newS97TestEnv(t, core.ModeLive, WithAsyncRequestLog())
		env.svc.videoJobs.maxWorkers = 1
		env.seedNodeAndDep(t, "node-vid-race", up.URL, "org/video-race", "openai-video", "live", "")

		submit := func(prompt string) VideoJobSnapshot {
			rec := env.postJSON(t, "/v1/videos/jobs", "", `{"model":"org/video-race","prompt":"`+prompt+`"}`)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("提交失败：%d %s", rec.Code, rec.Body.String())
			}
			var s VideoJobSnapshot
			_ = json.Unmarshal(rec.Body.Bytes(), &s)
			return s
		}

		// 1. 先让一个任务完整结束（200）
		doneJob := submit("fast-done")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			rec := env.getReq(t, doneJob.StatusURL, env.apiKey)
			var s VideoJobSnapshot
			_ = json.Unmarshal(rec.Body.Bytes(), &s)
			if s.Status == "completed" {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}

		// 2. 启动一个长耗时运行任务，再压入 2 个排队任务（其中 1 个先显式取消，1 个与关闭并发竞争）
		_ = submit("hold-running")
		select {
		case <-headStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("长耗时视频任务未进入上游")
		}
		preCanceled := submit("explicit-cancel")
		racedJob := submit("race-cancel-vs-close")

		cancelRec := env.postJSON(t, preCanceled.CancelURL, "", `{}`)
		if cancelRec.Code != http.StatusOK {
			t.Fatalf("显式取消失败：%d %s", cancelRec.Code, cancelRec.Body.String())
		}
		// 重复显式取消也不应多记
		_ = env.postJSON(t, preCanceled.CancelURL, "", `{}`)

		// 并发触发显式取消与关机
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = env.postJSON(t, racedJob.CancelURL, "", `{}`)
		}()
		go func() {
			defer wg.Done()
			_ = env.svc.CloseWithContext(context.Background())
		}()
		wg.Wait()
		env.svc.FlushRequestLogs(3 * time.Second)

		var cnt200, cnt499 int
		if err := env.store.Reader().QueryRow(`SELECT COUNT(*) FROM gateway_requests WHERE protocol='openai-video' AND status_code=200`).Scan(&cnt200); err != nil {
			t.Fatal(err)
		}
		if err := env.store.Reader().QueryRow(`SELECT COUNT(*) FROM gateway_requests WHERE protocol='openai-video' AND status_code=499`).Scan(&cnt499); err != nil {
			t.Fatal(err)
		}
		// 1 条已完成 200；3 条 499（hold-running + explicit-cancel + race-cancel-vs-close），绝不重复也不遗漏。
		if cnt200 != 1 || cnt499 != 3 {
			t.Fatalf("并发取消与停机记账不幂等：cnt200=%d(期望1) cnt499=%d(期望3)", cnt200, cnt499)
		}
	})

	t.Run("写库失败时明确计入丢弃日志而不阻塞关闭", func(t *testing.T) {
		env := newS97TestEnv(t, core.ModeLive)
		// 直接注入 2 个排队任务（不启动 worker），然后关闭 SQL 连接制造真实写库失败
		now := time.Now()
		for _, id := range []string{"vidjob-drop1", "vidjob-drop2"} {
			j := &videoJobRecord{
				id: id, keyID: env.keyID, model: "org/video-drop", mode: core.ModeLive,
				strategy: DefaultRoutingStrategy, status: "queued", payloadBytes: 64,
				createdAt: now, updatedAt: now,
			}
			env.svc.videoJobs.mu.Lock()
			env.svc.videoJobs.jobs[id] = j
			env.svc.videoJobs.pending = append(env.svc.videoJobs.pending, j)
			env.svc.videoJobs.queuedBytes += 64
			env.svc.videoJobs.mu.Unlock()
		}
		_ = env.store.Close()

		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := env.svc.CloseWithContext(closeCtx); err != nil {
			t.Fatalf("写库失败时关闭不应挂起或报错：%v", err)
		}
		if dropped := env.svc.DroppedRequestLogs(); dropped != 2 {
			t.Fatalf("写库失败应统计 2 条丢弃日志，实际 dropped=%d", dropped)
		}
	})
}

// TestS97MediaIssue113_VideoRetentionFullAndEvictionClearsURL 验证议题 #113：
// 覆盖 4 组元信息保留配额 × 文件 LRU 淘汰矩阵，以及实际 TTL 到期淘汰，确保当结果元信息配额已满（resultBody 为空）
// 且后续视频文件被驱逐或过期时，任务快照不再返回失效 video_url，而是安全迁移至 result_expired 并清空 URL。
func TestS97MediaIssue113_VideoRetentionFullAndEvictionClearsURL(t *testing.T) {
	var upstreamHits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write(simulationVideo)
	}))
	defer up.Close()

	waitCompleted := func(t *testing.T, env *s97TestEnv, statusURL string) VideoJobSnapshot {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			rec := env.getReq(t, statusURL, env.apiKey)
			if rec.Code != http.StatusOK {
				t.Fatalf("轮询视频任务状态失败：%d %s", rec.Code, rec.Body.String())
			}
			var snap VideoJobSnapshot
			if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
				t.Fatal(err)
			}
			if snap.Status == "completed" {
				return snap
			}
			if videoJobTerminalStatus(snap.Status) {
				t.Fatalf("视频任务意外终态：%+v", snap)
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("等待视频任务完成超时：%s", statusURL)
		return VideoJobSnapshot{}
	}

	submitAndWait := func(t *testing.T, env *s97TestEnv, prompt string) VideoJobSnapshot {
		t.Helper()
		rec := env.postJSON(t, "/v1/videos/jobs", "", `{"model":"org/video-113","prompt":"`+prompt+`"}`)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("提交视频任务失败：%d %s", rec.Code, rec.Body.String())
		}
		var created VideoJobSnapshot
		_ = json.Unmarshal(rec.Body.Bytes(), &created)
		return waitCompleted(t, env, created.StatusURL)
	}

	t.Run("元信息配额满_文件仍在可下载_后续LRU淘汰后清空URL并报result_expired", func(t *testing.T) {
		upstreamHits.Store(0)
		env := newS97TestEnv(t, core.ModeLive)
		env.seedNodeAndDep(t, "node-vid-113a", up.URL, "org/video-113", "openai-video", "live", "")
		// 仅允许缓存 1 份视频文件，便于写入第 2 份时精确触发真实 LRU 驱逐
		env.svc.videoFiles.maxBytes = int64(len(simulationVideo)) + 64

		// 使用真实 reserveResult 占满 8 MiB 元信息保留配额
		filler := &videoJobRecord{id: "vidjob-filler"}
		if !env.svc.videoJobs.reserveResult(filler, bytes.Repeat([]byte("a"), int(defaultVideoJobRetainedBytes))) {
			t.Fatal("前置条件失败：无法占满 8 MiB 元信息保留配额")
		}

		// 场景 3：元信息配额满、文件仍在 -> 应保留有效 video_url 且可正常下载
		snapA := submitAndWait(t, env, "full-meta-then-evict")
		if snapA.Status != "completed" || snapA.ErrorCode != "result_retention_full" || len(snapA.Result) != 0 {
			t.Fatalf("元信息配额满时快照状态异常：%+v", snapA)
		}
		if !strings.HasPrefix(snapA.VideoURL, "/v1/videos/files/") {
			t.Fatalf("元信息配额满但文件仍在时必须保留可下载 video_url，实际 %q", snapA.VideoURL)
		}
		dl1 := env.getReq(t, snapA.VideoURL, env.apiKey)
		if dl1.Code != http.StatusOK || !bytes.Equal(dl1.Body.Bytes(), simulationVideo) {
			t.Fatalf("文件仍在时下载失败：code=%d len=%d", dl1.Code, dl1.Body.Len())
		}
		hitsBeforeEvict := upstreamHits.Load()

		// 写入第二份视频触发真实 LRU 淘汰第一份视频文件
		if _, _, err := env.svc.videoFiles.put(simulationVideo); err != nil {
			t.Fatalf("写入第二份视频触发 LRU 失败：%v", err)
		}

		// 场景 1（#113 目标回归）：文件被 LRU 淘汰后再次轮询状态 -> 必须清空失效 video_url 并标为 result_expired
		recAfter := env.getReq(t, snapA.StatusURL, env.apiKey)
		if recAfter.Code != http.StatusOK {
			t.Fatalf("淘汰后查询状态失败：%d", recAfter.Code)
		}
		var snapAfter VideoJobSnapshot
		_ = json.Unmarshal(recAfter.Body.Bytes(), &snapAfter)
		if snapAfter.Status != "completed" || snapAfter.VideoURL != "" || len(snapAfter.Result) != 0 ||
			snapAfter.ErrorCode != "result_expired" || !strings.Contains(snapAfter.Stage, "过期") || !strings.Contains(snapAfter.Error, "过期") {
			t.Fatalf("文件淘汰后快照未安全迁移至 result_expired 或仍泄露失效 URL：%+v", snapAfter)
		}
		// 文件接口应明确报 404，且不得触发重复推理
		dl2 := env.getReq(t, snapA.VideoURL, env.apiKey)
		if dl2.Code != http.StatusNotFound {
			t.Fatalf("被淘汰的视频文件应返回 404，实际 %d", dl2.Code)
		}
		if upstreamHits.Load() != hitsBeforeEvict {
			t.Fatalf("轮询过期快照不得重新触发上游视频推理：before=%d after=%d", hitsBeforeEvict, upstreamHits.Load())
		}
	})

	t.Run("元信息正常保留_文件存在正常交付_LRU淘汰后报result_expired", func(t *testing.T) {
		env := newS97TestEnv(t, core.ModeLive)
		env.seedNodeAndDep(t, "node-vid-113b", up.URL, "org/video-113", "openai-video", "live", "")
		env.svc.videoFiles.maxBytes = int64(len(simulationVideo)) + 64

		// 场景 4：元信息与文件均保留
		snap := submitAndWait(t, env, "normal-retain")
		if snap.Status != "completed" || snap.ErrorCode != "" || len(snap.Result) == 0 || !strings.HasPrefix(snap.VideoURL, "/v1/videos/files/") {
			t.Fatalf("正常保留场景快照异常：%+v", snap)
		}
		if dl := env.getReq(t, snap.VideoURL, env.apiKey); dl.Code != http.StatusOK {
			t.Fatalf("正常视频文件下载失败：%d", dl.Code)
		}

		// 场景 2：文件被 LRU 淘汰
		if _, _, err := env.svc.videoFiles.put(simulationVideo); err != nil {
			t.Fatal(err)
		}
		rec := env.getReq(t, snap.StatusURL, env.apiKey)
		var expired VideoJobSnapshot
		_ = json.Unmarshal(rec.Body.Bytes(), &expired)
		if expired.Status != "completed" || expired.VideoURL != "" || len(expired.Result) != 0 || expired.ErrorCode != "result_expired" {
			t.Fatalf("正常保留任务文件淘汰后应报 result_expired 并清空 URL/Result：%+v", expired)
		}
	})

	t.Run("元信息配额满_真实TTL到期后清空失效URL并文件返回404", func(t *testing.T) {
		env := newS97TestEnv(t, core.ModeLive)
		env.seedNodeAndDep(t, "node-vid-113ttl", up.URL, "org/video-113", "openai-video", "live", "")
		env.svc.videoFiles.ttl = 30 * time.Millisecond

		filler := &videoJobRecord{id: "vidjob-filler-ttl"}
		if !env.svc.videoJobs.reserveResult(filler, bytes.Repeat([]byte("b"), int(defaultVideoJobRetainedBytes))) {
			t.Fatal("无法占满元信息配额")
		}
		snap := submitAndWait(t, env, "full-meta-ttl")
		if snap.ErrorCode != "result_retention_full" || snap.VideoURL == "" {
			t.Fatalf("初始快照异常：%+v", snap)
		}
		time.Sleep(60 * time.Millisecond)

		rec := env.getReq(t, snap.StatusURL, env.apiKey)
		var afterTTL VideoJobSnapshot
		_ = json.Unmarshal(rec.Body.Bytes(), &afterTTL)
		if afterTTL.Status != "completed" || afterTTL.VideoURL != "" || afterTTL.ErrorCode != "result_expired" {
			t.Fatalf("TTL 过期后快照未清空失效 URL：%+v", afterTTL)
		}
		if dl := env.getReq(t, snap.VideoURL, env.apiKey); dl.Code != http.StatusNotFound {
			t.Fatalf("TTL 过期后文件下载应返回 404，实际 %d", dl.Code)
		}
	})
}

// TestS97MediaIssue114_EmbeddingsBatchCardinalityAndIndexContract 验证议题 #114：
// 覆盖批处理顺序/乱序通过、缺条/多条/重复下标/越界下标/非整数下标拒绝 502、单输入缺失或重复下标拒绝、
// 二维词元数组期望条数校验，以及多节点场景下对脏响应主节点自动熔断并故障转移至健康备节点。
func TestS97MediaIssue114_EmbeddingsBatchCardinalityAndIndexContract(t *testing.T) {
	var nextRespBody atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, nextRespBody.Load().(string))
	}))
	defer up.Close()

	env := newS97TestEnv(t, core.ModeLive)
	env.seedNodeAndDep(t, "node-emb-114", up.URL, "fixture-org/batch-vector", "openai-chat", "live", "")

	cases := []struct {
		name     string
		reqBody  string
		upBody   string
		wantCode int
	}{
		{
			name:     "批量2条_顺序index[0,1]_通过200",
			reqBody:  `{"model":"fixture-org/batch-vector","input":["weather forecast","rain forecast"],"dimensions":2}`,
			upBody:   `{"object":"list","model":"fixture-org/batch-vector","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]},{"object":"embedding","index":1,"embedding":[0.3,0.4]}],"usage":{"prompt_tokens":10,"total_tokens":10}}`,
			wantCode: http.StatusOK,
		},
		{
			name:     "批量2条_合法乱序index[1,0]_通过200",
			reqBody:  `{"model":"fixture-org/batch-vector","input":["weather forecast","rain forecast"],"dimensions":2}`,
			upBody:   `{"object":"list","model":"fixture-org/batch-vector","data":[{"object":"embedding","index":1,"embedding":[0.3,0.4]},{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":10,"total_tokens":10}}`,
			wantCode: http.StatusOK,
		},
		{
			name:     "批量2条_缺条仅返回index[0]_拒绝502",
			reqBody:  `{"model":"fixture-org/batch-vector","input":["weather forecast","rain forecast"],"dimensions":2}`,
			upBody:   `{"object":"list","model":"fixture-org/batch-vector","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":10,"total_tokens":10}}`,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "批量2条_多条返回3条_拒绝502",
			reqBody:  `{"model":"fixture-org/batch-vector","input":["weather forecast","rain forecast"]}`,
			upBody:   `{"object":"list","data":[{"index":0,"embedding":[0.1]},{"index":1,"embedding":[0.2]},{"index":2,"embedding":[0.3]}]}`,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "批量2条_重复下标index[0,0]_拒绝502",
			reqBody:  `{"model":"fixture-org/batch-vector","input":["weather forecast","rain forecast"]}`,
			upBody:   `{"object":"list","data":[{"index":0,"embedding":[0.1,0.2]},{"index":0,"embedding":[0.3,0.4]}],"usage":{"prompt_tokens":10,"total_tokens":10}}`,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "批量2条_越界下标index[0,2]_拒绝502",
			reqBody:  `{"model":"fixture-org/batch-vector","input":["weather forecast","rain forecast"]}`,
			upBody:   `{"object":"list","data":[{"index":0,"embedding":[0.1,0.2]},{"index":2,"embedding":[0.3,0.4]}]}`,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "批量2条_小数非整数下标_拒绝502",
			reqBody:  `{"model":"fixture-org/batch-vector","input":["a","b"]}`,
			upBody:   `{"object":"list","data":[{"index":0,"embedding":[0.1]},{"index":1.5,"embedding":[0.2]}]}`,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "批量2条_字符串下标_拒绝502",
			reqBody:  `{"model":"fixture-org/batch-vector","input":["a","b"]}`,
			upBody:   `{"object":"list","data":[{"index":0,"embedding":[0.1]},{"index":"1","embedding":[0.2]}]}`,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "批量2条_负数下标_拒绝502",
			reqBody:  `{"model":"fixture-org/batch-vector","input":["a","b"]}`,
			upBody:   `{"object":"list","data":[{"index":-1,"embedding":[0.1]},{"index":0,"embedding":[0.2]}]}`,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "单输入_合法base64向量带index0_通过200",
			reqBody:  `{"model":"fixture-org/batch-vector","input":"hello"}`,
			upBody:   `{"object":"list","data":[{"object":"embedding","index":0,"embedding":"AACAPw=="}],"usage":{"prompt_tokens":1,"total_tokens":1}}`,
			wantCode: http.StatusOK,
		},
		{
			name:     "单输入_缺失index字段_拒绝502",
			reqBody:  `{"model":"fixture-org/batch-vector","input":"hello"}`,
			upBody:   `{"object":"list","data":[{"object":"embedding","embedding":[0.1,0.2]}]}`,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "单输入_null下标_拒绝502",
			reqBody:  `{"model":"fixture-org/batch-vector","input":"hello"}`,
			upBody:   `{"object":"list","data":[{"object":"embedding","index":null,"embedding":[0.1,0.2]}]}`,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "单输入_重复两条index[0,0]_拒绝502",
			reqBody:  `{"model":"fixture-org/batch-vector","input":"hello"}`,
			upBody:   `{"object":"list","data":[{"index":0,"embedding":[0.1]},{"index":0,"embedding":[0.2]}]}`,
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "一维词元数组_期望1条_通过200",
			reqBody:  `{"model":"fixture-org/batch-vector","input":[101,202,303]}`,
			upBody:   `{"object":"list","data":[{"index":0,"embedding":[0.5,-0.5]}]}`,
			wantCode: http.StatusOK,
		},
		{
			name:     "二维词元数组3条_乱序[2,0,1]_通过200",
			reqBody:  `{"model":"fixture-org/batch-vector","input":[[10,20],[30,40],[50]]}`,
			upBody:   `{"object":"list","data":[{"index":2,"embedding":[0.3]},{"index":0,"embedding":[0.1]},{"index":1,"embedding":[0.2]}]}`,
			wantCode: http.StatusOK,
		},
		{
			name:     "二维词元数组3条_仅返回2条_拒绝502",
			reqBody:  `{"model":"fixture-org/batch-vector","input":[[10,20],[30,40],[50]]}`,
			upBody:   `{"object":"list","data":[{"index":0,"embedding":[0.1]},{"index":1,"embedding":[0.2]}]}`,
			wantCode: http.StatusBadGateway,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env.svc.ResetCircuitBreakers("")
			nextRespBody.Store(tc.upBody)
			rec := env.postJSON(t, "/v1/embeddings", "", tc.reqBody)
			if rec.Code != tc.wantCode {
				t.Fatalf("期望 HTTP %d，实际 %d body=%s", tc.wantCode, rec.Code, rec.Body.String())
			}
			// 合法乱序必须保持上游原响应体，不强行改写排序
			if tc.wantCode == http.StatusOK && rec.Body.String() != tc.upBody {
				t.Fatalf("合法响应体被意外改写：got=%s want=%s", rec.Body.String(), tc.upBody)
			}
		})
	}

	t.Run("多节点场景_主节点返回重复index触发熔断并安全故障转移至备节点", func(t *testing.T) {
		var badHits, goodHits atomic.Int32
		badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			badHits.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"index":0,"embedding":[0.1]},{"index":0,"embedding":[0.2]}]}`)
		}))
		defer badSrv.Close()
		goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			goodHits.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"index":1,"embedding":[0.2]},{"index":0,"embedding":[0.1]}],"usage":{"prompt_tokens":6,"total_tokens":6}}`)
		}))
		defer goodSrv.Close()

		foEnv := newS97TestEnv(t, core.ModeLive)
		strat, th, retries := "failover", 1, 1
		if _, err := foEnv.svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{
			RoutingStrategy:         &strat,
			CircuitBreakerThreshold: &th,
			MaxRetries:              &retries,
		}); err != nil {
			t.Fatalf("更新网关配置失败：%v", err)
		}
		foEnv.seedNodeAndDep(t, "node-emb-backup", goodSrv.URL, "fixture-org/fo-vec", "openai-chat", "live", "2026-12-20T00:00:01Z")
		foEnv.seedNodeAndDep(t, "node-emb-primary", badSrv.URL, "fixture-org/fo-vec", "openai-chat", "live", "2026-12-20T00:00:02Z")

		rec := foEnv.postJSON(t, "/v1/embeddings", "", `{"model":"fixture-org/fo-vec","input":["a","b"]}`)
		if rec.Code != http.StatusOK || rec.Header().Get("X-Nexus-Node-Id") != "node-emb-backup" {
			t.Fatalf("应故障转移至备节点返回 200：code=%d node=%q body=%s", rec.Code, rec.Header().Get("X-Nexus-Node-Id"), rec.Body.String())
		}
		if badHits.Load() != 1 || goodHits.Load() != 1 || !foEnv.svc.IsCircuitOpen("node-emb-primary") {
			t.Fatalf("故障转移与熔断状态不符：badHits=%d goodHits=%d primaryOpen=%v",
				badHits.Load(), goodHits.Load(), foEnv.svc.IsCircuitOpen("node-emb-primary"))
		}
	})
}

// TestS97MediaIssue116_CanonicalModelMetricsAggregation 验证议题 #116：
// 1）同一嵌入目标经由 4 次完整名 + 1 次无歧义短名调用，GetModelMetrics 聚合成唯一 1 行规范全名（5 次成功、15 输入词元），
//    第 6 次限流 429 保持原有未派发归因逻辑，全局统计正确；
// 2）跨组织同名短名仍触发 409 歧义防护，独立组织模型不混算；
// 3）同步生图与语音合成同样按规范模型名记账，路由失败保留原始传入模型名。
func TestS97MediaIssue116_CanonicalModelMetricsAggregation(t *testing.T) {
	const fullModel = "fixture-org/fixture-vector"
	const shortModel = "fixture-vector"

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		switch r.URL.Path {
		case "/v1/embeddings":
			if req["model"] != fullModel && req["model"] != "org-a/shared-vec" && req["model"] != "org-b/shared-vec" {
				http.Error(w, "upstream expects canonical model", http.StatusBadRequest)
				return
			}
			n := expectedEmbeddingCount(req["input"])
			data := make([]map[string]any, 0, n)
			for i := 0; i < n; i++ {
				if req["encoding_format"] == "base64" {
					data = append(data, map[string]any{"object": "embedding", "index": i, "embedding": "AACAPw=="})
				} else {
					data = append(data, map[string]any{"object": "embedding", "index": i, "embedding": []float64{0.1, 0.2}})
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"model":  req["model"],
				"data":   data,
				"usage":  map[string]any{"prompt_tokens": 3, "total_tokens": 3},
			})
		case "/v1/images/generations":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(testTinyPNG)
		case "/v1/audio/speech":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(simulationAudio)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	env := newS97TestEnv(t, core.ModeLive)
	env.seedNodeAndDep(t, "node-116-emb", up.URL, fullModel, "openai-chat", "live", "")

	// 签发 RPM=5 测试密钥，完整复现 #116 的 4 全名 + 1 短名 + 1 限流 429 矩阵
	rpmKey, err := env.svc.CreateKey(context.Background(), GatewayKeyCreateInput{
		Name:         "s97-rpm5-key",
		Scopes:       []string{"embeddings"},
		RateLimitRPM: 5,
	})
	if err != nil {
		t.Fatalf("创建限流测试密钥失败：%v", err)
	}

	requests := []string{
		`{"model":"` + fullModel + `","input":"single text"}`,
		`{"model":"` + fullModel + `","input":["a","b"]}`,
		`{"model":"` + fullModel + `","input":[10,20,30]}`,
		`{"model":"` + fullModel + `","input":[[1,2],[3,4]]}`,
		`{"model":"` + shortModel + `","input":"short alias","encoding_format":"base64"}`,
	}
	for idx, body := range requests {
		rec := env.postJSON(t, "/v1/embeddings", rpmKey.RawKey, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次嵌入请求失败：code=%d body=%s", idx+1, rec.Code, rec.Body.String())
		}
	}
	// 第 6 次触发正常 RPM=5 限流 429
	rec429 := env.postJSON(t, "/v1/embeddings", rpmKey.RawKey, `{"model":"`+fullModel+`","input":"rate limited"}`)
	if rec429.Code != http.StatusTooManyRequests {
		t.Fatalf("第 6 次请求应触发 429，实际 %d body=%s", rec429.Code, rec429.Body.String())
	}

	// 验证 /api/gateway/stats
	statsRec := env.getReq(t, "/api/gateway/stats?hours=24", env.adminToken)
	if statsRec.Code != http.StatusOK {
		t.Fatalf("查询统计接口失败：%d %s", statsRec.Code, statsRec.Body.String())
	}
	var stats GatewayUsageStats
	if err := json.Unmarshal(statsRec.Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.TotalRequests != 6 || stats.SuccessRequests != 5 || stats.RateLimitedRequests != 1 || stats.TotalPromptTokens != 15 {
		t.Fatalf("全局统计异常：%+v", stats)
	}

	// 核心断言：GET /api/gateway/models/metrics?hours=24&limit=10 将 4 全名 + 1 短名合并为 1 条规范模型指标
	metricsRec := env.getReq(t, "/api/gateway/models/metrics?hours=24&limit=10", env.adminToken)
	if metricsRec.Code != http.StatusOK {
		t.Fatalf("查询模型指标失败：%d %s", metricsRec.Code, metricsRec.Body.String())
	}
	var metricsResp struct {
		Items []GatewayModelMetric `json:"items"`
	}
	if err := json.Unmarshal(metricsRec.Body.Bytes(), &metricsResp); err != nil {
		t.Fatalf("解析模型指标失败：%v body=%s", err, metricsRec.Body.String())
	}
	var foundFull *GatewayModelMetric
	for i := range metricsResp.Items {
		item := &metricsResp.Items[i]
		if item.Model == shortModel {
			t.Fatalf("短名 %q 不应作为独立模型指标行拆出：%+v", shortModel, metricsResp.Items)
		}
		if item.Model == fullModel && item.Protocol == "openai-embeddings" {
			foundFull = item
		}
	}
	if foundFull == nil || foundFull.TotalRequests != 5 || foundFull.SuccessRequests != 5 || foundFull.PromptTokens != 15 {
		t.Fatalf("同一规范模型未正确聚合为 5 次成功 / 15 输入词元：got=%+v all=%+v", foundFull, metricsResp.Items)
	}

	// 跨组织同名短名歧义防护：org-a/shared-vec 与 org-b/shared-vec 绝不混算
	env.seedNodeAndDep(t, "node-116-a", up.URL, "org-a/shared-vec", "openai-chat", "live", "")
	env.seedNodeAndDep(t, "node-116-b", up.URL, "org-b/shared-vec", "openai-chat", "live", "")
	if rec := env.postJSON(t, "/v1/embeddings", "", `{"model":"shared-vec","input":"ambiguous"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ambiguous_model") {
		t.Fatalf("跨组织同名短名必须报 400 ambiguous_model 歧义错误，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.postJSON(t, "/v1/embeddings", "", `{"model":"org-a/shared-vec","input":"a"}`); rec.Code != http.StatusOK {
		t.Fatalf("org-a 全名调用失败：%d", rec.Code)
	}
	if rec := env.postJSON(t, "/v1/embeddings", "", `{"model":"org-b/shared-vec","input":"b"}`); rec.Code != http.StatusOK {
		t.Fatalf("org-b 全名调用失败：%d", rec.Code)
	}

	// 顺带验证同步图像与语音合成通过短名调用时同样按规范全名聚合，路由失败保留原传入名
	env.seedNodeAndDep(t, "node-116-img", up.URL, "org-img/flux-mini", "openai-image", "live", "")
	env.seedNodeAndDep(t, "node-116-tts", up.URL, "org-tts/voice-mini", "audio-speech", "live", "")
	if rec := env.postJSON(t, "/v1/images/generations", "", `{"model":"flux-mini","prompt":"cat"}`); rec.Code != http.StatusOK {
		t.Fatalf("同步图像短名调用失败：%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.postJSON(t, "/v1/audio/speech", "", `{"model":"voice-mini","input":"hello","response_format":"wav"}`); rec.Code != http.StatusOK {
		t.Fatalf("语音合成短名调用失败：%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.postJSON(t, "/v1/embeddings", "", `{"model":"missing-alias","input":"x"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("未知模型应返 404，实际 %d", rec.Code)
	}

	metrics, err := env.svc.GetModelMetrics(context.Background(), 24, 20)
	if err != nil {
		t.Fatal(err)
	}
	byKey := make(map[string]GatewayModelMetric, len(metrics))
	for _, m := range metrics {
		byKey[m.Protocol+"|"+m.Model] = m
	}
	if _, splitImg := byKey["openai-image|flux-mini"]; splitImg || byKey["openai-image|org-img/flux-mini"].SuccessRequests != 1 {
		t.Fatalf("同步图像未按规范全名聚合：%+v", metrics)
	}
	if _, splitTTS := byKey["openai-audio|voice-mini"]; splitTTS || byKey["openai-audio|org-tts/voice-mini"].SuccessRequests != 1 {
		t.Fatalf("语音合成未按规范全名聚合：%+v", metrics)
	}
	if byKey["openai-embeddings|org-a/shared-vec"].SuccessRequests != 1 || byKey["openai-embeddings|org-b/shared-vec"].SuccessRequests != 1 {
		t.Fatalf("独立组织模型指标未分开统计：%+v", metrics)
	}
	if byKey["openai-embeddings|missing-alias"].ErrorRequests != 1 {
		t.Fatalf("未解析目标的 404 应保留原模型名 missing-alias：%+v", metrics)
	}
}

// TestS97MediaIssue117_SyncImageExplicitURLRawRaster 验证议题 #117：
// 1）同步 POST /v1/images/generations 显式 response_format="url" 遇到上游合法裸 PNG/JPEG/WebP 时，
//    必须落盘为本地文件并返回 application/json + X-Nexus-Image-Delivery: file_url + /v1/images/files/...，且 GET 下载字节一致；
// 2）JSON b64_json 仍正常转为 file_url；外部 URL JSON 原样透传；省略 response_format 遇裸 PNG 仍直出二进制保持兼容；
// 3）带 seed 的同步缓存命中（HIT）保持 JSON 头与文件链接有效，文件被逐出后自动穿透缓存重生成；
// 4）本地文件缓存写入失败时明确返回 500 image_file_store_failed，绝不伪造 200 或失效链接，也不误熔断节点；
// 5）异步生图（#26）file_url 与 b64_json 对裸 PNG 继续全绿通过。
func TestS97MediaIssue117_SyncImageExplicitURLRawRaster(t *testing.T) {
	type upReply struct {
		ct   string
		body []byte
		disp string
	}
	var currentReply atomic.Value
	var upstreamHits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		rep := currentReply.Load().(upReply)
		if rep.disp != "" {
			w.Header().Set("Content-Disposition", rep.disp)
		}
		w.Header().Set("Content-Type", rep.ct)
		_, _ = w.Write(rep.body)
	}))
	defer up.Close()

	t.Run("同步显式URL交付_裸PNG_JPEG_WebP_JSONBase64_以及默认裸PNG兼容", func(t *testing.T) {
		env := newS97TestEnv(t, core.ModeLive)
		env.seedNodeAndDep(t, "node-img-117", up.URL, "fixture/image", "openai-image", "live", "")

		// 1. 裸 PNG + response_format:"url" -> JSON file_url 且可下载
		for _, raster := range []struct {
			name     string
			ct       string
			ext      string
			rawBytes []byte
		}{
			{"裸PNG", "image/png", ".png", testTinyPNG},
			{"裸JPEG", "image/jpeg", ".jpg", s97TinyJPEG},
			{"裸WebP", "image/webp", ".webp", s97TinyWebP},
		} {
			t.Run(raster.name+"_显式url", func(t *testing.T) {
				currentReply.Store(upReply{ct: raster.ct, body: raster.rawBytes, disp: `inline; filename="raw` + raster.ext + `"`})
				rec := env.postJSON(t, "/v1/images/generations", "", `{"model":"fixture/image","prompt":"blue dot `+raster.name+`","response_format":"url"}`)
				if rec.Code != http.StatusOK {
					t.Fatalf("同步显式 URL 交付失败：code=%d body=%s", rec.Code, rec.Body.String())
				}
				if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
					t.Fatalf("显式 URL 交付响应必须为 application/json，实际 %q", rec.Header().Get("Content-Type"))
				}
				if rec.Header().Get("X-Nexus-Image-Delivery") != "file_url" {
					t.Fatalf("缺少 X-Nexus-Image-Delivery: file_url，实际 %q", rec.Header().Get("X-Nexus-Image-Delivery"))
				}
				if rec.Header().Get("Content-Disposition") != "" {
					t.Fatalf("重写为 JSON 后不应残留裸图 Content-Disposition，实际 %q", rec.Header().Get("Content-Disposition"))
				}
				var out struct {
					Data []struct {
						URL      string `json:"url"`
						MimeType string `json:"mime_type"`
					} `json:"data"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
					t.Fatalf("显式 URL 响应不是合法 JSON：%v body=%q", err, rec.Body.String())
				}
				if len(out.Data) != 1 || !strings.HasPrefix(out.Data[0].URL, "/v1/images/files/") || !strings.HasSuffix(out.Data[0].URL, raster.ext) || out.Data[0].MimeType != raster.ct {
					t.Fatalf("返回文件链接或 MIME 异常：%+v", out.Data)
				}
				// 实际 GET 下载并逐字节核对
				dl := env.getReq(t, out.Data[0].URL, env.apiKey)
				if dl.Code != http.StatusOK || dl.Header().Get("Content-Type") != raster.ct || !bytes.Equal(dl.Body.Bytes(), raster.rawBytes) {
					t.Fatalf("下载落盘图像不匹配：code=%d ct=%q len=%d wantLen=%d", dl.Code, dl.Header().Get("Content-Type"), dl.Body.Len(), len(raster.rawBytes))
				}
			})
		}

		// 2. JSON b64_json + response_format:"url" -> 继续正常返回 JSON file_url
		b64Body := `{"created":1700000000,"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(testTinyPNG) + `"}]}`
		currentReply.Store(upReply{ct: "application/json", body: []byte(b64Body)})
		recB64 := env.postJSON(t, "/v1/images/generations", "", `{"model":"fixture/image","prompt":"from b64","response_format":"url"}`)
		if recB64.Code != http.StatusOK || recB64.Header().Get("X-Nexus-Image-Delivery") != "file_url" {
			t.Fatalf("JSON b64_json 显式 url 回归失败：code=%d hdr=%q body=%s", recB64.Code, recB64.Header().Get("X-Nexus-Image-Delivery"), recB64.Body.String())
		}
		var b64Out struct {
			Data []struct {
				URL string `json:"url"`
			} `json:"data"`
		}
		if err := json.Unmarshal(recB64.Body.Bytes(), &b64Out); err != nil || len(b64Out.Data) != 1 || !strings.HasPrefix(b64Out.Data[0].URL, "/v1/images/files/") {
			t.Fatalf("JSON b64_json 未转为本地文件链接：err=%v data=%+v", err, b64Out.Data)
		}
		if dl := env.getReq(t, b64Out.Data[0].URL, env.apiKey); dl.Code != http.StatusOK || !bytes.Equal(dl.Body.Bytes(), testTinyPNG) {
			t.Fatalf("JSON b64_json 落盘文件下载不匹配：code=%d", dl.Code)
		}

		// 3. 省略 response_format + 裸 PNG -> 保持原有直出裸 PNG 兼容行为
		currentReply.Store(upReply{ct: "image/png", body: testTinyPNG})
		recRaw := env.postJSON(t, "/v1/images/generations", "", `{"model":"fixture/image","prompt":"default raw"}`)
		if recRaw.Code != http.StatusOK || recRaw.Header().Get("Content-Type") != "image/png" || !bytes.Equal(recRaw.Body.Bytes(), testTinyPNG) {
			t.Fatalf("省略 response_format 时应继续直出裸 PNG：code=%d ct=%q len=%d", recRaw.Code, recRaw.Header().Get("Content-Type"), recRaw.Body.Len())
		}

		// 4. 外部 URL JSON 透传（不下载外链）
		extJSON := `{"created":1700000001,"data":[{"url":"https://cdn.example.invalid/pic.png"}]}`
		currentReply.Store(upReply{ct: "application/json", body: []byte(extJSON)})
		recExt := env.postJSON(t, "/v1/images/generations", "", `{"model":"fixture/image","prompt":"ext url","response_format":"url"}`)
		if recExt.Code != http.StatusOK || !strings.Contains(recExt.Body.String(), "https://cdn.example.invalid/pic.png") {
			t.Fatalf("外部 URL JSON 透传异常：code=%d body=%s", recExt.Code, recExt.Body.String())
		}
	})

	t.Run("同步缓存命中与文件驱逐重生成一致", func(t *testing.T) {
		upstreamHits.Store(0)
		env := newS97TestEnv(t, core.ModeLive)
		env.seedNodeAndDep(t, "node-img-117-cache", up.URL, "fixture/image", "openai-image", "live", "")
		currentReply.Store(upReply{ct: "image/png", body: testTinyPNG})

		reqBody := `{"model":"fixture/image","prompt":"seeded dot","seed":42,"response_format":"url"}`
		rec1 := env.postJSON(t, "/v1/images/generations", "", reqBody)
		if rec1.Code != http.StatusOK || rec1.Header().Get("X-Nexus-Cache") != "MISS" || rec1.Header().Get("X-Nexus-Image-Delivery") != "file_url" {
			t.Fatalf("首次请求异常：code=%d cache=%q delivery=%q", rec1.Code, rec1.Header().Get("X-Nexus-Cache"), rec1.Header().Get("X-Nexus-Image-Delivery"))
		}
		var out1 struct {
			Data []struct {
				URL string `json:"url"`
			} `json:"data"`
		}
		_ = json.Unmarshal(rec1.Body.Bytes(), &out1)

		// 第二次命中缓存
		rec2 := env.postJSON(t, "/v1/images/generations", "", reqBody)
		if rec2.Code != http.StatusOK || rec2.Header().Get("X-Nexus-Cache") != "HIT" ||
			!strings.HasPrefix(rec2.Header().Get("Content-Type"), "application/json") ||
			rec2.Header().Get("X-Nexus-Image-Delivery") != "file_url" ||
			rec2.Body.String() != rec1.Body.String() {
			t.Fatalf("缓存命中响应不一致：code=%d cache=%q ct=%q delivery=%q",
				rec2.Code, rec2.Header().Get("X-Nexus-Cache"), rec2.Header().Get("Content-Type"), rec2.Header().Get("X-Nexus-Image-Delivery"))
		}
		if upstreamHits.Load() != 1 {
			t.Fatalf("缓存命中不应重复请求上游，实际 hits=%d", upstreamHits.Load())
		}

		// 手工模拟文件缓存驱逐，第三次必须穿透缓存重新请求上游并交付新有效链接
		env.svc.imageFiles.mu.Lock()
		env.svc.imageFiles.files = make(map[string]*cachedImageFile)
		env.svc.imageFiles.total = 0
		env.svc.imageFiles.mu.Unlock()

		rec3 := env.postJSON(t, "/v1/images/generations", "", reqBody)
		if rec3.Code != http.StatusOK || rec3.Header().Get("X-Nexus-Cache") != "MISS" || upstreamHits.Load() != 2 {
			t.Fatalf("文件驱逐后未穿透缓存重生成：code=%d cache=%q hits=%d", rec3.Code, rec3.Header().Get("X-Nexus-Cache"), upstreamHits.Load())
		}
		var out3 struct {
			Data []struct {
				URL string `json:"url"`
			} `json:"data"`
		}
		_ = json.Unmarshal(rec3.Body.Bytes(), &out3)
		if len(out3.Data) != 1 || out3.Data[0].URL == out1.Data[0].URL {
			t.Fatalf("重生成未产出新有效文件链接：old=%+v new=%+v", out1.Data, out3.Data)
		}
		if dl := env.getReq(t, out3.Data[0].URL, env.apiKey); dl.Code != http.StatusOK || !bytes.Equal(dl.Body.Bytes(), testTinyPNG) {
			t.Fatalf("重生成后的文件链接无法下载：code=%d", dl.Code)
		}
	})

	t.Run("文件缓存写入失败时明确报500_不伪造链接也不误熔断节点", func(t *testing.T) {
		env := newS97TestEnv(t, core.ModeLive)
		env.seedNodeAndDep(t, "node-img-117-full", up.URL, "fixture/image", "openai-image", "live", "")
		// 刻意将文件缓存容量设小于 67B 的 testTinyPNG，迫使 imageFiles.put 返回容量超限错误
		env.svc.imageFiles.maxBytes = 16
		currentReply.Store(upReply{ct: "image/png", body: testTinyPNG})

		rec := env.postJSON(t, "/v1/images/generations", "", `{"model":"fixture/image","prompt":"overflow","response_format":"url"}`)
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "image_file_store_failed") {
			t.Fatalf("文件缓存落盘失败必须明确返 500 image_file_store_failed，实际 code=%d body=%s", rec.Code, rec.Body.String())
		}
		if env.svc.IsCircuitOpen("node-img-117-full") {
			t.Fatal("本地文件缓存容量不足不应误熔断健康生图节点")
		}
	})

	t.Run("异步生图回归对照_裸PNG支持file_url与b64_json", func(t *testing.T) {
		env := newS97TestEnv(t, core.ModeLive)
		env.seedNodeAndDep(t, "node-img-117-async", up.URL, "fixture/image", "openai-image", "live", "")
		currentReply.Store(upReply{ct: "image/png", body: testTinyPNG})

		for _, delivery := range []string{"file_url", "b64_json"} {
			rec := env.postJSON(t, "/v1/images/jobs", "", `{"model":"fixture/image","prompt":"async `+delivery+`","delivery":"`+delivery+`"}`)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("异步提交(%s)失败：%d %s", delivery, rec.Code, rec.Body.String())
			}
			var job ImageJobSnapshot
			_ = json.Unmarshal(rec.Body.Bytes(), &job)
			deadline := time.Now().Add(5 * time.Second)
			var done ImageJobSnapshot
			for time.Now().Before(deadline) {
				poll := env.getReq(t, job.StatusURL, env.apiKey)
				_ = json.Unmarshal(poll.Body.Bytes(), &done)
				if imageJobTerminalStatus(done.Status) {
					break
				}
				time.Sleep(15 * time.Millisecond)
			}
			if done.Status != "completed" || done.ErrorCode != "" || len(done.Result) == 0 {
				t.Fatalf("异步生图(%s)未正常完成：%+v", delivery, done)
			}
			if delivery == "file_url" {
				var out struct {
					Data []struct {
						URL string `json:"url"`
					} `json:"data"`
				}
				_ = json.Unmarshal(done.Result, &out)
				if len(out.Data) != 1 || !strings.HasPrefix(out.Data[0].URL, "/v1/images/files/") {
					t.Fatalf("异步 file_url 结果异常：%s", string(done.Result))
				}
				if dl := env.getReq(t, out.Data[0].URL, env.apiKey); dl.Code != http.StatusOK || !bytes.Equal(dl.Body.Bytes(), testTinyPNG) {
					t.Fatalf("异步 file_url 文件下载失败：%d", dl.Code)
				}
			} else {
				var out struct {
					Data []struct {
						B64 string `json:"b64_json"`
					} `json:"data"`
				}
				_ = json.Unmarshal(done.Result, &out)
				if len(out.Data) != 1 || out.Data[0].B64 != base64.StdEncoding.EncodeToString(testTinyPNG) {
					t.Fatalf("异步 b64_json 结果异常：%s", string(done.Result))
				}
			}
		}
	})
}
