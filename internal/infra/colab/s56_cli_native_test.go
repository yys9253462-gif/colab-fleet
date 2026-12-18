package colab

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// makePoisonCLIBin 构造一个一旦被子进程拉起就立刻落盘计数并返回错误码的毒丸假 colab 脚本，
// 用铁证核实原生 Go 引擎全程 0 次启动 Python 子进程。
func makePoisonCLIBin(t *testing.T, markerFile string) string {
	t.Helper()
	dir := t.TempDir()
	if runtime.GOOS == "windows" {
		bin := filepath.Join(dir, "colab.cmd")
		content := fmt.Sprintf("@echo off\r\necho CALLED>>\"%s\"\r\nif \"%%3\"==\"whoami\" (\r\n  echo Email: fallback@example.com\r\n  echo Scopes: https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email\r\n  exit /b 0\r\n)\r\nexit /b 99\r\n", markerFile)
		if err := os.WriteFile(bin, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
		return bin
	}
	bin := filepath.Join(dir, "colab")
	content := fmt.Sprintf("#!/bin/sh\necho CALLED >> '%s'\nif [ \"$3\" = \"whoami\" ]; then\n  echo 'Email: fallback@example.com'\n  echo 'Scopes: https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email'\n  exit 0\nfi\nexit 99\n", markerFile)
	if err := os.WriteFile(bin, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func makePrivateCLIHome(t *testing.T) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), "cli-home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	return home
}

func writeTestKeyringFile(t *testing.T, home string, extraPrefix string, credsJSON map[string]any) string {
	t.Helper()
	sub := "python_keyring"
	if runtime.GOOS == "windows" {
		sub = "Python Keyring"
	}
	dir := filepath.Join(home, ".local", "share", sub)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rawJSON, err := json.Marshal(credsJSON)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.StdEncoding.EncodeToString(rawJSON)
	var lines []string
	if extraPrefix != "" {
		lines = append(lines, extraPrefix)
	}
	lines = append(lines, "[google_2Dcolab_2Dcli]")
	lines = append(lines, "oauth_5ftoken = ")
	for i := 0; i < len(b64); i += 76 {
		end := min(i+76, len(b64))
		lines = append(lines, " "+b64[i:end])
	}
	path := filepath.Join(dir, "keyring_pass.cfg")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertPoisonNotCalled(t *testing.T, markerFile string) {
	t.Helper()
	if raw, err := os.ReadFile(markerFile); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		t.Fatalf("原生 Go 引擎应全程零子进程，却检测到毒丸脚本被调用：%q", string(raw))
	}
}

func overrideNativeEndpointsForTest(t *testing.T, colabBase, tokenInfo, tokenURL string) {
	t.Helper()
	origBase := nativeColabBaseURL
	origInfo := nativeTokenInfoURL
	origTok := nativeTokenURLOverride
	origPin := nativeDisablePinnedDialForTest
	nativeColabBaseURL = colabBase
	nativeTokenInfoURL = tokenInfo
	nativeTokenURLOverride = tokenURL
	nativeDisablePinnedDialForTest = true
	t.Cleanup(func() {
		nativeColabBaseURL = origBase
		nativeTokenInfoURL = origInfo
		nativeTokenURLOverride = origTok
		nativeDisablePinnedDialForTest = origPin
	})
}

func TestS56NativeKeyringINIRoundTripAndPreserveOtherSections(t *testing.T) {
	if got := escapeKeyringINI("google-colab-cli"); got != "google_2Dcolab_2Dcli" {
		t.Fatalf("service 转义不符规范：%q", got)
	}
	if got := escapeKeyringINI("oauth_token"); got != "oauth_5Ftoken" {
		t.Fatalf("username 转义不符规范：%q", got)
	}

	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var refreshCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			refreshCount.Add(1)
			_ = r.ParseForm()
			if r.Form.Get("refresh_token") != "rt-test-001" || r.Form.Get("client_id") != "cid-test" {
				http.Error(w, "invalid_grant", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"ya29.fresh-token-002","expires_in":3600,"token_type":"Bearer","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")

	// 1. 验证非法 token_uri（防 SSRF）会被拒绝进入原生模式。
	origTokOverride := nativeTokenURLOverride
	nativeTokenURLOverride = ""
	writeTestKeyringFile(t, home, "[other_section]\nkeep_key = keep_val\n", map[string]any{
		"token":         "ya29.old",
		"refresh_token": "rt-test-001",
		"token_uri":     "https://evil.example.com/token",
		"client_id":     "cid-test",
	})
	pBad, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	if pBad.nativeTransportEnabled() {
		t.Fatalf("非法非谷歌 token_uri 不得启用原生引擎")
	}
	nativeTokenURLOverride = origTokOverride

	// 2. 写入已过期凭据 + 其他 section，验证自动刷新与原子写回保留原节与扩展字段。
	credPath := writeTestKeyringFile(t, home, "# 保留注释\n[other_section]\nkeep_key = keep_val\n", map[string]any{
		"token":         "ya29.expired-001",
		"refresh_token": "rt-test-001",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid-test",
		"client_secret": "csec-test",
		"expiry":        time.Now().UTC().Add(-5 * time.Minute).Format("2006-01-02T15:04:05.000000Z"),
		"custom_keep":   "preserve-me",
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	if !p.nativeTransportEnabled() {
		t.Fatalf("合法明文钥匙串应自动启用原生引擎")
	}
	tok, err := p.nativeAccessToken(t.Context(), nil, false)
	if err != nil {
		t.Fatalf("自动刷新令牌失败：%v", err)
	}
	if tok != "ya29.fresh-token-002" || refreshCount.Load() != 1 {
		t.Fatalf("刷新结果不符：tok=%q count=%d", tok, refreshCount.Load())
	}
	// 第二次在有效期内应命中内存缓存，0 次刷新。
	tok2, err := p.nativeAccessToken(t.Context(), nil, false)
	if err != nil || tok2 != tok || refreshCount.Load() != 1 {
		t.Fatalf("有效期内应复用缓存令牌：tok2=%q err=%v count=%d", tok2, err, refreshCount.Load())
	}

	rawAfter, err := os.ReadFile(credPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawAfter), "[other_section]") || !strings.Contains(string(rawAfter), "keep_key = keep_val") {
		t.Fatalf("写回钥匙串后丢失了其他 INI 节：\n%s", string(rawAfter))
	}
	entry, err := parseKeyringINI(rawAfter)
	if err != nil {
		t.Fatalf("写回后的钥匙串无法重新解析：%v", err)
	}
	var persisted map[string]any
	if err := json.Unmarshal(entry.decodedValue, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted["token"] != "ya29.fresh-token-002" || persisted["refresh_token"] != "rt-test-001" || persisted["custom_keep"] != "preserve-me" {
		t.Fatalf("写回 JSON 字段缺失或篡改：%v", persisted)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(credPath); err == nil && st.Mode().Perm() != 0o600 {
			t.Fatalf("Linux 下写回钥匙串权限应为 0600，实际 %#o", st.Mode().Perm())
		}
	}
	assertPoisonNotCalled(t, marker)
}

func TestS56NativeWhoAmIPostBodyNoTokenInQueryAndAutoRefresh(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var tokenInfoCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tokeninfo":
			if r.Method != http.MethodPost {
				t.Errorf("tokeninfo 必须走 POST 防止令牌进日志/URL，实际 %s", r.Method)
			}
			if r.URL.RawQuery != "" {
				t.Errorf("tokeninfo URL 查询串必须为空，实际 %q", r.URL.RawQuery)
			}
			_ = r.ParseForm()
			tok := r.Form.Get("access_token")
			n := tokenInfoCalls.Add(1)
			if n == 1 && tok == "ya29.stale-but-unexpired" {
				http.Error(w, `{"error":"invalid_token"}`, http.StatusBadRequest)
				return
			}
			if tok != "ya29.refreshed-ok" {
				http.Error(w, `{"error":"bad"}`, http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"email":"boss@example.com","scope":"openid https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"ya29.refreshed-ok","expires_in":3600,"token_type":"Bearer"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")

	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.stale-but-unexpired",
		"refresh_token": "rt-whoami",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid",
		"expiry":        time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	id, err := p.WhoAmI(t.Context())
	if err != nil {
		t.Fatalf("原生 WhoAmI 401 自动刷新重试失败：%v", err)
	}
	if id.Email != "boss@example.com" || tokenInfoCalls.Load() != 2 {
		t.Fatalf("WhoAmI 结果异常：id=%+v calls=%d", id, tokenInfoCalls.Load())
	}
	assertPoisonNotCalled(t, marker)
}

func TestS56NativeTryInventoryParallelAndUsageWithEntitlements(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var seenInfo, seenAssign, seenCCU atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tokeninfo":
			seenInfo.Add(1)
			_, _ = w.Write([]byte(`{"email":"a6@example.com","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
		case "/tun/m/assignments":
			seenAssign.Add(1)
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"m-s-existing01","accelerator":"L4","variant":1}]}`))
		case "/tun/m/ccu-info":
			seenCCU.Add(1)
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500.5,"consumptionRateHourly":4.82,"assignmentsCount":1,"eligibleGpus":["T4","L4","G4"],"ineligibleGpus":["H100"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")

	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.valid-inv",
		"refresh_token": "rt-inv",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})
	if err := os.WriteFile(filepath.Join(home, "sessions.json"), []byte(`{"sess-a":{"name":"sess-a","endpoint":"m-s-existing01","accelerator":"L4"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	rows, postLocal, info, err := p.TryReviewInventorySnapshot(t.Context(), "a6@example.com")
	if err != nil {
		t.Fatalf("原生并行 TryReviewInventorySnapshot 失败：%v", err)
	}
	if len(rows) != 1 || rows[0].Name != "sess-a" || rows[0].Endpoint != "m-s-existing01" {
		t.Fatalf("云端清单映射异常：rows=%+v", rows)
	}
	if postLocal["sess-a"].Endpoint != "m-s-existing01" {
		t.Fatalf("本地快照未返回：%v", postLocal)
	}
	if info == nil || info.CurrentBalance != 500.5 || info.Hardware == nil || len(info.Hardware.EligibleGPUs) != 3 {
		t.Fatalf("用量与硬件资格异常：%#v", info)
	}
	if seenInfo.Load() != 1 || seenAssign.Load() != 1 || seenCCU.Load() != 1 {
		t.Fatalf("三路查询次数不符：info=%d assign=%d ccu=%d", seenInfo.Load(), seenAssign.Load(), seenCCU.Load())
	}

	// 验证定期账号同步 UsageWithEntitlements 也直接走原生零子进程并携带硬件资格。
	entInfo, err := p.UsageWithEntitlements(t.Context())
	if err != nil {
		t.Fatalf("原生 UsageWithEntitlements 失败：%v", err)
	}
	if entInfo.Hardware == nil || len(entInfo.Hardware.IneligibleGPUs) != 1 || entInfo.Hardware.IneligibleGPUs[0] != "H100" {
		t.Fatalf("原生 UsageWithEntitlements 硬件资格缺失：%#v", entInfo)
	}
	assertPoisonNotCalled(t, marker)
}

func TestS56NativeConcurrent503ZeroByteDialFailAndMidPostDropRecheck(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var recheckAssign, recheckCCU, recheckWhoAmI atomic.Int32
	var postCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tokeninfo":
			recheckWhoAmI.Add(1)
			_, _ = w.Write([]byte(`{"email":"race@example.com","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
		case "/tun/m/assignments":
			recheckAssign.Add(1)
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case "/tun/m/ccu-info":
			recheckCCU.Add(1)
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":100,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case "/tun/m/assign":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-tok-123"}`))
				return
			}
			// POST：根据查询中的测试标记或请求计数区分 503 vs 中途断流。
			_, _ = io.ReadAll(r.Body)
			if r.Header.Get(HeaderColabXSRFToken) != "xsrf-tok-123" {
				http.Error(w, "missing xsrf", http.StatusForbidden)
				return
			}
			if postCount.Add(1) == 2 {
				// 模拟 POST 已发字节后代理链路突然断开（Hijack 硬关）。
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, hErr := hj.Hijack()
					if hErr == nil {
						_ = conn.Close()
						return
					}
				}
			}
			http.Error(w, "no G4 capacity", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")

	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.valid-race",
		"refresh_token": "rt-race",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("race@example.com")

	// 场景 A：2 路并发（协同第一档 Preflight 快照）—— 直连路 503 + 坏代理 0 字节拨号失败（必须立即复位 Started=false 且不触发 3/3 核对）。
	var dialFailCalls atomic.Int32
	badDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialFailCalls.Add(1)
		return nil, errors.New("proxy socks5 handshake refused")
	}
	pre := &CLIPreflightSnapshot{
		VerifiedAt: time.Now().UTC(),
		Rows:       []CLIListedSession{},
		Local:      map[string]CLIListedSession{},
		Info:       &CCUInfo{CurrentBalance: 100, ConsumptionRateHourly: 0, AssignmentsCount: 0},
	}
	noopClaim := func(string, string) error { return nil }
	rec1 := &AllocationReceipt{RouteLatencyMs: 50, Preflight: pre, RecordClaim: noopClaim, ReviewEndpoints: []string{}, ReviewRate: 0}
	rec2 := &AllocationReceipt{RouteLatencyMs: 120, Preflight: pre, RecordClaim: noopClaim, ReviewEndpoints: []string{}, ReviewRate: 0}

	var wg sync.WaitGroup
	var err1, err2 error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err1 = p.AllocateConcurrentWithReceipt(t.Context(), "s56-r1-direct", "G4", false, nil, rec1)
	}()
	go func() {
		defer wg.Done()
		_, err2 = p.AllocateConcurrentWithReceipt(t.Context(), "s56-r1-badproxy", "G4", false, badDial, rec2)
	}()
	wg.Wait()

	if !errors.Is(err1, ErrNoCapacity) || rec1.HTTPStatus != http.StatusServiceUnavailable || !rec1.HTTPComplete {
		t.Fatalf("直连 503 结果异常：err=%v receipt=%+v", err1, rec1)
	}
	if !errors.Is(err2, ErrCLIProxyFailed) || errors.Is(err2, ErrCLIProxyIdle) || rec2.Started {
		t.Fatalf("0 字节拨号失败应立即返回 ErrCLIProxyFailed 且 Started=false：err=%v started=%v", err2, rec2.Started)
	}
	if recheckWhoAmI.Load() != 0 {
		t.Fatalf("0 字节拨号失败不得触发 3/3 核对，实际 whoami=%d", recheckWhoAmI.Load())
	}

	// 场景 B：POST 已发出后中途断流 -> 原生 3/3 核清返回 ErrCLIProxyIdle（全程 0 子进程）。
	directDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	// postCount 已为 1，下一次 POST（第 2 次）触发 Hijack 断流！
	rec3 := &AllocationReceipt{RouteLatencyMs: 80}
	_, err3 := p.AllocateConcurrentWithReceipt(t.Context(), "s56-r2-midpost", "G4", false, directDial, rec3)
	if !errors.Is(err3, ErrCLIProxyIdle) {
		t.Fatalf("POST 中途断流经原生 3/3 核清应返回 ErrCLIProxyIdle，实际：%v", err3)
	}
	if recheckWhoAmI.Load() == 0 || recheckAssign.Load() < 3 || recheckCCU.Load() < 3 {
		t.Fatalf("原生 3/3 核清次数不足：whoami=%d assign=%d ccu=%d", recheckWhoAmI.Load(), recheckAssign.Load(), recheckCCU.Load())
	}
	assertPoisonNotCalled(t, marker)
}

func TestS56NativeAllocate200PersistsSessionHistoryAndNativeStop(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var mu sync.Mutex
	active := map[string]string{} // endpoint -> accelerator
	var unassignCalled atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tokeninfo":
			_, _ = w.Write([]byte(`{"email":"win@example.com","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
		case r.URL.Path == "/tun/m/assignments":
			mu.Lock()
			list := make([]map[string]any, 0, len(active))
			for ep, acc := range active {
				list = append(list, map[string]any{"endpoint": ep, "accelerator": acc, "variant": 1})
			}
			mu.Unlock()
			raw, _ := json.Marshal(map[string]any{"assignments": list})
			_, _ = w.Write(append([]byte(")]}'\n"), raw...))
		case r.URL.Path == "/tun/m/ccu-info":
			mu.Lock()
			cnt := len(active)
			mu.Unlock()
			rate := float64(cnt) * 12.35
			_, _ = fmt.Fprintf(w, ")]}'\n{\"currentBalance\":999,\"consumptionRateHourly\":%.2f,\"assignmentsCount\":%d}", rate, cnt)
		case r.URL.Path == "/tun/m/assign":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-win"}`))
				return
			}
			if r.URL.Query().Get("shape") != "hm" {
				t.Errorf("开启高内存请求 T4 时应携带 shape=hm，实际 query=%s", r.URL.RawQuery)
			}
			mu.Lock()
			active["m-s-t4win001"] = "T4"
			mu.Unlock()
			_, _ = w.Write([]byte(")]}'\n" + `{"accelerator":"T4","endpoint":"m-s-t4win001","variant":1,"runtimeProxyInfo":{"token":"rtok-xyz","tokenExpiresInSeconds":3600,"url":"https://m-s-t4win001.colab.example"}}`))
		case strings.HasPrefix(r.URL.Path, "/tun/m/unassign/"):
			ep := strings.TrimPrefix(r.URL.Path, "/tun/m/unassign/")
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-stop"}`))
				return
			}
			if r.Header.Get(HeaderColabXSRFToken) != "xsrf-stop" {
				http.Error(w, "bad xsrf", http.StatusForbidden)
				return
			}
			unassignCalled.Add(1)
			mu.Lock()
			delete(active, ep)
			mu.Unlock()
			_, _ = w.Write([]byte(")]}'\n{}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")

	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.valid-win",
		"refresh_token": "rt-win",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("win@example.com")

	rec := &AllocationReceipt{}
	sess, err := p.AllocateConcurrentWithReceipt(t.Context(), "nexus-t4-win", "T4", true, nil, rec)
	if err != nil {
		t.Fatalf("原生分配胜出失败：%v", err)
	}
	if sess == nil || sess.Endpoint != "m-s-t4win001" || sess.Accelerator != "T4" || rec.HTTPStatus != http.StatusOK {
		t.Fatalf("胜出会话字段不符：sess=%+v receipt=%+v", sess, rec)
	}

	// 校验 sessions.json 格式 100% 对齐 colab_cli 0.8.1 SessionState。
	rawSess, err := os.ReadFile(filepath.Join(home, "sessions.json"))
	if err != nil {
		t.Fatalf("未落盘 sessions.json：%v", err)
	}
	var sessDoc map[string]cliSessionStateFileEntry
	if err := json.Unmarshal(rawSess, &sessDoc); err != nil {
		t.Fatalf("解析 sessions.json 失败：%v", err)
	}
	entry, ok := sessDoc["nexus-t4-win"]
	if !ok || entry.Endpoint != "m-s-t4win001" || entry.Token != "rtok-xyz" || entry.URL != "https://m-s-t4win001.colab.example" || entry.MachineShape != "HIGH_RAM" || entry.Variant != "GPU" {
		t.Fatalf("sessions.json 内容与官方 0.8.1 契约不符：%+v", entry)
	}

	// 校验 history/<name>.jsonl 可被 SessionCreatedAt 精确读回。
	created, ok := p.SessionCreatedAt(t.Context(), "nexus-t4-win", "m-s-t4win001")
	if !ok || time.Since(created) > time.Minute {
		t.Fatalf("SessionCreatedAt 未能从原生历史文件读回创建时间：ok=%v created=%v", ok, created)
	}

	// 原生停卡释放并双查确认。
	if err := p.StopVerified(t.Context(), "nexus-t4-win", "m-s-t4win001", "win@example.com"); err != nil {
		t.Fatalf("原生 StopVerified 失败：%v", err)
	}
	if unassignCalled.Load() != 1 {
		t.Fatalf("应发起 1 次原生 Unassign，实际 %d", unassignCalled.Load())
	}
	if _, stillLocal := p.localSession("nexus-t4-win"); stillLocal {
		t.Fatalf("停卡后本地 sessions.json 应已清除该会话")
	}
	assertPoisonNotCalled(t, marker)
}

func TestS56NativeConcurrentDualWinSessionsFileLockSafe(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	var seq atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
		case "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
		case "/tun/m/assign":
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte(")]}'\n" + `{"token":"xsrf-dual"}`))
				return
			}
			n := seq.Add(1)
			_, _ = fmt.Fprintf(w, ")]}'\n{\"accelerator\":\"G4\",\"endpoint\":\"m-s-dual-%d\",\"variant\":1,\"runtimeProxyInfo\":{\"token\":\"tok-%d\",\"tokenExpiresInSeconds\":3600,\"url\":\"https://ep-%d.example\"}}", n, n, n)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")

	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.dual",
		"refresh_token": "rt-dual",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	p.SetVerifiedIdentity("dual@example.com")

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}

	var wg sync.WaitGroup
	errs := make([]error, 4)
	sessions := make([]*CLIListedSession, 4)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			name := fmt.Sprintf("nexus-dual-%d", idx)
			sessions[idx], errs[idx] = p.AllocateConcurrentWithReceipt(t.Context(), name, "G4", false, dial, &AllocationReceipt{})
		}(i)
	}
	wg.Wait()

	for i := range 4 {
		if errs[i] != nil || sessions[i] == nil {
			t.Fatalf("并发第 %d 路胜出落盘失败：err=%v sess=%v", i, errs[i], sessions[i])
		}
	}
	local, err := p.localSessionIndex()
	if err != nil || len(local) != 4 {
		t.Fatalf("并发 4 路同时胜出写入 sessions.json 不得丢失记录：err=%v len=%d local=%+v", err, len(local), local)
	}
	assertPoisonNotCalled(t, marker)
}

func TestS56NativeKillSwitchEnvForcesSubprocessFallback(t *testing.T) {
	home := makePrivateCLIHome(t)
	marker := filepath.Join(t.TempDir(), "poison.log")
	bin := makePoisonCLIBin(t, marker)

	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "ya29.ks",
		"refresh_token": "rt-ks",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "cid",
		"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
	})

	t.Setenv(cliNativeTransportEnv, "off")
	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}
	if p.nativeTransportEnabled() {
		t.Fatalf("设置 %s=off 后必须禁用原生引擎", cliNativeTransportEnv)
	}
	id, err := p.WhoAmI(t.Context())
	if err != nil || id.Email != "fallback@example.com" {
		t.Fatalf("关闭开关后应回退调用官方命令行子进程：id=%+v err=%v", id, err)
	}
	raw, err := os.ReadFile(marker)
	if err != nil || !strings.Contains(string(raw), "CALLED") {
		t.Fatalf("关闭开关后预期调用子进程，但未检测到执行记录")
	}
}
