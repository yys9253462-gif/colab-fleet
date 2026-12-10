package colab

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func runProfileCLIProxyNewFixture(sessionsPath, name, accel string) int {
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
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	userPass := ""
	if parsed.User != nil {
		pw, _ := parsed.User.Password()
		userPass = parsed.User.Username() + ":" + pw
	}
	authHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(userPass))
	req := fmt.Sprintf("CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: %s\r\n\r\n", authHeader)
	if _, err := io.WriteString(conn, req); err != nil {
		fmt.Fprintln(os.Stderr, "ProxyError: write failed")
		return 1
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "200") {
		fmt.Fprintln(os.Stderr, "ProxyError: Tunnel connection failed: 502 Bad Gateway")
		return 1
	}
	for {
		line, readErr := br.ReadString('\n')
		if readErr != nil || line == "\r\n" || line == "\n" {
			break
		}
	}
	if _, err := io.WriteString(conn, "PING\n"); err != nil {
		fmt.Fprintln(os.Stderr, "ProxyError: tunnel write failed")
		return 1
	}
	reply, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(reply) != "PONG" {
		fmt.Fprintln(os.Stderr, "ProxyError: unexpected tunnel reply")
		return 1
	}

	f, err := os.OpenFile(sessionsPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return 2
	}
	fmt.Fprintf(f, "[%s] endpoint-%s | Hardware: %s | Shape: STANDARD | Variant: GPU\n", name, name, accel)
	_ = f.Close()
	return 0
}

func TestCLIProxyBridgeAuthWhitelistAndTunnel(t *testing.T) {
	// 启动一个本地微型应答服务模拟谷歌 443 上游。
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstreamLn.Close()
	go func() {
		for {
			c, acceptErr := upstreamLn.Accept()
			if acceptErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				if strings.TrimSpace(line) == "HELLO" {
					_, _ = io.WriteString(conn, "WORLD\n")
				}
			}(c)
		}
	}()

	var dialedTarget string
	var dialCount atomic.Int32
	bridge, err := startCLIProxyBridge(func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCount.Add(1)
		dialedTarget = addr
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", upstreamLn.Addr().String())
	})
	if err != nil {
		t.Fatalf("启动临时代理桥失败: %v", err)
	}
	defer bridge.Close()

	parsedProxy, err := url.Parse(bridge.ProxyURL())
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := parsedProxy.User.Password()
	validAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(parsedProxy.User.Username()+":"+pw))

	sendConnect := func(target, auth string) (string, net.Conn) {
		t.Helper()
		c, dialErr := net.DialTimeout("tcp", parsedProxy.Host, 3*time.Second)
		if dialErr != nil {
			t.Fatal(dialErr)
		}
		_ = c.SetDeadline(time.Now().Add(4 * time.Second))
		hdr := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
		if auth != "" {
			hdr += "Proxy-Authorization: " + auth + "\r\n"
		}
		hdr += "\r\n"
		if _, wErr := io.WriteString(c, hdr); wErr != nil {
			t.Fatal(wErr)
		}
		br := bufio.NewReader(c)
		line, rErr := br.ReadString('\n')
		if rErr != nil {
			t.Fatal(rErr)
		}
		for {
			l, e := br.ReadString('\n')
			if e != nil || l == "\r\n" || l == "\n" {
				break
			}
		}
		return strings.TrimSpace(line), c
	}

	// 反例 1：无鉴权与错口令必须 407 且不得触达底层拨号。
	for _, badAuth := range []string{"", "Basic " + base64.StdEncoding.EncodeToString([]byte("nexus:wrong"))} {
		line, c := sendConnect("colab.research.google.com:443", badAuth)
		_ = c.Close()
		if !strings.Contains(line, "407") {
			t.Fatalf("未授权代理请求未返回 407: %q", line)
		}
	}
	if dialCount.Load() != 0 {
		t.Fatalf("未授权请求不应触发底层代理拨号: count=%d", dialCount.Load())
	}

	// 反例 2：非谷歌外网域名、内网元数据地址、非常规端口必须 403 且不得触达底层拨号。
	for _, badTarget := range []string{"evil.example.com:443", "169.254.169.254:80", "127.0.0.1:8080", "colab.research.google.com:22"} {
		line, c := sendConnect(badTarget, validAuth)
		_ = c.Close()
		if !strings.Contains(line, "403") {
			t.Fatalf("非法目标 %s 未被 403 拦截: %q", badTarget, line)
		}
	}
	if dialCount.Load() != 0 {
		t.Fatalf("被拦截目标不应触发底层代理拨号: count=%d", dialCount.Load())
	}

	// 正例：谷歌官方白名单域名 + 正确鉴权成功建立双向隧道。
	line, c := sendConnect("colab.research.google.com:443", validAuth)
	defer c.Close()
	if !strings.Contains(line, "200") {
		t.Fatalf("合法隧道请求失败: %q", line)
	}
	if _, err := io.WriteString(c, "HELLO\n"); err != nil {
		t.Fatal(err)
	}
	got, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || strings.TrimSpace(got) != "WORLD" {
		t.Fatalf("双向隧道数据不匹配: got=%q err=%v", got, err)
	}
	if dialedTarget != "colab.research.google.com:443" {
		t.Fatalf("底层拨号目标不匹配: %q", dialedTarget)
	}
}

