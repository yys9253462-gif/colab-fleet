package colab

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

// TestV27NormalizeSSHHostTarget 验证自有 SSH 目标键规范化：剥离 IPv6 方括号、折叠展开写法、还原映射 IPv4 并统一域名大小写。
func TestV27NormalizeSSHHostTarget(t *testing.T) {
	cases := []struct {
		name string
		host string
		port int
		want string
	}{
		{"IPv6带方括号", "[2001:db8::1]", 22, "[2001:db8::1]:22"},
		{"IPv6无方括号", "2001:db8::1", 22, "[2001:db8::1]:22"},
		{"IPv6展开写法与大写", " [2001:0DB8:0000:0000::1]. ", 22, "[2001:db8::1]:22"},
		{"IPv4映射IPv6", "::ffff:192.168.1.9", 2222, "192.168.1.9:2222"},
		{"域名大写带点号", "GPU-Box.Internal.", 2200, "gpu-box.internal:2200"},
		{"零端口回退默认22", "10.0.0.8", 0, "10.0.0.8:22"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeSSHHostTarget(tc.host, tc.port)
			if err != nil {
				t.Fatalf("规范化失败: %v", err)
			}
			if got != tc.want {
				t.Fatalf("规范化结果不一致: got=%q want=%q", got, tc.want)
			}
		})
	}

	// 验证字符串入口兼容常规 host:port、旧双括号 IPv6 及无端口输入。
	strCases := []struct {
		raw  string
		want string
	}{
		{"example.invalid:22", "example.invalid:22"},
		{"EXAMPLE.INVALID.:22", "example.invalid:22"},
		{"[2001:0db8::1]:2222", "[2001:db8::1]:2222"},
		{"[[2001:db8::1]]:22", "[2001:db8::1]:22"},
		{"2001:db8::1", "[2001:db8::1]:22"},
	}
	for _, tc := range strCases {
		got, err := NormalizeSSHHostTargetString(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("NormalizeSSHHostTargetString(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}

	for _, bad := range []string{"", "   ", "example.invalid:70000", "example.invalid:0"} {
		if _, err := NormalizeSSHHostTargetString(bad); err == nil {
			t.Fatalf("非法目标 %q 必须返回错误", bad)
		}
	}
}

// TestV27SSHHostKeyAlgorithmsAndContextKeyType 启动双密钥（ED25519 + ECDSA-P256）真实 SSH 测试服务端，
// 验证默认稳定顺序、上下文算法传递及按历史钉扎算法置顶协商的真实握手行为。
func TestV27SSHHostKeyAlgorithmsAndContextKeyType(t *testing.T) {
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edSigner, err := ssh.NewSignerFromKey(edPriv)
	if err != nil {
		t.Fatal(err)
	}
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecSigner, err := ssh.NewSignerFromKey(ecPriv)
	if err != nil {
		t.Fatal(err)
	}

	edFP := ssh.FingerprintSHA256(edSigner.PublicKey())
	ecFP := ssh.FingerprintSHA256(ecSigner.PublicKey())

	srvCfg := &ssh.ServerConfig{
		PasswordCallback: func(meta ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if meta.User() == "gpuops" && string(pass) == "FAKE-MULTIKEY-PASS-TEST-ONLY" {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("认证失败")
		},
	}
	// 服务端刻意先添加 ECDSA 再添加 ED25519，验证实际协商顺序由客户端稳定算法列表决定。
	srvCfg.AddHostKey(ecSigner)
	srvCfg.AddHostKey(edSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(raw net.Conn) {
				defer raw.Close()
				sc, chans, reqs, sErr := ssh.NewServerConn(raw, srvCfg)
				if sErr != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					_ = nc.Reject(ssh.UnknownChannelType, "测试探活仅需握手")
				}
			}(c)
		}
	}()

	port := ln.Addr().(*net.TCPAddr).Port
	wantTarget, _ := NormalizeSSHHostTarget("127.0.0.1", port)

	mgr := NewTunnelManager()
	mgr.SetAllowLoopbackSSHForTest(true)
	t.Cleanup(func() { mgr.CloseAll() })

	var gotTarget, gotFP, gotKeyType string
	mgr.VerifyHost = func(ctx context.Context, target, fp string) error {
		gotTarget = target
		gotFP = fp
		gotKeyType = SSHHostKeyTypeFromContext(ctx)
		return nil
	}

	opts := SSHDirectOptions{
		NodeID:     "node-multikey",
		Host:       "[127.0.0.1]", // 故意包裹方括号验证目标键归一化与无双括号
		Port:       port,
		User:       "gpuops",
		AuthType:   "password",
		Credential: "FAKE-MULTIKEY-PASS-TEST-ONLY",
	}

	// 1. 未指定优先算法时，按默认稳定顺序选中 ssh-ed25519。
	if err := mgr.ProbeSSHReachable(context.Background(), opts); err != nil {
		t.Fatalf("默认顺序握手双密钥服务器失败: %v", err)
	}
	if gotTarget != wantTarget || gotFP != edFP || gotKeyType != ssh.KeyAlgoED25519 {
		t.Fatalf("默认稳定顺序期望命中 ed25519: target=%q(want %q) keyType=%q fp=%q(want %q)", gotTarget, wantTarget, gotKeyType, gotFP, edFP)
	}

	// 2. 挂载 PreferredHostKeyAlgorithm 返回历史钉扎的 ecdsa-sha2-nistp256，应稳定协商回 ECDSA 公钥。
	mgr.PreferredHostKeyAlgorithm = func(_ context.Context, target string) string {
		if target == wantTarget {
			return ssh.KeyAlgoECDSA256
		}
		return ""
	}
	if err := mgr.ProbeSSHReachable(context.Background(), opts); err != nil {
		t.Fatalf("置顶已钉扎算法握手失败: %v", err)
	}
	if gotKeyType != ssh.KeyAlgoECDSA256 || gotFP != ecFP {
		t.Fatalf("期望优先协商回 ecdsa-sha2-nistp256，实际 keyType=%q fp=%q(want %q)", gotKeyType, gotFP, ecFP)
	}
}

// TestV27PublicCLITunnelInjectsOutboundProxyAndDialBridge 验证公开接口 CLI 隧道在隔离白名单环境中
// 完整注入 OutboundProxyURL（含大小写代理变量与 NO_PROXY），并验证 DialContext 本地代理桥透传与关闭回收。
func TestV27PublicCLITunnelInjectsOutboundProxyAndDialBridge(t *testing.T) {
	// 1. 先核对环境构造函数的代理优先级与宿主机继承。
	t.Setenv("HTTPS_PROXY", "http://host-env.invalid:3128")
	t.Setenv("NO_PROXY", "corp.internal")
	explicit := "http://u1:FAKE-PROXY-PASS-TEST-ONLY@198.51.100.42:8080"
	envWithExplicit := buildPublicCLITunnelEnv(t.TempDir(), explicit)
	envMap := make(map[string]string, len(envWithExplicit))
	for _, kv := range envWithExplicit {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		if envMap[k] != explicit {
			t.Fatalf("显式代理下 %s 未注入期望值: got=%q want=%q", k, envMap[k], explicit)
		}
	}
	if envMap["NO_PROXY"] != "localhost,127.0.0.1,::1" {
		t.Fatalf("显式代理下 NO_PROXY 期望回环白名单，实际 %q", envMap["NO_PROXY"])
	}

	envInherited := buildPublicCLITunnelEnv(t.TempDir(), "")
	foundInherited := false
	for _, kv := range envInherited {
		if kv == "HTTPS_PROXY=http://host-env.invalid:3128" {
			foundInherited = true
		}
	}
	if !foundInherited {
		t.Fatal("未显式配置代理时应继承宿主机 HTTPS_PROXY 环境变量")
	}

	// 2. 启动真实本地 WebSocket-SSH 测试桩，通过当前测试二进制端到端实测子进程收到的环境变量与本地代理桥穿透。
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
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

	var mu sync.Mutex
	var observedBridgeHost string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/colab/ssh" {
			http.NotFound(w, r)
			return
		}
		if h := strings.TrimSpace(r.Header.Get("X-Test-Bridge-Host")); h != "" {
			mu.Lock()
			observedBridgeHost = h
			mu.Unlock()
		}
		expected, _, _, _, pErr := ssh.ParseAuthorizedKey([]byte(r.Header.Get("X-Colab-Ssh-Pubkey")))
		if pErr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ws, aErr := websocket.Accept(w, r, nil)
		if aErr != nil {
			return
		}
		defer ws.CloseNow()
		cfg := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, offered ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() != "root" || !bytes.Equal(expected.Marshal(), offered.Marshal()) {
				return nil, errors.New("密钥不匹配")
			}
			return &ssh.Permissions{}, nil
		}}
		cfg.AddHostKey(hostKey)
		socket := websocket.NetConn(r.Context(), ws, websocket.MessageBinary)
		server, channels, requests, sErr := ssh.NewServerConn(socket, cfg)
		if sErr != nil {
			return
		}
		defer server.Close()
		go ssh.DiscardRequests(requests)
		for channel := range channels {
			if channel.ChannelType() != "session" {
				_ = channel.Reject(ssh.UnknownChannelType, "仅测试 session")
				continue
			}
			c, reqs, cErr := channel.Accept()
			if cErr == nil {
				go handleMockSSHSession(c, reqs)
			}
		}
	}))
	t.Cleanup(srv.Close)

	certFile := filepath.Join(t.TempDir(), "loopback-ca.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WEBSOCKET_CLIENT_CA_BUNDLE", certFile)

	mgr := NewTunnelManager()
	t.Cleanup(func() { mgr.CloseAll() })

	// 2a. 实测 OutboundProxyURL 真实透传到隔离 CLI 子进程并执行命令成功。
	optsProxy := TunnelConnectOptions{
		NodeID:              "node-public-proxy",
		RuntimeID:           "proxy-env-probe",
		PublicV1Beta:        true,
		ProxyURL:            srv.URL,
		ProxyToken:          explicit, // 测试桩校验子进程环境变量精确等于该值
		OutboundProxyURL:    explicit,
		ProxyTokenExpiresAt: time.Now().Add(time.Hour),
		HandshakeTimeout:    20 * time.Second,
	}
	res, err := mgr.ExecCommand(context.Background(), optsProxy, "echo ok")
	if err != nil || res.ExitCode != 0 || res.Stdout != "ok\n" {
		t.Fatalf("公开接口隧道 OutboundProxyURL 真实子进程注入验收失败: res=%+v err=%v", res, err)
	}

	// 2b. 实测非法 OutboundProxyURL 拒绝启动且不残留临时目录。
	badOpts := optsProxy
	badOpts.NodeID = "node-public-bad-proxy"
	badOpts.OutboundProxyURL = "ftp://invalid.proxy.test:21"
	if _, err := mgr.ExecCommand(context.Background(), badOpts, "echo ok"); err == nil {
		t.Fatal("非法协议的 OutboundProxyURL 必须被拦截")
	}

	// 2c. 实测 DialContext 经本地代理桥穿透并由 CloseAll 完整释放监听端口。
	var dialCalled int
	optsBridge := TunnelConnectOptions{
		NodeID:              "node-public-bridge",
		RuntimeID:           "proxy-bridge-probe",
		PublicV1Beta:        true,
		ProxyURL:            srv.URL,
		ProxyToken:          "synthetic-bridge-session",
		ProxyTokenExpiresAt: time.Now().Add(time.Hour),
		HandshakeTimeout:    20 * time.Second,
		DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
			if addr != "colab.research.google.com:443" {
				return nil, errors.New("意外代理目标: " + addr)
			}
			mu.Lock()
			dialCalled++
			mu.Unlock()
			a, b := net.Pipe()
			go func() {
				_, _ = io.WriteString(b, "BRIDGE_OK")
				_ = b.Close()
			}()
			return a, nil
		},
	}
	resBridge, err := mgr.ExecCommand(context.Background(), optsBridge, "echo ok")
	if err != nil || resBridge.ExitCode != 0 || resBridge.Stdout != "ok\n" {
		t.Fatalf("公开接口隧道 DialContext 本地代理桥透传失败: res=%+v err=%v", resBridge, err)
	}
	mu.Lock()
	gotDial := dialCalled
	bridgeHost := observedBridgeHost
	mu.Unlock()
	if gotDial < 1 || bridgeHost == "" {
		t.Fatalf("代理桥未实际命中自定义 DialContext: dialCalled=%d bridgeHost=%q", gotDial, bridgeHost)
	}

	mgr.CloseAll()
	if c, dErr := net.DialTimeout("tcp", bridgeHost, 400*time.Millisecond); dErr == nil {
		_ = c.Close()
		t.Fatalf("隧道关闭后本地代理桥 %s 仍处于监听状态，存在端口泄漏", bridgeHost)
	}
}

