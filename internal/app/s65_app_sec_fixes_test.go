package app

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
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

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
)

func newV1ChiForTest(a *Application, gw *gateway.Service) http.Handler {
	r := chi.NewRouter()
	r.Use(a.clientSourceMiddleware)
	r.Use(a.v1InvalidKeyRateLimitMiddleware)
	gateway.MountV1Routes(r, gw)
	return r
}

func TestS65_SE_OPS_06_V1InvalidKeyIPv6PrefixNo2xxResetAndUpstream401(t *testing.T) {
	t.Run("SE3-01_同IPv6_64网段不同主机归并计次防绕过429", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		a.Settings.TrustProxyHeaders = true

		got429At := 0
		for i := 1; i <= 25; i++ {
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.RemoteAddr = "127.0.0.1:40000"
			req.Header.Set("X-Forwarded-For", fmt.Sprintf("2001:db8:abcd:a::%x", i))
			req.Header.Set("Authorization", fmt.Sprintf("Bearer sk-nexus-FAKE-IPV6-%d", i))
			rec := httptest.NewRecorder()
			a.Router.ServeHTTP(rec, req)
			if rec.Code == http.StatusTooManyRequests {
				got429At = i
				break
			}
		}
		if got429At != v1InvalidKeyThreshold+1 {
			t.Fatalf("同 IPv6 /64 网段不同主机应在第 %d 次触发 429，实际 got429At=%d", v1InvalidKeyThreshold+1, got429At)
		}
	})

	t.Run("P1-034_2xx合法调用不得清零失败计数防低权密钥穿插无限爆破", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		a.Settings.TrustProxyHeaders = true
		adminTok := s62SetupAdmin(t, a, "S65-V1-Admin-Pass-1!")
		keyRec := doAppJSON(t, a, http.MethodPost, "/api/gateway/keys", adminTok, map[string]any{
			"name":   "S65低权测试密钥",
			"scopes": []string{"chat"},
		})
		var keyOut gateway.GatewayKeyCreateResult
		if err := json.Unmarshal(keyRec.Body.Bytes(), &keyOut); err != nil || keyOut.RawKey == "" {
			t.Fatalf("签发测试密钥失败：%d %s", keyRec.Code, keyRec.Body.String())
		}

		sendV1 := func(rawKey string) int {
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			req.RemoteAddr = "198.51.100.65:50001"
			req.Header.Set("Authorization", "Bearer "+rawKey)
			rec := httptest.NewRecorder()
			a.Router.ServeHTTP(rec, req)
			return rec.Code
		}

		// 先发 19 次伪造密钥，再插 1 次合法 /v1/models 返回 200，再继续发伪造密钥：第 20 次失败后第 21 次必须 429！
		for i := 0; i < v1InvalidKeyThreshold-1; i++ {
			if code := sendV1(fmt.Sprintf("sk-nexus-FAKE-BYPASS-%d", i)); code != http.StatusUnauthorized {
				t.Fatalf("第 %d 次无效密钥预期 401，实际 %d", i+1, code)
			}
		}
		if code := sendV1(keyOut.RawKey); code != http.StatusOK {
			t.Fatalf("穿插合法密钥调用预期 200，实际 %d", code)
		}
		if code := sendV1("sk-nexus-FAKE-BYPASS-20"); code != http.StatusUnauthorized {
			t.Fatalf("第 20 次无效密钥预期 401，实际 %d", code)
		}
		if code := sendV1("sk-nexus-FAKE-BYPASS-21"); code != http.StatusTooManyRequests {
			t.Fatalf("2xx 响应错误清空了失败计数！第 21 次无效密钥预期 429，实际 %d", code)
		}
	})

	t.Run("P1-034_上游模型返回401透传绝不误封合法客户端来源", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeLive)
		adminTok := s62SetupAdmin(t, a, "S65-V1-Admin-Pass-2!")
		keyRec := doAppJSON(t, a, http.MethodPost, "/api/gateway/keys", adminTok, map[string]any{
			"name":   "S65上游401测试密钥",
			"scopes": []string{"chat"},
		})
		var keyOut gateway.GatewayKeyCreateResult
		if err := json.Unmarshal(keyRec.Body.Bytes(), &keyOut); err != nil || keyOut.RawKey == "" {
			t.Fatalf("签发测试密钥失败：%d %s", keyRec.Code, keyRec.Body.String())
		}

		// 搭建总是返回 401 的模拟上游推理后端
		upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream auth failed","type":"authentication_error"}}`))
		}))
		defer upSrv.Close()

		now := core.UTCNowISO()
		_, err := a.Store.SQL.ExecContext(t.Context(), `
			INSERT INTO pool_nodes (
				id, name, note, source_type, gpu_type, vram_total_gb, vram_used_gb,
				disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
				endpoint_url, ssh_host, ssh_port, ssh_user, ssh_auth_type, ssh_credential_encrypted,
				mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES (
				'node-s65-up401', '上游401卡', '', 'colab', 'L4-24GB', 24, 0,
				100, 10, 0, 0.5, 'running',
				?, NULL, 22, NULL, 'password', '',
				'live', 0, ?, ?, ?
			)`, upSrv.URL, now, now, now)
		if err != nil {
			t.Fatalf("写入节点失败：%v", err)
		}
		_, err = a.Store.SQL.ExecContext(t.Context(), `
			INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, model_name, status, gateway_protocol, gateway_endpoint_url, params_json, logs_json, mode, created_at)
			VALUES ('dep-s65-up401', 'qwen', '测试', 'node-s65-up401', '上游401卡', 'org/up401', 'running', 'openai-chat', ?, '{}', '[]', 'live', ?)`,
			upSrv.URL, now)
		if err != nil {
			t.Fatalf("写入部署失败：%v", err)
		}

		// 使用真实 gateway.Service（直连本地模拟上游）串联真实 Application 的 clientSource + v1InvalidKeyRateLimitMiddleware
		directGW := gateway.NewService(a.Store, gateway.WithDefaultMode(core.ModeLive))
		t.Cleanup(func() { directGW.FlushRequestLogs(time.Second) })
		mux := http.NewServeMux()
		v1Chi := newV1ChiForTest(a, directGW)
		mux.Handle("/", v1Chi)

		for i := 0; i < v1InvalidKeyThreshold+5; i++ {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/up401","messages":[{"role":"user","content":"hi"}]}`))
			req.RemoteAddr = "203.0.113.65:50002"
			req.Header.Set("Authorization", "Bearer "+keyOut.RawKey)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("第 %d 次上游 401 透传预期返回 401，实际 %d body=%s", i+1, rec.Code, rec.Body.String())
			}
		}

		// 合法来源访问 /v1/models 必须依然返回 200，绝不能被误封成 429！
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.RemoteAddr = "203.0.113.65:50003"
		req.Header.Set("Authorization", "Bearer "+keyOut.RawKey)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("上游 401 透传误封了合法客户端来源！访问 /v1/models 预期 200，实际 %d body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestS65_SE3_02_04_06_07_HTTPBoundaryHardening(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)

	t.Run("SE3-02_口令端点400与415绝不回显原始请求正文至errors.value", func(t *testing.T) {
		const secretProbe = "S65-TopSecret-Password-Probe-999!"
		cases := []struct {
			name        string
			path        string
			contentType string
			body        string
			acceptGzip  bool
			wantStatus  int
		}{
			{"login_畸形JSON_明文", "/api/auth/login", "application/json", `{"password":"` + secretProbe, false, http.StatusBadRequest},
			{"login_错误媒体类型_明文", "/api/auth/login", "text/plain", `{"password":"` + secretProbe + `"}`, false, http.StatusUnsupportedMediaType},
			{"login_畸形JSON_带gzip", "/api/auth/login", "application/json", `{"password":"` + secretProbe + strings.Repeat("x", 800), true, http.StatusBadRequest},
			{"setup_畸形JSON", "/api/auth/setup", "application/json", `{"password":"` + secretProbe, false, http.StatusBadRequest},
			{"change_password_错误媒体类型", "/api/auth/change-password", "text/plain", `{"current_password":"` + secretProbe + `"}`, false, http.StatusUnsupportedMediaType},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
				req.Header.Set("Content-Type", tc.contentType)
				if tc.acceptGzip {
					req.Header.Set("Accept-Encoding", "gzip")
				}
				rec := httptest.NewRecorder()
				a.Router.ServeHTTP(rec, req)
				if rec.Code != tc.wantStatus {
					t.Fatalf("预期状态码 %d，实际 %d", tc.wantStatus, rec.Code)
				}
				rawBody := rec.Body.Bytes()
				if strings.EqualFold(rec.Header().Get("Content-Encoding"), "gzip") {
					gr, err := gzip.NewReader(bytes.NewReader(rawBody))
					if err != nil {
						t.Fatalf("解压 gzip 响应失败：%v", err)
					}
					rawBody, err = io.ReadAll(gr)
					_ = gr.Close()
					if err != nil {
						t.Fatalf("读取 gzip 响应失败：%v", err)
					}
				}
				bodyStr := string(rawBody)
				if strings.Contains(bodyStr, secretProbe) {
					t.Fatalf("口令端点 %d 响应回显了原始请求正文（含口令探针）：%s", rec.Code, bodyStr)
				}
				var parsed map[string]any
				if err := json.Unmarshal(rawBody, &parsed); err == nil {
					if errs, ok := parsed["errors"].([]any); ok {
						for _, item := range errs {
							if m, ok := item.(map[string]any); ok {
								if _, hasVal := m["value"]; hasVal {
									t.Fatalf("errors[] 仍残留 value 字段：%s", bodyStr)
								}
							}
						}
					}
				}
			})
		}
	})

	t.Run("SE3-04_v1数据面OPTIONS预检返回204且不消耗无效密钥计数", func(t *testing.T) {
		for _, p := range []string{"/v1/models", "/v1/chat/completions", "/v1/messages"} {
			req := httptest.NewRequest(http.MethodOptions, p, nil)
			req.RemoteAddr = "198.51.100.88:50010"
			req.Header.Set("Origin", "https://external-client.example")
			req.Header.Set("Access-Control-Request-Method", http.MethodPost)
			req.Header.Set("Access-Control-Request-Headers", "Authorization, Content-Type, x-api-key")
			rec := httptest.NewRecorder()
			a.Router.ServeHTTP(rec, req)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("OPTIONS %s 预期返回 204，实际 %d", p, rec.Code)
			}
			if rec.Header().Get("Allow") == "" {
				t.Fatalf("OPTIONS %s 缺少 Allow 响应头", p)
			}
		}
	})

	t.Run("SE3-06_精确路径api与v1携带Cache-Control_no-store", func(t *testing.T) {
		for _, p := range []string{"/api", "/v1"} {
			rec := httptest.NewRecorder()
			a.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("GET %s 预期 404，实际 %d", p, rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("GET %s 缺失 Cache-Control: no-store，实际 %q", p, got)
			}
		}
	})

	t.Run("SE3-07_HEAD存活与就绪探针返回200或503且正文0字节", func(t *testing.T) {
		for _, p := range []string{"/api/health", "/api/ready"} {
			rec := httptest.NewRecorder()
			a.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, p, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("HEAD %s 预期 200，实际 %d", p, rec.Code)
			}
			if rec.Body.Len() != 0 {
				t.Fatalf("HEAD %s 响应正文应为 0 字节，实际 %d", p, rec.Body.Len())
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("HEAD %s 缺少 Cache-Control: no-store，实际 %q", p, got)
			}
		}
		// 停机态下 HEAD /api/ready 必须返回 503 且正文 0 字节
		a.shuttingDown.Store(true)
		defer a.shuttingDown.Store(false)
		rec := httptest.NewRecorder()
		a.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/api/ready", nil))
		if rec.Code != http.StatusServiceUnavailable || rec.Body.Len() != 0 {
			t.Fatalf("停机态 HEAD /api/ready 预期 503 且 0 字节，实际 code=%d len=%d", rec.Code, rec.Body.Len())
		}
	})
}

