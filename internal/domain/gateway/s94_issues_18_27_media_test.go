// 本文件为议题 #18、#19、#21、#25、#26、#27 的真实网关路由与并发状态回归测试（全合成上游，零真实 GPU 消耗）：
// - #18：视频运行时返回 HTTP 500 + exact code=video_termination_unconfirmed 时，异步置 uncertain 且同步保留错误码、不切换备节点；
// - #19：同步图片/视频已派发遇中断/超时时，未确认远端停止严禁 fallback，返回结构化 uncertain；确认 stopped=true 或连接前失败才切换；
// - #21：音频调度清除并发参数后立即回落默认 4 路；同节点 ASR(1) 与 TTS(16) 混部两层护栏互不覆写放宽；
// - #25：异步生图终态回执持久化期间外部 GET/SSE/WS 与重复取消绝不可提前见 completed/result，失败仅单调见 uncertain；
// - #26：异步生图接收合法裸 image/png 响应后，file_url 与 b64_json 均可正常交付有效 JSON 与图片字节，绝不误报 result_expired；
// - #27：异步图片/视频队列满时取消全部排队任务，立即释放队列容量并更新位次，新任务立刻返回 202 且旧任务绝不执行。
package gateway

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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
)

func setupS94VideoKey(t *testing.T, svc *Service) string {
	t.Helper()
	kr, err := svc.CreateKey(context.Background(), GatewayKeyCreateInput{
		Name: "s94-video-key", Scopes: []string{"videos", "images"}, RateLimitRPM: 1000,
	})
	if err != nil {
		t.Fatalf("创建视频测试密钥失败: %v", err)
	}
	return kr.RawKey
}

func addGatewayVideoFixtureDeployment(t *testing.T, s *Service, id, model, url, createdAt string) {
	t.Helper()
	now := core.UTCNowISO()
	if createdAt == "" {
		createdAt = now
	}
	_, err := s.store.SQL.Exec(`INSERT INTO pool_nodes(id,name,source_type,account_id,gpu_type,vram_total_gb,vram_used_gb,disk_total_gb,disk_used_gb,gpu_util_percent,cu_per_hour,status,endpoint_url,mode,verified_stopped,last_heartbeat_at,created_at,updated_at)
        VALUES(?,?,'colab','acc-s94','L4-24GB',22,0,100,0,0,1,'running',?,'live',0,?,?,?)`, "node-"+id, id, url, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.store.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,node_name,status,model_name,gateway_base_url,gateway_endpoint_url,gateway_protocol,runtime_tuning_json,mode,created_at)
        VALUES(?,'rcp-s94',?, ?,?,'running',?,?,?,'openai-video','{}','live',?)`, "dep-"+id, model, "node-"+id, id, model, url, url, createdAt)
	if err != nil {
		t.Fatal(err)
	}
}

func waitVideoJobTerminal(t *testing.T, router http.Handler, key, id string) VideoJobSnapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec := gatewayJobRequest(t, router, http.MethodGet, "/v1/videos/jobs/"+id, key, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("轮询视频任务状态失败: status=%d body=%s", rec.Code, rec.Body.String())
		}
		var snap VideoJobSnapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
			t.Fatalf("解析视频任务快照失败: %v body=%s", err, rec.Body.String())
		}
		if videoJobTerminalStatus(snap.Status) {
			return snap
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("视频任务 %s 未在超时前收敛至终态", id)
	return VideoJobSnapshot{}
}

// TestS94Issue18VideoTerminationUnconfirmedContract 覆盖议题 #18 同步与异步视频终止未确认结构化标记及负向对照。
func TestS94Issue18VideoTerminationUnconfirmedContract(t *testing.T) {
	// 1. 精确分类器正反例
	exact := []byte(`{"error":{"code":"video_termination_unconfirmed","message":"CUDA error, 远端视频任务终止状态尚未核实"}}`)
	got := classifyVideoTerminationUnconfirmed("/v1/videos/generations", http.StatusInternalServerError, exact)
	if got == nil || got.ErrorCode != videoTerminationUnconfirmedCode || got.ShouldFailover || got.ShouldTripCircuit || got.ShouldTripDeployment {
		t.Fatalf("视频终止未确认标记分级不安全: %+v", got)
	}
	for _, neg := range []struct {
		path   string
		status int
		body   []byte
	}{
		{"/v1/videos/generations", http.StatusServiceUnavailable, exact},
		{"/v1/images/generations", http.StatusInternalServerError, exact},
		{"/v1/videos/generations", http.StatusInternalServerError, []byte(`{"error":{"message":"video_termination_unconfirmed"}}`)},
		{"/v1/videos/generations", http.StatusInternalServerError, []byte(`{"code":"video_termination_unconfirmed"}`)},
		{"/v1/videos/generations", http.StatusInternalServerError, []byte(`{"error":{"code":"video_termination_unconfirmed_extra"}}`)},
	} {
		if classifyVideoTerminationUnconfirmed(neg.path, neg.status, neg.body) != nil {
			t.Fatalf("普通错误响应被误识别为视频终止未确认标记: %+v", neg)
		}
	}

	// 2. 真实 Gateway 路由双目标回归（同步 + 异步）
	var primaryHits, backupHits, cancelHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			cancelHits.Add(1)
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/videos/jobs/"), "/cancel")
			_ = json.NewEncoder(w).Encode(map[string]any{"job_id": id, "status": "cancelled", "stopped": true})
			return
		}
		primaryHits.Add(1)
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req["prompt"] {
		case "marker":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"video_termination_unconfirmed","message":"远端视频任务终止状态尚未核实，请勿重复提交。"}}`))
		case "ordinary500":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"普通 500 含 video_termination_unconfirmed 文本但无 code"}}`))
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"节点临时不可用"}}`))
		}
	}))
	defer primary.Close()

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write(simulationVideo)
	}))
	defer backup.Close()

	svc, router, _ := setupS71GatewayMux(t, primary.URL, "org/video", "openai-video")
	rawKey := setupS94VideoKey(t, svc)
	addGatewayVideoFixtureDeployment(t, svc, "v-backup", "org/video", backup.URL, "2026-01-01T00:00:00Z")
	strategy := "failover"
	retries := 1
	if _, err := svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{RoutingStrategy: &strategy, MaxRetries: &retries}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.store.SQL.Exec("UPDATE recipe_deployments SET created_at=? WHERE id='dep-s71'", "2099-12-31T00:00:00Z"); err != nil {
		t.Fatal(err)
	}

	// 同步路径保留精确错误码且不切换备节点、不触发熔断
	syncRec := gatewayJobRequest(t, router, http.MethodPost, "/v1/videos/generations", rawKey, map[string]any{"model": "org/video", "prompt": "marker"})
	if syncRec.Code != http.StatusInternalServerError || !strings.Contains(syncRec.Body.String(), videoTerminationUnconfirmedCode) {
		t.Fatalf("同步视频未保留精确错误码: status=%d body=%s", syncRec.Code, syncRec.Body.String())
	}
	if svc.IsCircuitOpen("node-s71") {
		t.Fatal("视频终止未确认标记不应熔断节点")
	}

	// 异步路径终态必须为 uncertain 且保留 video_termination_unconfirmed，备节点命中必须为 0
	asyncRec := gatewayJobRequest(t, router, http.MethodPost, "/v1/videos/jobs", rawKey, map[string]any{"model": "org/video", "prompt": "marker"})
	if asyncRec.Code != http.StatusAccepted {
		t.Fatalf("提交异步视频任务失败: status=%d body=%s", asyncRec.Code, asyncRec.Body.String())
	}
	var submitted VideoJobSnapshot
	if err := json.Unmarshal(asyncRec.Body.Bytes(), &submitted); err != nil {
		t.Fatal(err)
	}
	done := waitVideoJobTerminal(t, router, rawKey, submitted.JobID)
	if done.Status != "uncertain" || done.ErrorCode != videoTerminationUnconfirmedCode {
		t.Fatalf("异步视频终止未确认终态应为 uncertain+video_termination_unconfirmed，实际 %+v", done)
	}
	if primaryHits.Load() != 2 || backupHits.Load() != 0 || cancelHits.Load() != 0 {
		t.Fatalf("终止未确认响应不应自动切备或再取消: primary=%d backup=%d cancel=%d", primaryHits.Load(), backupHits.Load(), cancelHits.Load())
	}

	// 普通 500 仍应落为 failed 而非 uncertain
	ordRec := gatewayJobRequest(t, router, http.MethodPost, "/v1/videos/jobs", rawKey, map[string]any{"model": "org/video", "prompt": "ordinary500"})
	var ordSub VideoJobSnapshot
	_ = json.Unmarshal(ordRec.Body.Bytes(), &ordSub)
	ordDone := waitVideoJobTerminal(t, router, rawKey, ordSub.JobID)
	if ordDone.Status != "failed" || ordDone.ErrorCode == videoTerminationUnconfirmedCode || backupHits.Load() != 0 {
		t.Fatalf("普通 500 不应误标 uncertain 或切备: %+v backup=%d", ordDone, backupHits.Load())
	}

	// 普通 503 在取消确认后仍可切备成功
	sub503Rec := gatewayJobRequest(t, router, http.MethodPost, "/v1/videos/jobs", rawKey, map[string]any{"model": "org/video", "prompt": "ordinary503"})
	var sub503 VideoJobSnapshot
	_ = json.Unmarshal(sub503Rec.Body.Bytes(), &sub503)
	done503 := waitVideoJobTerminal(t, router, rawKey, sub503.JobID)
	if done503.Status != "completed" || backupHits.Load() != 1 || cancelHits.Load() != 1 {
		t.Fatalf("普通 503 经停止确认后应切换备节点成功: %+v backup=%d cancel=%d", done503, backupHits.Load(), cancelHits.Load())
	}
}

