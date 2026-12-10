// 本文件验证第 5 轮多区域代理抢卡三大修复：
// 1）谷歌机房分配 G4 等待超时（ReadTimeout 且代理桥正常）绝不误判为 ErrCLIProxyFailed / 不熔断健康代理；
// 2）sing-box 懒握手（EarlyConn）首包失败与 403 非白名单拦截均完整透传底层错因至 LastDialError 与外层报错；
// 3）白名单放行 colab.dev/google.dev、CONNECT 兼容无端口 Host 头、超时环境变量默认 45s 且支持覆盖。
package colab

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func runProfileCLIR5ProxyFixture(mode, accel string) int {
	rawProxy := strings.TrimSpace(os.Getenv("HTTPS_PROXY"))
	if rawProxy == "" {
		fmt.Fprintln(os.Stderr, "missing HTTPS_PROXY")
		return 2
	}
	parsed, err := url.Parse(rawProxy)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid HTTPS_PROXY")
		return 2
	}
	conn, err := net.DialTimeout("tcp", parsed.Host, 3*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ProxyError: Cannot connect to proxy")
		return 1
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))

	userPass := ""
	if parsed.User != nil {
		pw, _ := parsed.User.Password()
		userPass = parsed.User.Username() + ":" + pw
	}
	authHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(userPass))

	target := "colab.research.google.com:443"
	if mode == "blocked-host" {
		target = "evil.outside.test:443"
	}
	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", target, target, authHeader)
	if _, err := io.WriteString(conn, req); err != nil {
		fmt.Fprintln(os.Stderr, "ProxyError: write failed")
		return 1
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "200") {
		fmt.Fprintf(os.Stderr, "ProxyError: Tunnel connection failed: %s\n", strings.TrimSpace(statusLine))
		return 1
	}
	for {
		line, readErr := br.ReadString('\n')
		if readErr != nil || line == "\r\n" || line == "\n" {
			break
		}
	}

	switch mode {
	case "alloc-timeout":
		// 发送正常请求，模拟谷歌后端慢响应触发客户端 ReadTimeout 并主动关连接（代理桥全程正常）。
		_, _ = io.WriteString(conn, "POST /tun/m/assign\n")
		time.Sleep(80 * time.Millisecond)
		_ = conn.Close()
		fmt.Fprintf(os.Stderr, "[colab] Allocation request for %s GPU timed out (timeout=%s). Run colab sessions to check or set COLAB_CLI_REQUEST_TIMEOUT.\n",
			accel, os.Getenv("COLAB_CLI_REQUEST_TIMEOUT"))
		return 1
	case "lazy-handshake-fail":
		// 经 200 隧道发首包后上游懒握手失败断开连接，模拟 Python 抛出 SSLError / ConnectionResetError。
		_, _ = io.WriteString(conn, "CLIENT_HELLO_FIRST_PACKET\n")
		_, _ = br.ReadString('\n')
		fmt.Fprintln(os.Stderr, "SSLError: EOF occurred in violation of protocol")
		return 1
	}
	return 2
}

// failingEarlyConn 模拟 sing-box 懒握手（EarlyConn）行为：DialContext 同步返回成功，直到首次 Write 才真正建连并报错。
type failingEarlyConn struct {
	writeErr error
	closed   chan struct{}
}

func newFailingEarlyConn(err error) *failingEarlyConn {
	return &failingEarlyConn{writeErr: err, closed: make(chan struct{})}
}

func (c *failingEarlyConn) Read(_ []byte) (int, error) {
	<-c.closed
	return 0, c.writeErr
}
func (c *failingEarlyConn) Write(_ []byte) (int, error) {
	select {
	case <-c.closed:
	default:
		close(c.closed)
	}
	return 0, c.writeErr
}
func (c *failingEarlyConn) Close() error {
	select {
	case <-c.closed:
	default:
		close(c.closed)
	}
	return nil
}
func (c *failingEarlyConn) LocalAddr() net.Addr                { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }
func (c *failingEarlyConn) RemoteAddr() net.Addr               { return &net.TCPAddr{IP: net.IPv4(1, 1, 1, 1), Port: 443} }
func (c *failingEarlyConn) SetDeadline(_ time.Time) error      { return nil }
func (c *failingEarlyConn) SetReadDeadline(_ time.Time) error  { return nil }
func (c *failingEarlyConn) SetWriteDeadline(_ time.Time) error { return nil }