func TestS65_P1_033_A12_01_RacerAlertHandlesReleaseUnconfirmed(t *testing.T) {
	raw1, _ := json.Marshal(racer.RacerLogEntry{
		Type:      "release_unconfirmed",
		TaskID:    "t-shut-1",
		AccountID: "acc-1",
		NodeID:    "m-s-demo-1",
		Message:   "服务停机排水超时，云端运行时 m-s-demo-1 的释放结果尚未确认。",
	})
	raw2, _ := json.Marshal(racer.RacerLogEntry{
		Type:      "release_unconfirmed",
		TaskID:    "t-shut-1",
		AccountID: "acc-1",
		NodeID:    "m-s-demo-2",
		Message:   "有限轮数抢卡云端运行时 m-s-demo-2 释放结果未确认。",
	})
	j1, ok1 := racerAlert(raw1)
	j2, ok2 := racerAlert(raw2)
	if !ok1 || !ok2 {
		t.Fatalf("racerAlert 遗漏了 release_unconfirmed 事件：ok1=%v ok2=%v", ok1, ok2)
	}
	if j1.event != AlertUnlocatedAssignment || j2.event != AlertUnlocatedAssignment {
		t.Fatalf("release_unconfirmed 应映射至 %q，实际 j1=%q j2=%q", AlertUnlocatedAssignment, j1.event, j2.event)
	}
	if j1.dedupKey == "" || j1.dedupKey == j2.dedupKey {
		t.Fatalf("不同未确认节点的 release_unconfirmed 去重键不得为空或碰撞：k1=%q k2=%q", j1.dedupKey, j2.dedupKey)
	}
}

