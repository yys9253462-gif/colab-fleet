package colab

import (
	"bytes"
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

// TestCL64_B01_P0_1_ClassifyPreservesStructuredErrorOverOuterCancel 验证 B01-P0-1：
// 外层上下文已取消时，已收到的结构化业务/协议/代理错误必须优先保留，严禁被洗白为 context.Canceled。
func TestCL64_B01_P0_1_ClassifyPreservesStructuredErrorOverOuterCancel(t *testing.T) {
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"结构化接口错", &APIError{StatusCode: http.StatusTooManyRequests, Message: "限流"}, nil},
		{"鉴权失败", fmt.Errorf("上游鉴权失效: %w", ErrAuth), ErrAuth},
		{"速率限流", ErrRateLimit, ErrRateLimit},
		{"实例数超限", ErrTooManyAssignments, ErrTooManyAssignments},
		{"无库存", ErrNoCapacity, ErrNoCapacity},
		{"加速器被拒", ErrAcceleratorRejected, ErrAcceleratorRejected},
		{"地区受限", ErrGeoRestricted, ErrGeoRestricted},
		{"账单受限", ErrBillingRestricted, ErrBillingRestricted},
		{"代理故障", fmt.Errorf("%w：网关断流", ErrCLIProxyFailed), ErrCLIProxyFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyNativeTransportErrWithCtxErr(context.Canceled, dial, tc.err)
			if errors.Is(got, context.Canceled) {
				t.Fatalf("结构化错误被外层取消洗白：got=%v", got)
			}
			if tc.want != nil {
				if !errors.Is(got, tc.want) {
					t.Fatalf("期望保留 %v，实际得到 %v", tc.want, got)
				}
			} else {
				var apiErr *APIError
				if !errors.As(got, &apiErr) || apiErr.StatusCode != http.StatusTooManyRequests {
					t.Fatalf("期望保留 *APIError(429)，实际得到 %v", got)
				}
			}
		})
	}
	// 无明确业务错且受外层取消中断时，仍应正确归类为 context.Canceled。
	if got := classifyNativeTransportErrWithCtxErr(context.Canceled, dial, errors.New("read: connection reset")); !errors.Is(got, context.Canceled) {
		t.Fatalf("非结构化传输错误伴外层取消应归类为 context.Canceled，实际=%v", got)
	}
	// 原始错误本身为 context.Canceled 时直接返回 context.Canceled。
	if got := classifyNativeTransportErrWithCtxErr(nil, dial, fmt.Errorf("已取消: %w", context.Canceled)); !errors.Is(got, context.Canceled) {
		t.Fatalf("原生取消错误应返回 context.Canceled，实际=%v", got)
	}
}

// cancelAfterBodyConn 包装底层连接：确认已读取完整响应体且连接关闭后再经短延迟触发外层首胜取消，
// 既避免 net/http 后台 readLoop 关连接时抢在 io.ReadAll 完成前提前掐断读体，又确定性命中瞬时错误退避期的取消竞态。
type cancelAfterBodyConn struct {
	net.Conn
	marker     []byte
	cancel     func()
	delay      time.Duration
	onTimer    func(*time.Timer)
	mu         sync.Mutex
	buf        []byte
	sawBody    bool
	cancelOnce sync.Once
}

func (c *cancelAfterBodyConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && len(c.marker) > 0 {
		c.mu.Lock()
		if !c.sawBody {
			c.buf = append(c.buf, p[:n]...)
			if bytes.Contains(c.buf, c.marker) {
				c.sawBody = true
				c.buf = nil
			} else if len(c.buf) > 4096 {
				c.buf = c.buf[len(c.buf)-len(c.marker):]
			}
		}
		c.mu.Unlock()
	}
	return n, err
}

func (c *cancelAfterBodyConn) Close() error {
	err := c.Conn.Close()
	c.mu.Lock()
	ready := c.sawBody || len(c.marker) == 0
	c.mu.Unlock()
	if ready && c.cancel != nil {
		c.cancelOnce.Do(func() {
			if c.delay > 0 {
				t := time.AfterFunc(c.delay, c.cancel)
				if c.onTimer != nil {
					c.onTimer(t)
				}
			} else {
				c.cancel()
			}
		})
	}
	return err
}