func TestR5AllocationTimeoutNotMisclassifiedAsProxyFailure(t *testing.T) {
	ctx := context.Background()
	p := fixtureCLIProfile(t)

	// 1. 验证默认请求超时升级为 45 秒且支持环境变量覆盖（越界回退 45 秒）。
	if got := cliRequestTimeoutSeconds(); got != 45 {
		t.Fatalf("默认 COLAB_CLI_REQUEST_TIMEOUT 应为 45 秒，实际 %d", got)
	}
	t.Setenv("COLAB_NEXUS_CLI_REQUEST_TIMEOUT", "60")
	if got := cliRequestTimeoutSeconds(); got != 60 {
		t.Fatalf("环境变量覆盖 COLAB_NEXUS_CLI_REQUEST_TIMEOUT=60 应生效，实际 %d", got)
	}

	// 2. 启动模拟谷歌后端：正常接受连接并挂住不回包（模拟 G4 分配慢等待触发客户端 ReadTimeout）。
	slowGoogleLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer slowGoogleLn.Close()
	go func() {
		for {
			c, aErr := slowGoogleLn.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn)
			}(c)
		}
	}()

	goodDial := func(dCtx context.Context, _, addr string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(dCtx, "tcp", slowGoogleLn.Addr().String())
	}

	// 强断言：代理健康、谷歌分配等待超时必须返回 ErrCLIAllocationTimeout，绝不可返回 ErrCLIProxyFailed 冤杀熔断健康代理！
	_, err = p.AllocateViaProxy(ctx, "alloc-timeout", "G4", false, goodDial)
	if err == nil {
		t.Fatal("预期返回分配等待超时错误，实际为 nil")
	}
	if errors.Is(err, ErrCLIProxyFailed) {
		t.Fatalf("代理桥正常时的谷歌分配超时绝不可归类为 ErrCLIProxyFailed（会误杀熔断健康代理），实际: %v", err)
	}
	if !errors.Is(err, ErrCLIAllocationTimeout) {
		t.Fatalf("应归类为 ErrCLIAllocationTimeout，实际: %v", err)
	}
	if !strings.Contains(err.Error(), "谷歌机房分配 G4 等待超时") || !strings.Contains(err.Error(), "代理通道正常") {
		t.Fatalf("中文提示不清晰: %v", err)
	}
}

func TestR5LazyHandshakeFailure403DiagnosticsAndBridgeHardening(t *testing.T) {
	ctx := context.Background()
	p := fixtureCLIProfile(t)

	// 1. 懒握手（EarlyConn）首包失败必须被 pipeBiDirectional 捕获并透传真实错因到 ErrCLIProxyFailed（绝不黑盒吞错）。
	lazyErr := errors.New("dial tcp [2606:2800::1]:443: connect: network is unreachable")
	lazyDial := func(_ context.Context, _, _ string) (net.Conn, error) {
		return newFailingEarlyConn(lazyErr), nil
	}
	_, err := p.AllocateViaProxy(ctx, "lazy-handshake-fail", "G4", false, lazyDial)
	if !errors.Is(err, ErrCLIProxyFailed) {
		t.Fatalf("懒握手首包失败应归类为 ErrCLIProxyFailed 触发熔断，实际: %v", err)
	}
	if !strings.Contains(err.Error(), "network is unreachable") {
		t.Fatalf("懒握手真实底层错因未透传（发生黑盒吞错）: %v", err)
	}

	// 2. 非白名单域名 403 拦截必须记录脱敏目标并透传到 ErrCLIProxyFailed（绝不光秃秃吞错）。
	_, err403 := p.AllocateViaProxy(ctx, "blocked-host", "G4", false, lazyDial)
	if !errors.Is(err403, ErrCLIProxyFailed) {
		t.Fatalf("403 拦截应归类为 ErrCLIProxyFailed，实际: %v", err403)
	}
	if !strings.Contains(err403.Error(), "403") || !strings.Contains(err403.Error(), "evil.outside.test") {
		t.Fatalf("403 拦截应透传状态码与被拒域名，实际: %v", err403)
	}

	// 3. 白名单必须放行 colab.dev 与 google.dev，且 CONNECT 附带无端口 Host 头时必须正常解析目标端口 :443。
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstreamLn.Close()
	go func() {
		for {
			c, aErr := upstreamLn.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	var gotTargets []string
	bridge, err := startCLIProxyBridge(func(dCtx context.Context, _, addr string) (net.Conn, error) {
		gotTargets = append(gotTargets, addr)
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(dCtx, "tcp", upstreamLn.Addr().String())
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	parsedProxy, _ := url.Parse(bridge.ProxyURL())
	pw, _ := parsedProxy.User.Password()
	validAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(parsedProxy.User.Username()+":"+pw))

	for _, tc := range []struct {
		reqLine string
		hostHdr string
		want    string
	}{
		{"CONNECT 8080-m-s-g4.prod.colab.dev:443 HTTP/1.1", "8080-m-s-g4.prod.colab.dev:443", "8080-m-s-g4.prod.colab.dev:443"},
		{"CONNECT ai.google.dev:443 HTTP/1.1", "ai.google.dev:443", "ai.google.dev:443"},
		// 无端口 Host 头覆盖 req.Host 时，必须优先取 req.URL.Host 保留 :443 不误拒 403。
		{"CONNECT colab.research.google.com:443 HTTP/1.1", "colab.research.google.com", "colab.research.google.com:443"},
	} {
		c, dErr := net.DialTimeout("tcp", parsedProxy.Host, 3*time.Second)
		if dErr != nil {
			t.Fatal(dErr)
		}
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		raw := fmt.Sprintf("%s\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", tc.reqLine, tc.hostHdr, validAuth)
		_, _ = io.WriteString(c, raw)
		statusLine, rErr := bufio.NewReader(c).ReadString('\n')
		_ = c.Close()
		if rErr != nil || !strings.Contains(statusLine, "200") {
			t.Fatalf("合法请求 %q（Host=%q）应返 200，实际 %q err=%v", tc.reqLine, tc.hostHdr, statusLine, rErr)
		}
	}
	if len(gotTargets) != 3 || gotTargets[0] != "8080-m-s-g4.prod.colab.dev:443" || gotTargets[2] != "colab.research.google.com:443" {
		t.Fatalf("代理桥拨号目标列表不符合预期: %v", gotTargets)
	}
}