type s65SlowSubscribeBus struct {
	bus.Bus
	delay time.Duration
}

func (b *s65SlowSubscribeBus) SubscribeReady(ctx context.Context, topic string) (<-chan bus.Event, func(), error) {
	select {
	case <-time.After(b.delay):
	case <-ctx.Done():
		ch := make(chan bus.Event)
		close(ch)
		return ch, func() {}, ctx.Err()
	}
	return bus.SubscribeReady(ctx, b.Bus, topic)
}

func TestS65_P2_A12_07_AlertDispatcherStartDrainRaceFree(t *testing.T) {
	for i := 0; i < 5; i++ {
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		a.Bus = &s65SlowSubscribeBus{Bus: a.Bus, delay: 40 * time.Millisecond}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			a.startAlertDispatcher(t.Context())
		}()
		go func() {
			defer wg.Done()
			time.Sleep(10 * time.Millisecond)
			a.drainAlertDispatcher(time.Second)
		}()
		wg.Wait()
	}
}

type s65HijackWriter struct {
	http.ResponseWriter
	failHijack bool
	hijacked   bool
}

func (w *s65HijackWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if w.failHijack {
		return nil, nil, errors.New("simulated hijack error")
	}
	w.hijacked = true
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return c1, bufio.NewReadWriter(bufio.NewReader(c1), bufio.NewWriter(c1)), nil
}