// TestCL64_B01_P0_1_AsyncPollFailurePreservesCauseAndTriggersDefaultFallback 验证 B01-P0-1 残余点 2 与 3：
// 异步长轮询已收到上游错误响应（如 429 限流或代理非结构化 502）的同时外层上下文被首胜取消时：
// 1）轮询归因绝不被 ctx.Err() 洗白为 context.Canceled；
// 2）清理阶段能切回默认出口完成止损删卡与 404 核验；
// 3）wrapCleanedAsyncError 保留真实根因而不被吞为 errCLIVerifiedCancel。
func TestCL64_B01_P0_1_AsyncPollFailurePreservesCauseAndTriggersDefaultFallback(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		respBody   string
		contentTyp string
		wantCheck  func(error) bool
		wantDesc   string
	}{
		{
			name:       "轮询收到429同时外层取消保留ErrRateLimit",
			statusCode: http.StatusTooManyRequests,
			respBody:   `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota exceeded"}}`,
			contentTyp: "application/json",
			wantCheck:  func(e error) bool { return errors.Is(e, ErrRateLimit) },
			wantDesc:   "ErrRateLimit",
		},
		{
			name:       "轮询收到代理非结构化502同时外层取消保留APIError并切默认出口",
			statusCode: http.StatusBadGateway,
			respBody:   `<html><body>502 Bad Gateway from proxy</body></html>`,
			contentTyp: "text/html",
			wantCheck: func(e error) bool {
				var apiErr *APIError
				return errors.As(e, &apiErr) && apiErr.StatusCode == http.StatusBadGateway
			},
			wantDesc: "*APIError(502)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ResetAsyncQuotaLimiterForTest(t)
			home := makePrivateCLIHome(t)
			bin := makePoisonCLIBin(t, filepath.Join(t.TempDir(), "poison.log"))

			var (
				mu               sync.Mutex
				createdID        string
				pollHits         atomic.Int32
				proxyDialHits    atomic.Int32
				deleteHits       atomic.Int32
				getAbsentHits    atomic.Int32
				outerCtx, cancel = context.WithCancel(t.Context())
			)
			defer cancel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1beta/runtimes":
					mu.Lock()
					createdID = r.URL.Query().Get("runtimeId")
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Connection", "close")
					_, _ = w.Write([]byte(`{"name":"operations/op-cl64-poll","done":false}`))
				case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op-cl64-poll":
					if pollHits.Add(1) == 1 {
						w.Header().Set("Content-Type", tc.contentTyp)
						w.Header().Set("Connection", "close")
						w.WriteHeader(tc.statusCode)
						_, _ = w.Write([]byte(tc.respBody))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"name":"operations/op-cl64-poll","done":true}`))
				case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
					deleteHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{}`))
				case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
					getAbsentHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"runtime not found"}}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
			overrideGCPQuotaEndpointsForTest(t, srv.URL, srv.URL, srv.URL)
			overrideAsyncTimingForTest(t, 5*time.Millisecond, 5*time.Second, 5*time.Second)

			writeTestKeyringFile(t, home, "", map[string]any{
				"token":         "FAKE-CL64-POLL-TOK-TEST-ONLY",
				"refresh_token": "FAKE-CL64-POLL-RT-TEST-ONLY",
				"token_uri":     DefaultGoogleTokenURL,
				"client_id":     "FAKE-CL64-POLL-CID-TEST-ONLY",
				"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			})

			p, err := NewCLIProfile(bin, home)
			if err != nil {
				t.Fatal(err)
			}
			p.SetVerifiedIdentity("cl64-poll@example.invalid")
			p.SetQuotaProject("colab-nexus-cl64poll")

			dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
				hit := proxyDialHits.Add(1)
				if hit > 2 {
					// 进入清理阶段保底确保外层已取消（429 不走 250ms 退避，在此精确同步触发外层取消，绝不抢杀 io.ReadAll）；
					// 同时让区域代理拨号失败，验证 abandonNativePublicCreate 切默认出口完成止损删卡。
					cancel()
					return nil, errors.New("区域代理已彻底失效")
				}
				var d net.Dialer
				conn, dErr := d.DialContext(ctx, network, addr)
				if dErr != nil {
					return nil, dErr
				}
				if hit == 2 && tc.statusCode == http.StatusBadGateway {
					// 第 2 次拨号对应首次轮询 502：确认响应体完整送达后延迟 30ms 触发取消，精准命中 250ms 重试退避窗口。
					return &cancelAfterBodyConn{
						Conn:    conn,
						marker:  []byte(tc.respBody),
						cancel:  cancel,
						delay:   30 * time.Millisecond,
						onTimer: func(tm *time.Timer) { t.Cleanup(func() { tm.Stop() }) },
					}, nil
				}
				return conn, nil
			}

			lease, ok := defaultCLIAsyncQuotaLimiter.tryAcquireAsyncSlot(p.home, cliAsyncQuotaNow())
			if !ok {
				t.Fatal("未能获取异步配额槽位")
			}
			_, sentPost, fallback, _, asyncErr := p.nativeAssignSessionAsync(
				outerCtx, "nexus-cl64-poll", "G4", false, dial, &AllocationReceipt{},
				"colab-nexus-cl64poll", "FAKE-CL64-POLL-TOK-TEST-ONLY", 5*time.Second, lease, nil, nil, nil,
			)
			if sentPost || fallback {
				t.Fatalf("应完成清理且无需回退同步：sentPost=%v fallback=%v err=%v", sentPost, fallback, asyncErr)
			}
			if outerCtx.Err() == nil {
				t.Fatal("测试前提未满足：外层上下文尚未被触发取消")
			}
			if errors.Is(asyncErr, errCLIVerifiedCancel) || errors.Is(asyncErr, context.Canceled) {
				t.Fatalf("上游真实错误不应被外层取消洗白：got=%v", asyncErr)
			}
			if !tc.wantCheck(asyncErr) {
				t.Fatalf("期望保留 %s，实际=%v", tc.wantDesc, asyncErr)
			}
			if deleteHits.Load() == 0 || getAbsentHits.Load() == 0 {
				t.Fatalf("止损清理必须完成删卡与 404 核验：delete=%d getAbsent=%d created=%s", deleteHits.Load(), getAbsentHits.Load(), createdID)
			}
		})
	}
}