func TestCLIProfileAllocateViaProxySuccessFailureAndConcurrent(t *testing.T) {
	ctx := context.Background()
	p := fixtureCLIProfile(t)

	// 模拟代理出口后面的响应端。
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, acceptErr := echoLn.Accept()
			if acceptErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				if strings.TrimSpace(line) == "PING" {
					_, _ = io.WriteString(conn, "PONG\n")
				}
			}(c)
		}
	}()

	var okDialed atomic.Int32
	goodDial := func(dCtx context.Context, _, addr string) (net.Conn, error) {
		if addr != "colab.research.google.com:443" {
			return nil, fmt.Errorf("unexpected target %s", addr)
		}
		okDialed.Add(1)
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(dCtx, "tcp", echoLn.Addr().String())
	}

	// 1. 代理节点故障反例：底层拨号超时应准确识别为 ErrCLIProxyFailed 以便引擎熔断热切备胎。
	badDial := func(_ context.Context, _, _ string) (net.Conn, error) {
		return nil, errors.New("proxy node SG-01 connection refused")
	}
	if _, err := p.AllocateViaProxy(ctx, "proxy-fail", "G4", false, badDial); !errors.Is(err, ErrCLIProxyFailed) {
		t.Fatalf("代理节点故障应返回 ErrCLIProxyFailed，实际: %v", err)
	}

	// 2. 多路并发正例：一路 503 无库存 + 一路经代理成功分配，互不误伤！
	var wg sync.WaitGroup
	var resOK *CLIListedSession
	var errOK, errCap error
	wg.Add(2)
	go func() {
		defer wg.Done()
		resOK, errOK = p.AllocateViaProxy(ctx, "proxy-ok", "G4", false, goodDial)
	}()
	go func() {
		defer wg.Done()
		_, errCap = p.AllocateViaProxy(ctx, "capacity081", "G4", false, goodDial)
	}()
	wg.Wait()

	if errOK != nil || resOK == nil || resOK.Name != "proxy-ok" || resOK.Endpoint != "endpoint-proxy-ok" || resOK.Accelerator != "G4" {
		t.Fatalf("并发代理分配胜出路异常: res=%+v err=%v", resOK, errOK)
	}
	if !errors.Is(errCap, ErrNoCapacity) {
		t.Fatalf("并发无库存路应干净返回 ErrNoCapacity，实际: %v", errCap)
	}
	if okDialed.Load() < 1 {
		t.Fatalf("官方命令行未经过本地代理桥拨号: dialed=%d", okDialed.Load())
	}
	_ = http.StatusOK
}
