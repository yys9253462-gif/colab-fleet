package colab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestS58RevP0_1AsyncUnconfirmedProxyDoesNotWrapErrCLIProxyFailed 验证 P0-1：
// 代理断流且异步清理无法确认时，返回错误必须包含 ErrRuntimeCleanupUnconfirmed、
// 实现 ProxyFailed()/HasUnconfirmed()/UnconfirmedPeer()，且严禁包装 ErrCLIProxyFailed 防止上层误按普通代理错吞掉待核对。
func TestS58RevP0_1AsyncUnconfirmedProxyDoesNotWrapErrCLIProxyFailed(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var (
		proxyDead atomic.Bool
		deleteHit atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			// POST 受理后立即关闭连接并令区域代理断线，确保紧随其后的 poll 触发真实 ErrCLIProxyFailed。
			w.Header().Set("Connection", "close")
			proxyDead.Store(true)
			_, _ = w.Write([]byte(`{"name":"operations/op-p01-drop","done":false}`))
		case r.URL.Path == "/v1/operations/op-p01-drop":
			_, _ = w.Write([]byte(`{"name":"operations/op-p01-drop","done":true}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
			deleteHit.Add(1)
			// 服务端持续 500 导致默认出口补删亦无法确认。
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":500,"status":"INTERNAL","message":"backend delete error"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.p01",
		"refresh_token": "rt-p01",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-p01",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("p01@example.com")
	p.SetQuotaProject("colab-nexus-p0100001")

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if proxyDead.Load() {
			return nil, errors.New("regional proxy reset mid-poll")
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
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

	_, err = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-p01-g4", "G4", false, dial, rec)
	if deleteHit.Load() == 0 {
		t.Fatalf("应经默认出口尝试补删一次，实际 deleteHit=%d", deleteHit.Load())
	}
	if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
		t.Fatalf("清理未确认必须返回 ErrRuntimeCleanupUnconfirmed，实际：%v", err)
	}
	if errors.Is(err, ErrCLIProxyFailed) {
		t.Fatalf("待核对错误严禁直接包装 ErrCLIProxyFailed（否则会被应用层代理分类吞掉），实际：%v", err)
	}
	var pf ProxyFailedError
	if !errors.As(err, &pf) || !pf.ProxyFailed() {
		t.Fatalf("代理断流叠加待核对须实现 ProxyFailed()=true 供引擎同步熔断坏代理，实际：%T (%v)", err, err)
	}
	var hu HasUnconfirmedError
	if !errors.As(err, &hu) || !hu.HasUnconfirmed() {
		t.Fatalf("待核对错误须实现 HasUnconfirmed()=true，实际：%T (%v)", err, err)
	}
	var up interface{ UnconfirmedPeer() bool }
	if !errors.As(err, &up) || !up.UnconfirmedPeer() {
		t.Fatalf("待核对错误须实现 UnconfirmedPeer()=true，实际：%T (%v)", err, err)
	}
}

// TestS58RevP0_2AbandonSwitchesToDefaultRouteWhenProxyDies 验证 P0-2：
// 多区域代理发出 POST 拿到 op.Name 后代理彻底挂断，abandonNativePublicCreate 必须自动回退
// 直连/账号默认出口完成轮询落定、401 刷新（经默认出口）与 DELETE + GET 404 止损删卡。
func TestS58RevP0_2AbandonSwitchesToDefaultRouteWhenProxyDies(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var (
		mu             sync.Mutex
		runtimeID      string
		proxyBroken    atomic.Bool
		deleteHits     atomic.Int32
		get404Hits     atomic.Int32
		tokenRefreshes atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		id := runtimeID
		mu.Unlock()
		switch {
		case r.URL.Path == "/token":
			tokenRefreshes.Add(1)
			_, _ = w.Write([]byte(`{"access_token":"ya29.p02-refreshed","expires_in":3600,"token_type":"Bearer"}`))
		case r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			mu.Lock()
			runtimeID = r.URL.Query().Get("runtimeId")
			mu.Unlock()
			// POST 受理后立即令区域代理彻底失效（后续所有经 dialFn 的连接必然失败）。
			proxyBroken.Store(true)
			_, _ = w.Write([]byte(`{"name":"operations/op-p02-deadproxy","done":false}`))
		case r.URL.Path == "/v1/operations/op-p02-deadproxy":
			// 切回默认出口后先返一次 401 验证刷新令牌也改走默认出口，再返 done=true。
			if r.Header.Get("Authorization") != "Bearer ya29.p02-refreshed" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"name":"operations/op-p02-deadproxy","done":true}`))
		case id != "" && r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/"+id:
			deleteHits.Add(1)
			_, _ = w.Write([]byte(`{}`))
		case id != "" && r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+id:
			get404Hits.Add(1)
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
		"token":         "ya29.p02-initial",
		"refresh_token": "rt-p02",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-p02",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("p02@example.com")
	p.SetQuotaProject("colab-nexus-p0200001")

	flakyDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if proxyBroken.Load() {
			return nil, errors.New("regional proxy died permanently")
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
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

	_, err = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-p02-g4", "G4", false, flakyDial, rec)
	if errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
		t.Fatalf("区域代理死后应自动切默认出口完成 DELETE+GET 404 止损，不应留待核对：%v", err)
	}
	if !errors.Is(err, ErrCLIProxyFailed) || !isVerifiedNoExtraError(err) {
		t.Fatalf("止损干净后应保留 ErrCLIProxyFailed 与 VerifiedNoExtra 标记，实际：%v", err)
	}
	if deleteHits.Load() != 1 || get404Hits.Load() != 1 || tokenRefreshes.Load() != 1 {
		t.Fatalf("默认出口补删与刷令牌统计异常：deletes=%d gets=%d refreshes=%d", deleteHits.Load(), get404Hits.Load(), tokenRefreshes.Load())
	}
	assertPoisonNotCalled(t, marker)
}

// TestS58RevP0_3AsyncRecordsClaimRuntimeIDOperationAndResetsOnFallback 验证 P0-3（colab 侧落盘）：
// 1）POST 前落盘 (runtimeID, "")，收到 op.Name 后落盘 (runtimeID, op.Name)；
// 2）403/404 降级同步前必须重置落盘 ("", "") 防止残留 nexus-* 污染旧同步线索。
func TestS58RevP0_3AsyncRecordsClaimRuntimeIDOperationAndResetsOnFallback(t *testing.T) {
	t.Run("正常异步路径依次落盘runtimeID与operationName", func(t *testing.T) {
		home := makePrivateCLIHome(t)
		marker := filepath.Join(t.TempDir(), "poison.log")
		bin := makePoisonCLIBin(t, marker)

		var runtimeID string
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			id := runtimeID
			mu.Unlock()
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				mu.Lock()
				runtimeID = r.URL.Query().Get("runtimeId")
				mu.Unlock()
				_, _ = w.Write([]byte(`{"name":"operations/op-p03-track","done":false}`))
			case r.URL.Path == "/v1/operations/op-p03-track":
				_, _ = w.Write([]byte(`{"name":"operations/op-p03-track","done":true}`))
			case id != "" && r.URL.Path == "/v1beta/runtimes/"+id:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":        "runtimes/" + id,
					"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
					"connectionInfo": map[string]any{
						"endpoint":   "gpu-g4-s-p03",
						"url":        "https://gpu-g4-s-p03.colab.example",
						"token":      "tok-p03",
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
			"token":         "ya29.p03",
			"refresh_token": "rt-p03",
			"token_uri":     DefaultGoogleTokenURL,
			"client_id":     "cid-p03",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})

		p, err := NewCLIProfile(bin, home)
		if err != nil {
			t.Fatal(err)
		}
		p.SetVerifiedIdentity("p03@example.com")
		p.SetQuotaProject("colab-nexus-p0300001")

		var claims [][2]string
		pre := &CLIPreflightSnapshot{
			VerifiedAt: time.Now().UTC(),
			Rows:       []CLIListedSession{},
			Local:      map[string]CLIListedSession{},
			Info:       &CCUInfo{CurrentBalance: 100, ConsumptionRateHourly: 0, AssignmentsCount: 0},
		}
		rec := &AllocationReceipt{
			Preflight:       pre,
			ReviewEndpoints: []string{},
			ReviewRate:      0,
			RecordClaim: func(ep, op string) error {
				claims = append(claims, [2]string{ep, op})
				return nil
			},
		}

		sess, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-p03-g4", "G4", false, nil, rec)
		if err != nil || sess == nil || sess.Endpoint != "gpu-g4-s-p03" {
			t.Fatalf("异步分配失败：sess=%+v err=%v", sess, err)
		}
		mu.Lock()
		wantID := runtimeID
		mu.Unlock()
		foundPre := false
		foundOp := false
		for _, c := range claims {
			if c == [2]string{wantID, ""} {
				foundPre = true
			}
			if c == [2]string{wantID, "operations/op-p03-track"} {
				foundOp = true
			}
		}
		if !foundPre || !foundOp {
			t.Fatalf("未按约定依次落盘 (runtimeID, '') 与 (runtimeID, op.Name)：claims=%v wantID=%s", claims, wantID)
		}
	})

	t.Run("403降级同步前必须重置线索为空防止nexus前缀残留", func(t *testing.T) {
		home := makePrivateCLIHome(t)
		marker := filepath.Join(t.TempDir(), "poison.log")
		bin := makePoisonCLIBin(t, marker)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"SERVICE_DISABLED"}]}}`))
			case r.URL.Path == "/tun/m/assign":
				if r.Method == http.MethodGet {
					_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-p03fb"}`))
					return
				}
				_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"G4","endpoint":"m-s-p03-sync","variant":1,"runtimeProxyInfo":{"token":"tok-sync","tokenExpiresInSeconds":3600,"url":"https://p03-sync.example"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
		writeTestKeyringFile(t, home, "", map[string]any{
			"token":         "ya29.p03fb",
			"refresh_token": "rt-p03fb",
			"token_uri":     DefaultGoogleTokenURL,
			"client_id":     "cid-p03fb",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})

		p, err := NewCLIProfile(bin, home)
		if err != nil {
			t.Fatal(err)
		}
		p.SetVerifiedIdentity("p03fb@example.com")
		p.SetQuotaProject("colab-nexus-p03fb001")

		var claims [][2]string
		pre := &CLIPreflightSnapshot{
			VerifiedAt: time.Now().UTC(),
			Rows:       []CLIListedSession{},
			Local:      map[string]CLIListedSession{},
			Info:       &CCUInfo{CurrentBalance: 100, ConsumptionRateHourly: 0, AssignmentsCount: 0},
		}
		rec := &AllocationReceipt{
			Preflight:       pre,
			ReviewEndpoints: []string{},
			ReviewRate:      0,
			RecordClaim: func(ep, op string) error {
				claims = append(claims, [2]string{ep, op})
				return nil
			},
		}

		sess, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-p03fb-g4", "G4", false, nil, rec)
		if err != nil || sess == nil || sess.Endpoint != "m-s-p03-sync" {
			t.Fatalf("降级同步失败：sess=%+v err=%v", sess, err)
		}
		if len(claims) < 3 || !strings.HasPrefix(claims[len(claims)-2][0], "nexus-") || claims[len(claims)-1] != [2]string{"", ""} {
			t.Fatalf("降级同步前应先写 nexus-ID 再重置 ('','')，实际 claims=%v", claims)
		}
	})
}

