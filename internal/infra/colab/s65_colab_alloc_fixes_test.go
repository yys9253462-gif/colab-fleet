package colab

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestS65_P1_016_StopEndpointVerifiedOfflineCleansNativeSession 验证 P1-016（S64-A6-03）：
// 原生模式下 StopEndpointVerified 走离线四次快路径确认云端离线返回 nil 后，
// 必须同步按已确认离线的端点清理本地 sessions.json 并追加终止历史，避免随后 10 分钟预检误报 ErrAllocationPreflight。
func TestS65_P1_016_StopEndpointVerifiedOfflineCleansNativeSession(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const email = "s65-p1016@example.invalid"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
			_, _ = w.Write([]byte(`{"email":"` + email + `","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-P1016-TOK-TEST-ONLY",
		"refresh_token": "FAKE-P1016-RT-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-P1016-CID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.persistNativeSessionState(cliSessionStateFileEntry{
		Name: "sess-short", Endpoint: "gpu-t4-s-dead01", Accelerator: "T4", Variant: "GPU", MachineShape: "STANDARD",
		Token: "FAKE-SESS-TEST-ONLY", URL: "https://8080-dead01.prod.colab.dev",
		TokenExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	if err := p.StopEndpointVerified(t.Context(), "gpu-t4-s-dead01", "sess-short", email); err != nil {
		t.Fatalf("离线快路径应成功返回 nil，实际：%v", err)
	}
	local, err := p.localSessionIndex()
	if err != nil {
		t.Fatal(err)
	}
	if _, stillExists := local["sess-short"]; stillExists {
		t.Fatalf("P1-016 复现：StopEndpointVerified 离线快路径未清理本地残留别名：local=%+v", local)
	}
	if _, _, _, err := p.TryReviewInventorySnapshot(t.Context(), email); err != nil {
		t.Fatalf("离线快路径清理后，后续预检不应误报 ErrAllocationPreflight，实际：%v", err)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS65_P1_017_FiniteRoundPrunesExpiredNativeAliasForProxyRecheck 验证 P1-017（S64-A6-04）：
// 原生模式下存在超 10 分钟历史死别名时，有限轮（!receipt.canReview()）批组快照必须清理/剔除过期死别名，
// 避免其永久滞留 g.livePriorEndpoints 导致代理断流三次核清失效并误报 ErrRuntimeCleanupUnconfirmed。
func TestS65_P1_017_FiniteRoundPrunesExpiredNativeAliasForProxyRecheck(t *testing.T) {
	ResetAsyncQuotaLimiterForTest(t)
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const email = "s65-p1017@example.invalid"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
			_, _ = w.Write([]byte(`{"email":"` + email + `","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.URL.Path == "/tun/m/assign":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-s65-p1017"}`))
				return
			}
			// POST 已发字节后模拟代理中途断流
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, hErr := hj.Hijack()
				if hErr == nil {
					_ = conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-P1017-TOK-TEST-ONLY",
		"refresh_token": "FAKE-P1017-RT-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-P1017-CID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity(email)

	// 写入 2 小时前创建的过期死别名与历史记录
	if err := p.persistNativeSessionState(cliSessionStateFileEntry{
		Name: "sess-stale", Endpoint: "gpu-t4-s-expired01", Accelerator: "T4", Variant: "GPU", MachineShape: "STANDARD",
		Token: "FAKE-OLD-TEST-ONLY", URL: "https://8080-expired01.prod.colab.dev",
		TokenExpiresAt: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	histDir := filepath.Join(home, ".config", "colab-cli", "history")
	oldTS := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)
	histLine := `{"timestamp":"` + oldTS + `","event_type":"session_created","endpoint":"gpu-t4-s-expired01","variant":"GPU","accelerator":"T4","machine_shape":"STANDARD"}` + "\n"
	if err := os.WriteFile(filepath.Join(histDir, "sess-stale.jsonl"), []byte(histLine), 0600); err != nil {
		t.Fatal(err)
	}

	var dialCalls atomic.Int32
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCalls.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}

	// 有限轮（RecordClaim == nil）下 POST 断流，经三次核清应返回 ErrCLIProxyIdle，绝不应退化为 ErrRuntimeCleanupUnconfirmed
	_, err = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s65-finite1", "T4", false, dial, &AllocationReceipt{})
	if !errors.Is(err, ErrCLIProxyIdle) {
		t.Fatalf("P1-017 复现：有限轮未剪除过期死别名导致三次核清失效，期望 ErrCLIProxyIdle，实际=%v", err)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS65_P1_018_BillingDisabled403FallsBackToSyncChannel 验证 P1-018（S64-A6-05 / A8-02 / M2）：
// 谷歌云配额项目返回 HTTP 403 BILLING_DISABLED 且正文含标准结算禁用短语时，
// isPublicQuotaProjectFallbackErr 必须返回 true 并无缝降级回同步通道，绝不可错杀为账号级 ErrBillingRestricted。
func TestS65_P1_018_BillingDisabled403FallsBackToSyncChannel(t *testing.T) {
	ResetAsyncQuotaLimiterForTest(t)
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const syncEP = "gpu-g4-s-s65syncfb01"
	var syncPostHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Billing account is disabled (BILLING_DISABLED)","details":[{"reason":"BILLING_DISABLED","domain":"googleapis.com"}]}}`))
		case r.URL.Path == "/tun/m/assign":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-s65-fb"}`))
				return
			}
			syncPostHits.Add(1)
			_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"G4","endpoint":"` + syncEP + `","variant":1,"runtimeProxyInfo":{"token":"FAKE-SYNCFB-TEST-ONLY","tokenExpiresInSeconds":3600,"url":"https://8080-syncfb.prod.colab.dev"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-P1018-TOK-TEST-ONLY",
		"refresh_token": "FAKE-P1018-RT-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-P1018-CID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetQuotaProject("colab-nexus-p1018")
	var staleCalled atomic.Bool
	p.SetOnQuotaProjectStale(func(projectID, reason string) {
		staleCalled.Store(true)
	})

	receipt := &AllocationReceipt{}
	sess, _, err := p.nativeAssignSessionWithBatch(t.Context(), "nexus-s65-p1018", "G4", false, nil, receipt, nil, nil, nil)
	if err != nil || sess == nil || sess.Endpoint != syncEP {
		t.Fatalf("P1-018 复现：配额项目 403 BILLING_DISABLED 应无缝降级同步通道，实际 sess=%+v err=%v", sess, err)
	}
	if !receipt.QuotaProjectStale || !staleCalled.Load() || p.QuotaProject() != "" {
		t.Fatalf("配额项目应已失效清空：stale=%v cb=%v proj=%q", receipt.QuotaProjectStale, staleCalled.Load(), p.QuotaProject())
	}
	if syncPostHits.Load() != 1 {
		t.Fatalf("期望同步通道提交 1 次，实际=%d", syncPostHits.Load())
	}
	// 同时确认真正的账号级滥用封禁（无配额项目原因码）仍不会误触发项目降级
	abuseErr := classifyTunnelHTTPError(http.MethodPost, "/v1beta/runtimes", http.StatusForbidden, "Account suspended due to abuse detected")
	if isPublicQuotaProjectFallbackErr(abuseErr) {
		t.Fatalf("账号级封禁错误不得误判为配额项目降级")
	}
	assertPoisonNotCalled(t, marker)
}