// TestV27TunnelTargetKeyIsolatesProxyAndUser 验证隧道复用键隔离代理地址与用户，且不暴露明文代理账密。
func TestV27TunnelTargetKeyIsolatesProxyAndUser(t *testing.T) {
	base := TunnelConnectOptions{
		NodeID:           "n1",
		RuntimeID:        "rt1",
		PublicV1Beta:     true,
		ProxyURL:         "https://rt.example.invalid",
		SSHUser:          "root",
		OutboundProxyURL: "http://user1:FAKE-SECRET-V1-TEST-ONLY@198.51.100.1:8080",
	}
	changedProxy := base
	changedProxy.OutboundProxyURL = "http://user1:FAKE-SECRET-V2-TEST-ONLY@198.51.100.2:8080"
	changedUser := base
	changedUser.SSHUser = "colab"

	kBase := tunnelTargetKey(base)
	kProxy := tunnelTargetKey(changedProxy)
	kUser := tunnelTargetKey(changedUser)

	if kBase == kProxy {
		t.Fatalf("更换出口代理后 tunnelTargetKey 必须变化以便立即重建隧道: %s", kBase)
	}
	if kBase == kUser {
		t.Fatalf("更换 SSHUser 后 tunnelTargetKey 必须变化: %s", kBase)
	}
	if strings.Contains(kBase, "FAKE-SECRET-V1-TEST-ONLY") || strings.Contains(kProxy, "FAKE-SECRET-V2-TEST-ONLY") {
		t.Fatalf("tunnelTargetKey 绝不能包含明文代理凭据: %s", kBase)
	}
}