// TestS58RevP1_2ZeroCUT4NeverInheritsQuotaProject 验证 P1-2：
// 即使外层 CLIProfile 配置了配额项目，直接调用 AllocateZeroCUT4 也绝不继承配额项目或访问异步公开接口。
func TestS58RevP1_2ZeroCUT4NeverInheritsQuotaProject(t *testing.T) {
	var asyncHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1beta/runtimes":
			asyncHits.Add(1)
			http.Error(w, "ZeroCUT4 must never call public async API", http.StatusInternalServerError)
		case "/tokeninfo":
			_, _ = w.Write([]byte(`{"email":"fixture@example.invalid","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
		case "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":0,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case "/tun/m/assign":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-zero"}`))
				return
			}
			_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"T4","endpoint":"m-s-zero-t4","variant":1,"runtimeProxyInfo":{"token":"tok-zero","tokenExpiresInSeconds":3600,"url":"https://zero-t4.example"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)

	p := makeS54ZeroCUProfile(t, `{"balance":0,"rate":0,"count":0}`)
	writeTestKeyringFile(t, p.home, "", map[string]any{
		"token":         "ya29.zero-t4",
		"refresh_token": "rt-zero",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-zero",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})
	p.SetQuotaProject("colab-nexus-zero0001")

	sess, rate, err := p.AllocateZeroCUT4(t.Context(), "nexus-zero-t4", "fixture@example.invalid", &AllocationReceipt{})
	if err != nil || sess == nil || sess.Endpoint != "m-s-zero-t4" || rate != 0 {
		t.Fatalf("AllocateZeroCUT4 应严格走同步通道拿到 T4：sess=%+v rate=%v err=%v", sess, rate, err)
	}
	if asyncHits.Load() != 0 || sess.AllocChannel != AllocChannelSyncTunnel {
		t.Fatalf("ZeroCUT4 绝不可调用异步公开接口：asyncHits=%d channel=%q", asyncHits.Load(), sess.AllocChannel)
	}
}

// TestS58RevP1_4ProjectLevelBillingDisabled403FallsBackToSync 验证 P1-4：
// 配额项目本身触发 403 BILLING_DISABLED / CONSUMER_INVALID（即使错误正文含 "billing" 字样）
// 必须识别为项目级配额失效并无缝降级回退旧同步接口，绝不误判整个 Colab 账号为 ErrBillingRestricted。
func TestS58RevP1_4ProjectLevelBillingDisabled403FallsBackToSync(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "BILLING_DISABLED带billing字样降级同步",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"This API method requires billing to be enabled. Please enable billing on project colab-nexus-bill01.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BILLING_DISABLED","domain":"googleapis.com"}]}}`,
		},
		{
			name: "CONSUMER_INVALID带billing字样降级同步",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Consumer project billing setup invalid","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"CONSUMER_INVALID","domain":"googleapis.com"}]}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := makePrivateCLIHome(t)
			marker := filepath.Join(t.TempDir(), "poison.log")
			bin := makePoisonCLIBin(t, marker)

			var asyncHits, syncHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/tun/m/assignments":
					_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
				case r.URL.Path == "/tun/m/ccu-info":
					_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":0}`))
				case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
					asyncHits.Add(1)
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(tc.body))
				case r.URL.Path == "/tun/m/assign":
					if r.Method == http.MethodGet {
						_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-billfb"}`))
						return
					}
					syncHits.Add(1)
					_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"G4","endpoint":"m-s-billfb-ok","variant":1,"runtimeProxyInfo":{"token":"tok-billfb","tokenExpiresInSeconds":3600,"url":"https://billfb.example"}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
			overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
			writeTestKeyringFile(t, home, "", map[string]any{
				"token":         "ya29.p14",
				"refresh_token": "rt-p14",
				"token_uri":     DefaultGoogleTokenURL,
				"client_id":     "cid-p14",
				"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})

			p, err := NewCLIProfile(bin, home)
			if err != nil {
				t.Fatal(err)
			}
			p.SetVerifiedIdentity("p14@example.com")
			p.SetQuotaProject("colab-nexus-bill0001")

			rec := &AllocationReceipt{}
			sess, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-p14-g4", "G4", false, nil, rec)
			if err != nil || sess == nil || sess.Endpoint != "m-s-billfb-ok" {
				t.Fatalf("项目级 BILLING_DISABLED/CONSUMER_INVALID 应无缝降级同步拿卡，不应误报 ErrBillingRestricted：sess=%+v err=%v", sess, err)
			}
			if asyncHits.Load() != 1 || syncHits.Load() != 1 || !rec.QuotaProjectStale || p.QuotaProject() != "" {
				t.Fatalf("降级与缓存失效状态异常：async=%d sync=%d stale=%v qp=%q", asyncHits.Load(), syncHits.Load(), rec.QuotaProjectStale, p.QuotaProject())
			}
		})
	}
}