// TestS94Issue19SyncMediaFailoverRequiresStopConfirmation 覆盖议题 #19 同步图像/视频全部回退与阻断分支。
func TestS94Issue19SyncMediaFailoverRequiresStopConfirmation(t *testing.T) {
	cases := []struct {
		name      string
		modality  string
		path      string
		protocol  string
		model     string
		cancelPfx string
	}{
		{"图像同步", "image", "/v1/images/generations", "openai-image", "org/img-s94", "/v1/images/jobs/"},
		{"视频同步", "video", "/v1/videos/generations", "openai-video", "org/vid-s94", "/v1/videos/jobs/"},
	}

	for _, m := range cases {
		t.Run(m.name+"/已派发断流且取消返回404或unknown时绝不切备", func(t *testing.T) {
			var primaryPosts, backupPosts, cancelPosts atomic.Int32
			var seenJobID atomic.Value
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/cancel") {
					cancelPosts.Add(1)
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.WriteString(w, `{"status":"unknown"}`)
					return
				}
				primaryPosts.Add(1)
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				seenJobID.Store(body["nexus_job_id"])
				// 模拟已接收请求并开始长时推理，随后连接被对端劫持断开（EOF），但远端未确认停止。
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer primary.Close()

			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backupPosts.Add(1)
				if m.modality == "video" {
					w.Header().Set("Content-Type", "video/mp4")
					_, _ = w.Write(simulationVideo)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": base64.StdEncoding.EncodeToString(testTinyPNG)}}})
			}))
			defer backup.Close()

			svc, router, rawKey := setupS71GatewayMux(t, primary.URL, m.model, m.protocol)
			if m.modality == "video" {
				rawKey = setupS94VideoKey(t, svc)
				addGatewayVideoFixtureDeployment(t, svc, "backup-19", m.model, backup.URL, "2026-01-01T00:00:00Z")
			} else {
				addGatewayFixtureDeployment(t, svc, "backup-19", m.model, backup.URL)
				_, _ = svc.store.SQL.Exec("UPDATE recipe_deployments SET created_at=? WHERE id='dep-backup-19'", "2026-01-01T00:00:00Z")
			}
			_, _ = svc.store.SQL.Exec("UPDATE recipe_deployments SET created_at=? WHERE id='dep-s71'", "2099-12-31T00:00:00Z")
			strategy, retries := "failover", 1
			_, _ = svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{RoutingStrategy: &strategy, MaxRetries: &retries})

			rec := gatewayJobRequest(t, router, http.MethodPost, m.path, rawKey, map[string]any{
				"model": m.model, "prompt": "synthetic sync disconnect", "nexus_job_id": "forged-sync-id",
			})
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("未确认远端停止时应返回 502 uncertain 错误，实际 status=%d body=%s", rec.Code, rec.Body.String())
			}
			if rec.Header().Get("X-Nexus-Outcome") != "uncertain" || !strings.Contains(rec.Body.String(), "job_upstream_unconfirmed") {
				t.Fatalf("缺少结构化 uncertain 错误标记: header=%v body=%s", rec.Header(), rec.Body.String())
			}
			if primaryPosts.Load() != 1 || backupPosts.Load() != 0 || cancelPosts.Load() < 1 {
				t.Fatalf("未确认远端停止严禁切备节点: primary=%d backup=%d cancel=%d", primaryPosts.Load(), backupPosts.Load(), cancelPosts.Load())
			}
			jid, _ := seenJobID.Load().(string)
			if len(jid) != 24 || jid == "forged-sync-id" {
				t.Fatalf("同步请求应由网关生成受控 24 位内部 job_id: got=%q", jid)
			}
		})

		t.Run(m.name+"/已派发断流但远端明确确认stopped=true后允许切备成功", func(t *testing.T) {
			var primaryPosts, backupPosts, cancelPosts atomic.Int32
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/cancel") {
					cancelPosts.Add(1)
					id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, m.cancelPfx), "/cancel")
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"job_id": id, "status": "cancelled", "stopped": true})
					return
				}
				primaryPosts.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
			}))
			defer primary.Close()

			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backupPosts.Add(1)
				if m.modality == "video" {
					w.Header().Set("Content-Type", "video/mp4")
					_, _ = w.Write(simulationVideo)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": base64.StdEncoding.EncodeToString(testTinyPNG)}}})
			}))
			defer backup.Close()

			svc, router, rawKey := setupS71GatewayMux(t, primary.URL, m.model, m.protocol)
			if m.modality == "video" {
				rawKey = setupS94VideoKey(t, svc)
				addGatewayVideoFixtureDeployment(t, svc, "backup-ok", m.model, backup.URL, "2026-01-01T00:00:00Z")
			} else {
				addGatewayFixtureDeployment(t, svc, "backup-ok", m.model, backup.URL)
				_, _ = svc.store.SQL.Exec("UPDATE recipe_deployments SET created_at=? WHERE id='dep-backup-ok'", "2026-01-01T00:00:00Z")
			}
			_, _ = svc.store.SQL.Exec("UPDATE recipe_deployments SET created_at=? WHERE id='dep-s71'", "2099-12-31T00:00:00Z")
			strategy, retries := "failover", 1
			_, _ = svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{RoutingStrategy: &strategy, MaxRetries: &retries})

			rec := gatewayJobRequest(t, router, http.MethodPost, m.path, rawKey, map[string]any{"model": m.model, "prompt": "confirmed stop failover"})
			if rec.Code != http.StatusOK || primaryPosts.Load() != 1 || backupPosts.Load() != 1 || cancelPosts.Load() != 1 {
				t.Fatalf("确认远端 stopped=true 后应安全切备成功: code=%d primary=%d backup=%d cancel=%d body=%s",
					rec.Code, primaryPosts.Load(), backupPosts.Load(), cancelPosts.Load(), rec.Body.String())
			}
		})

		t.Run(m.name+"/连接建立前明确拒绝可直接安全切备", func(t *testing.T) {
			// 申请一个空闲端口并立即关闭，构造确定未派发的 connection refused 目标。
			deadLn, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			deadURL := "http://" + deadLn.Addr().String()
			_ = deadLn.Close()

			var backupPosts atomic.Int32
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backupPosts.Add(1)
				if m.modality == "video" {
					w.Header().Set("Content-Type", "video/mp4")
					_, _ = w.Write(simulationVideo)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": base64.StdEncoding.EncodeToString(testTinyPNG)}}})
			}))
			defer backup.Close()

			svc, router, rawKey := setupS71GatewayMux(t, deadURL, m.model, m.protocol)
			if m.modality == "video" {
				rawKey = setupS94VideoKey(t, svc)
				addGatewayVideoFixtureDeployment(t, svc, "backup-dial", m.model, backup.URL, "2026-01-01T00:00:00Z")
			} else {
				addGatewayFixtureDeployment(t, svc, "backup-dial", m.model, backup.URL)
				_, _ = svc.store.SQL.Exec("UPDATE recipe_deployments SET created_at=? WHERE id='dep-backup-dial'", "2026-01-01T00:00:00Z")
			}
			_, _ = svc.store.SQL.Exec("UPDATE recipe_deployments SET created_at=? WHERE id='dep-s71'", "2099-12-31T00:00:00Z")
			strategy, retries := "failover", 1
			_, _ = svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{RoutingStrategy: &strategy, MaxRetries: &retries})

			rec := gatewayJobRequest(t, router, http.MethodPost, m.path, rawKey, map[string]any{"model": m.model, "prompt": "dial refused before dispatch"})
			if rec.Code != http.StatusOK || backupPosts.Load() != 1 {
				t.Fatalf("连接前明确拒绝应直接切备成功: code=%d backup=%d body=%s", rec.Code, backupPosts.Load(), rec.Body.String())
			}
		})
	}
}

