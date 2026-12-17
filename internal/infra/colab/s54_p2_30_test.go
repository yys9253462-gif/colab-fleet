package colab

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestS54P230DirectSSHAndLegacyTunnelPreserveContextChain 验证 P2-30：
// 自有安全外壳与旧网页隧道在拨号或握手阶段遇到超时与取消时，
// 必须使用 %w 保留 context.DeadlineExceeded / context.Canceled 错误链，且普通网络报错仍须脱敏。
func TestS54P230DirectSSHAndLegacyTunnelPreserveContextChain(t *testing.T) {
	t.Run("自有SSH拨号阶段取消保留错误链", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		port := ln.Addr().(*net.TCPAddr).Port

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		opts := SSHDirectOptions{
			NodeID:               "s54-ssh-dial-cancel",
			Host:                 "127.0.0.1",
			Port:                 port,
			User:                 "root",
			AuthType:             "password",
			Credential:           "fixture-secret",
			HandshakeTimeout:     2 * time.Second,
			allowLoopbackForTest: true,
		}
		tun, err := openDirectSSHTunnel(ctx, opts, "s54-dial-cancel")
		if tun != nil {
			tun.close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("自有 SSH 拨号取消应保留 context.Canceled 错误链，实际 err=%v", err)
		}
	})

	t.Run("自有SSH握手超时保留错误链", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		accepted := make(chan net.Conn, 1)
		go func() {
			c, aErr := ln.Accept()
			if aErr == nil {
				accepted <- c
			}
		}()
		t.Cleanup(func() {
			select {
			case c := <-accepted:
				_ = c.Close()
			default:
			}
		})
		port := ln.Addr().(*net.TCPAddr).Port
		opts := SSHDirectOptions{
			NodeID:               "s54-ssh-hs-timeout",
			Host:                 "127.0.0.1",
			Port:                 port,
			User:                 "root",
			AuthType:             "password",
			Credential:           "fixture-secret",
			HandshakeTimeout:     150 * time.Millisecond,
			allowLoopbackForTest: true,
		}
		tun, err := openDirectSSHTunnel(t.Context(), opts, "s54-hs-timeout")
		if tun != nil {
			tun.close()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("自有 SSH 握手超时应保留 context.DeadlineExceeded 错误链，实际 err=%v", err)
		}
	})

	t.Run("自有SSH握手取消保留错误链", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		accepted := make(chan net.Conn, 1)
		go func() {
			c, aErr := ln.Accept()
			if aErr == nil {
				accepted <- c
			}
		}()
		t.Cleanup(func() {
			select {
			case c := <-accepted:
				_ = c.Close()
			default:
			}
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			select {
			case c := <-accepted:
				cancel()
				// 保持对端连接直到测试结束，让客户端仅因取消退出。
				t.Cleanup(func() { _ = c.Close() })
			case <-time.After(3 * time.Second):
			}
		}()
		port := ln.Addr().(*net.TCPAddr).Port
		opts := SSHDirectOptions{
			NodeID:               "s54-ssh-hs-cancel",
			Host:                 "127.0.0.1",
			Port:                 port,
			User:                 "root",
			AuthType:             "password",
			Credential:           "fixture-secret",
			HandshakeTimeout:     3 * time.Second,
			allowLoopbackForTest: true,
		}
		tun, err := openDirectSSHTunnel(ctx, opts, "s54-hs-cancel")
		if tun != nil {
			tun.close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("自有 SSH 握手取消应保留 context.Canceled 错误链，实际 err=%v", err)
		}
	})

	t.Run("旧网页隧道拨号超时与取消保留错误链", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer srv.Close()

		opts := TunnelConnectOptions{
			NodeID:           "s54-ws-dial-timeout",
			ProxyURL:         srv.URL,
			ProxyToken:       "FAKE-TOKEN-FOR-TEST-ONLY",
			HTTPClient:       srv.Client(),
			HandshakeTimeout: 150 * time.Millisecond,
		}
		tun, err := openNodeTunnel(t.Context(), opts)
		if tun != nil {
			tun.close()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("旧网页隧道拨号超时应保留 context.DeadlineExceeded 错误链，实际 err=%v", err)
		}
		if strings.Contains(err.Error(), "FAKE-TOKEN-FOR-TEST-ONLY") {
			t.Fatalf("报错不应泄露代理令牌：%v", err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		tun, err = openNodeTunnel(ctx, opts)
		if tun != nil {
			tun.close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("旧网页隧道拨号取消应保留 context.Canceled 错误链，实际 err=%v", err)
		}
	})

	t.Run("旧网页隧道SSH握手超时与取消保留错误链", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		upgraded := make(chan struct{}, 2)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer ws.CloseNow()
			upgraded <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		defer srv.Close()

		opts := TunnelConnectOptions{
			NodeID:           "s54-ws-hs-timeout",
			ProxyURL:         srv.URL,
			ProxyToken:       "FAKE-TOKEN-FOR-TEST-ONLY",
			HTTPClient:       srv.Client(),
			HandshakeTimeout: 180 * time.Millisecond,
		}
		tun, err := openNodeTunnel(t.Context(), opts)
		if tun != nil {
			tun.close()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("旧网页隧道 SSH 握手超时应保留 context.DeadlineExceeded 错误链，实际 err=%v", err)
		}

		// 排空前一次通知。
		select {
		case <-upgraded:
		default:
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			select {
			case <-upgraded:
				cancel()
			case <-time.After(3 * time.Second):
			}
		}()
		opts.HandshakeTimeout = 3 * time.Second
		tun, err = openNodeTunnel(ctx, opts)
		if tun != nil {
			tun.close()
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("旧网页隧道 SSH 握手取消应保留 context.Canceled 错误链，实际 err=%v", err)
		}
	})
}