// TestCL64_B01_P0_1_WrapCleanedAsyncErrorWhitelist 验证 B01-P0-1 残余点 3：
// wrapCleanedAsyncError 在外层取消时必须保留限流、超额、分配超时、上下文超时与结构化 API 错误。
func TestCL64_B01_P0_1_WrapCleanedAsyncErrorWhitelist(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	kept := []struct {
		name  string
		cause error
		check func(error) bool
	}{
		{"限流", ErrRateLimit, func(e error) bool { return errors.Is(e, ErrRateLimit) }},
		{"超额", ErrTooManyAssignments, func(e error) bool { return errors.Is(e, ErrTooManyAssignments) }},
		{"分配超时", ErrCLIAllocationTimeout, func(e error) bool { return errors.Is(e, ErrCLIAllocationTimeout) }},
		{"上下文超时", context.DeadlineExceeded, func(e error) bool { return errors.Is(e, context.DeadlineExceeded) }},
		{"结构化接口错", &APIError{StatusCode: http.StatusServiceUnavailable, Message: "无库存"}, func(e error) bool {
			var apiErr *APIError
			return errors.As(e, &apiErr) && apiErr.StatusCode == http.StatusServiceUnavailable
		}},
	}
	for _, tc := range kept {
		t.Run(tc.name, func(t *testing.T) {
			got := wrapCleanedAsyncError(ctx, tc.cause)
			if errors.Is(got, errCLIVerifiedCancel) {
				t.Fatalf("可行动错误 %s 不应被吞为 errCLIVerifiedCancel：got=%v", tc.name, got)
			}
			if !tc.check(got) {
				t.Fatalf("期望保留根因 %s，实际=%v", tc.name, got)
			}
		})
	}
	// 非可行动普通错误伴外层取消仍应收敛为 errCLIVerifiedCancel。
	if got := wrapCleanedAsyncError(ctx, errors.New("普通中间态报错")); !errors.Is(got, errCLIVerifiedCancel) {
		t.Fatalf("非白名单普通错误伴取消应收敛为 errCLIVerifiedCancel，实际=%v", got)
	}
}