// TestS65_P1_019_TryScanInventoryPreservesRowsAndSkipsLocalAliases 验证 P1-019（S64-A7-01）：
// 游离卡只读扫描 TryScanInventory（review=false）：
// 1）ccu-info 返回 503 时必须保留已查回的云端活跃实例 rows，不得丢弃为 nil；
// 2）本地存在 10 分钟内死别名时不得抛出 ErrAllocationPreflight，也不得改写磁盘 sessions.json。
func TestS65_P1_019_TryScanInventoryPreservesRowsAndSkipsLocalAliases(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const email = "s65-p1019@example.invalid"
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
			_, _ = w.Write([]byte(`{"email":"` + email + `","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			if mode.Load() == 0 {
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"gpu-l4-s-orphan01","accelerator":"L4","runtimeProxyInfo":{"url":"https://8080-orphan01.prod.colab.dev","token":"FAKE-ORPH-TEST-ONLY","tokenExpiresInSeconds":3600}}]}`))
				return
			}
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			if mode.Load() == 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":503,"message":"backend unavailable"}}`))
				return
			}
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-P1019-TOK-TEST-ONLY",
		"refresh_token": "FAKE-P1019-RT-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-P1019-CID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}

	// 场景 1：ccu-info 503 但 assignments 有游离卡，TryScanInventory 必须保留 rows
	mode.Store(0)
	rows, _, scanErr := p.TryScanInventory(t.Context(), email)
	if scanErr == nil {
		t.Fatal("ccu-info 503 时应透传用量错误")
	}
	if len(rows) != 1 || rows[0].Endpoint != "gpu-l4-s-orphan01" {
		t.Fatalf("P1-019 复现：ccu-info 503 丢弃了已查回的游离卡清单 rows=%+v err=%v", rows, scanErr)
	}

	// 场景 2：10 分钟内本地死别名不得导致游离扫描报 ErrAllocationPreflight
	if err := p.persistNativeSessionState(cliSessionStateFileEntry{
		Name: "sess-young-dead", Endpoint: "gpu-t4-s-young01", Accelerator: "T4", Variant: "GPU", MachineShape: "STANDARD",
		Token: "FAKE-YOUNG-TEST-ONLY", URL: "https://8080-young01.prod.colab.dev",
		TokenExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	mode.Store(1)
	rows2, info2, scanErr2 := p.TryScanInventory(t.Context(), email)
	if scanErr2 != nil {
		t.Fatalf("P1-019 复现：游离扫描遇到 10 分钟内本地死别名误报错：%v", scanErr2)
	}
	if len(rows2) != 0 || info2 == nil {
		t.Fatalf("期望返回空清单和有效用量：rows=%+v info=%+v", rows2, info2)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS65_P1_021_TunnelRequestMarksHTMLUnstructuredBody 验证 P1-021（A8-03）：
// 同步隧道入口遇到代理/网关伪造的非结构化 HTML 404/401/503 时必须置位 unstructuredBody=true，
// 使 nativeStopEndpoint 拒绝假 404、isNativeHTTP401 拒绝假 401、Client.Assign 拒绝假 503 绕过待核对。
func TestS65_P1_021_TunnelRequestMarksHTMLUnstructuredBody(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const ep = "gpu-g4-s-s65html01"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tun/m/unassign/" + ep:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<html><body>404 Proxy Not Found</body></html>`))
		case "/tun/m/assignments":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`<!doctype html><html><body>Proxy Auth Required</body></html>`))
		case "/tun/m/assign":
			if r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-html-503"}`))
				return
			}
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`<html><body>503 Bad Gateway HTML</body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-P1021-TOK-TEST-ONLY",
		"refresh_token": "FAKE-P1021-RT-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-P1021-CID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}

	// 1) HTML 404 不得被 nativeStopEndpoint 静默吞为 nil
	if err := p.nativeStopEndpoint(t.Context(), "sess-html", ep, nil); err == nil {
		t.Fatal("P1-021 复现：nativeStopEndpoint 静默吞掉了非结构化 HTML 404")
	}

	// 2) HTML 401 必须标记 unstructuredBody=true 且 isNativeHTTP401 返回 false
	client, err := NewClient(ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	_, err401 := client.ListAssignments(t.Context(), "FAKE-TOK-TEST-ONLY")
	var apiErr *APIError
	if !errors.As(err401, &apiErr) || !apiErr.IsUnstructuredBody() {
		t.Fatalf("P1-021 复现：HTML 401 未设置 unstructuredBody=true：err=%v", err401)
	}
	if isNativeHTTP401(err401) {
		t.Fatalf("P1-021 复现：isNativeHTTP401 对 HTML 401 误返 true")
	}

	// 3) POST /tun/m/assign 收到非结构化 HTML 503 必须落入 ErrRuntimeCleanupUnconfirmed
	_, err503 := client.Assign(t.Context(), "FAKE-TOK-TEST-ONLY", AssignOptions{Accelerator: "G4"})
	if !errors.Is(err503, ErrRuntimeCleanupUnconfirmed) {
		t.Fatalf("P1-021 复现：POST /tun/m/assign 收到 HTML 503 未进入待核对，实际=%v", err503)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS65_P2_020_SnapshotUsesFreshContextForLocalAliasCheck 验证 P2-020（S64-A6-06）：
// 当 sessionsVia 与 readBaseline 各自在 cliPreflightWindow 内成功但总耗时超过单段 cliPreflightWindow 时，
// snapshot 必须使用基于 base 的全新上下文调用 checkLocalAliasesWithUsage 与 SessionCreatedAt，不得因旧 ctx 过期拒剪死别名。
func TestS65_P2_020_SnapshotUsesFreshContextForLocalAliasCheck(t *testing.T) {
	ResetAsyncQuotaLimiterForTest(t)
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	prevWindow := cliPreflightWindow
	cliPreflightWindow = 120 * time.Millisecond
	t.Cleanup(func() { cliPreflightWindow = prevWindow })

	const email = "s65-p2020@example.invalid"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
			_, _ = w.Write([]byte(`{"email":"` + email + `","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			time.Sleep(75 * time.Millisecond)
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
			time.Sleep(75 * time.Millisecond)
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case r.URL.Path == "/tun/m/assign":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-p2020"}`))
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"message":"no capacity"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-P2020-TOK-TEST-ONLY",
		"refresh_token": "FAKE-P2020-RT-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-P2020-CID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity(email)

	// 写入 2 小时前创建的过期死别名
	if err := p.persistNativeSessionState(cliSessionStateFileEntry{
		Name: "sess-old-p2020", Endpoint: "gpu-t4-s-oldp2020", Accelerator: "T4", Variant: "GPU", MachineShape: "STANDARD",
		Token: "FAKE-P2020-OLD-TEST-ONLY", URL: "https://8080-oldp2020.prod.colab.dev",
		TokenExpiresAt: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	histDir := filepath.Join(home, ".config", "colab-cli", "history")
	oldTS := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)
	histLine := `{"timestamp":"` + oldTS + `","event_type":"session_created","endpoint":"gpu-t4-s-oldp2020","variant":"GPU","accelerator":"T4","machine_shape":"STANDARD"}` + "\n"
	if err := os.WriteFile(filepath.Join(histDir, "sess-old-p2020.jsonl"), []byte(histLine), 0600); err != nil {
		t.Fatal(err)
	}

	receipt := &AllocationReceipt{
		RecordClaim: func(endpoint, operation string) error { return nil },
	}
	_, err = p.AllocateConcurrentWithReceipt(t.Context(), "nexus-s65-p2020", "T4", false, nil, receipt)
	if errors.Is(err, ErrAllocationPreflight) {
		t.Fatalf("P2-020 复现：snapshot 复用过期 20s ctx 拒剪死别名并报 ErrAllocationPreflight：%v", err)
	}
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("预检应剪除死别名并顺利走到 503 无库存，实际=%v", err)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS65_P2_021_DeletePublicRuntimeDefersSessionRemovalUntil404 验证 P2-021（S64-A7-03）：
// DeletePublicRuntimeWithEndpoint 收到 DELETE 200 但尚未经 ConfirmPublicRuntimeAbsent 确认结构化 404 前，
// 绝不可提前销毁 sessions.json 与写入终止历史；仅在确认结构化 404 后才清理本地映射。
func TestS65_P2_021_DeletePublicRuntimeDefersSessionRemovalUntil404(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const (
		sessName = "nexus-s65-del"
		rtID     = "nexus-s65-rt-del01"
		ep       = "gpu-g4-s-s65del01"
	)
	var getOnline atomic.Bool
	getOnline.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/"+rtID:
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+rtID:
			if getOnline.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":        "runtimes/" + rtID,
					"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
					"connectionInfo": map[string]any{
						"url":        "https://8080-s65del01.prod.colab.dev",
						"token":      "FAKE-DEL01-TEST-ONLY",
						"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
					},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"Runtime not found"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-P2021-TOK-TEST-ONLY",
		"refresh_token": "FAKE-P2021-RT-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-P2021-CID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetQuotaProject("colab-nexus-p2021")
	if err := p.persistNativeSessionState(cliSessionStateFileEntry{
		Name: sessName, Endpoint: ep, Accelerator: "G4", Variant: "GPU", MachineShape: "STANDARD",
		Token: "FAKE-DEL01-TEST-ONLY", URL: "https://8080-s65del01.prod.colab.dev",
		TokenExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	if err := p.DeletePublicRuntimeWithEndpoint(t.Context(), rtID, ep); err != nil {
		t.Fatalf("DeletePublicRuntimeWithEndpoint 失败：%v", err)
	}
	// DELETE 返回 200 后实例仍在线，此时绝不可已提前销毁 sessions.json！
	absent, err := p.ConfirmPublicRuntimeAbsent(t.Context(), rtID)
	if err != nil || absent {
		t.Fatalf("云端实例仍在线时 ConfirmPublicRuntimeAbsent 应返回 (false, nil)：absent=%v err=%v", absent, err)
	}
	if _, ok := p.localSession(sessName); !ok {
		t.Fatal("P2-021 复现：云端尚未确认 404 离线前 sessions.json 已被提前销毁！")
	}

	// 一旦 ConfirmPublicRuntimeAbsent 确认结构化 404 离线，必须同步清理本地 sessions.json
	getOnline.Store(false)
	absent, err = p.ConfirmPublicRuntimeAbsent(t.Context(), rtID)
	if err != nil || !absent {
		t.Fatalf("云端确认 404 后应返回 (true, nil)：absent=%v err=%v", absent, err)
	}
	if _, ok := p.localSession(sessName); ok {
		t.Fatal("结构化 404 确认离线后应已清除本地 sessions.json 映射")
	}
	assertPoisonNotCalled(t, marker)
}

// TestS65_P2_022_CheckPublicOperationRespectsCallerTimeout 验证 P2-022（S64-A7-04）：
// CheckPublicOperationWithKnown 内部反查 /tun/m/assignments 时必须严格遵守外层调用方 ctx 超时与取消，
// 绝不可经 cliLifetime(ctx) 剥离外层截止时间导致硬阻塞数倍于超时上限。
func TestS65_P2_022_CheckPublicOperationRespectsCallerTimeout(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	const rtID = "nexus-s65-hang01"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op-s65-hang01":
			_, _ = w.Write([]byte(`{"name":"operations/op-s65-hang01","done":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+rtID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "runtimes/" + rtID,
				"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
				"connectionInfo": map[string]any{
					"url":        "https://8080-hang01.prod.colab.dev",
					"token":      "FAKE-HANG01-TEST-ONLY",
					"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
			select {
			case <-r.Context().Done():
				return
			case <-time.After(1500 * time.Millisecond):
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
	prevWaits := cliAsyncEndpointResolveWaits
	cliAsyncEndpointResolveWaits = []time.Duration{0, 200 * time.Millisecond, 400 * time.Millisecond}
	t.Cleanup(func() { cliAsyncEndpointResolveWaits = prevWaits })

	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-P2022-TOK-TEST-ONLY",
		"refresh_token": "FAKE-P2022-RT-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-P2022-CID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetQuotaProject("colab-nexus-p2022")

	start := time.Now()
	shortCtx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer cancel()
	_, _, _ = p.CheckPublicOperationWithKnown(shortCtx, "operations/op-s65-hang01", rtID, map[string]bool{}, nil)
	elapsed := time.Since(start)
	if elapsed > 450*time.Millisecond {
		t.Fatalf("P2-022 复现：外层 ctx 120ms 超时被 cliLifetime 剥离，硬阻塞 %v", elapsed)
	}
	assertPoisonNotCalled(t, marker)
}

// TestS65_P2_023_UnifiedRPC8RateLimitTable 验证 P2-023（A8-06）：
// RuntimeOperationError.isRateLimit 与 isPublicAsyncRateLimitOpError 共用同一张 RPC 8 限流词表，
// "Too many requests" 与 "rate_limit_exceeded" / "create_runtime_requests" 两端判定完全一致。
func TestS65_P2_023_UnifiedRPC8RateLimitTable(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want bool
	}{
		{"too_many_requests", "Too many requests", true},
		{"rate_limit_exceeded", "rate_limit_exceeded for user", true},
		{"user_rate_limit_exceeded", "user_rate_limit_exceeded", true},
		{"create_runtime_requests", "Quota exceeded: create_runtime_requests", true},
		{"plain_no_capacity", "No GPUs available in this region", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opErr := &RuntimeOperationError{Code: 8, Message: tc.msg}
			gotOp := isPublicAsyncRateLimitOpError(opErr)
			gotRL := errors.Is(opErr, ErrRateLimit)
			gotNoCap := errors.Is(opErr, ErrNoCapacity)
			if gotOp != tc.want || gotRL != tc.want {
				t.Fatalf("P2-023 复现：词表分裂 msg=%q isPublicAsyncRateLimitOpError=%v isRateLimit=%v want=%v", tc.msg, gotOp, gotRL, tc.want)
			}
			if tc.want && gotNoCap {
				t.Fatalf("RPC 8 限流错误 %q 不得同时被归类为无库存 ErrNoCapacity", tc.msg)
			}
		})
	}
	// 防止 unused import io 检查告警
	_ = io.EOF
	_ = strings.TrimSpace
}
