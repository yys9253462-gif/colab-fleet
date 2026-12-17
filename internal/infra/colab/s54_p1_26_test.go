package colab

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

func startS54ManagedCLITunnelServer(t *testing.T, handshakeDelay time.Duration) *httptest.Server {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/colab/ssh" {
			http.NotFound(w, r)
			return
		}
		expected, _, _, _, err := ssh.ParseAuthorizedKey([]byte(r.Header.Get("X-Colab-Ssh-Pubkey")))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if handshakeDelay > 0 {
			timer := time.NewTimer(handshakeDelay)
			select {
			case <-timer.C:
			case <-r.Context().Done():
				timer.Stop()
				return
			}
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		cfg := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, offered ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() != "root" || !bytes.Equal(expected.Marshal(), offered.Marshal()) {
				return nil, errors.New("未预期的安全外壳身份")
			}
			return &ssh.Permissions{}, nil
		}}
		cfg.AddHostKey(hostKey)
		sock := websocket.NetConn(r.Context(), ws, websocket.MessageBinary)
		server, channels, requests, err := ssh.NewServerConn(sock, cfg)
		if err != nil {
			return
		}
		defer server.Close()
		go ssh.DiscardRequests(requests)
		for ch := range channels {
			if ch.ChannelType() != "session" {
				_ = ch.Reject(ssh.UnknownChannelType, "仅支持测试会话")
				continue
			}
			c, reqs, err := ch.Accept()
			if err == nil {
				go handleMockSSHSession(c, reqs)
			}
		}
	}))
	t.Cleanup(srv.Close)
	certFile := filepath.Join(t.TempDir(), "s54-ca.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WEBSOCKET_CLIENT_CA_BUNDLE", certFile)
	return srv
}

// TestS54P126PostHandshakeOwnershipPreservesUpstreamErrorsAndBudget 验证 P1-26：
// 官方命令行持久隧道在安全外壳握手后的二次归属复查必须使用独立有界预算，
// 且鉴权、限流、代理、超时、取消等上游错误必须原样透传，仅真实归属失配才返回会话不匹配。
func TestS54P126PostHandshakeOwnershipPreservesUpstreamErrorsAndBudget(t *testing.T) {
	srv := startS54ManagedCLITunnelServer(t, 0)

	cases := []struct {
		name        string
		mode        string
		wantErr     error
		wantNotWrap error
	}{
		{"鉴权失败透传", "p1-26-auth", ErrAuth, errCLIWrongSession},
		{"限流失败透传", "p1-26-ratelimit", ErrRateLimit, errCLIWrongSession},
		{"代理故障透传", "p1-26-proxy", ErrCLIProxyFailed, errCLIWrongSession},
		{"超时失败透传", "p1-26-timeout", context.DeadlineExceeded, errCLIWrongSession},
		{"真实归属变更仍报会话不匹配", "p1-26-wrong-owner", errCLIWrongSession, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := fixtureCLIProfile(t)
			writeCLIState(t, p, "tls-url", srv.URL)
			writeCLIState(t, p, "s54-net", tc.mode)
			opts := TunnelConnectOptions{
				NodeID:           "s54-p1-26-" + tc.mode,
				RuntimeID:        "owned-runtime",
				CLIProfile:       p,
				CLISessionName:   "qa-owned",
				HandshakeTimeout: 8 * time.Second,
			}
			tun, err := openPublicCLITunnel(t.Context(), opts)
			if tun != nil {
				tun.close()
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("二次归属复查错误类型不符：期望命中 %v，实际 err=%v", tc.wantErr, err)
			}
			if tc.wantNotWrap != nil && errors.Is(err, tc.wantNotWrap) {
				t.Fatalf("上游错误不应被伪装为 %v，实际 err=%v", tc.wantNotWrap, err)
			}
		})
	}

	t.Run("外层取消透传上下文取消而非会话不匹配", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "tls-url", srv.URL)
		writeCLIState(t, p, "s54-net", "p1-26-cancel")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			deadline := time.Now().Add(8 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(filepath.Join(p.home, "s54-p1-26-second-entered")); err == nil {
					cancel()
					return
				}
				time.Sleep(15 * time.Millisecond)
			}
		}()
		opts := TunnelConnectOptions{
			NodeID:           "s54-p1-26-cancel",
			RuntimeID:        "owned-runtime",
			CLIProfile:       p,
			CLISessionName:   "qa-owned",
			HandshakeTimeout: 10 * time.Second,
		}
		tun, err := openPublicCLITunnel(ctx, opts)
		if tun != nil {
			tun.close()
		}
		if !errors.Is(err, context.Canceled) || errors.Is(err, errCLIWrongSession) {
			t.Fatalf("外层取消应透传 context.Canceled 而非会话不匹配，实际 err=%v", err)
		}
	})

	t.Run("握手消耗大半预算后二次归属复查仍获独立预算不被饿死", func(t *testing.T) {
		slowSrv := startS54ManagedCLITunnelServer(t, 2200*time.Millisecond)
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "tls-url", slowSrv.URL)
		writeCLIState(t, p, "s54-net", "p1-26-slow-ok")
		opts := TunnelConnectOptions{
			NodeID:           "s54-p1-26-budget",
			RuntimeID:        "owned-runtime",
			CLIProfile:       p,
			CLISessionName:   "qa-owned",
			HandshakeTimeout: 3200 * time.Millisecond,
		}
		tun, err := openPublicCLITunnel(t.Context(), opts)
		if err != nil {
			t.Fatalf("握手消耗大半预算后二次归属复查不应被已耗尽握手上下文饿死，实际 err=%v", err)
		}
		tun.close()
	})
}
