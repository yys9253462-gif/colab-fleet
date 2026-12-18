package colab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func overrideAsyncTimingForTest(t *testing.T, pollInterval, minBudget, abandonBudget time.Duration) {
	t.Helper()
	origPoll := publicOpPollInterval
	origMin := cliAsyncMinWaitBudget
	origAbandon := cliAsyncAbandonWaitBudget
	origDel := cliAsyncAbandonDeleteTimeout
	publicOpPollInterval = pollInterval
	if minBudget > 0 {
		cliAsyncMinWaitBudget = minBudget
	}
	if abandonBudget > 0 {
		cliAsyncAbandonWaitBudget = abandonBudget
	}
	cliAsyncAbandonDeleteTimeout = 5 * time.Second
	t.Cleanup(func() {
		publicOpPollInterval = origPoll
		cliAsyncMinWaitBudget = origMin
		cliAsyncAbandonWaitBudget = origAbandon
		cliAsyncAbandonDeleteTimeout = origDel
	})
}

func TestS58PublicRuntimeConnectionEndpointCompatAndRuntimeIDPreserved(t *testing.T) {
	exp := time.Now().UTC().Add(time.Hour)

	// 1. 不含 connectionInfo.endpoint 时，assignment() 与 assignmentWithRuntimeID() 均回退 runtimeId。
	rtNoConnEP := publicRuntime{
		Name: "runtimes/nexus-compat-01",
		Spec: publicRuntimeSpec{Variant: "VARIANT_GPU", Accelerator: "G4", Shape: "SHAPE_STANDARD"},
	}
	rtNoConnEP.Connection.URL = "https://runtime.example.invalid"
	rtNoConnEP.Connection.Token = "tok-1"
	rtNoConnEP.Connection.Expires = exp

	a1, err := rtNoConnEP.assignment()
	if err != nil || a1.Endpoint != "nexus-compat-01" || a1.PublicRuntimeID != "nexus-compat-01" || a1.AllocChannel != AllocChannelAsyncV1Beta {
		t.Fatalf("无 connectionInfo.endpoint 兼容失败：a=%+v err=%v", a1, err)
	}
	a2, err := rtNoConnEP.assignmentWithRuntimeID()
	if err != nil || a2.Endpoint != "nexus-compat-01" || a2.PublicRuntimeID != "nexus-compat-01" {
		t.Fatalf("assignmentWithRuntimeID 回退失败：a=%+v err=%v", a2, err)
	}

	// 2. 包含真实隧道端点 connectionInfo.endpoint 时：
	//    assignment() 保持 Endpoint==id 确保旧 public_api 单测零回归；
	//    assignmentWithRuntimeID() 取真实隧道端点同时保留 PublicRuntimeID。
	rtWithConnEP := rtNoConnEP
	rtWithConnEP.Connection.Endpoint = "gpu-g4-s-real9988"

	compat, err := rtWithConnEP.assignment()
	if err != nil || compat.Endpoint != "nexus-compat-01" || compat.PublicRuntimeID != "nexus-compat-01" {
		t.Fatalf("publicRuntime.assignment() 必须保持向后兼容 Endpoint==id：%+v err=%v", compat, err)
	}
	rich, err := rtWithConnEP.assignmentWithRuntimeID()
	if err != nil || rich.Endpoint != "gpu-g4-s-real9988" || rich.PublicRuntimeID != "nexus-compat-01" || rich.AllocChannel != AllocChannelAsyncV1Beta {
		t.Fatalf("assignmentWithRuntimeID 未正确提取真实隧道端点：%+v err=%v", rich, err)
	}

	// 3. 单规格卡（G4/L4/H100/V5E1/V6E1）即使传 highMem=true 也必须对齐 SHAPE_STANDARD；T4/A100 映射 SHAPE_HIGHMEM。
	for _, tc := range []struct {
		accel       string
		highMem     bool
		wantVariant string
		wantShape   string
	}{
		{"G4", true, "VARIANT_GPU", "SHAPE_STANDARD"},
		{"L4", true, "VARIANT_GPU", "SHAPE_STANDARD"},
		{"H100", true, "VARIANT_GPU", "SHAPE_STANDARD"},
		{"V5E1", true, "VARIANT_TPU", "SHAPE_STANDARD"},
		{"V6E1", true, "VARIANT_TPU", "SHAPE_STANDARD"},
		{"T4", true, "VARIANT_GPU", "SHAPE_HIGHMEM"},
		{"A100", true, "VARIANT_GPU", "SHAPE_HIGHMEM"},
		{"T4", false, "VARIANT_GPU", "SHAPE_STANDARD"},
	} {
		spec := publicRuntimeSpecFor(tc.accel, tc.highMem)
		if spec.Variant != tc.wantVariant || spec.Shape != tc.wantShape {
			t.Fatalf("%s highMem=%v 规格映射错误：got=%+v wantVariant=%s wantShape=%s", tc.accel, tc.highMem, spec, tc.wantVariant, tc.wantShape)
		}
	}
}