// TestCL64_B01_P1_2_NativeAccessTokenProxyRefreshTimeoutClassifiedAsProxyFailed 验证 B01-P1-2：
// 经区域代理（dial != nil）刷新 OAuth 访问令牌触发客户端内部超时且外层 ctx 未超时时，必须归类为 ErrCLIProxyFailed；
// 直连（dial == nil）或外层 ctx 自身超时时保持原样返回 context.DeadlineExceeded。
func TestCL64_B01_P1_2_NativeAccessTokenProxyRefreshTimeoutClassifiedAsProxyFailed(t *testing.T) {
	home := makePrivateCLIHome(t)
	bin := makePoisonCLIBin(t, filepath.Join(t.TempDir(), "poison.log"))

	blockCh := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-blockCh:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(blockCh)

	overrideNativeEndpointsForTest(t, srv.URL, srv.URL+"/tokeninfo", srv.URL+"/token")
	prevTimeout := cliNativeRefreshTimeout
	cliNativeRefreshTimeout = 80 * time.Millisecond
	t.Cleanup(func() { cliNativeRefreshTimeout = prevTimeout })

	writeTestKeyringFile(t, home, "", map[string]any{
		"token":         "FAKE-CL64-EXPIRED-TOK-TEST-ONLY",
		"refresh_token": "FAKE-CL64-EXPIRED-RT-TEST-ONLY",
		"token_uri":     DefaultGoogleTokenURL,
		"client_id":     "FAKE-CL64-EXPIRED-CID-TEST-ONLY",
		"expiry":        time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
	})

	p, err := NewCLIProfile(bin, home)
	if err != nil {
		t.Fatal(err)
	}

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}

	// 场景 1：经区域代理发生内部超时（外层 ctx 未取消/未超时）-> 必须归类 ErrCLIProxyFailed。
	if _, err := p.nativeAccessToken(t.Context(), dial, true); !errors.Is(err, ErrCLIProxyFailed) {
		t.Fatalf("经区域代理刷新令牌超时必须返回 ErrCLIProxyFailed，实际=%v", err)
	}

	// 场景 2：直连发生内部超时 -> 保留 context.DeadlineExceeded，不误报代理故障。
	if _, err := p.nativeAccessToken(t.Context(), nil, true); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrCLIProxyFailed) {
		t.Fatalf("直连刷新令牌超时应返回 context.DeadlineExceeded 且不含代理故障，实际=%v", err)
	}

	// 场景 3：外层 ctx 自身先超时（即使走代理）-> 保留 context.DeadlineExceeded，不归咎代理。
	shortCtx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if _, err := p.nativeAccessToken(shortCtx, dial, true); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrCLIProxyFailed) {
		t.Fatalf("外层上下文自身超时不应归类为 ErrCLIProxyFailed，实际=%v", err)
	}
}

// TestCL64_B01_P2_3_SidecarBoundedSingleHandleRead 验证 B01-P2-3：
// 旁路映射读取与剪枝统一 64KiB 上限并在单次已打开句柄上安全完成有界读取。
func TestCL64_B01_P2_3_SidecarBoundedSingleHandleRead(t *testing.T) {
	home := makePrivateCLIHome(t)
	sidecar := filepath.Join(home, ".nexus-public-runtimes.json")

	// 正常大小旁路映射可精确反查与剪枝。
	doc := map[string]string{
		"gpu-g4-s-keep01":  "nexus-rt-keep",
		"gpu-g4-s-prune01": "nexus-rt-prune",
	}
	raw, _ := json.Marshal(doc)
	if err := os.WriteFile(sidecar, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	got := lookupSidecarEndpointsForPublicRuntime(home, "nexus-rt-keep")
	if len(got) != 1 || got[0] != "gpu-g4-s-keep01" {
		t.Fatalf("正常旁路映射反查失败：got=%v", got)
	}
	pruneExpiredPublicRuntimeSidecar(home, map[string]bool{"gpu-g4-s-prune01": true})
	if after := lookupSidecarEndpointsForPublicRuntime(home, "nexus-rt-prune"); len(after) != 0 {
		t.Fatalf("过期端点应已从旁路映射剪枝：after=%v", after)
	}
	if still := lookupSidecarEndpointsForPublicRuntime(home, "nexus-rt-keep"); len(still) != 1 {
		t.Fatalf("有效端点不应被误删：still=%v", still)
	}

	// 超过 64KiB 上限的异常旁路文件在反查与剪枝两侧均被安全拒读（不改写原文件）。
	oversized := `{"gpu-g4-s-big":"` + strings.Repeat("a", publicRuntimeSidecarMaxBytes+128) + `"}`
	if err := os.WriteFile(sidecar, []byte(oversized), 0o600); err != nil {
		t.Fatal(err)
	}
	if big := lookupSidecarEndpointsForPublicRuntime(home, strings.Repeat("a", publicRuntimeSidecarMaxBytes+128)); len(big) != 0 {
		t.Fatalf("超 64KiB 的旁路映射必须被拒绝读取：got=%v", big)
	}
	pruneExpiredPublicRuntimeSidecar(home, map[string]bool{"gpu-g4-s-big": true})
	afterBytes, err := os.ReadFile(sidecar)
	if err != nil || len(afterBytes) != len(oversized) {
		t.Fatalf("超 64KiB 的旁路映射在剪枝时应安全跳过且不破坏原文件：err=%v len=%d", err, len(afterBytes))
	}
}
