package colab

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrCLIProxyFailed 表示官方命令行经由本地代理桥连接指定国家代理出口时失败，应触发任务内代理熔断与备胎热切。
var ErrCLIProxyFailed = errors.New("官方 Colab CLI 经由区域代理连接失败")

// ErrCLIAllocationTimeout 表示请求已成功经由通道送达谷歌机房，但谷歌后端分配显卡等待超时（通道健康，绝不应熔断代理）。
var ErrCLIAllocationTimeout = errors.New("谷歌机房分配显卡等待超时")

// defaultMaxCLIProxyBridgeConns 限制本地临时代理桥最大同时处理的客户端连接数，
// 防止多用户宿主机上低权限进程借半开连接耗尽协程与套接字资源。
const defaultMaxCLIProxyBridgeConns = 64

// cliProxyBridge 在 127.0.0.1 随机端口上为单次官方命令行探测提供轻量、短命、带一次性随机鉴权的 HTTP CONNECT 代理桥，
// 底层直接复用代理池内嵌 sing-box 拨号器（DialContextFunc），用完即关、零端口与协程泄漏。
type cliProxyBridge struct {
	ctx               context.Context
	cancel            context.CancelFunc
	listener          net.Listener
	proxyURL          string
	expectedAuth      string
	dial              DialContextFunc
	allowTestTarget   bool
	connSem           chan struct{}
	forwardedUpstream atomic.Bool

	mu             sync.Mutex
	closed         bool
	lastDialErr    error
	lastBlockedErr error
	conns          map[net.Conn]struct{}
	wg             sync.WaitGroup
}

type cliProxyBridgeOptions struct {
	allowTestTarget    bool
	maxConcurrentConns int
}

func startCLIProxyBridge(dial DialContextFunc, opts ...cliProxyBridgeOptions) (*cliProxyBridge, error) {
	if dial == nil {
		return nil, errors.New("缺少区域代理拨号函数")
	}
	var opt cliProxyBridgeOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	maxConns := opt.maxConcurrentConns
	if maxConns <= 0 {
		maxConns = defaultMaxCLIProxyBridgeConns
	}

	rawSecret := make([]byte, 18)
	if _, err := io.ReadFull(rand.Reader, rawSecret); err != nil {
		return nil, fmt.Errorf("生成临时代理鉴权口令失败: %w", err)
	}
	secret := hex.EncodeToString(rawSecret)
	authToken := "Basic " + base64.StdEncoding.EncodeToString([]byte("nexus:"+secret))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("启动本机回环临时代理桥失败: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	b := &cliProxyBridge{
		ctx: ctx, cancel: cancel,
		listener:        ln,
		proxyURL:        fmt.Sprintf("http://nexus:%s@%s", secret, ln.Addr().String()),
		expectedAuth:    authToken,
		dial:            dial,
		allowTestTarget: opt.allowTestTarget,
		connSem:         make(chan struct{}, maxConns),
		conns:           make(map[net.Conn]struct{}),
	}

	b.wg.Add(1)
	go b.acceptLoop()
	return b, nil
}

// ProxyURL 返回带一次性随机账密的本机回环 HTTP 代理地址。
func (b *cliProxyBridge) ProxyURL() string {
	return b.proxyURL
}

// LastDialError 返回最近一次经由区域代理拨号或转发失败的底层错误（用于区分代理故障与谷歌业务错误）。
// 若此前仅触发非白名单 HTTP 403 拦截且从未成功向白名单上游转发字节，则回退返回该拦截错误；
// 一旦已向白名单上游转发字节，先前的 403 拦截不再覆写后续结果。
func (b *cliProxyBridge) LastDialError() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lastDialErr != nil {
		return b.lastDialErr
	}
	if b.forwardedUpstream.Load() {
		return nil
	}
	return b.lastBlockedErr
}

func (b *cliProxyBridge) recordDialError(err error) {
	if err == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if b.lastDialErr == nil {
		b.lastDialErr = err
	}
}

func (b *cliProxyBridge) recordBlockedError(err error) {
	if err == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	if b.lastBlockedErr == nil {
		b.lastBlockedErr = err
	}
}

func (b *cliProxyBridge) isClosed() bool {
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	return closed
}

// Close 立即停止监听并关闭所有活跃隧道连接。
func (b *cliProxyBridge) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	b.cancel()
	active := make([]net.Conn, 0, len(b.conns))
	for c := range b.conns {
		active = append(active, c)
	}
	b.mu.Unlock()

	err := b.listener.Close()
	for _, c := range active {
		_ = c.Close()
	}
	b.wg.Wait()
	return err
}

func (b *cliProxyBridge) trackConn(c net.Conn) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	b.conns[c] = struct{}{}
	return true
}