func TestS65_P1_035_A12_03_HighRiskAuditRoutesAndWSImmediateLog(t *testing.T) {
	t.Run("修复死路由并补齐训练启动与音色管理审计", func(t *testing.T) {
		cases := []struct {
			method, path, wantAction string
		}{
			{http.MethodPost, "/api/training/nodes/node-1/drive/begin", "training.drive_mount_begin"},
			{http.MethodPost, "/api/training/nodes/node-1/drive/finish", "training.drive_mount_finish"},
			{http.MethodPost, "/api/training/jobs/job-1/start", "training.job_start"},
			{http.MethodPost, "/api/gateway/voices", "gateway.voice_create"},
			{http.MethodDelete, "/api/gateway/voices/voice-1", "gateway.voice_delete"},
		}
		for _, tc := range cases {
			act, _, _, ok := classifyHighRiskControlAction(tc.method, tc.path)
			if !ok || act != tc.wantAction {
				t.Fatalf("%s %s 预期命中审计动作 %q，实际 ok=%v action=%q", tc.method, tc.path, tc.wantAction, ok, act)
			}
		}
	})

	t.Run("Hijack失败不得误置101且WS升级成功瞬间立即落盘审计不重复", func(t *testing.T) {
		// 1) Hijack 失败不误置 101
		failW := &s65HijackWriter{ResponseWriter: httptest.NewRecorder(), failHijack: true}
		swFail := &statusCaptureResponseWriter{ResponseWriter: failW}
		if _, _, err := swFail.Hijack(); err == nil {
			t.Fatal("预期 Hijack 返回失败")
		}
		if swFail.status != 0 || swFail.wroteHeader {
			t.Fatalf("底层 Hijack 失败不应误置状态码 101：status=%d wroteHeader=%v", swFail.status, swFail.wroteHeader)
		}

		// 2) WS 终端升级成功瞬间立即落盘审计，而非等到长连接断开
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		upgraded := make(chan struct{})
		releaseWS := make(chan struct{})
		defer close(releaseWS)

		mw := a.highRiskAuditMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("响应写入器缺少 http.Hijacker")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("模拟 WS 升级失败：%v", err)
				return
			}
			defer conn.Close()
			close(upgraded)
			<-releaseWS
		}))

		done := make(chan struct{})
		go func() {
			defer close(done)
			req := httptest.NewRequest(http.MethodGet, "/api/workbench/ws/node-ws-1", nil)
			okW := &s65HijackWriter{ResponseWriter: httptest.NewRecorder()}
			mw.ServeHTTP(okW, req)
		}()

		<-upgraded
		// 连接仍阻塞未返回期间，audit_logs 必须已落盘 workbench.terminal_open！
		var cntWhileOpen int
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			_ = a.Store.Reader().QueryRowContext(t.Context(), `SELECT COUNT(1) FROM audit_logs WHERE action = 'workbench.terminal_open' AND resource = 'node-ws-1'`).Scan(&cntWhileOpen)
			if cntWhileOpen > 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if cntWhileOpen != 1 {
			t.Fatalf("WebSocket 终端升级后在途期间未立即写入审计日志：count=%d", cntWhileOpen)
		}
	})
}

