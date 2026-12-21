package colab

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

func TestTunnelUsageRequiresReportedBalanceRateAndCount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		body  string
		valid bool
	}{
		{"explicit zero", `{"currentBalance":0,"consumptionRateHourly":0,"assignmentsCount":0}`, true},
		{"missing balance", `{"consumptionRateHourly":12.35,"assignmentsCount":1}`, false},
		{"null balance", `{"currentBalance":null,"consumptionRateHourly":12.35,"assignmentsCount":1}`, false},
		{"missing rate", `{"currentBalance":0,"assignmentsCount":1}`, false},
		{"null count", `{"currentBalance":0,"consumptionRateHourly":0,"assignmentsCount":null}`, false},
		{"invalid count", `{"currentBalance":0,"consumptionRateHourly":0,"assignmentsCount":-1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/tun/m/ccu-info" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client, err := NewClient(ClientOptions{BaseURL: server.URL, HTTPClient: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			info, err := client.GetCCUInfo(context.Background(), "fixture")
			if tc.valid {
				if err != nil || info == nil || *info != (CCUInfo{}) {
					t.Fatalf("expected explicit zero usage, got %+v, %v", info, err)
				}
			} else if err == nil || info != nil {
				t.Fatalf("incomplete usage accepted: %+v", info)
			}
		})
	}
}

func TestGPUSpecsAndHelpers(t *testing.T) {
	cases := []struct {
		name     string
		wantRate float64
		wantVRAM float64
		wantAcc  string
	}{
		{"G4-Blackwell-96GB", 12.35, 96.0, "G4"},
		{"G4", 12.35, 96.0, "G4"},
		{"L4", 2.73, 24.0, "L4"},
		{"T4", 1.32, 16.0, "T4"},
		{"A100", 11.77, 40.0, "A100"},
		{"A100-80GB", 14.50, 80.0, "A100"},
		{"H100", 19.60, 80.0, "H100"},
		{"V5E1", 2.00, 16.0, "V5E1"},
		{"V6E1", 3.50, 32.0, "V6E1"},
	}
	for _, tc := range cases {
		spec := GetGPUSpec(tc.name)
		if spec.CUPerHour != tc.wantRate || spec.VRAMGB != tc.wantVRAM || spec.Accelerator != tc.wantAcc {
			t.Fatalf("显卡 %s 规格不符：got=%+v want rate=%.2f vram=%.1f acc=%s", tc.name, spec, tc.wantRate, tc.wantVRAM, tc.wantAcc)
		}
	}

	if SupportsHighMem("L4") || SupportsHighMem("G4") || SupportsHighMem("H100") {
		t.Fatal("L4、G4 与 H100 均为谷歌单规格形态，绝不应允许发送 shape=hm")
	}
	if !SupportsHighMem("T4") || !SupportsHighMem("A100") {
		t.Fatal("T4 与 A100 应支持可选高内存形态")
	}

	nbh := GenerateNotebookHash()
	if err := ValidateNotebookHash(nbh); err != nil {
		t.Fatalf("生成的 44 字符安全 nbh 校验失败: %v (nbh=%q)", err, nbh)
	}
	if err := ValidateNotebookHash("short-nbh"); err == nil {
		t.Fatal("反向断言失败：非法短 nbh 应当被拦截")
	}

	stripped := StripXSSIPrefix([]byte(")]}'\n{\"ok\":true}"))
	if string(stripped) != `{"ok":true}` {
		t.Fatalf("剥离 XSSI 前缀失败，得到 %q", string(stripped))
	}
}

func TestOAuthPKCEFlowAndSSRFGuard(t *testing.T) {
	pair, err := GeneratePKCE()
	if err != nil {
		t.Fatalf("GeneratePKCE 失败: %v", err)
	}
	sum := sha256.Sum256([]byte(pair.CodeVerifier))
	if expected := base64.RawURLEncoding.EncodeToString(sum[:]); pair.CodeChallenge != expected {
		t.Fatalf("PKCE S256 挑战值不匹配：got=%s want=%s", pair.CodeChallenge, expected)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			grant := r.FormValue("grant_type")
			if grant == "authorization_code" {
				if r.FormValue("code") != "FAKE-AUTH-CODE-TEST-ONLY" || r.FormValue("code_verifier") != pair.CodeVerifier {
					http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "FAKE-ACCESS-TOKEN-TEST-ONLY",
					"refresh_token": "FAKE-REFRESH-TOKEN-TEST-ONLY",
					"expires_in":    3600,
					"token_type":    "Bearer",
				})
				return
			}
			if grant == "refresh_token" && r.FormValue("refresh_token") == "FAKE-REFRESH-TOKEN-TEST-ONLY" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": "FAKE-ACCESS-REFRESHED-TEST-ONLY",
					"expires_in":   1800,
					"token_type":   "Bearer",
				})
				return
			}
			http.Error(w, `{"error":"unsupported_grant"}`, http.StatusBadRequest)
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer FAKE-ACCESS-TOKEN-TEST-ONLY" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             "u-1001",
				"email":          "tester@example.invalid",
				"verified_email": true,
				"name":           "测试账号",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewOAuthClient(OAuthConfig{
		ClientID:     "FAKE-CLIENT-ID-TEST-ONLY",
		ClientSecret: "FAKE-CLIENT-SECRET-TEST-ONLY",
		RedirectURI:  srv.URL + OAuthCallbackPath,
		AuthURL:      srv.URL + "/auth",
		TokenURL:     srv.URL + "/token",
		UserInfoURL:  srv.URL + "/userinfo",
		HTTPClient:   srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewOAuthClient 失败: %v", err)
	}

	authURL, err := client.BuildAuthURL("state-xyz", pair.CodeChallenge, "tester@example.invalid")
	if err != nil {
		t.Fatalf("BuildAuthURL 失败: %v", err)
	}
	parsedAuth, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("解析授权链接失败: %v", err)
	}
	if parsedAuth.Query().Get("code_challenge_method") != "S256" || parsedAuth.Query().Get("state") != "state-xyz" || parsedAuth.Query().Get("redirect_uri") != srv.URL+OAuthCallbackPath || parsedAuth.Query().Has("token_usage") {
		t.Fatalf("授权链接缺少 PKCE 核心参数: %s", authURL)
	}

	code, st, err := ExtractCodeAndState("https://sdk.cloud.google.com/applicationdefaultauthcode.html?code=FAKE-AUTH-CODE-TEST-ONLY&state=state-xyz")
	if err != nil || code != "FAKE-AUTH-CODE-TEST-ONLY" || st != "state-xyz" {
		t.Fatalf("ExtractCodeAndState 解析异常: code=%q state=%q err=%v", code, st, err)
	}

	tok, err := client.ExchangeCode(context.Background(), code, pair.CodeVerifier)
	if err != nil || tok.AccessToken != "FAKE-ACCESS-TOKEN-TEST-ONLY" || tok.RefreshToken != "FAKE-REFRESH-TOKEN-TEST-ONLY" {
		t.Fatalf("ExchangeCode 结果异常: tok=%+v err=%v", tok, err)
	}

	info, err := client.FetchUserInfo(context.Background(), tok.AccessToken)
	if err != nil || info.Email != "tester@example.invalid" {
		t.Fatalf("FetchUserInfo 结果异常: info=%+v err=%v", info, err)
	}

	refreshed, err := client.RefreshToken(context.Background(), tok.RefreshToken, DefaultGoogleTokenURL, "", "")
	if err != nil || refreshed.AccessToken != "FAKE-ACCESS-REFRESHED-TEST-ONLY" {
		t.Fatalf("RefreshToken 结果异常: refreshed=%+v err=%v", refreshed, err)
	}

	// 反向测试：非法内网/元数据时地址必须触发 SSRF 白名单拦截。
	if _, err := client.RefreshToken(context.Background(), tok.RefreshToken, "http://169.254.169.254/latest/meta-data", "", ""); !errors.Is(err, ErrInvalidTokenURI) {
		t.Fatalf("反向断言失败：非法 token_uri 应返回 ErrInvalidTokenURI，实际 %v", err)
	}
}

func TestWebOAuthRedirectConfiguration(t *testing.T) {
	t.Setenv("COLAB_NEXUS_GOOGLE_REDIRECT_URI", "")
	t.Setenv("COLAB_NEXUS_PUBLIC_BASE_URL", "")
	if got := LoadOAuthConfigFromEnv().RedirectURI; got != "" {
		t.Fatalf("unexpected default redirect: %s", got)
	}
	t.Setenv("COLAB_NEXUS_PUBLIC_BASE_URL", "https://panel.example.invalid/tools/")
	if got := LoadOAuthConfigFromEnv().RedirectURI; got != "https://panel.example.invalid/tools/oauth/callback" {
		t.Fatalf("public base redirect: %s", got)
	}
	t.Setenv("COLAB_NEXUS_GOOGLE_REDIRECT_URI", "https://panel.example.invalid/registered")
	if got := LoadOAuthConfigFromEnv().RedirectURI; got != "https://panel.example.invalid/registered" {
		t.Fatalf("explicit redirect: %s", got)
	}
}

func TestColabTunnelAPIProtocolAndErrors(t *testing.T) {
	var assignStep int32
	var unassignStep int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Colab-Client-Agent") != "colab-cli" {
			http.Error(w, "missing agent header", http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("authuser") != "0" {
			http.Error(w, "missing authuser=0", http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") != "Bearer FAKE-COLAB-TOKEN-TEST-ONLY" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost {
			if ct := r.Header.Get("Content-Type"); ct != "" {
				http.Error(w, "unexpected Content-Type: "+ct, http.StatusBadRequest)
				return
			}
			b, _ := io.ReadAll(r.Body)
			if string(b) != "{}" {
				http.Error(w, "POST body must be {}", http.StatusLengthRequired)
				return
			}
		}

		switch r.URL.Path {
		case "/tun/m/ccu-info":
			_, _ = w.Write([]byte(")]}'\n{\"currentBalance\":2797.74,\"consumptionRateHourly\":12.35,\"assignmentsCount\":1}"))
		case "/tun/m/assignments":
			_, _ = w.Write([]byte(")]}'\n{\"assignments\":[{\"accelerator\":\"G4\",\"endpoint\":\"m-s-g4-001\",\"variant\":1,\"machineShape\":0,\"runtimeProxyInfo\":{\"token\":\"FAKE-PROXY-TOK-TEST-ONLY\",\"tokenExpiresInSeconds\":3600,\"url\":\"https://8080-m-s-g4-001.prod.colab.dev\"}}]}"))
		case "/tun/m/assign":
			nbh := r.URL.Query().Get("nbh")
			if len(nbh) != 44 {
				http.Error(w, "invalid nbh length", http.StatusBadRequest)
				return
			}
			accel := r.URL.Query().Get("accelerator")
			if r.URL.Query().Get("shape") == "hm" && (accel == "G4" || accel == "H100" || accel == "L4") {
				w.Header().Set("Content-Type", "text/html; charset=UTF-8")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`<!DOCTYPE html><html lang=en><meta charset=utf-8><meta name=viewport content="initial-scale=1, minimum-scale=1, width=device-width"><title>Error 400 (Bad Request)!!1</title><style>body{color:#222}</style><p><b>400.</b> <ins>That&#39;s an error.</ins><p>That&#39;s all we know.`))
				return
			}
			if accel == "BAD_GPU" {
				w.Header().Set("Content-Type", "text/html; charset=UTF-8")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`<!DOCTYPE html><html lang=en><meta charset=utf-8><meta name=viewport content="initial-scale=1, minimum-scale=1, width=device-width"><title>Error 400 (Bad Request)!!1</title><style>body{color:#222}</style><p><b>400.</b> <ins>That&#39;s an error.</ins><p>That&#39;s all we know.`))
				return
			}
			if accel == "H100" && r.Method == http.MethodPost {
				http.Error(w, "no gpu available", http.StatusServiceUnavailable)
				return
			}
			if r.Method == http.MethodGet {
				atomic.AddInt32(&assignStep, 1)
				_, _ = w.Write([]byte(")]}'\n{\"acc\":\"G4\",\"nbh\":\"" + nbh + "\",\"token\":\"FAKE-XSRF-ASSIGN-TEST-ONLY\",\"variant\":\"GPU\"}"))
				return
			}
			if r.Header.Get("X-Goog-Colab-Token") != "FAKE-XSRF-ASSIGN-TEST-ONLY" {
				http.Error(w, "bad xsrf", http.StatusForbidden)
				return
			}
			atomic.AddInt32(&assignStep, 1)
			_, _ = w.Write([]byte(")]}'\n{\"accelerator\":\"G4\",\"endpoint\":\"m-s-g4-new\",\"variant\":1,\"runtimeProxyInfo\":{\"token\":\"FAKE-PROXY-NEW-TEST-ONLY\",\"tokenExpiresInSeconds\":3600,\"url\":\"https://8080-m-s-g4-new.prod.colab.dev\"}}"))
		case "/tun/m/unassign/m-s-g4-new":
			if r.Method == http.MethodGet {
				atomic.AddInt32(&unassignStep, 1)
				_, _ = w.Write([]byte(")]}'\n{\"token\":\"FAKE-XSRF-UNASSIGN-TEST-ONLY\"}"))
				return
			}
			if r.Header.Get("X-Goog-Colab-Token") != "FAKE-XSRF-UNASSIGN-TEST-ONLY" {
				http.Error(w, "bad unassign xsrf", http.StatusForbidden)
				return
			}
			atomic.AddInt32(&unassignStep, 1)
			_, _ = w.Write([]byte(")]}'\n{}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := NewClient(ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewClient 失败: %v", err)
	}
	ctx := context.Background()

	ccu, err := c.GetCCUInfo(ctx, "FAKE-COLAB-TOKEN-TEST-ONLY")
	if err != nil || ccu.CurrentBalance != 2797.74 || ccu.ConsumptionRateHourly != 12.35 || ccu.AssignmentsCount != 1 {
		t.Fatalf("GetCCUInfo 结果异常: ccu=%+v err=%v", ccu, err)
	}

	assignments, err := c.ListAssignments(ctx, "FAKE-COLAB-TOKEN-TEST-ONLY")
	if err != nil || len(assignments) != 1 || assignments[0].Endpoint != "m-s-g4-001" {
		t.Fatalf("ListAssignments 结果异常: list=%+v err=%v", assignments, err)
	}

	res, err := c.Assign(ctx, "FAKE-COLAB-TOKEN-TEST-ONLY", AssignOptions{Accelerator: "G4-Blackwell-96GB", HighMem: true})
	if err != nil || res.Endpoint != "m-s-g4-new" || atomic.LoadInt32(&assignStep) != 2 {
		t.Fatalf("Assign 两步握手异常: res=%+v steps=%d err=%v", res, atomic.LoadInt32(&assignStep), err)
	}

	if err := c.Unassign(ctx, "FAKE-COLAB-TOKEN-TEST-ONLY", "m-s-g4-new"); err != nil || atomic.LoadInt32(&unassignStep) != 2 {
		t.Fatalf("Unassign 两步握手异常: steps=%d err=%v", atomic.LoadInt32(&unassignStep), err)
	}

	// 反向断言：错误令牌应归类为 ErrAuth，503 缺卡应归类为 ErrNoCapacity。
	if _, err := c.GetCCUInfo(ctx, "FAKE-WRONG-TOKEN-TEST-ONLY"); !errors.Is(err, ErrAuth) {
		t.Fatalf("反向断言失败：401 应映射为 ErrAuth，实际 %v", err)
	}
	if _, err := c.Assign(ctx, "FAKE-COLAB-TOKEN-TEST-ONLY", AssignOptions{Accelerator: "H100"}); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("反向断言失败：503 应映射为 ErrNoCapacity，实际 %v", err)
	}

	// 反向断言：谷歌 HTML 400 错误页必须剥离标签提取可读摘要，严禁暴露原始 <meta 标记。
	htmlErr := classifyTunnelHTTPError(http.MethodGet, "/tun/m/assign", http.StatusBadRequest,
		`<!DOCTYPE html><html lang=en><meta charset=utf-8><meta name=viewport content="initial-scale=1, width=device-width"><title>Error 400 (Bad Request)!!1</title><style>body{margin:0}</style><p><b>400.</b> That&#39;s an error.`)
	if !errors.Is(htmlErr, ErrAcceleratorRejected) {
		t.Fatalf("反向断言失败：HTML 400 应映射为 ErrAcceleratorRejected，实际 %v", htmlErr)
	}
	if strings.Contains(htmlErr.Error(), "<!DOCTYPE") || strings.Contains(htmlErr.Error(), "<meta") {
		t.Fatalf("HTML 400 错误消息未剥离标签：%s", htmlErr.Error())
	}
	if !strings.Contains(htmlErr.Error(), "Error 400 (Bad Request)") {
		t.Fatalf("HTML 400 错误消息缺少可读摘要：%s", htmlErr.Error())
	}

	// 反向断言：上下文取消必须保留 context.Canceled 错误链，便于抢卡引擎静默处理首胜/停机取消。
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Assign(cancelCtx, "FAKE-COLAB-TOKEN-TEST-ONLY", AssignOptions{Accelerator: "G4"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("反向断言失败：已取消上下文应保留 context.Canceled 链，实际 %v", err)
	}
}

