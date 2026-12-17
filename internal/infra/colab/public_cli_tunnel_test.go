package colab

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

// The test executable doubles as a local-only stdio proxy for machines that
// do not have the optional official CLI installed.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "--config" {
		if len(os.Args) > 2 {
			if mode, err := os.ReadFile(filepath.Join(filepath.Dir(os.Args[2]), "fixture-s54-net")); err == nil {
				if rc, handled := runS54ColabNetFixture(filepath.Dir(os.Args[2]), strings.TrimSpace(string(mode)), os.Args[1:]); handled {
					os.Exit(rc)
				}
			}
		}
		if os.Getenv("PYTHON_KEYRING_BACKEND") == "keyrings.alt.file.PlaintextKeyring" {
			os.Exit(runProfileCLIFixture(os.Args[1:]))
		}
		os.Exit(runLocalCLIProxy(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func runLocalCLIProxy(args []string) int {
	if len(args) != 8 || !slices.Equal(args[2:7], []string{"ssh", "--proxy-mode", "-s", "nexus", "-i"}) {
		return 2
	}
	dir := filepath.Dir(args[1])
	if os.Getenv("HOME") != dir || os.Getenv("COLAB_NEXUS_CLI_PROFILE_DIR") != "" || os.Getenv("GOOGLE_APPLICATION_CREDENTIALS") != "" {
		return 2
	}
	if runtime.GOOS != "windows" {
		for _, path := range []string{dir, args[1], args[7]} {
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm()&0077 != 0 {
				return 2
			}
		}
	}
	data, err := os.ReadFile(args[1])
	var sessions map[string]cliSession
	if err != nil || json.Unmarshal(data, &sessions) != nil || len(sessions) != 1 {
		return 2
	}
	s := sessions["nexus"]
	u, err := url.Parse(s.URL)
	if err != nil || u.Hostname() != "127.0.0.1" || s.Name != "nexus" || time.Until(s.TokenExpiresAt) <= cliTokenRefreshMargin {
		return 2
	}
	extraHeader := http.Header{}
	switch s.Endpoint {
	case "owned-runtime":
	case "proxy-env-probe":
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
			if os.Getenv(k) != s.Token {
				io.WriteString(os.Stderr, "[colab] proxy env mismatch on "+k+"\n")
				return 3
			}
		}
		if os.Getenv("NO_PROXY") != "localhost,127.0.0.1,::1" || os.Getenv("no_proxy") != "localhost,127.0.0.1,::1" {
			io.WriteString(os.Stderr, "[colab] no_proxy mismatch\n")
			return 3
		}
	case "proxy-bridge-probe":
		proxyRaw := os.Getenv("HTTPS_PROXY")
		pu, pErr := url.Parse(proxyRaw)
		if pErr != nil || pu.Host == "" || pu.User == nil {
			io.WriteString(os.Stderr, "[colab] missing bridge HTTPS_PROXY\n")
			return 4
		}
		pass, _ := pu.User.Password()
		auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(pu.User.Username()+":"+pass))
		conn, dErr := net.DialTimeout("tcp", pu.Host, 3*time.Second)
		if dErr != nil {
			io.WriteString(os.Stderr, "[colab] dial bridge failed\n")
			return 4
		}
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = io.WriteString(conn, "CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: "+auth+"\r\n\r\n")
		br := bufio.NewReader(conn)
		statusLine, rErr := br.ReadString('\n')
		if rErr != nil || !strings.Contains(statusLine, "200") {
			_ = conn.Close()
			io.WriteString(os.Stderr, "[colab] bridge connect status rejected\n")
			return 4
		}
		for {
			line, lErr := br.ReadString('\n')
			if lErr != nil || line == "\r\n" || line == "\n" {
				break
			}
		}
		banner := make([]byte, len("BRIDGE_OK"))
		if _, rErr := io.ReadFull(br, banner); rErr != nil || string(banner) != "BRIDGE_OK" {
			_ = conn.Close()
			io.WriteString(os.Stderr, "[colab] bridge payload mismatch\n")
			return 4
		}
		_ = conn.Close()
		extraHeader.Set("X-Test-Bridge-Host", pu.Host)
	default:
		return 2
	}
	pub, err := os.ReadFile(args[7])
	if err != nil {
		return 2
	}
	ca, err := os.ReadFile(os.Getenv("WEBSOCKET_CLIENT_CA_BUNDLE"))
	pool := x509.NewCertPool()
	if err != nil || !pool.AppendCertsFromPEM(ca) {
		return 2
	}
	extraHeader.Set("X-Colab-Ssh-Pubkey", strings.TrimSpace(string(pub)))
	ws, _, err := websocket.Dial(context.Background(), "wss://"+u.Host+"/colab/ssh?colab-runtime-proxy-token="+url.QueryEscape(s.Token), &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}},
		HTTPHeader: extraHeader,
	})
	if err != nil {
		io.WriteString(os.Stderr, "[colab] Authentication failed (HTTP 401): invalid test token\n")
		return 1
	}
	connection := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	go func() {
		_, _ = io.Copy(connection, os.Stdin)
		_ = connection.Close()
	}()
	_, _ = io.Copy(os.Stdout, connection)
	return 0
}