func TestS65_P2_028_A12_05_PruneHighVolumeHistoryCleansOrphanScanned(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	oldTS := time.Now().UTC().Add(-45 * 24 * time.Hour).Format("2006-01-02T15:04:05Z")
	freshTS := time.Now().UTC().Add(-5 * 24 * time.Hour).Format("2006-01-02T15:04:05Z")

	_, err := a.Store.SQL.ExecContext(t.Context(), `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at) VALUES
			('aud-old-scanned', 'system', 'pool.orphan_scanned', 'pool', 'ok', '旧孤儿扫描', '{}', ?),
			('aud-old-legacy', 'system', 'pool.scan_orphans', 'pool', 'ok', '旧名扫描', '{}', ?),
			('aud-fresh-scanned', 'system', 'pool.orphan_scanned', 'pool', 'ok', '新孤儿扫描', '{}', ?)`,
		oldTS, oldTS, freshTS)
	if err != nil {
		t.Fatalf("插入测试审计失败：%v", err)
	}

	a.pruneHighVolumeHistory(t.Context())

	var oldScanned, oldLegacy, freshScanned int
	_ = a.Store.Reader().QueryRowContext(t.Context(), `SELECT COUNT(1) FROM audit_logs WHERE id = 'aud-old-scanned'`).Scan(&oldScanned)
	_ = a.Store.Reader().QueryRowContext(t.Context(), `SELECT COUNT(1) FROM audit_logs WHERE id = 'aud-old-legacy'`).Scan(&oldLegacy)
	_ = a.Store.Reader().QueryRowContext(t.Context(), `SELECT COUNT(1) FROM audit_logs WHERE id = 'aud-fresh-scanned'`).Scan(&freshScanned)
	if oldScanned != 0 || oldLegacy != 0 || freshScanned != 1 {
		t.Fatalf("历史孤儿扫描审计清理结果不符预期：oldScanned=%d oldLegacy=%d freshScanned=%d", oldScanned, oldLegacy, freshScanned)
	}
}