func TestListAssignmentsRequiresCompleteList(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		valid  bool
	}{
		{"explicit empty list", http.StatusOK, `{"assignments":[]}`, true},
		{"empty body", http.StatusOK, "", false},
		{"no content", http.StatusNoContent, "", false},
		{"null response", http.StatusOK, "null", false},
		{"unknown shape", http.StatusOK, `{"items":[]}`, false},
		{"null list", http.StatusOK, `{"assignments":null}`, false},
		{"null entry", http.StatusOK, `{"assignments":[null]}`, false},
		{"entry without endpoint", http.StatusOK, `{"assignments":[{"endpoint":"valid-endpoint"},{}]}`, false},
		{"blank endpoint", http.StatusOK, `{"assignments":[{"endpoint":"  "}]}`, false},
		{"redirect", http.StatusTemporaryRedirect, `{"assignments":[]}`, false},
		{"partial content", http.StatusPartialContent, `{"assignments":[]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			client, err := NewClient(ClientOptions{BaseURL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			items, err := client.ListAssignments(context.Background(), "test-only-token")
			if tc.valid {
				if err != nil || items == nil || len(items) != 0 {
					t.Fatalf("explicit empty list: %#v, err=%v", items, err)
				}
			} else if err == nil || items != nil {
				t.Fatalf("incomplete list accepted: %#v, err=%v", items, err)
			}
		})
	}
}

func TestTunnelManagerForwardAndExecCommand(t *testing.T) {
	// 启动真实目标 HTTP 后端，验证通过 WebSocket-SSH 隧道透明端口转发。
	backendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello-via-ssh-tunnel"))
	}))
	defer backendSrv.Close()
	backendAddr := backendSrv.Listener.Addr().(*net.TCPAddr)

	// 构造真实内嵌 SSH 服务端（挂在 httptest WebSocket 之上）。
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成测试 SSH 主机密钥失败: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("构造主机签名器失败: %v", err)
	}

	var wsConnectCount int32
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/colab/ssh" {
			http.NotFound(w, r)
			return
		}
		tok := r.URL.Query().Get("colab-runtime-proxy-token")
		if tok == "FAKE-EXPIRED-TOK-TEST-ONLY" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if tok != "FAKE-VALID-WS-TOK-TEST-ONLY" {
			http.Error(w, "too many", http.StatusTooManyRequests)
			return
		}
		pubHeader := strings.TrimSpace(r.Header.Get("X-Colab-Ssh-Pubkey"))
		if !strings.HasPrefix(pubHeader, "ssh-ed25519 ") {
			http.Error(w, "missing pubkey", http.StatusBadRequest)
			return
		}

		wsConn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		atomic.AddInt32(&wsConnectCount, 1)
		wsConn.SetReadLimit(-1)
		netConn := websocket.NetConn(r.Context(), wsConn, websocket.MessageBinary)

		sshSrvCfg := &ssh.ServerConfig{
			PublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
				return &ssh.Permissions{}, nil
			},
		}
		sshSrvCfg.AddHostKey(hostSigner)

		srvConn, chans, reqs, err := ssh.NewServerConn(netConn, sshSrvCfg)
		if err != nil {
			_ = wsConn.Close(websocket.StatusInternalError, "ssh failed")
			return
		}
		defer srvConn.Close()
		go ssh.DiscardRequests(reqs)

		for newChan := range chans {
			switch newChan.ChannelType() {
			case "session":
				ch, chReqs, err := newChan.Accept()
				if err != nil {
					continue
				}
				go handleMockSSHSession(ch, chReqs)
			case "direct-tcpip":
				var payload struct {
					Host       string
					Port       uint32
					OriginHost string
					OriginPort uint32
				}
				if err := ssh.Unmarshal(newChan.ExtraData(), &payload); err != nil {
					_ = newChan.Reject(ssh.Prohibited, "bad payload")
					continue
				}
				target, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", payload.Host, payload.Port), 3*time.Second)
				if err != nil {
					_ = newChan.Reject(ssh.ConnectionFailed, err.Error())
					continue
				}
				ch, chReqs, err := newChan.Accept()
				if err != nil {
					_ = target.Close()
					continue
				}
				go ssh.DiscardRequests(chReqs)
				go func() {
					defer target.Close()
					defer ch.Close()
					done := make(chan struct{})
					go func() {
						_, _ = io.Copy(ch, target)
						close(done)
					}()
					_, _ = io.Copy(target, ch)
					<-done
				}()
			default:
				_ = newChan.Reject(ssh.UnknownChannelType, "unsupported")
			}
		}
	}))
	defer wsSrv.Close()

	mgr := NewTunnelManager()
	defer mgr.CloseAll()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	opts := TunnelConnectOptions{
		NodeID:     "node-test-g4",
		ProxyURL:   wsSrv.URL,
		ProxyToken: "FAKE-VALID-WS-TOK-TEST-ONLY",
		HTTPClient: wsSrv.Client(),
	}

	// 1. 测试 EnsureForward 端口转发与复用。
	localURL1, err := mgr.EnsureForward(ctx, opts, backendAddr.Port)
	if err != nil {
		t.Fatalf("EnsureForward 失败: %v", err)
	}
	localURL2, err := mgr.EnsureForward(ctx, opts, backendAddr.Port)
	if err != nil || localURL1 != localURL2 {
		t.Fatalf("EnsureForward 应复用同一本机端口：first=%s second=%s err=%v", localURL1, localURL2, err)
	}
	resp, err := http.Get(localURL1)
	if err != nil {
		t.Fatalf("通过本机转发端口访问后端失败: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "hello-via-ssh-tunnel" {
		t.Fatalf("隧道转发响应不匹配：got=%q", string(body))
	}

	// 2. 测试同一隧道上复用执行远端命令（正向 0 退出码与非零退出码）。
	execOK, err := mgr.ExecCommand(ctx, opts, "echo ok")
	if err != nil || execOK.ExitCode != 0 || strings.TrimSpace(execOK.Stdout) != "ok" {
		t.Fatalf("ExecCommand 正向执行异常: res=%+v err=%v", execOK, err)
	}
	execFail, err := mgr.ExecCommand(ctx, opts, "fail-cmd")
	if err != nil || execFail.ExitCode != 42 || !strings.Contains(execFail.Stderr, "simulated failure") {
		t.Fatalf("ExecCommand 非零退出码解析异常: res=%+v err=%v", execFail, err)
	}
	if got := atomic.LoadInt32(&wsConnectCount); got != 1 {
		t.Fatalf("同节点 EnsureForward 与 ExecCommand 必须复用唯一一条隧道，实际建连 %d 次", got)
	}

	// 3. 反向断言：401 令牌失效返回 ErrTunnelAuth，且错误信息绝不泄漏明文令牌。
	badOpts := TunnelConnectOptions{
		NodeID:     "node-bad-auth",
		ProxyURL:   wsSrv.URL,
		ProxyToken: "FAKE-EXPIRED-TOK-TEST-ONLY",
		HTTPClient: wsSrv.Client(),
	}
	if _, err := mgr.EnsureForward(ctx, badOpts, backendAddr.Port); !errors.Is(err, ErrTunnelAuth) {
		t.Fatalf("反向断言失败：401 应返回 ErrTunnelAuth，实际 %v", err)
	} else if strings.Contains(err.Error(), "FAKE-EXPIRED-TOK-TEST-ONLY") {
		t.Fatalf("安全断言失败：错误文本泄漏了 proxy_token：%s", err.Error())
	}

	if closed := mgr.CloseAll(); closed != 1 {
		t.Fatalf("CloseAll 应回收 1 条隧道，实际 %d", closed)
	}
}

func handleMockSSHSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		if req.Type != "exec" {
			_ = req.Reply(false, nil)
			continue
		}
		var payload struct{ Command string }
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
			_ = req.Reply(false, nil)
			return
		}
		_ = req.Reply(true, nil)

		exitStatus := uint32(0)
		switch strings.TrimSpace(payload.Command) {
		case "echo ok":
			_, _ = ch.Write([]byte("ok\n"))
		default:
			_, _ = ch.Stderr().Write([]byte("simulated failure\n"))
			exitStatus = 42
		}
		var statusBuf [4]byte
		binary.BigEndian.PutUint32(statusBuf[:], exitStatus)
		_, _ = ch.SendRequest("exit-status", false, statusBuf[:])
		return
	}
}

// 未知型号与 CPU 不能静默回退成 T4。
func TestP1A03GetGPUSpecNoSilentT4(t *testing.T) {
	for _, name := range []string{"NONE", "CPU", "VARIANT_CPU"} {
		spec, ok := LookupGPUSpec(name)
		if !ok || spec.CanonicalTier != "CPU" || spec.AcceleratorKind != AcceleratorKindCPU || spec.VRAMGB != 0 || spec.CUPerHour != 0 || spec.Label == "T4-16GB" {
			t.Fatalf("LookupGPUSpec(%q) 应返回零显存零费率 CPU 规格：%+v ok=%v", name, spec, ok)
		}
	}
	for _, name := range []string{"", "V100-32GB", "TPU-X"} {
		spec := GetGPUSpec(name)
		if spec.VRAMGB > 0 || spec.CUPerHour > 0 || spec.Label == "T4-16GB" {
			t.Fatalf("GetGPUSpec(%q) 静默回退：%+v", name, spec)
		}
		if _, ok := LookupGPUSpec(name); ok {
			t.Fatalf("LookupGPUSpec(%q) 不应识别为已知型号", name)
		}
	}
	if spec, ok := LookupGPUSpec("t4"); !ok || spec.Label != "T4-16GB" {
		t.Fatalf("已知型号查找失败：%+v %v", spec, ok)
	}
	if !IsCPUAccelerator("none") || !IsCPUAccelerator(" ") || !IsCPUAccelerator("CPU") || IsCPUAccelerator("T4") {
		t.Fatal("CPU 加速器判定错误")
	}
}