func (b *cliProxyBridge) untrackConn(c net.Conn) {
	b.mu.Lock()
	delete(b.conns, c)
	b.mu.Unlock()
}

func (b *cliProxyBridge) acceptLoop() {
	defer b.wg.Done()
	for {
		conn, err := b.listener.Accept()
		if err != nil {
			return
		}
		select {
		case b.connSem <- struct{}{}:
		default:
			// 超出最大并发连接上限时立即拒收关闭，严防低权进程靠半开连接耗尽协程。
			_ = conn.Close()
			continue
		}
		if !b.trackConn(conn) {
			<-b.connSem
			_ = conn.Close()
			return
		}
		b.wg.Add(1)
		go func(c net.Conn) {
			defer func() { <-b.connSem }()
			defer b.wg.Done()
			defer b.untrackConn(c)
			defer c.Close()
			b.handleClient(c)
		}(conn)
	}
}

func (b *cliProxyBridge) checkProxyAuth(headerVal string) bool {
	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(headerVal)), []byte(b.expectedAuth)) == 1
}

func isAllowedCLIProxyHost(host string, allowTestTarget bool) bool {
	clean := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if clean == "" {
		return false
	}
	if allowTestTarget && (clean == "127.0.0.1" || clean == "localhost" || clean == "::1") {
		return true
	}
	if net.ParseIP(clean) != nil {
		return false
	}
	allowedSuffixes := []string{
		"google.com",
		"googleapis.com",
		"googleusercontent.com",
		"gstatic.com",
		"colab.dev",
		"google.dev",
	}
	for _, suffix := range allowedSuffixes {
		if clean == suffix || strings.HasSuffix(clean, "."+suffix) {
			return true
		}
	}
	return false
}

func isAllowedCLIProxyTarget(hostPort string, allowTestTarget bool) (string, bool) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(hostPort))
	if err != nil || host == "" || port == "" {
		return "", false
	}
	if !isAllowedCLIProxyHost(host, allowTestTarget) {
		return "", false
	}
	if !allowTestTarget && port != "443" && port != "80" {
		return "", false
	}
	return net.JoinHostPort(host, port), true
}

func resolveConnectTarget(req *http.Request) string {
	raw := ""
	if req != nil {
		if req.URL != nil && strings.TrimSpace(req.URL.Host) != "" {
			raw = strings.TrimSpace(req.URL.Host)
		} else {
			raw = strings.TrimSpace(req.Host)
		}
	}
	if raw == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(raw); err == nil {
		return raw
	}
	return net.JoinHostPort(strings.Trim(raw, "[]"), "443")
}

func (b *cliProxyBridge) handleClient(client net.Conn) {
	_ = client.SetReadDeadline(time.Now().Add(15 * time.Second))
	reader := bufio.NewReader(client)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	_ = client.SetReadDeadline(time.Time{})

	if !b.checkProxyAuth(req.Header.Get("Proxy-Authorization")) {
		// 未认证请求（HTTP 407）绝不写入 lastDialErr 首次锁定故障态，严防本机低权用户零成本毒化触发健康区域代理熔断。
		_, _ = io.WriteString(client, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"colab-cli\"\r\nConnection: close\r\n\r\n")
		return
	}

	if strings.EqualFold(req.Method, http.MethodConnect) {
		rawTarget := resolveConnectTarget(req)
		target, ok := isAllowedCLIProxyTarget(rawTarget, b.allowTestTarget)
		if !ok {
			b.recordBlockedError(fmt.Errorf("本地临时代理桥拦截非白名单目标（HTTP 403：%s）", RedactSecrets(rawTarget)))
			_, _ = io.WriteString(client, "HTTP/1.1 403 Forbidden\r\nConnection: close\r\n\r\n")
			return
		}
		dialCtx, cancel := context.WithTimeout(b.ctx, 25*time.Second)
		upstream, dialErr := b.dial(dialCtx, "tcp", target)
		cancel()
		if dialErr != nil {
			b.recordDialError(dialErr)
			_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n")
			return
		}
		if !b.trackConn(upstream) {
			_ = upstream.Close()
			return
		}
		defer b.untrackConn(upstream)
		defer upstream.Close()

		if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		b.pipeBiDirectional(client, upstream, reader)
		return
	}

	// 兼容标准明文 HTTP 代理转发（仅放行白名单主机，便于测试或非 CONNECT 请求）。
	targetURL := req.URL
	if targetURL == nil || targetURL.Host == "" {
		_, _ = io.WriteString(client, "HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n")
		return
	}
	hostPort := targetURL.Host
	if _, _, splitErr := net.SplitHostPort(hostPort); splitErr != nil {
		defaultPort := "80"
		if strings.EqualFold(targetURL.Scheme, "https") {
			defaultPort = "443"
		}
		hostPort = net.JoinHostPort(hostPort, defaultPort)
	}
	target, ok := isAllowedCLIProxyTarget(hostPort, b.allowTestTarget)
	if !ok {
		b.recordBlockedError(fmt.Errorf("本地临时代理桥拦截非白名单目标（HTTP 403：%s）", RedactSecrets(hostPort)))
		_, _ = io.WriteString(client, "HTTP/1.1 403 Forbidden\r\nConnection: close\r\n\r\n")
		return
	}

	outReq := req.Clone(b.ctx)
	outReq.RequestURI = ""
	outReq.Header.Del("Proxy-Authorization")
	outReq.Header.Del("Proxy-Connection")
	if outReq.URL.Scheme == "" {
		outReq.URL = &url.URL{Scheme: "http", Host: target, Path: req.URL.Path, RawQuery: req.URL.RawQuery}
	}

	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dialCtx, cancel := context.WithTimeout(b.ctx, 25*time.Second)
			defer cancel()
			stop := context.AfterFunc(ctx, cancel)
			defer stop()
			c, dErr := b.dial(dialCtx, network, target)
			if dErr != nil {
				b.recordDialError(dErr)
				return nil, dErr
			}
			if !b.trackConn(c) {
				_ = c.Close()
				return nil, net.ErrClosed
			}
			return &bridgeHTTPConn{upstreamDeliveryConn: upstreamDeliveryConn{Conn: c, forwarded: &b.forwardedUpstream}, bridge: b}, nil
		},
		DisableCompression:    true,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	defer tr.CloseIdleConnections()

	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		b.recordDialError(err)
		_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n")
		return
	}
	defer resp.Body.Close()
	_ = resp.Write(client)
}