// TestS58RevP2_2Post401RefreshFailureResetsReceipt 验证 P2-2：
// 首次 POST /v1beta/runtimes 返回 401 后，若刷新令牌失败返回，必须重置 receipt.Started/HTTPStatus/HTTPComplete。
func TestS58RevP2_2Post401RefreshFailureResetsReceipt(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/token":
			// 模拟刷新令牌时经代理断流或网关异常。
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","message":"token expired"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.p22-expired",
		"refresh_token": "rt-p22",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-p22",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("p22@example.com")
	p.SetQuotaProject("colab-nexus-p2200001")

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	rec := &AllocationReceipt{}
	_, err = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-p22-g4", "G4", false, dial, rec)
	if !errors.Is(err, ErrCLIProxyFailed) {
		t.Fatalf("刷新令牌走代理断流应返回 ErrCLIProxyFailed，实际：%v", err)
	}
	if rec.Started || rec.HTTPStatus != 0 || rec.HTTPComplete {
		t.Fatalf("401 后刷新失败必须重置 receipt 防止残留 401 误判代理健康：%+v", rec)
	}
}

// TestS58RevP2_3AutoBootstrapPrefersNexusTop10AndFallsBackToCreate 验证 P2-3：
// 1）活跃项目超过 3 个且 colab-nexus-* 位于第 5 位时，优先检查并复用 colab-nexus-*，且最多枚举前 10 个；
// 2）当现有活跃项目全部因只读无权启用服务时，自动回退尝试自建 colab-nexus-* 隔离项目并启用成功。
func TestS58RevP2_3AutoBootstrapPrefersNexusTop10AndFallsBackToCreate(t *testing.T) {
	t.Run("优先复用排在后面的colab-nexus项目且最多查前10个", func(t *testing.T) {
		var checkedOrder []string
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
				items := make([]map[string]string, 0, 12)
				for i := 1; i <= 12; i++ {
					pid := fmt.Sprintf("biz-proj-%02d", i)
					if i == 5 {
						pid = "colab-nexus-reuse005"
					}
					items = append(items, map[string]string{"projectId": pid, "lifecycleState": "ACTIVE"})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"projects": items})
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimespecs":
				pid := r.Header.Get(HeaderGoogleUserProject)
				mu.Lock()
				checkedOrder = append(checkedOrder, pid)
				mu.Unlock()
				if pid == "colab-nexus-reuse005" {
					_, _ = w.Write([]byte(`{"runtimeSpecs":[]}`))
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"details":[{"reason":"SERVICE_DISABLED"}]}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)

		res, err := BootstrapQuotaProject(t.Context(), srv.Client(), "tok-p23a", "")
		if err != nil {
			t.Fatalf("自动引导失败：%v", err)
		}
		if res.Status != QuotaStatusReady || res.ProjectID != "colab-nexus-reuse005" {
			t.Fatalf("应优先复用 colab-nexus-reuse005：%+v", res)
		}
		mu.Lock()
		firstChecked := ""
		if len(checkedOrder) > 0 {
			firstChecked = checkedOrder[0]
		}
		mu.Unlock()
		if firstChecked != "colab-nexus-reuse005" {
			t.Fatalf("colab-nexus-* 应排在候选首位优先探测，实际顺序：%v", checkedOrder)
		}
	})

	t.Run("已有项目全只读无权启用时自动回退自建隔离项目且枚举上限10个", func(t *testing.T) {
		var (
			mu            sync.Mutex
			checked       = map[string]bool{}
			createdID     string
			serviceEnable atomic.Bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
				items := make([]map[string]string, 0, 12)
				for i := 1; i <= 12; i++ {
					items = append(items, map[string]string{
						"projectId":      fmt.Sprintf("readonly-proj-%02d", i),
						"lifecycleState": "ACTIVE",
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"projects": items})
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimespecs":
				pid := r.Header.Get(HeaderGoogleUserProject)
				mu.Lock()
				checked[pid] = true
				cid := createdID
				mu.Unlock()
				if cid != "" && pid == cid && serviceEnable.Load() {
					_, _ = w.Write([]byte(`{"runtimeSpecs":[]}`))
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"details":[{"reason":"SERVICE_DISABLED"}]}}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v1/projects":
				var payload struct {
					ProjectID string `json:"projectId"`
				}
				_ = json.NewDecoder(r.Body).Decode(&payload)
				mu.Lock()
				createdID = payload.ProjectID
				mu.Unlock()
				_, _ = w.Write([]byte(`{"done":true}`))
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":enable"):
				mu.Lock()
				cid := createdID
				mu.Unlock()
				if cid != "" && strings.Contains(r.URL.Path, cid) {
					serviceEnable.Store(true)
					_, _ = w.Write([]byte(`{"done":true}`))
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"viewer role only"}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)

		res, err := BootstrapQuotaProject(t.Context(), srv.Client(), "tok-p23b", "")
		if err != nil {
			t.Fatalf("全只读项目回退自建失败：%v", err)
		}
		mu.Lock()
		cid := createdID
		has10 := checked["readonly-proj-10"]
		has11 := checked["readonly-proj-11"]
		mu.Unlock()
		if res.Status != QuotaStatusReady || !strings.HasPrefix(res.ProjectID, "colab-nexus-") || res.ProjectID != cid {
			t.Fatalf("所有现有项目只读无权时应自动回退自建隔离项目：%+v createdID=%q", res, cid)
		}
		if !has10 || has11 {
			t.Fatalf("活跃项目枚举上限应放宽至前 10 个：has10=%v has11=%v", has10, has11)
		}
	})
}