// TestS94Issue21AudioSchedulerClearLimitAndCrossDeploymentIsolation 覆盖议题 #21 全部场景：
// 1）显式 16 路清空回缺省后立即恢复默认 4 路与默认队列上限 8，第 5 路必须排队/超时；
// 2）同节点混部 ASR(max=1) 与 TTS(max=16) 时，高上限 TTS 绝不可覆写放宽低上限 ASR 的串行约束（ASR active 永不超过 1）；
// 3）配置缩容时允许既有在途任务有序结束，绝不超额放行新任务或排队任务。
func TestS94Issue21AudioSchedulerClearLimitAndCrossDeploymentIsolation(t *testing.T) {
	t.Run("清除并发参数16回落默认4且队列上限同步收缩", func(t *testing.T) {
		sched := newAudioScheduler(4, 2, 8)
		rel16, _, err := sched.acquireForDeployment(context.Background(), "node-21", "dep-tts", "tts", 20, 16)
		if err != nil {
			t.Fatalf("首次 16 路拿槽失败: %v", err)
		}
		rel16()

		// 清除并发参数（0 -> 回落默认 4 路）：前 4 路放行，第 5 路必须排队等待。
		var rels []func()
		for i := 0; i < 4; i++ {
			r, _, err := sched.acquireForDeployment(context.Background(), "node-21", "dep-tts", "tts", 20, 0)
			if err != nil {
				t.Fatalf("回落默认后第 %d 路应成功拿槽: %v", i+1, err)
			}
			rels = append(rels, r)
		}
		shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		_, _, err = sched.acquireForDeployment(shortCtx, "node-21", "dep-tts", "tts", 20, 0)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("清除 16 路配置后第 5 路必须按默认 4 路排队超时，实际 err=%v", err)
		}

		// 验证队列上限同样缩回 8（而非停留在 16*2=32）：填满 8 个等待者后第 9 个立即 429。
		waitCtx, cancelWaiters := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, _, wErr := sched.acquireForDeployment(waitCtx, "node-21", "dep-tts", "tts", 20, 0)
				if wErr == nil && r != nil {
					r()
				}
			}()
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			sched.mu.Lock()
			n := len(sched.nodes["node-21"].waiters)
			sched.mu.Unlock()
			if n == 8 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if _, _, qErr := sched.acquireForDeployment(context.Background(), "node-21", "dep-tts", "tts", 20, 0); !errors.Is(qErr, ErrAudioQueueFull) {
			t.Fatalf("缩回默认配置后排队满 8 个必须返回 ErrAudioQueueFull，实际 err=%v", qErr)
		}
		cancelWaiters()
		wg.Wait()
		for _, r := range rels {
			r()
		}
	})

	t.Run("同节点ASR上限1与TTS上限16交替释放绝不放宽ASR串行上限", func(t *testing.T) {
		sched := newAudioScheduler(4, 2, 8)
		relA, _, err := sched.acquireForDeployment(context.Background(), "node-mix", "dep-asr-1", "asr", 10, 1)
		if err != nil {
			t.Fatalf("ASR 请求 A 应立即拿槽: %v", err)
		}

		var asrActive, asrMaxObserved atomic.Int32
		asrActive.Store(1)
		asrMaxObserved.Store(1)

		releaseB := make(chan struct{})
		bStarted := make(chan struct{})
		cDone := make(chan struct{})
		dDone := make(chan struct{})

		// B、C 属于同一 ASR(max=1) 部署进入等待
		go func() {
			r, _, err := sched.acquireForDeployment(context.Background(), "node-mix", "dep-asr-1", "asr", 10, 1)
			if err != nil {
				t.Errorf("ASR B 拿槽失败: %v", err)
				return
			}
			cur := asrActive.Add(1)
			for {
				prev := asrMaxObserved.Load()
				if cur <= prev || asrMaxObserved.CompareAndSwap(prev, cur) {
					break
				}
			}
			close(bStarted)
			<-releaseB
			asrActive.Add(-1)
			r()
		}()
		go func() {
			defer close(cDone)
			r, _, err := sched.acquireForDeployment(context.Background(), "node-mix", "dep-asr-1", "asr", 10, 1)
			if err != nil {
				t.Errorf("ASR C 拿槽失败: %v", err)
				return
			}
			cur := asrActive.Add(1)
			for {
				prev := asrMaxObserved.Load()
				if cur <= prev || asrMaxObserved.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			asrActive.Add(-1)
			r()
		}()
		// 等 B、C 入队
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			sched.mu.Lock()
			wLen := len(sched.nodes["node-mix"].waiters)
			sched.mu.Unlock()
			if wLen == 2 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		// D 属于同节点 TTS(max=16) 部署：因已有排队项进入等待，不得覆写放宽 ASR 上限
		go func() {
			defer close(dDone)
			r, _, err := sched.acquireForDeployment(context.Background(), "node-mix", "dep-tts-16", "tts", 20, 16)
			if err != nil {
				t.Errorf("TTS D 拿槽失败: %v", err)
				return
			}
			time.Sleep(10 * time.Millisecond)
			r()
		}()
		for time.Now().Before(deadline) {
			sched.mu.Lock()
			wLen := len(sched.nodes["node-mix"].waiters)
			sched.mu.Unlock()
			if wLen == 3 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		// 释放 A：D（TTS）与最多 1 个 ASR（B）可被唤醒，绝不能同时唤醒 B+C 导致 ASR active=2！
		asrActive.Add(-1)
		relA()
		select {
		case <-bStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("释放 A 后 ASR B 未被及时唤醒")
		}
		// 保持 B 运行一小段时间观察 C 是否被非法同时放行
		time.Sleep(30 * time.Millisecond)
		if gotMax := asrMaxObserved.Load(); gotMax > 1 {
			t.Fatalf("高上限 TTS 覆写导致低上限 ASR 并发越界：ASR 峰值 active=%d，期望 <= 1", gotMax)
		}
		close(releaseB)
		<-cDone
		<-dDone
		if gotMax := asrMaxObserved.Load(); gotMax != 1 {
			t.Fatalf("全程 ASR 并发上限必须严格保持为 1，实际峰值=%d", gotMax)
		}
	})

	t.Run("运行中缩容允许既有请求结束且不新超额放行", func(t *testing.T) {
		sched := newAudioScheduler(4, 2, 8)
		var rels []func()
		for i := 0; i < 4; i++ {
			r, _, err := sched.acquireForDeployment(context.Background(), "node-shrink", "dep-s", "tts", 20, 4)
			if err != nil {
				t.Fatal(err)
			}
			rels = append(rels, r)
		}
		// 缩容为 2：当前 active=4 > 2，新请求必须排队，释放 1 个（active=3 仍 >=2）仍不放行，释放第 3 个（active=1 < 2）才放行。
		woken := make(chan struct{})
		go func() {
			r, _, err := sched.acquireForDeployment(context.Background(), "node-shrink", "dep-s", "tts", 20, 2)
			if err == nil && r != nil {
				close(woken)
				r()
			}
		}()
		time.Sleep(25 * time.Millisecond)
		rels[0]() // active=3
		rels[1]() // active=2
		select {
		case <-woken:
			t.Fatal("缩容至 2 后 active 仍为 2 不应提前放行新请求")
		case <-time.After(35 * time.Millisecond):
		}
		rels[2]() // active=1 < 2 -> 应放行
		select {
		case <-woken:
		case <-time.After(2 * time.Second):
			t.Fatal("active 降至缩容上限 2 以下后应放行等待请求")
		}
		rels[3]()
	})
}

// TestS94Issue25ImageReceiptAtomicPublishNoEarlyCompleted 覆盖议题 #25 并发可见性竞态：
// 1）利用 SQLite 写锁事务阻塞终态回执落盘期间，并发 GET、首次 SSE、首次 WS 与重复取消绝不可见到 completed/result；
// 2）释放锁放行落盘成功后，客户端才看到单调一次的 completed 与完整结果；
// 3）通过 SQLite TRIGGER 注入终态回执落盘失败，全程绝不闪现 completed/result，最终仅见 uncertain + job_receipt_unavailable。
func TestS94Issue25ImageReceiptAtomicPublishNoEarlyCompleted(t *testing.T) {
	t.Run("持久化阻塞窗口内GET与SSE与WS与重复取消绝不提前见completed_成功后发布一次", func(t *testing.T) {
		upStarted := make(chan struct{})
		upRelease := make(chan struct{})
		var startOnce sync.Once
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			startOnce.Do(func() { close(upStarted) })
			<-upRelease
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []any{map[string]any{"b64_json": base64.StdEncoding.EncodeToString(testTinyPNG)}},
			})
		}))
		defer up.Close()

		svc, router, rawKey := setupS71GatewayMux(t, up.URL, "org/img-25", "openai-image")
		srv := httptest.NewServer(router)
		defer srv.Close()

		subRec := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", rawKey, map[string]any{
			"model": "org/img-25", "prompt": "atomic publish ok", "delivery": "b64_json",
		})
		if subRec.Code != http.StatusAccepted {
			t.Fatalf("提交失败: %d %s", subRec.Code, subRec.Body.String())
		}
		job := gatewayJobDecode(t, subRec)
		<-upStarted

		// 持有 SQLite IMMEDIATE 写事务短暂阻塞终态回执写库，制造持久化在途窗口。
		tx, err := svc.store.SQL.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO gateway_image_job_receipts(id,key_id,model,mode,status,node_id,delivery,cached,error_code,created_at,updated_at)
			VALUES('lock-holder','k','m','live','completed','','b64_json',0,'','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}

		// 放行上游响应，让 worker 进入 finalizing 并阻塞于终态回执落盘。
		close(upRelease)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			j, ok := svc.imageJobs.get(job.JobID)
			if ok {
				j.mu.Lock()
				fin := j.finalizing
				j.mu.Unlock()
				if fin {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
		}

		// 窗口内并发校验：GET、重复取消、首次 SSE、首次 WS 都绝对不能观察到 completed 或 result。
		getRec := gatewayJobRequest(t, router, http.MethodGet, "/v1/images/jobs/"+job.JobID, rawKey, nil)
		getSnap := gatewayJobDecode(t, getRec)
		if imageJobTerminalStatus(getSnap.Status) || len(getSnap.Result) > 0 {
			_ = tx.Rollback()
			t.Fatalf("回执未持久化前 GET 提前泄漏终态或结果: %+v", getSnap)
		}

		cancelRec := gatewayJobRequest(t, router, http.MethodPost, job.CancelURL, rawKey, nil)
		cancelSnap := gatewayJobDecode(t, cancelRec)
		if imageJobTerminalStatus(cancelSnap.Status) || len(cancelSnap.Result) > 0 {
			_ = tx.Rollback()
			t.Fatalf("回执未持久化前重复取消提前泄漏终态或结果: %+v", cancelSnap)
		}

		// 建立真实 SSE 订阅，确认首事件为非终态，再释放写锁后收到唯一 completed 事件。
		sseReq, _ := http.NewRequest(http.MethodGet, srv.URL+job.EventsURL, nil)
		sseReq.Header.Set("Authorization", "Bearer "+rawKey)
		sseResp, err := http.DefaultClient.Do(sseReq)
		if err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		defer sseResp.Body.Close()

		// 建立真实 WS 订阅，确认首帧非终态。
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + job.WSURL + "?token=" + rawKey
		wsConn, _, err := websocket.Dial(context.Background(), wsURL, nil)
		if err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		defer wsConn.CloseNow()

		_, firstWSBytes, err := wsConn.Read(context.Background())
		if err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		var firstWSSnap ImageJobSnapshot
		if err := json.Unmarshal(firstWSBytes, &firstWSSnap); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if imageJobTerminalStatus(firstWSSnap.Status) || len(firstWSSnap.Result) > 0 {
			_ = tx.Rollback()
			t.Fatalf("回执未持久化前首次 WS 提前泄漏终态或结果: %+v", firstWSSnap)
		}

		// 释放 SQLite 写锁，允许终态回执原子落盘并发布。
		_ = tx.Rollback()

		// 校验 SSE 流：首帧非终态，最终恰好一次 completed 且含有效结果。
		scanner := bufio.NewScanner(sseResp.Body)
		var sseSnaps []ImageJobSnapshot
		for scanner.Scan() {
			line := scanner.Text()
			if raw, ok := strings.CutPrefix(line, "data: "); ok {
				var sp ImageJobSnapshot
				if err := json.Unmarshal([]byte(raw), &sp); err == nil {
					sseSnaps = append(sseSnaps, sp)
				}
			}
		}
		if len(sseSnaps) < 2 {
			t.Fatalf("SSE 应至少先发非终态快照再发终态快照，实际 %+v", sseSnaps)
		}
		if imageJobTerminalStatus(sseSnaps[0].Status) || len(sseSnaps[0].Result) > 0 {
			t.Fatalf("SSE 首帧在持久化前泄露终态或结果: %+v", sseSnaps[0])
		}
		lastSSE := sseSnaps[len(sseSnaps)-1]
		if lastSSE.Status != "completed" || len(lastSSE.Result) == 0 {
			t.Fatalf("SSE 终帧应为 completed 且携带结果: %+v", lastSSE)
		}
		completedCount := 0
		for _, sp := range sseSnaps {
			if sp.Status == "completed" {
				completedCount++
			}
		}
		if completedCount != 1 {
			t.Fatalf("SSE 终态 completed 应仅发布一次，实际 %d", completedCount)
		}

		// 校验 WS 收到终态 completed
		var finalWS ImageJobSnapshot
		for {
			_, msgBytes, rErr := wsConn.Read(context.Background())
			if rErr != nil {
				break
			}
			var sp ImageJobSnapshot
			if json.Unmarshal(msgBytes, &sp) == nil {
				finalWS = sp
				if imageJobTerminalStatus(sp.Status) {
					break
				}
			}
		}
		if finalWS.Status != "completed" || len(finalWS.Result) == 0 {
			t.Fatalf("WS 终帧应为 completed 且含结果: %+v", finalWS)
		}
	})

	t.Run("注入终态持久化失败时全程绝不闪现completed_仅单调发布uncertain", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []any{map[string]any{"b64_json": base64.StdEncoding.EncodeToString(testTinyPNG)}},
			})
		}))
		defer up.Close()

		svc, router, rawKey := setupS71GatewayMux(t, up.URL, "org/img-25-fail", "openai-image")
		// 注入 SQLite TRIGGER：仅拦截终态 status='completed' 的 UPSERT，模拟终态回执落盘失败。
		if _, err := svc.store.SQL.Exec(`
			CREATE TRIGGER fail_terminal_image_receipt
			BEFORE UPDATE ON gateway_image_job_receipts
			WHEN NEW.status = 'completed'
			BEGIN
				SELECT RAISE(ABORT, 'synthetic terminal receipt failure');
			END;
		`); err != nil {
			t.Fatal(err)
		}

		subRec := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", rawKey, map[string]any{
			"model": "org/img-25-fail", "prompt": "inject receipt fail", "delivery": "b64_json",
		})
		if subRec.Code != http.StatusAccepted {
			t.Fatalf("提交失败: %d %s", subRec.Code, subRec.Body.String())
		}
		job := gatewayJobDecode(t, subRec)

		// 在整个执行到收敛过程中高频轮询 GET，确保全程从未观察到 completed 或 result。
		var final ImageJobSnapshot
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			sp := gatewayJobDecode(t, gatewayJobRequest(t, router, http.MethodGet, "/v1/images/jobs/"+job.JobID, rawKey, nil))
			if sp.Status == "completed" || len(sp.Result) > 0 {
				t.Fatalf("持久化失败场景绝不可提前观察到 completed 或 result: %+v", sp)
			}
			if imageJobTerminalStatus(sp.Status) {
				final = sp
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		if final.Status != "uncertain" || final.ErrorCode != "job_receipt_unavailable" || len(final.Result) != 0 {
			t.Fatalf("终态落盘失败后必须单调发布 uncertain 且无 result，实际 %+v", final)
		}
	})
}