// 懒握手拨号可能在首次写入时才失败。只要写出过字节，就不能仅凭本机连接错误排除云端收到申请。
type bridgeHTTPConn struct {
	upstreamDeliveryConn
	bridge *cliProxyBridge
}

func (c *bridgeHTTPConn) Close() error {
	c.bridge.untrackConn(c.Conn)
	return c.Conn.Close()
}

type upstreamDeliveryConn struct {
	net.Conn
	forwarded *atomic.Bool
}

func (c upstreamDeliveryConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.forwarded.Store(true)
	}
	return n, err
}

// writeErrorRecorder 包裹上游写入端，仅记录真实写往上游（如 sing-box 懒握手首包失败）产生的错误，
// 将本地 CLI 子进程被强杀触发的 127.0.0.1 读重置错误与真实上游故障彻底剥离，杜绝误污染 LastDialError。
type writeErrorRecorder struct {
	dst      io.Writer
	writeErr error
}

func (w *writeErrorRecorder) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if err != nil && w.writeErr == nil {
		w.writeErr = err
	}
	return n, err
}

// pipeBiDirectional 在本地 CLI 与上游代理隧道之间双向透传，并在懒握手（EarlyConn）首包失败或上游异常中断时记录真实错因，
// 同时严格忽略对端正常关闭（如客户端 ReadTimeout 主动关闭或被强杀）触发的读重置与收尾超时错误，杜绝误记为代理故障。
func (b *cliProxyBridge) pipeBiDirectional(client, upstream net.Conn, bufferedClient *bufio.Reader) {
	done := make(chan struct{}, 2)
	var peerClosing atomic.Bool

	recordIfUpstreamBroken := func(err error) {
		if err == nil || peerClosing.Load() || b.isClosed() {
			return
		}
		if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
			return
		}
		b.recordDialError(err)
	}

	go func() {
		rec := &writeErrorRecorder{dst: upstreamDeliveryConn{Conn: upstream, forwarded: &b.forwardedUpstream}}
		_, _ = io.Copy(rec, bufferedClient)
		// 仅记录真实上游写错误（含 sing-box 懒握手失败），本地客户端读 RST 绝不误记为代理故障。
		recordIfUpstreamBroken(rec.writeErr)
		peerClosing.Store(true)
		if cw, ok := upstream.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		rec := &writeErrorRecorder{dst: client}
		_, copyErr := io.Copy(rec, upstream)
		// 仅当写客户端无错而读上游真实报错时才记为上游故障（排除客户端先断开导致的写客户端错）。
		if rec.writeErr == nil {
			recordIfUpstreamBroken(copyErr)
		}
		peerClosing.Store(true)
		if cw, ok := client.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	peerClosing.Store(true)
	_ = client.SetDeadline(time.Now().Add(200 * time.Millisecond))
	_ = upstream.SetDeadline(time.Now().Add(200 * time.Millisecond))
	<-done
}