// TestS58RevP0_3CheckPublicOperationStatesAndRuntimeFetch 验证 P0-3 新增的公开操作三态只读核对接口：
// 覆盖 Pending / Failed / Succeeded(带真实隧道端点) / Succeeded(结构化 404) 以及 401 自动刷新重试。
func TestS58RevP0_3CheckPublicOperationStatesAndRuntimeFetch(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const wantProj = "colab-nexus-chk00001"
	var (
		mode      atomic.Int32 // 0=pending, 1=failed, 2=succeeded+online, 3=succeeded+404
		need401   atomic.Bool
		refreshes atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/token":
			refreshes.Add(1)
			_, _ = w.Write([]byte(`{"access_token":"ya29.chk-fresh","expires_in":3600,"token_type":"Bearer"}`))
		case r.URL.Path == "/v1/operations/op-chk-1":
			if r.Header.Get(HeaderGoogleUserProject) != wantProj {
				t.Errorf("CheckPublicOperation 缺少配额项目头：%q", r.Header.Get(HeaderGoogleUserProject))
			}
			if need401.CompareAndSwap(true, false) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":401,"status":"UNAUTHENTICATED"}}`))
				return
			}
			switch mode.Load() {
			case 0:
				_, _ = w.Write([]byte(`{"name":"operations/op-chk-1","done":false}`))
			case 1:
				_, _ = w.Write([]byte(`{"name":"operations/op-chk-1","done":true,"error":{"code":8,"message":"no capacity"}}`))
			default:
				_, _ = w.Write([]byte(`{"name":"operations/op-chk-1","done":true}`))
			}
		case r.URL.Path == "/v1beta/runtimes/nexus-chk-rt1":
			if mode.Load() == 3 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "runtimes/nexus-chk-rt1",
				"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
				"connectionInfo": map[string]any{
					"endpoint":   "gpu-g4-s-chk001",
					"url":        "https://gpu-g4-s-chk001.colab.example",
					"token":      "tok-chk-1",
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
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.chk-init",
		"refresh_token": "rt-chk",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-chk",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetQuotaProject(wantProj)

	// 1. Pending + 首次 401 自动刷新
	mode.Store(0)
	need401.Store(true)
	st, item, err := p.CheckPublicOperation(t.Context(), "operations/op-chk-1", "nexus-chk-rt1")
	if err != nil || st != PublicOperationStatusPending || item != nil || refreshes.Load() != 1 {
		t.Fatalf("Pending 核对异常：st=%v item=%+v err=%v refreshes=%d", st, item, err, refreshes.Load())
	}

	// 2. Failed
	mode.Store(1)
	st, item, err = p.CheckPublicOperation(t.Context(), "operations/op-chk-1", "nexus-chk-rt1")
	if err != nil || st != PublicOperationStatusFailed || item != nil {
		t.Fatalf("Failed 核对异常：st=%v item=%+v err=%v", st, item, err)
	}

	// 3. Succeeded + 在线（返回真实隧道端点与 PublicRuntimeID）
	mode.Store(2)
	st, item, err = p.CheckPublicOperation(t.Context(), "operations/op-chk-1", "nexus-chk-rt1")
	if err != nil || st != PublicOperationStatusSucceeded || item == nil ||
		item.Endpoint != "gpu-g4-s-chk001" || item.PublicRuntimeID != "nexus-chk-rt1" || item.Accelerator != "G4" {
		t.Fatalf("Succeeded 在线核对异常：st=%v item=%+v err=%v", st, item, err)
	}

	// 4. Succeeded + 结构化 404（确认实例不存在）
	mode.Store(3)
	st, item, err = p.CheckPublicOperation(t.Context(), "operations/op-chk-1", "nexus-chk-rt1")
	if err != nil || st != PublicOperationStatusSucceeded || item != nil {
		t.Fatalf("Succeeded 404 核对异常：st=%v item=%+v err=%v", st, item, err)
	}

	// 5. 非法操作名直接拒
	if _, _, err := p.CheckPublicOperation(t.Context(), "../evil", "nexus-chk-rt1"); !errors.Is(err, ErrInvalidAllocationReply) {
		t.Fatalf("非法操作名应返回 ErrInvalidAllocationReply，实际：%v", err)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS58RevP0_4DeletePublicRuntimeWithEndpointLockAndConfirmAbsent 验证 P0-4：
// 1）DeletePublicRuntimeWithEndpoint 持 .nexus-operation.lock 锁互斥，删除后同步清理 runtimeID 与真实隧道 endpoint 的 sessions.json；
// 2）ConfirmPublicRuntimeAbsent 仅在谷歌返回结构化 404 时返 (true,nil)，在线返 (false,nil)，非结构化 HTML 404 返 (false,err)。
func TestS58RevP0_4DeletePublicRuntimeWithEndpointLockAndConfirmAbsent(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const wantProj = "colab-nexus-del00001"
	var (
		getMode    atomic.Int32 // 0=online, 1=structured 404, 2=html 404
		deleteHits atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderGoogleUserProject) != wantProj {
			t.Errorf("公开释放/核验缺少配额项目头：%q", r.Header.Get(HeaderGoogleUserProject))
		}
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/nexus-del-rt1":
			deleteHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/nexus-del-rt1":
			switch getMode.Load() {
			case 0:
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":        "runtimes/nexus-del-rt1",
					"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
					"connectionInfo": map[string]any{
						"endpoint":   "gpu-g4-s-del001",
						"url":        "https://gpu-g4-s-del001.colab.example",
						"token":      "tok-del-1",
						"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
					},
				})
			case 1:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND"}}`))
			case 2:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`<html>proxy route not found</html>`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.del-ok",
		"refresh_token": "rt-del",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-del",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetQuotaProject(wantProj)

	// 写入以真实隧道端点登记的 sessions.json，验证 DeletePublicRuntimeWithEndpoint 同步清除。
	if err := p.persistNativeSessionState(cliSessionStateFileEntry{
		Name:           "nexus-sess-del",
		Endpoint:       "gpu-g4-s-del001",
		Token:          "tok-del-1",
		URL:            "https://gpu-g4-s-del001.colab.example",
		TokenExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		Variant:        "GPU",
		Accelerator:    "G4",
		MachineShape:   "STANDARD",
	}); err != nil {
		t.Fatal(err)
	}

	// 验证持 .nexus-operation.lock 时 DeletePublicRuntimeWithEndpoint 会被锁阻塞而非并发破坏。
	unlock, err := p.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	shortCtx, shortCancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	lockErr := p.DeletePublicRuntimeWithEndpoint(shortCtx, "nexus-del-rt1", "gpu-g4-s-del001")
	shortCancel()
	unlock()
	if !errors.Is(lockErr, context.DeadlineExceeded) || deleteHits.Load() != 0 {
		t.Fatalf("账号锁被占用时 DeletePublicRuntimeWithEndpoint 应阻塞等待锁而非绕过锁发删除：err=%v hits=%d", lockErr, deleteHits.Load())
	}

	// 放锁后正常发起删除；收到 DELETE 200 但未确认结构化 404 前，本地 sessions.json 须保留防活卡沦为孤儿。
	if err := p.DeletePublicRuntimeWithEndpoint(t.Context(), "nexus-del-rt1", "gpu-g4-s-del001"); err != nil {
		t.Fatalf("DeletePublicRuntimeWithEndpoint 失败：%v", err)
	}
	if deleteHits.Load() != 1 {
		t.Fatalf("预期删除 1 次，实际 %d", deleteHits.Load())
	}
	if _, stillLocal := p.localSession("nexus-sess-del"); !stillLocal {
		t.Fatalf("DELETE 200 后未确认 404 离线前不应提前删除本地 sessions.json 会话映射")
	}

	// ConfirmPublicRuntimeAbsent 三态验证：在线 / 结构化 404（确认后清理本地映射）/ 非结构化 HTML 404。
	getMode.Store(0)
	absent, err := p.ConfirmPublicRuntimeAbsent(t.Context(), "nexus-del-rt1")
	if err != nil || absent {
		t.Fatalf("实例在线时应返回 (false, nil)，实际 absent=%v err=%v", absent, err)
	}
	if _, stillLocal := p.localSession("nexus-sess-del"); !stillLocal {
		t.Fatalf("实例仍在线时不应清除本地 sessions.json 会话映射")
	}
	getMode.Store(1)
	absent, err = p.ConfirmPublicRuntimeAbsent(t.Context(), "nexus-del-rt1")
	if err != nil || !absent {
		t.Fatalf("结构化 404 时应返回 (true, nil)，实际 absent=%v err=%v", absent, err)
	}
	if _, stillLocal := p.localSession("nexus-sess-del"); stillLocal {
		t.Fatalf("结构化 404 确认离线后，本地 sessions.json 中对应真实隧道端点会话应已清除")
	}
	getMode.Store(2)
	absent, err = p.ConfirmPublicRuntimeAbsent(t.Context(), "nexus-del-rt1")
	if err == nil || absent {
		t.Fatalf("代理 HTML 404 绝不可判为已不存在，实际 absent=%v err=%v", absent, err)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS58RevP1_6ExportedCLIAsyncAllocDisabled 验证 P1-6 导出的统一环境变量开关判断函数。
func TestS58RevP1_6ExportedCLIAsyncAllocDisabled(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{
		{"", false},
		{"on", false},
		{"true", false},
		{"auto", false},
		{"off", true},
		{"0", true},
		{"false", true},
		{"no", true},
		{"disabled", true},
		{" DISABLED ", true},
	} {
		t.Setenv(cliAsyncAllocEnv, tc.val)
		if got := CLIAsyncAllocDisabled(); got != tc.want {
			t.Fatalf("CLIAsyncAllocDisabled(%q) = %v, want %v", tc.val, got, tc.want)
		}
	}
}

// TestS58RevP2_1TestingHookLoopbackGuard 验证 P2-1 重构后的跨包测试钩子：
// 接收最小清理鸭子接口、仅放行本地回环地址并在结束时还原，拒绝外网/云元数据地址或 nil 句柄。
func TestS58RevP2_1TestingHookLoopbackGuard(t *testing.T) {
	origBase := nativeColabBaseURL
	t.Run("合法本地回环地址自动覆写并还原", func(t *testing.T) {
		OverrideNativeEndpointsForTest(t, "http://127.0.0.1:18999/")
		if nativeColabBaseURL != "http://127.0.0.1:18999" || gcpColabPublicBaseURL != "http://127.0.0.1:18999" {
			t.Fatalf("未按预期覆写本地测试地址：%q / %q", nativeColabBaseURL, gcpColabPublicBaseURL)
		}
	})
	if nativeColabBaseURL != origBase {
		t.Fatalf("测试结束后未恢复原端点：got=%q want=%q", nativeColabBaseURL, origBase)
	}

	for _, bad := range []string{
		"https://evil.example.com",
		"http://169.254.169.254",
		"http://10.0.0.1:8080",
		"ftp://127.0.0.1:8080",
		"not-a-url",
	} {
		t.Run("拒绝非回环地址_"+bad, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("非回环地址 %q 必须触发 panic 拦截", bad)
				}
			}()
			OverrideNativeEndpointsForTest(t, bad)
		})
	}
	t.Run("拒绝nil清理句柄", func(t *testing.T) {
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("传入 nil 清理句柄必须触发 panic")
			}
		}()
		OverrideNativeEndpointsForTest(nil, "http://127.0.0.1:18999")
	})
}