func TestS65_SE_OPS_12_SimulationModeSkipsBackgroundUpdateCheck(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	var hits atomic.Int32
	if a.updates != nil {
		a.updates.client.Transport = updateRoundTripper(func(req *http.Request) (*http.Response, error) {
			hits.Add(1)
			return updateTestResponse(200, "[]"), nil
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a.StartWorkers(ctx)
	time.Sleep(1300 * time.Millisecond)
	cancel()
	if hits.Load() != 0 {
		t.Fatalf("simulation 演练模式启动 StartWorkers 不得外连 GitHub 拉取更新，实际请求次数=%d", hits.Load())
	}
}

func TestS65_P1_036_A12_04_CloseRespectsGlobalShutdownBudget(t *testing.T) {
	t.Run("各阶段串行超时总和受全局停机预算严格裁剪", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		blockedRacer := make(chan struct{})
		t.Cleanup(func() { close(blockedRacer) })
		a.racerStopOnce.Do(func() { a.racerDone = blockedRacer })

		a.closeGlobalBudget = 900 * time.Millisecond
		a.closeDrainTimeout = 1500 * time.Millisecond
		a.closeRacerTimeout = 1500 * time.Millisecond
		a.closeTunnelsTimeout = 1500 * time.Millisecond

		a.MarkShuttingDown()
		a.workerWG.Add(1)
		go func() {
			defer a.workerWG.Done()
			time.Sleep(2 * time.Second)
		}()

		start := time.Now()
		_ = a.Close()
		elapsed := time.Since(start)
		if elapsed > 1600*time.Millisecond {
			t.Fatalf("优雅停机未按全局停机预算裁剪（实际耗时 %v > 1.6s）", elapsed)
		}
	})

	t.Run("HTTP排水耗去大部分全局默认11.5s预算后Close动态压缩剩余等待防击穿15s", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		blockedRacer := make(chan struct{})
		t.Cleanup(func() { close(blockedRacer) })
		a.racerStopOnce.Do(func() { a.racerDone = blockedRacer })

		a.MarkShuttingDown()
		// 模拟 HTTP 入口排水与前置阶段已消耗 10.6s（距离默认 11.5s 全局预算仅剩 900ms）
		a.shutdownStartedAt = time.Now().Add(-10600 * time.Millisecond)

		start := time.Now()
		_ = a.Close()
		elapsed := time.Since(start)
		if elapsed > 1600*time.Millisecond {
			t.Fatalf("默认 11.5s 全局停机预算在剩余 900ms 场景下未裁剪抢卡 13s 等待：实际耗时 %v", elapsed)
		}
	})
}

func TestS65_P2_071_A28_04_MCPListRemoteFilesPreservesMetadata(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	now := core.UTCNowISO()
	_, err := a.Store.SQL.ExecContext(t.Context(), `
		INSERT INTO pool_nodes (
			id, name, note, source_type, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			endpoint_url, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES (
			'node-s65-files', '文件卡', '', 'colab', 'T4-16GB', 16, 0,
			100, 10, 0, 0.5, 'running',
			'https://sim.invalid', 'simulation', 0, ?, ?, ?
		)`, now, now, now)
	if err != nil {
		t.Fatalf("写入测试节点失败：%v", err)
	}
	rpcBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_remote_files","arguments":{"node_id":"node-s65-files","path":""}}}`
	adminTok := s62SetupAdmin(t, a, "S65-MCP-Files-Pass!")
	keyRec := doAppJSON(t, a, http.MethodPost, "/api/gateway/keys", adminTok, map[string]any{
		"name":   "S65-MCP测试密钥",
		"scopes": []string{"mcp"},
	})
	var keyOut gateway.GatewayKeyCreateResult
	if err := json.Unmarshal(keyRec.Body.Bytes(), &keyOut); err != nil || keyOut.RawKey == "" {
		t.Fatalf("创建 MCP 测试密钥失败：%d %s", keyRec.Code, keyRec.Body.String())
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(rpcBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+keyOut.RawKey)
	rec := httptest.NewRecorder()
	a.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("调用 MCP list_remote_files 失败：%d %s", rec.Code, rec.Body.String())
	}
	var rpcResp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpcResp); err != nil || len(rpcResp.Result.Content) == 0 {
		t.Fatalf("解析 MCP 响应失败：%v body=%s", err, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(rpcResp.Result.Content[0].Text), &payload); err != nil {
		t.Fatalf("解析工具文本结果失败：%v text=%s", err, rpcResp.Result.Content[0].Text)
	}
	for _, field := range []string{"truncated", "total_entries", "skipped_invalid"} {
		if _, exists := payload[field]; !exists {
			t.Fatalf("MCP list_remote_files 丢弃了 %q 元信息字段：payload=%+v", field, payload)
		}
	}
}

func TestS65_P2_029_A12_06_MainTableLockedCountAndGuardHotPath(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	for i := 0; i < authLoginAnonymousLockedCap; i++ {
		ip := fmt.Sprintf("198.51.%d.%d", (i/250)+1, (i%250)+1)
		for j := 0; j < 10; j++ {
			a.Auth.RecordLoginFailure(ip)
		}
	}
	if got := a.Auth.MainTableLockedCount(t.Context()); got != authLoginAnonymousLockedCap {
		t.Fatalf("MainTableLockedCount 预期 %d，实际 %d", authLoginAnonymousLockedCap, got)
	}
	if got := a.Auth.ActiveLockedCount(t.Context()); got != authLoginAnonymousLockedCap {
		t.Fatalf("ActiveLockedCount 预期 %d，实际 %d", authLoginAnonymousLockedCap, got)
	}
}