// TestS94Issue26AsyncImageRawPNGDelivery 覆盖议题 #26：
// 合法裸 image/png 上游响应在异步 file_url 与 b64_json 两种交付模式下均可正常交付并被 SSE/WS/GET 合法 JSON 序列化。
func TestS94Issue26AsyncImageRawPNGDelivery(t *testing.T) {
	var mode atomic.Value
	mode.Store("raw_png")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load().(string) {
		case "raw_png":
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(testTinyPNG)
		case "bad_svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg"></svg>`)
		}
	}))
	defer up.Close()

	svc, router, rawKey := setupS71GatewayMux(t, up.URL, "org/img-raw-png", "openai-image")
	srv := httptest.NewServer(router)
	defer srv.Close()

	t.Run("delivery=file_url落盘真实PNG并交付可下载链接_绝不误报result_expired", func(t *testing.T) {
		rec := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", rawKey, map[string]any{
			"model": "org/img-raw-png", "prompt": "raw png to file url", "delivery": "file_url",
		})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("提交失败: %d %s", rec.Code, rec.Body.String())
		}
		job := gatewayJobDecode(t, rec)
		done := gatewayJobWait(t, router, rawKey, job.JobID)
		if done.Status != "completed" || done.ErrorCode != "" {
			t.Fatalf("裸 PNG file_url 交付不应失败或报 result_expired: %+v", done)
		}
		var result struct {
			Data []struct {
				URL      string `json:"url"`
				MimeType string `json:"mime_type"`
			} `json:"data"`
		}
		if err := json.Unmarshal(done.Result, &result); err != nil || len(result.Data) != 1 {
			t.Fatalf("file_url 结果不是合法 JSON 信封: err=%v raw=%s", err, string(done.Result))
		}
		if !strings.HasPrefix(result.Data[0].URL, "/v1/images/files/") || result.Data[0].MimeType != "image/png" {
			t.Fatalf("返回的文件链接或 MIME 异常: %+v", result.Data[0])
		}
		// 通过真实路由拉取该文件，核验字节与原始 PNG 完全一致。
		fileRec := gatewayJobRequest(t, router, http.MethodGet, result.Data[0].URL, rawKey, nil)
		if fileRec.Code != http.StatusOK || !bytes.Equal(fileRec.Body.Bytes(), testTinyPNG) {
			t.Fatalf("下载落盘 PNG 文件内容不匹配: code=%d len=%d", fileRec.Code, fileRec.Body.Len())
		}
	})

	t.Run("delivery=b64_json封装为合法JSON且SSE与GET均可完整序列化", func(t *testing.T) {
		rec := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", rawKey, map[string]any{
			"model": "org/img-raw-png", "prompt": "raw png to b64", "delivery": "b64_json",
		})
		if rec.Code != http.StatusAccepted {
			t.Fatalf("提交失败: %d %s", rec.Code, rec.Body.String())
		}
		job := gatewayJobDecode(t, rec)
		done := gatewayJobWait(t, router, rawKey, job.JobID)
		if done.Status != "completed" || done.ErrorCode != "" {
			t.Fatalf("裸 PNG b64_json 交付失败: %+v", done)
		}
		var result struct {
			Data []struct {
				B64      string `json:"b64_json"`
				MimeType string `json:"mime_type"`
			} `json:"data"`
		}
		if err := json.Unmarshal(done.Result, &result); err != nil || len(result.Data) != 1 {
			t.Fatalf("b64_json 结果不是合法 JSON 信封: err=%v raw=%s", err, string(done.Result))
		}
		decoded, err := base64.StdEncoding.DecodeString(result.Data[0].B64)
		if err != nil || !bytes.Equal(decoded, testTinyPNG) || result.Data[0].MimeType != "image/png" {
			t.Fatalf("b64_json 解码字节或 MIME 不匹配: err=%v mime=%q len=%d", err, result.Data[0].MimeType, len(decoded))
		}

		// 验证 SSE 读取已完成的裸 PNG 任务可正常 JSON 编码返回
		sseReq, _ := http.NewRequest(http.MethodGet, srv.URL+job.EventsURL, nil)
		sseReq.Header.Set("Authorization", "Bearer "+rawKey)
		sseResp, err := http.DefaultClient.Do(sseReq)
		if err != nil {
			t.Fatal(err)
		}
		sseBody, _ := io.ReadAll(sseResp.Body)
		sseResp.Body.Close()
		if !strings.Contains(string(sseBody), result.Data[0].B64) {
			t.Fatalf("SSE 输出缺少有效 b64_json 数据: %s", string(sseBody))
		}
	})

	t.Run("文件缓存容量不足时明确失败而非伪造completed与result_expired", func(t *testing.T) {
		origStore := svc.imageFiles
		svc.imageFiles = newImageFileStore(16, time.Minute) // 小于 69 字节 PNG，触发落盘容量失败
		defer func() { svc.imageFiles = origStore }()

		rec := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", rawKey, map[string]any{
			"model": "org/img-raw-png", "prompt": "store full", "delivery": "file_url",
		})
		job := gatewayJobDecode(t, rec)
		done := gatewayJobWait(t, router, rawKey, job.JobID)
		if done.Status != "failed" || done.ErrorCode != "image_file_store_failed" {
			t.Fatalf("文件缓存容量不足应明确返回 failed+image_file_store_failed，实际 %+v", done)
		}
	})

	t.Run("禁止SVG等非法MIME保持拦截策略", func(t *testing.T) {
		mode.Store("bad_svg")
		rec := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", rawKey, map[string]any{
			"model": "org/img-raw-png", "prompt": "bad svg", "delivery": "file_url",
		})
		job := gatewayJobDecode(t, rec)
		done := gatewayJobWait(t, router, rawKey, job.JobID)
		// 上游返回被禁止的 SVG 触发 validateModelResponse 拦截，绝不得放行 completed 或交付结果。
		if done.Status == "completed" || len(done.Result) > 0 || done.ErrorCode == "" {
			t.Fatalf("非法 SVG 响应必须被拦截且绝不交付结果，实际 %+v", done)
		}
		// 同时校验直接调用 normalizeAsyncImageResult 同样拒绝 SVG 与 HTML 多态载荷。
		if _, errCode, _ := svc.normalizeAsyncImageResult([]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), "image/svg+xml", "file_url"); errCode == "" {
			t.Fatal("normalizeAsyncImageResult 必须拒绝 image/svg+xml")
		}
	})
}

// TestS94Issue27QueuedCancellationFreesCapacityImmediately 覆盖议题 #27：
// 阻塞全部异步图片/视频工作协程、填满队列（确认 429）、取消全部排队任务后，立即提交新任务必须返回 202，
// 旧已取消任务永不被派发，队列位次准确排除已取消项。
func TestS94Issue27QueuedCancellationFreesCapacityImmediately(t *testing.T) {
	t.Run("异步图片队列满后全取消立即释放名额且旧任务不执行", func(t *testing.T) {
		workerEntered := make(chan struct{})
		releaseWorker := make(chan struct{})
		var enterOnce sync.Once
		var executedPrompts sync.Map
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/cancel") {
				id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/images/jobs/"), "/cancel")
				_ = json.NewEncoder(w).Encode(map[string]any{"job_id": id, "status": "cancelled", "stopped": true})
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			p, _ := body["prompt"].(string)
			executedPrompts.Store(p, true)
			if p == "blocker" {
				enterOnce.Do(func() { close(workerEntered) })
				<-releaseWorker
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"b64_json": base64.StdEncoding.EncodeToString(testTinyPNG)}}})
		}))
		defer up.Close()

		svc, router, rawKey := setupS71GatewayMux(t, up.URL, "org/img-27", "openai-image")
		svc.imageJobs = newImageJobManager(svc, 3, 1) // 队列容量 3，工作协程 1

		// 1. 提交 blocker 占住唯一 worker
		blockerRec := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", rawKey, map[string]any{"model": "org/img-27", "prompt": "blocker"})
		if blockerRec.Code != http.StatusAccepted {
			t.Fatalf("blocker 提交失败: %d", blockerRec.Code)
		}
		<-workerEntered

		// 2. 填满全部 3 个等待名额
		var queuedIDs []string
		for i := 0; i < 3; i++ {
			rec := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", rawKey, map[string]any{
				"model": "org/img-27", "prompt": fmt.Sprintf("cancelled-q-%d", i),
			})
			if rec.Code != http.StatusAccepted {
				t.Fatalf("排队项 %d 提交失败: %d %s", i, rec.Code, rec.Body.String())
			}
			sp := gatewayJobDecode(t, rec)
			if sp.QueuePosition != i+1 {
				t.Fatalf("排队项 %d 位次期望 %d，实际 %d", i, i+1, sp.QueuePosition)
			}
			queuedIDs = append(queuedIDs, sp.JobID)
		}

		// 3. 队列满时第 4 个等待任务必须返回 429
		fullRec := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", rawKey, map[string]any{"model": "org/img-27", "prompt": "overflow"})
		if fullRec.Code != http.StatusTooManyRequests {
			t.Fatalf("队列满时应返回 429，实际 %d %s", fullRec.Code, fullRec.Body.String())
		}

		// 4. 先取消队首项，校验剩余项位次前移；再取消其余全部等待任务
		c0 := gatewayJobDecode(t, gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs/"+queuedIDs[0]+"/cancel", rawKey, nil))
		if c0.Status != "cancelled" {
			t.Fatalf("取消排队任务 0 应立即返回 cancelled，实际 %+v", c0)
		}
		q1Snap := gatewayJobDecode(t, gatewayJobRequest(t, router, http.MethodGet, "/v1/images/jobs/"+queuedIDs[1], rawKey, nil))
		if q1Snap.QueuePosition != 1 {
			t.Fatalf("取消队首后原第 2 项位次应更新为 1，实际 %d", q1Snap.QueuePosition)
		}
		for _, qid := range queuedIDs[1:] {
			cs := gatewayJobDecode(t, gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs/"+qid+"/cancel", rawKey, nil))
			if cs.Status != "cancelled" {
				t.Fatalf("取消排队任务 %s 失败: %+v", qid, cs)
			}
		}

		// 5. worker 依然阻塞，此时立即提交新任务必须成功 202 且队列位次为 1
		freshRec := gatewayJobRequest(t, router, http.MethodPost, "/v1/images/jobs", rawKey, map[string]any{"model": "org/img-27", "prompt": "fresh-after-cancel"})
		if freshRec.Code != http.StatusAccepted {
			close(releaseWorker)
			t.Fatalf("全部取消排队项后新任务必须立即 202 入队，实际 %d %s", freshRec.Code, freshRec.Body.String())
		}
		fresh := gatewayJobDecode(t, freshRec)
		if fresh.QueuePosition != 1 {
			close(releaseWorker)
			t.Fatalf("新任务队列位次期望 1，实际 %d", fresh.QueuePosition)
		}

		// 放行 blocker，确认新任务执行完成，所有旧取消任务从未被派发
		close(releaseWorker)
		doneFresh := gatewayJobWait(t, router, rawKey, fresh.JobID)
		if doneFresh.Status != "completed" {
			t.Fatalf("新任务应正常执行完成，实际 %+v", doneFresh)
		}
		for i := 0; i < 3; i++ {
			if _, ran := executedPrompts.Load(fmt.Sprintf("cancelled-q-%d", i)); ran {
				t.Fatalf("已取消的排队图片任务 cancelled-q-%d 被错误派发执行", i)
			}
		}
	})

	t.Run("异步视频队列满后全取消立即释放名额且旧任务不执行", func(t *testing.T) {
		workerEntered := make(chan struct{})
		releaseWorker := make(chan struct{})
		var enterOnce sync.Once
		var executedPrompts sync.Map
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/cancel") {
				id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/videos/jobs/"), "/cancel")
				_ = json.NewEncoder(w).Encode(map[string]any{"job_id": id, "status": "cancelled", "stopped": true})
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			p, _ := body["prompt"].(string)
			executedPrompts.Store(p, true)
			if p == "v-blocker" {
				enterOnce.Do(func() { close(workerEntered) })
				<-releaseWorker
			}
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(simulationVideo)
		}))
		defer up.Close()

		svc, router, _ := setupS71GatewayMux(t, up.URL, "org/vid-27", "openai-video")
		rawKey := setupS94VideoKey(t, svc)
		svc.videoJobs = newVideoJobManager(svc, 3, 1)

		blockerRec := gatewayJobRequest(t, router, http.MethodPost, "/v1/videos/jobs", rawKey, map[string]any{"model": "org/vid-27", "prompt": "v-blocker"})
		if blockerRec.Code != http.StatusAccepted {
			t.Fatalf("v-blocker 提交失败: %d", blockerRec.Code)
		}
		<-workerEntered

		var queuedIDs []string
		for i := 0; i < 3; i++ {
			rec := gatewayJobRequest(t, router, http.MethodPost, "/v1/videos/jobs", rawKey, map[string]any{
				"model": "org/vid-27", "prompt": fmt.Sprintf("v-cancelled-%d", i),
			})
			if rec.Code != http.StatusAccepted {
				t.Fatalf("视频排队项 %d 提交失败: %d %s", i, rec.Code, rec.Body.String())
			}
			var sp VideoJobSnapshot
			_ = json.Unmarshal(rec.Body.Bytes(), &sp)
			queuedIDs = append(queuedIDs, sp.JobID)
		}

		fullRec := gatewayJobRequest(t, router, http.MethodPost, "/v1/videos/jobs", rawKey, map[string]any{"model": "org/vid-27", "prompt": "v-overflow"})
		if fullRec.Code != http.StatusTooManyRequests {
			close(releaseWorker)
			t.Fatalf("视频队列满时应返回 429，实际 %d", fullRec.Code)
		}

		for _, qid := range queuedIDs {
			cRec := gatewayJobRequest(t, router, http.MethodPost, "/v1/videos/jobs/"+qid+"/cancel", rawKey, nil)
			if cRec.Code != http.StatusOK {
				close(releaseWorker)
				t.Fatalf("取消排队视频任务失败: %d %s", cRec.Code, cRec.Body.String())
			}
		}

		freshRec := gatewayJobRequest(t, router, http.MethodPost, "/v1/videos/jobs", rawKey, map[string]any{"model": "org/vid-27", "prompt": "v-fresh"})
		if freshRec.Code != http.StatusAccepted {
			close(releaseWorker)
			t.Fatalf("全部取消视频排队项后新任务必须立即 202 入队，实际 %d %s", freshRec.Code, freshRec.Body.String())
		}
		var fresh VideoJobSnapshot
		_ = json.Unmarshal(freshRec.Body.Bytes(), &fresh)
		if fresh.QueuePosition != 1 {
			close(releaseWorker)
			t.Fatalf("新视频任务位次期望 1，实际 %d", fresh.QueuePosition)
		}

		close(releaseWorker)
		done := waitVideoJobTerminal(t, router, rawKey, fresh.JobID)
		if done.Status != "completed" {
			t.Fatalf("新视频任务应完成，实际 %+v", done)
		}
		for i := 0; i < 3; i++ {
			if _, ran := executedPrompts.Load(fmt.Sprintf("v-cancelled-%d", i)); ran {
				t.Fatalf("已取消的排队视频任务 v-cancelled-%d 被错误派发", i)
			}
		}
	})
}

// 静默引用 chi 与 sql，避免条件裁剪时误报未用导入。
var (
	_ chi.Router
	_ = sql.ErrNoRows
)