func TestS58CLIAsyncAllocateSuccessViaProxyPersistsRealEndpointAndDeleteFallback(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const wantProj = "colab-nexus-async001"
	var (
		mu              sync.Mutex
		createdID       string
		seenSpecs       atomic.Int32
		seenSyncAssign  atomic.Int32
		seenOpPolls     atomic.Int32
		seenDeleteCalls atomic.Int32
		refreshCalls    atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/token":
			refreshCalls.Add(1)
			_, _ = w.Write([]byte(`{"access_token":"ya29.async-refreshed","expires_in":3600,"token_type":"Bearer"}`))
		case r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.URL.Path == "/tun/m/assign":
			seenSyncAssign.Add(1)
			http.Error(w, "should not hit sync assign", http.StatusInternalServerError)
		case r.URL.Path == "/v1beta/runtimespecs":
			seenSpecs.Add(1)
			http.Error(w, "should skip runtimespecs preflight", http.StatusInternalServerError)
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			if r.Header.Get(HeaderGoogleUserProject) != wantProj {
				t.Errorf("POST /v1beta/runtimes 缺少配额项目头：%q", r.Header.Get(HeaderGoogleUserProject))
			}
			var body struct {
				RuntimeSpec publicRuntimeSpec `json:"runtimeSpec"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			// G4 单规格卡传 highMem=true 时必须仍发 SHAPE_STANDARD。
			if body.RuntimeSpec.Accelerator != "G4" || body.RuntimeSpec.Shape != "SHAPE_STANDARD" {
				t.Errorf("G4 规格映射错误：%+v", body.RuntimeSpec)
			}
			mu.Lock()
			createdID = r.URL.Query().Get("runtimeId")
			mu.Unlock()
			_, _ = w.Write([]byte(`{"name":"operations/async-g4-001","done":false}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/async-g4-001":
			if r.Header.Get(HeaderGoogleUserProject) != wantProj {
				t.Errorf("轮询操作缺少配额项目头")
			}
			if seenOpPolls.Add(1) < 3 {
				_, _ = w.Write([]byte(`{"name":"operations/async-g4-001","done":false}`))
				return
			}
			_, _ = w.Write([]byte(`{"name":"operations/async-g4-001","done":true}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
			mu.Lock()
			id := createdID
			mu.Unlock()
			if r.URL.Path != "/v1beta/runtimes/"+id {
				http.NotFound(w, r)
				return
			}
			resp := map[string]any{
				"name": "runtimes/" + id,
				"runtimeSpec": map[string]any{
					"variant":     "VARIANT_GPU",
					"accelerator": "G4",
					"shape":       "SHAPE_STANDARD",
				},
				"connectionInfo": map[string]any{
					"endpoint":   "gpu-g4-s-async001",
					"url":        "https://gpu-g4-s-async001.colab.example",
					"token":      "rt-token-g4-001",
					"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
			if r.Header.Get(HeaderGoogleUserProject) != wantProj || r.URL.Query().Get("allowMissing") != "true" {
				t.Errorf("DeletePublicRuntime 头或参数异常：hdr=%q query=%q", r.Header.Get(HeaderGoogleUserProject), r.URL.RawQuery)
			}
			n := seenDeleteCalls.Add(1)
			if n == 1 {
				// 验证 DeletePublicRuntime 遇 401 自动刷新令牌重试。
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`))
				return
			}
			if r.Header.Get("Authorization") != "Bearer ya29.async-refreshed" {
				t.Errorf("DeletePublicRuntime 401 重试未使用新令牌：%q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{}`))
		default:
			t.Errorf("未预期请求：%s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)

	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.async-valid",
		"refresh_token": "rt-async",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-async",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("async@example.com")
	p.SetQuotaProject(wantProj)

	var dialCalls atomic.Int32
	proxyDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCalls.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}

	rec := &AllocationReceipt{}
	sess, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-async-g4", "G4", true, proxyDial, rec)
	if err != nil {
		t.Fatalf("原生异步抢卡失败：%v", err)
	}
	mu.Lock()
	wantRuntimeID := createdID
	mu.Unlock()
	if sess == nil || sess.Endpoint != "gpu-g4-s-async001" || sess.PublicRuntimeID != wantRuntimeID || sess.AllocChannel != AllocChannelAsyncV1Beta {
		t.Fatalf("异步胜出会话字段异常：%+v wantRuntimeID=%s", sess, wantRuntimeID)
	}
	if rec.AllocChannel != AllocChannelAsyncV1Beta || rec.PublicRuntimeID != wantRuntimeID {
		t.Fatalf("AllocationReceipt 未记录异步通道或运行时编号：%+v", rec)
	}
	if seenSpecs.Load() != 0 || seenSyncAssign.Load() != 0 || seenOpPolls.Load() != 3 || dialCalls.Load() == 0 {
		t.Fatalf("请求统计异常：specs=%d sync=%d polls=%d dials=%d", seenSpecs.Load(), seenSyncAssign.Load(), seenOpPolls.Load(), dialCalls.Load())
	}

	// 验证落盘 sessions.json 写入真实隧道端点 gpu-g4-s-async001。
	rawSess, err := os.ReadFile(filepath.Join(home, "sessions.json"))
	if err != nil {
		t.Fatalf("未生成 sessions.json：%v", err)
	}
	var doc map[string]cliSessionStateFileEntry
	if err := json.Unmarshal(rawSess, &doc); err != nil {
		t.Fatal(err)
	}
	entry := doc["nexus-async-g4"]
	if entry.Endpoint != "gpu-g4-s-async001" || entry.Token != "rt-token-g4-001" || entry.URL != "https://gpu-g4-s-async001.colab.example" {
		t.Fatalf("sessions.json 内容与预期不符：%+v", entry)
	}

	// 验证释放兜底 DeletePublicRuntime（含 401 自动刷新令牌重试）。
	if err := p.DeletePublicRuntime(t.Context(), wantRuntimeID); err != nil {
		t.Fatalf("DeletePublicRuntime 失败：%v", err)
	}
	if seenDeleteCalls.Load() != 2 || refreshCalls.Load() != 1 {
		t.Fatalf("DeletePublicRuntime 重试统计异常：deletes=%d refreshes=%d", seenDeleteCalls.Load(), refreshCalls.Load())
	}
	assertPoisonNotCalled(t, marker)
}

func TestS58CLIAsync403And404InvalidateCacheAndSeamlessFallbackToSync(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		body       string
	}{
		{
			name:       "403_SERVICE_DISABLED无缝回退同步",
			statusCode: http.StatusForbidden,
			body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Service disabled","details":[{"reason":"SERVICE_DISABLED"}]}}`,
		},
		{
			name:       "404_配额项目被删无缝回退同步",
			statusCode: http.StatusNotFound,
			body:       `{"error":{"code":404,"status":"NOT_FOUND","message":"Project not found"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := makePrivateCLIHome(t)
			marker := filepath.Join(t.TempDir(), "poison.log")
			bin := makePoisonCLIBin(t, marker)

			var asyncHits, syncPostHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/tun/m/assignments":
					_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
				case r.URL.Path == "/tun/m/ccu-info":
					_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":200,"consumptionRateHourly":0,"assignmentsCount":0}`))
				case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
					asyncHits.Add(1)
					w.WriteHeader(tc.statusCode)
					_, _ = w.Write([]byte(tc.body))
				case r.URL.Path == "/tun/m/assign":
					if r.Method == http.MethodGet {
						_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-fb"}`))
						return
					}
					syncPostHits.Add(1)
					_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"G4","endpoint":"m-s-sync-fallback","variant":1,"runtimeProxyInfo":{"token":"sync-tok","tokenExpiresInSeconds":3600,"url":"https://sync-fb.example"}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
			overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
			writeTestKeyringFile(t, home, "", map[string]any{
				"token":         "ya29.fb-valid",
				"refresh_token": "rt-fb",
				"token_uri":     DefaultGoogleTokenURL,
				"client_id":     "cid-fb",
				"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})

			p, err := NewCLIProfile(bin, home)
			if err != nil {
				t.Fatal(err)
			}
			p.SetVerifiedIdentity("fb@example.com")
			p.SetQuotaProject("colab-nexus-stale001")

			var staleProject, staleReason string
			p.SetOnQuotaProjectStale(func(projectID, reason string) {
				staleProject = projectID
				staleReason = reason
			})

			rec := &AllocationReceipt{}
			sess, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-fb-g4", "G4", false, nil, rec)
			if err != nil {
				t.Fatalf("异步 403/404 应无缝降级同步拿卡，不应报错：%v", err)
			}
			if sess == nil || sess.Endpoint != "m-s-sync-fallback" || sess.AllocChannel != AllocChannelSyncTunnel {
				t.Fatalf("降级后会话字段异常：%+v", sess)
			}
			if asyncHits.Load() != 1 || syncPostHits.Load() != 1 {
				t.Fatalf("预期先异步 1 次再回退同步 1 次，实际 async=%d sync=%d", asyncHits.Load(), syncPostHits.Load())
			}
			if p.QuotaProject() != "" {
				t.Fatalf("失效后应自动清空配额项目缓存，实际：%q", p.QuotaProject())
			}
			if staleProject != "colab-nexus-stale001" || staleReason == "" {
				t.Fatalf("未触发配额失效回调：proj=%q reason=%q", staleProject, staleReason)
			}
			if !rec.QuotaProjectStale || rec.AsyncFallbackReason == "" || rec.AllocChannel != AllocChannelSyncTunnel {
				t.Fatalf("回执未完整记录降级状态：%+v", rec)
			}
			assertPoisonNotCalled(t, marker)
		})
	}
}

func TestS58CLIAsyncEnvKillSwitchForcesSyncTunnel(t *testing.T) {
	for _, val := range []string{"off", "0", "false"} {
		t.Run("env="+val, func(t *testing.T) {
			t.Setenv(cliAsyncAllocEnv, val)
			home := makePrivateCLIHome(t)
			marker := filepath.Join(t.TempDir(), "poison.log")
			bin := makePoisonCLIBin(t, marker)

			var asyncHits, syncHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/tun/m/assignments":
					_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
				case r.URL.Path == "/tun/m/ccu-info":
					_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":0}`))
				case r.URL.Path == "/v1beta/runtimes":
					asyncHits.Add(1)
					http.Error(w, "async disabled", http.StatusInternalServerError)
				case r.URL.Path == "/tun/m/assign":
					if r.Method == http.MethodGet {
						_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-ks"}`))
						return
					}
					syncHits.Add(1)
					_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"T4","endpoint":"m-s-sync-ks","variant":1,"runtimeProxyInfo":{"token":"tok-ks","tokenExpiresInSeconds":3600,"url":"https://ks.example"}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
			overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
			writeTestKeyringFile(t, home, "", map[string]any{
				"token":         "ya29.ks-async",
				"refresh_token": "rt-ks",
				"token_uri":     DefaultGoogleTokenURL,
				"client_id":     "cid-ks",
				"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})

			p, err := NewCLIProfile(bin, home)
			if err != nil {
				t.Fatal(err)
			}
			p.SetVerifiedIdentity("ks@example.com")
			p.SetQuotaProject("colab-nexus-ks00001")

			rec := &AllocationReceipt{}
			sess, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-ks-t4", "T4", false, nil, rec)
			if err != nil || sess == nil || sess.AllocChannel != AllocChannelSyncTunnel || rec.AllocChannel != AllocChannelSyncTunnel {
				t.Fatalf("关闭异步开关后应走同步通道：sess=%+v rec=%+v err=%v", sess, rec, err)
			}
			if asyncHits.Load() != 0 || syncHits.Load() != 1 {
				t.Fatalf("关闭开关后不得访问公开异步接口：async=%d sync=%d", asyncHits.Load(), syncHits.Load())
			}
			assertPoisonNotCalled(t, marker)
		})
	}
}

func TestS58CLIAsyncCancelWaitsOperationAndDeletesRuntimeOrMarksUnconfirmed(t *testing.T) {
	t.Run("取消后等操作落定并删卡确认404不误报待核对", func(t *testing.T) {
		home := makePrivateCLIHome(t)
		marker := filepath.Join(t.TempDir(), "poison.log")
		bin := makePoisonCLIBin(t, marker)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var (
			mu        sync.Mutex
			runtimeID string
			polls     atomic.Int32
			deletes   atomic.Int32
			getChecks atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			id := runtimeID
			mu.Unlock()
			switch {
			case r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			case r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":0}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				mu.Lock()
				runtimeID = r.URL.Query().Get("runtimeId")
				mu.Unlock()
				_, _ = w.Write([]byte(`{"name":"operations/op-cancel-ok","done":false}`))
			case r.URL.Path == "/v1/operations/op-cancel-ok":
				n := polls.Add(1)
				if n == 1 {
					cancel()
					_, _ = w.Write([]byte(`{"name":"operations/op-cancel-ok","done":false}`))
					return
				}
				_, _ = w.Write([]byte(`{"name":"operations/op-cancel-ok","done":true}`))
			case id != "" && r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/"+id:
				deletes.Add(1)
				_, _ = w.Write([]byte(`{}`))
			case id != "" && r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+id:
				getChecks.Add(1)
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)
		writeTestKeyringFile(t, home, "", map[string]any{
			"token":         "ya29.cancel-ok",
			"refresh_token": "rt-cancel",
			"token_uri":     DefaultGoogleTokenURL,
			"client_id":     "cid-cancel",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})

		p, err := NewCLIProfile(bin, home)
		if err != nil {
			t.Fatal(err)
		}
		p.SetVerifiedIdentity("cancel@example.com")
		p.SetQuotaProject("colab-nexus-cancel01")

		_, err = p.AllocateConcurrentWithReceipt(ctx, "nexus-cancel-g4", "G4", false, nil, &AllocationReceipt{})
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) || !isVerifiedNoExtraError(err) {
			t.Fatalf("取消并清理 404 后应返回带 VerifiedNoExtra 的取消错误，实际：%v", err)
		}
		if polls.Load() < 2 || deletes.Load() != 1 || getChecks.Load() != 1 {
			t.Fatalf("防双扣清理流程次数不符：polls=%d deletes=%d gets=%d", polls.Load(), deletes.Load(), getChecks.Load())
		}
		assertPoisonNotCalled(t, marker)
	})

	t.Run("取消后删除失败或无法确认404必须返回ErrRuntimeCleanupUnconfirmed", func(t *testing.T) {
		home := makePrivateCLIHome(t)
		marker := filepath.Join(t.TempDir(), "poison.log")
		bin := makePoisonCLIBin(t, marker)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var (
			mu        sync.Mutex
			runtimeID string
			polls     atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			id := runtimeID
			mu.Unlock()
			switch {
			case r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			case r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":0}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				mu.Lock()
				runtimeID = r.URL.Query().Get("runtimeId")
				mu.Unlock()
				_, _ = w.Write([]byte(`{"name":"operations/op-cancel-fail","done":false}`))
			case r.URL.Path == "/v1/operations/op-cancel-fail":
				if polls.Add(1) == 1 {
					cancel()
					_, _ = w.Write([]byte(`{"name":"operations/op-cancel-fail","done":false}`))
					return
				}
				_, _ = w.Write([]byte(`{"name":"operations/op-cancel-fail","done":true}`))
			case id != "" && r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/"+id:
				// 模拟删除接口返回 500 故障，无法确认已释放！
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":500,"status":"INTERNAL","message":"delete failed"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)
		writeTestKeyringFile(t, home, "", map[string]any{
			"token":         "ya29.cancel-fail",
			"refresh_token": "rt-cancel",
			"token_uri":     DefaultGoogleTokenURL,
			"client_id":     "cid-cancel",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})

		p, err := NewCLIProfile(bin, home)
		if err != nil {
			t.Fatal(err)
		}
		p.SetVerifiedIdentity("cancel2@example.com")
		p.SetQuotaProject("colab-nexus-cancel02")

		rec := &AllocationReceipt{}
		_, err = p.AllocateConcurrentWithReceipt(ctx, "nexus-cancel-fail", "G4", false, nil, rec)
		if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || !rec.StopRetry {
			t.Fatalf("删除未确认时必须返回 ErrRuntimeCleanupUnconfirmed 并停止换档：err=%v stopRetry=%v", err, rec.StopRetry)
		}
		mu.Lock()
		wantID := runtimeID
		mu.Unlock()
		if !strings.Contains(err.Error(), wantID) {
			t.Fatalf("待核对报错应携带具体 runtimes ID 方便追查：err=%v wantID=%s", err, wantID)
		}
		assertPoisonNotCalled(t, marker)
	})
}

func TestS58CLIAsyncOperationErrorsMapToCapacityAndTooManyAssignments(t *testing.T) {
	cases := []struct {
		name      string
		opBody    string
		wantIs    error
		wantNotIs error
		wantOpErr bool
	}{
		{
			name:      "RPC_8_RESOURCE_EXHAUSTED映射无库存",
			opBody:    `{"name":"operations/op-err","done":true,"error":{"code":8,"message":"No G4 capacity in zone"}}`,
			wantIs:    ErrNoCapacity,
			wantNotIs: ErrRuntimeCleanupUnconfirmed,
			wantOpErr: true,
		},
		{
			name:      "RPC_14_UNAVAILABLE映射无库存",
			opBody:    `{"name":"operations/op-err","done":true,"error":{"code":14,"message":"Backend temporarily unavailable"}}`,
			wantIs:    ErrNoCapacity,
			wantNotIs: ErrRuntimeCleanupUnconfirmed,
			wantOpErr: true,
		},
		{
			name:      "RPC_9_活跃实例上限映射ErrTooManyAssignments",
			opBody:    `{"name":"operations/op-err","done":true,"error":{"code":9,"message":"Too many active runtimes for user"}}`,
			wantIs:    ErrTooManyAssignments,
			wantNotIs: ErrRuntimeCleanupUnconfirmed,
			wantOpErr: true,
		},
		{
			name:      "RPC_9_非上限前置条件保留清晰错误",
			opBody:    `{"name":"operations/op-err","done":true,"error":{"code":9,"message":"Region precondition rejected"}}`,
			wantNotIs: ErrTooManyAssignments,
			wantOpErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := makePrivateCLIHome(t)
			marker := filepath.Join(t.TempDir(), "poison.log")
			bin := makePoisonCLIBin(t, marker)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/tun/m/assignments":
					_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
				case r.URL.Path == "/tun/m/ccu-info":
					_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":0}`))
				case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
					_, _ = w.Write([]byte(`{"name":"operations/op-err","done":false}`))
				case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op-err":
					_, _ = w.Write([]byte(tc.opBody))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
			overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
			overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)
			writeTestKeyringFile(t, home, "", map[string]any{
				"token":         "ya29.operr",
				"refresh_token": "rt-operr",
				"token_uri":     DefaultGoogleTokenURL,
				"client_id":     "cid-operr",
				"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})

			p, err := NewCLIProfile(bin, home)
			if err != nil {
				t.Fatal(err)
			}
			p.SetVerifiedIdentity("operr@example.com")
			p.SetQuotaProject("colab-nexus-operr001")

			_, err = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-operr-g4", "G4", false, nil, &AllocationReceipt{})
			if err == nil {
				t.Fatal("操作失败必须返回错误")
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Fatalf("期望匹配 %v，实际：%v", tc.wantIs, err)
			}
			if tc.wantNotIs != nil && errors.Is(err, tc.wantNotIs) {
				t.Fatalf("不应匹配 %v，实际：%v", tc.wantNotIs, err)
			}
			var opErr *RuntimeOperationError
			if tc.wantOpErr && !errors.As(err, &opErr) {
				t.Fatalf("期望保留 *RuntimeOperationError，实际：%T (%v)", err, err)
			}
			assertPoisonNotCalled(t, marker)
		})
	}
}

func TestS58CLIAsyncConcurrentWinnerCancelsLoserNoDoubleBilling(t *testing.T) {
	// 本用例专项回归「两路并发异步竞速时，败者被首胜取消后自动补删防双扣」的底层纵深防线；
	// 生产默认 cliAsyncMaxInFlight=1 与 62 秒单号节流由 s59_async_rate_limit_test.go 专项覆盖。
	ResetAsyncQuotaLimiterForTest(t)
	origMaxInFlight := cliAsyncMaxInFlight
	origCooldown := cliAsyncCooldownInterval
	cliAsyncMaxInFlight = 2
	cliAsyncCooldownInterval = 0
	t.Cleanup(func() {
		cliAsyncMaxInFlight = origMaxInFlight
		cliAsyncCooldownInterval = origCooldown
	})

	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var (
		mu             sync.Mutex
		opByRuntime    = map[string]string{}
		runtimeByOp    = map[string]string{}
		activeRuntimes = map[string]string{} // runtimeID -> tunnelEndpoint
		seq            atomic.Int32
		loserDeleted   atomic.Int32
	)
	loserGate := make(chan struct{})
	var closeGateOnce sync.Once

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			n := seq.Add(1)
			rtID := r.URL.Query().Get("runtimeId")
			opName := fmt.Sprintf("operations/race-op-%d", n)
			mu.Lock()
			opByRuntime[rtID] = opName
			runtimeByOp[opName] = rtID
			mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"name":%q,"done":false}`, opName)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/operations/"):
			opName := strings.TrimPrefix(r.URL.Path, "/v1/")
			mu.Lock()
			rtID := runtimeByOp[opName]
			mu.Unlock()
			if opName == "operations/race-op-1" {
				mu.Lock()
				activeRuntimes[rtID] = "gpu-g4-s-winner-01"
				mu.Unlock()
				_, _ = fmt.Fprintf(w, `{"name":%q,"done":true}`, opName)
				return
			}
			// 第 2 路先卡在排队中，待第 1 路首胜取消后落定建出实例，检验后台清理是否自动补删防双计费。
			select {
			case <-loserGate:
				mu.Lock()
				activeRuntimes[rtID] = "gpu-g4-s-loser-02"
				mu.Unlock()
				_, _ = fmt.Fprintf(w, `{"name":%q,"done":true}`, opName)
			default:
				_, _ = fmt.Fprintf(w, `{"name":%q,"done":false}`, opName)
			}
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
			rtID := strings.TrimPrefix(r.URL.Path, "/v1beta/runtimes/")
			mu.Lock()
			ep, exists := activeRuntimes[rtID]
			mu.Unlock()
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "runtimes/" + rtID,
				"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
				"connectionInfo": map[string]any{
					"endpoint":   ep,
					"url":        "https://" + ep + ".colab.example",
					"token":      "tok-" + ep,
					"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
			rtID := strings.TrimPrefix(r.URL.Path, "/v1beta/runtimes/")
			mu.Lock()
			delete(activeRuntimes, rtID)
			mu.Unlock()
			loserDeleted.Add(1)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.race-async",
		"refresh_token": "rt-race-async",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-race",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("race-async@example.com")
	p.SetQuotaProject("colab-nexus-race0001")

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}

	raceCtx, cancelRace := context.WithCancel(t.Context())
	defer cancelRace()

	var wg sync.WaitGroup
	var winSess *CLIListedSession
	var errA, errB error
	wg.Add(2)
	go func() {
		defer wg.Done()
		s, e := p.AllocateConcurrentWithReceipt(raceCtx, "nexus-race-us", "G4", false, dial, &AllocationReceipt{})
		if e == nil && s != nil {
			mu.Lock()
			winSess = s
			mu.Unlock()
			cancelRace()
			closeGateOnce.Do(func() { close(loserGate) })
		}
		errA = e
	}()
	go func() {
		defer wg.Done()
		s, e := p.AllocateConcurrentWithReceipt(raceCtx, "nexus-race-jp", "G4", false, dial, &AllocationReceipt{})
		if e == nil && s != nil {
			mu.Lock()
			winSess = s
			mu.Unlock()
			cancelRace()
			closeGateOnce.Do(func() { close(loserGate) })
		}
		errB = e
	}()
	wg.Wait()

	if winSess == nil || winSess.Endpoint != "gpu-g4-s-winner-01" {
		t.Fatalf("未产生预期胜卡：win=%+v errA=%v errB=%v", winSess, errA, errB)
	}
	loserErr := errB
	if errA != nil {
		loserErr = errA
	}
	if !errors.Is(loserErr, context.Canceled) || errors.Is(loserErr, ErrRuntimeCleanupUnconfirmed) {
		t.Fatalf("败者被首胜取消并自动补删 404 后应干净返回取消错误：errA=%v errB=%v", errA, errB)
	}
	if loserDeleted.Load() != 1 {
		t.Fatalf("败者已落定实例必须被自动补删 1 次防双扣，实际删除次数=%d", loserDeleted.Load())
	}
	mu.Lock()
	remaining := len(activeRuntimes)
	mu.Unlock()
	if remaining != 1 {
		t.Fatalf("云端最终必须仅剩 1 台胜卡实例防双计费，实际剩余=%d (%+v)", remaining, activeRuntimes)
	}
	assertPoisonNotCalled(t, marker)
}

func TestS58CLIAsyncDirectAllocate401PollRefreshAndFallbackRuntimeID(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var (
		mu        sync.Mutex
		runtimeID string
		polls     atomic.Int32
		refreshes atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		id := runtimeID
		mu.Unlock()
		switch {
		case r.URL.Path == "/token":
			refreshes.Add(1)
			_, _ = w.Write([]byte(`{"access_token":"ya29.poll-refreshed","expires_in":3600,"token_type":"Bearer"}`))
		case r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			mu.Lock()
			runtimeID = r.URL.Query().Get("runtimeId")
			mu.Unlock()
			_, _ = w.Write([]byte(`{"name":"operations/op-direct-401","done":false}`))
		case r.URL.Path == "/v1/operations/op-direct-401":
			n := polls.Add(1)
			if n == 1 {
				// 模拟异步长轮询期间旧令牌刚过期返回 401。
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`))
				return
			}
			if r.Header.Get("Authorization") != "Bearer ya29.poll-refreshed" {
				t.Errorf("401 刷新后轮询未使用新令牌：%q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"name":"operations/op-direct-401","done":true}`))
		case id != "" && r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+id:
			// 省略 connectionInfo.endpoint，验证自动回退为 runtimeId。
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "runtimes/" + id,
				"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "T4", "shape": "SHAPE_HIGHMEM"},
				"connectionInfo": map[string]any{
					"url":        "https://direct-t4.colab.example",
					"token":      "rt-direct-tok",
					"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.direct-initial",
		"refresh_token": "rt-direct",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-direct",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("direct@example.com")
	p.SetQuotaProject("colab-nexus-direct01")

	sess, err := p.Allocate(t.Context(), "nexus-direct-t4", "T4", true)
	if err != nil {
		t.Fatalf("直连异步分配（含轮询 401 自动刷新）失败：%v", err)
	}
	mu.Lock()
	wantID := runtimeID
	mu.Unlock()
	if sess == nil || sess.Endpoint != wantID || sess.PublicRuntimeID != wantID || sess.AllocChannel != AllocChannelAsyncV1Beta {
		t.Fatalf("空 connectionInfo.endpoint 应回退 runtimeId：sess=%+v wantID=%s", sess, wantID)
	}
	if refreshes.Load() != 1 || polls.Load() != 2 {
		t.Fatalf("轮询 401 刷新统计异常：refreshes=%d polls=%d", refreshes.Load(), polls.Load())
	}
	assertPoisonNotCalled(t, marker)
}

func TestS58CLIAsyncEmptyOpErrorBillingGeoAndZeroByteProxyDial(t *testing.T) {
	t.Run("空错误封套严禁放行须执行补删或报待核对", func(t *testing.T) {
		home := makePrivateCLIHome(t)
		marker := filepath.Join(t.TempDir(), "poison.log")
		bin := makePoisonCLIBin(t, marker)

		var deleteCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			case r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":0}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				_, _ = w.Write([]byte(`{"name":"operations/op-empty-err","done":true,"error":{}}`))
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
				deleteCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":500,"status":"INTERNAL"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)
		writeTestKeyringFile(t, home, "", map[string]any{
			"token":         "ya29.emptyerr",
			"refresh_token": "rt-emptyerr",
			"token_uri":     DefaultGoogleTokenURL,
			"client_id":     "cid-emptyerr",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})

		p, err := NewCLIProfile(bin, home)
		if err != nil {
			t.Fatal(err)
		}
		p.SetVerifiedIdentity("empty@example.com")
		p.SetQuotaProject("colab-nexus-empty001")

		_, err = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-empty-g4", "G4", false, nil, &AllocationReceipt{})
		if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || deleteCalls.Load() != 1 {
			t.Fatalf("空错误封套删卡失败必须报 ErrRuntimeCleanupUnconfirmed：err=%v deletes=%d", err, deleteCalls.Load())
		}
		assertPoisonNotCalled(t, marker)
	})

	t.Run("账单冻结与地区受限403绝不误降级清空配额项目", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			body   string
			wantIs error
		}{
			{"账单风控", `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Account suspended due to billing issue"}}`, ErrBillingRestricted},
			{"地区不支持", `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Service is not available in your country"}}`, ErrGeoRestricted},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := makePrivateCLIHome(t)
				marker := filepath.Join(t.TempDir(), "poison.log")
				bin := makePoisonCLIBin(t, marker)

				var syncHits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.URL.Path == "/tun/m/assignments":
						_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
					case r.URL.Path == "/tun/m/ccu-info":
						_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":0}`))
					case r.URL.Path == "/tun/m/assign":
						syncHits.Add(1)
						http.Error(w, "must not fallback", http.StatusInternalServerError)
					case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
						w.WriteHeader(http.StatusForbidden)
						_, _ = w.Write([]byte(tc.body))
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
				overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
				writeTestKeyringFile(t, home, "", map[string]any{
					"token":         "ya29.nofb",
					"refresh_token": "rt-nofb",
					"token_uri":     DefaultGoogleTokenURL,
					"client_id":     "cid-nofb",
					"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				})

				p, err := NewCLIProfile(bin, home)
				if err != nil {
					t.Fatal(err)
				}
				p.SetVerifiedIdentity("nofb@example.com")
				p.SetQuotaProject("colab-nexus-keep0001")

				_, err = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-nofb-g4", "G4", false, nil, &AllocationReceipt{})
				if !errors.Is(err, tc.wantIs) {
					t.Fatalf("期望透传 %v，实际：%v", tc.wantIs, err)
				}
				if syncHits.Load() != 0 || p.QuotaProject() != "colab-nexus-keep0001" {
					t.Fatalf("账单/地区限制不应误降级同步或清空配额项目：sync=%d qp=%q", syncHits.Load(), p.QuotaProject())
				}
				assertPoisonNotCalled(t, marker)
			})
		}
	})

	t.Run("异步POST零字节代理拨号失败零核对复位Started", func(t *testing.T) {
		home := makePrivateCLIHome(t)
		marker := filepath.Join(t.TempDir(), "poison.log")
		bin := makePoisonCLIBin(t, marker)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		writeTestKeyringFile(t, home, "", map[string]any{
			"token":         "ya29.badproxy",
			"refresh_token": "rt-bp",
			"token_uri":     DefaultGoogleTokenURL,
			"client_id":     "cid-bp",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})

		p, err := NewCLIProfile(bin, home)
		if err != nil {
			t.Fatal(err)
		}
		p.SetVerifiedIdentity("bp@example.com")
		p.SetQuotaProject("colab-nexus-bp000001")

		badDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			return nil, errors.New("socks5 connect refused")
		}
		pre := &CLIPreflightSnapshot{
			VerifiedAt: time.Now().UTC(),
			Rows:       []CLIListedSession{},
			Local:      map[string]CLIListedSession{},
			Info:       &CCUInfo{CurrentBalance: 100, ConsumptionRateHourly: 0, AssignmentsCount: 0},
		}
		rec := &AllocationReceipt{
			Preflight:       pre,
			RecordClaim:     func(string, string) error { return nil },
			ReviewEndpoints: []string{},
			ReviewRate:      0,
		}
		_, err = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-bp-g4", "G4", false, badDial, rec)
		if !errors.Is(err, ErrCLIProxyFailed) || errors.Is(err, ErrRuntimeCleanupUnconfirmed) || rec.Started {
			t.Fatalf("0 字节代理失败应返回 ErrCLIProxyFailed 且 Started=false：err=%v started=%v", err, rec.Started)
		}
		assertPoisonNotCalled(t, marker)
	})
}