func TestPublicCLIProxyCommand(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	testPublicCLIProxyCommand(t, bin)
}

func TestPublicCLIInstalledProxyCommand(t *testing.T) {
	bin := os.Getenv("COLAB_NEXUS_TEST_OFFICIAL_CLI")
	if bin == "" {
		t.Skip("set COLAB_NEXUS_TEST_OFFICIAL_CLI to an installed official CLI for the loopback integration test")
	}
	testPublicCLIProxyCommand(t, bin)
}

func testPublicCLIProxyCommand(t *testing.T, bin string) {
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
	t.Setenv("COLAB_NEXUS_CLI_PROFILE_DIR", "unrelated-test-profile")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "unrelated-test-credentials")
	privateTemp := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, privateTemp)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/colab/ssh" {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Query().Get("colab-runtime-proxy-token") {
		case "synthetic-rejected":
			w.WriteHeader(401)
			return
		case "synthetic-pending":
			started <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		case "synthetic-local-session":
		default:
			w.WriteHeader(403)
			return
		}
		expected, _, _, _, err := ssh.ParseAuthorizedKey([]byte(r.Header.Get("X-Colab-Ssh-Pubkey")))
		if err != nil {
			w.WriteHeader(400)
			return
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		config := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, offered ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() != "root" || !bytes.Equal(expected.Marshal(), offered.Marshal()) {
				return nil, errors.New("unexpected SSH identity")
			}
			return &ssh.Permissions{}, nil
		}}
		config.AddHostKey(hostKey)
		socket := websocket.NetConn(r.Context(), ws, websocket.MessageBinary)
		server, channels, requests, err := ssh.NewServerConn(socket, config)
		if err != nil {
			return
		}
		defer server.Close()
		hits.Add(1)
		go ssh.DiscardRequests(requests)
		for channel := range channels {
			if channel.ChannelType() == "direct-tcpip" {
				var dest struct {
					Host       string
					Port       uint32
					Origin     string
					OriginPort uint32
				}
				if err := ssh.Unmarshal(channel.ExtraData(), &dest); err != nil || dest.Host != "127.0.0.1" || dest.Port != 8080 {
					_ = channel.Reject(ssh.Prohibited, "only local fixture 8080 is available")
					continue
				}
				c, reqs, err := channel.Accept()
				if err == nil {
					go ssh.DiscardRequests(reqs)
					go func() {
						defer c.Close()
						req, err := http.ReadRequest(bufio.NewReader(c))
						if err == nil && req.URL.Path == "/health" {
							io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
						}
					}()
				}
				continue
			}
			if channel.ChannelType() != "session" {
				_ = channel.Reject(ssh.UnknownChannelType, "test session required")
				continue
			}
			c, reqs, err := channel.Accept()
			if err == nil {
				go handleMockSSHSession(c, reqs)
			}
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	certFile := filepath.Join(t.TempDir(), "loopback-ca.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WEBSOCKET_CLIENT_CA_BUNDLE", certFile)
	opts := TunnelConnectOptions{
		NodeID: "local-test-node", RuntimeID: "owned-runtime", PublicV1Beta: true, ProxyURL: srv.URL,
		ProxyToken: "synthetic-local-session", ProxyTokenExpiresAt: time.Now().Add(time.Hour), HandshakeTimeout: 30 * time.Second,
	}
	manager := NewTunnelManager()
	t.Cleanup(func() { manager.CloseAll() })
	for i := 0; i < 2; i++ {
		result, err := manager.ExecCommand(context.Background(), opts, "echo ok")
		if err != nil || result.ExitCode != 0 || result.Stdout != "ok\n" {
			t.Fatalf("local CLI SSH exec: %v", err)
		}
	}
	forward, err := manager.EnsureForward(context.Background(), opts, 8080)
	if err != nil {
		t.Fatal(err)
	}
	hc := http.Client{Timeout: 5 * time.Second}
	resp, err := hc.Get(forward + "/health")
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || string(content) != "ok" {
		t.Fatal("HTTP model service could not be reached via CLI SSH local forward")
	}
	if hits.Load() != 1 {
		t.Fatal("existing session was reconnected")
	}
	if self, err := os.Executable(); err == nil && self == bin {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "sessions", "[qa-owned] owned-runtime | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")
		writeCLIState(t, p, "tls-url", srv.URL)
		managed := TunnelConnectOptions{NodeID: "managed", RuntimeID: "owned-runtime", CLIProfile: p, CLISessionName: "qa-owned", HandshakeTimeout: 30 * time.Second}
		result, err := manager.ExecCommand(context.Background(), managed, "echo ok")
		if err != nil || result.Stdout != "ok\n" {
			t.Fatalf("managed profile SSH: %v", err)
		}
		endpoint, err := manager.EnsureForward(context.Background(), managed, 8080)
		if err != nil {
			t.Fatal(err)
		}
		res, err := hc.Get(endpoint + "/health")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 || string(body) != "ok" {
			t.Fatalf("managed profile forward %d: %v", res.StatusCode, err)
		}
	}
	old := opts
	old.PublicV1Beta = false
	switched := opts
	switched.RuntimeID = "other-owned-runtime"
	if tunnelTargetKey(opts) == tunnelTargetKey(old) || tunnelTargetKey(opts) == tunnelTargetKey(switched) {
		t.Fatal("cache key did not isolate the runtime and transport")
	}
	manager.CloseAll()
	// 后续错误路径用独立管理器验证，CloseAll 后旧管理器不再接受新连接。
	manager = NewTunnelManager()
	opts.ProxyToken = "synthetic-rejected"
	if _, err := manager.ExecCommand(context.Background(), opts, "echo ok"); !errors.Is(err, ErrTunnelAuth) {
		t.Fatalf("expected refreshable WebSocket auth rejection: %v", err)
	}
	opts.ProxyToken = "synthetic-pending"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := manager.ExecCommand(ctx, opts, "echo ok"); done <- err }()
	select {
	case <-started:
		cancel()
	case <-ctx.Done():
		t.Fatal("proxy never reached the local endpoint")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("canceled CLI did not exit")
	}
	matches, err := filepath.Glob(filepath.Join(privateTemp, "colab-runtime-*"))
	if err != nil || len(matches) != 0 {
		t.Fatal("temporary CLI credentials were not cleaned up")
	}
}

func TestPublicCLIRejectsNearExpiryBeforeLaunching(t *testing.T) {
	t.Setenv("COLAB_NEXUS_CLI_BIN", "invalid executable")
	opts := TunnelConnectOptions{
		NodeID: "node", RuntimeID: "owned-runtime", PublicV1Beta: true, ProxyURL: "https://no-outbound.invalid",
		ProxyToken: "synthetic", ProxyTokenExpiresAt: time.Now().Add(cliTokenRefreshMargin + time.Second),
	}
	if _, err := openNodeTunnel(context.Background(), opts); !errors.Is(err, ErrTunnelAuth) {
		t.Fatalf("expected the REST client to refresh before any CLI launch: %v", err)
	}
}
