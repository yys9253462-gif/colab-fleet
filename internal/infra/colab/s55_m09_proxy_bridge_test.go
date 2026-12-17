package colab

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// s55BridgeConnect 建立经由本地临时代理桥的 CONNECT 隧道连接并读完 200 响应头。
func s55BridgeConnect(t *testing.T, bridge *cliProxyBridge) (net.Conn, *bufio.Reader) {
	t.Helper()
	parsed, err := url.Parse(bridge.ProxyURL())
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := parsed.User.Password()
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(parsed.User.Username()+":"+pw))
	c, err := net.DialTimeout("tcp", parsed.Host, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, err = io.WriteString(c, "CONNECT colab.research.google.com:443 HTTP/1.1\r\nHost: colab.research.google.com:443\r\nProxy-Authorization: "+auth+"\r\n\r\n")
	if err != nil {
		_ = c.Close()
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	status, err := br.ReadString('\n')
	if err != nil || !strings.Contains(status, "200") {
		_ = c.Close()
		t.Fatalf("CONNECT 应返 200，实际 %q err=%v", status, err)
	}
	for {
		line, rErr := br.ReadString('\n')
		if rErr != nil || line == "\r\n" || line == "\n" {
			break
		}
	}
	return c, br
}

// s55CloseTriggeredWriteErrConn 模拟 Hysteria2/TUIC/smux 流在 bridge.Close() 主动关闭上游时，
// 并发写协程收到非 net.ErrClosed 错误（如 "write on closed stream 4"、os.ErrDeadlineExceeded 或 io.ErrClosedPipe）。
type s55CloseTriggeredWriteErrConn struct {
	writeEntered  chan struct{}
	writeReturned chan struct{}
	closedCh      chan struct{}
	closeOnce     sync.Once
	writeErr      error
}

func newS55CloseTriggeredWriteErrConn(writeErr error) *s55CloseTriggeredWriteErrConn {
	return &s55CloseTriggeredWriteErrConn{
		writeEntered:  make(chan struct{}),
		writeReturned: make(chan struct{}),
		closedCh:      make(chan struct{}),
		writeErr:      writeErr,
	}
}

func (c *s55CloseTriggeredWriteErrConn) Read(_ []byte) (int, error) {
	<-c.closedCh
	// 模拟 quic-go Close() 先触发写侧返回错误/立即写超时，读协程尚未退出时 deadlineArmed 仍为 false。
	select {
	case <-c.writeReturned:
	case <-time.After(100 * time.Millisecond):
	}
	return 0, net.ErrClosed
}

func (c *s55CloseTriggeredWriteErrConn) Write(_ []byte) (int, error) {
	select {
	case <-c.writeEntered:
	default:
		close(c.writeEntered)
	}
	<-c.closedCh
	select {
	case <-c.writeReturned:
	default:
		close(c.writeReturned)
	}
	return 0, c.writeErr
}

func (c *s55CloseTriggeredWriteErrConn) Close() error {
	c.closeOnce.Do(func() { close(c.closedCh) })
	return nil
}

func (c *s55CloseTriggeredWriteErrConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}

func (c *s55CloseTriggeredWriteErrConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(1, 1, 1, 1), Port: 443}
}

func (c *s55CloseTriggeredWriteErrConn) SetDeadline(_ time.Time) error      { return nil }
func (c *s55CloseTriggeredWriteErrConn) SetReadDeadline(_ time.Time) error  { return nil }
func (c *s55CloseTriggeredWriteErrConn) SetWriteDeadline(_ time.Time) error { return nil }

// TestS55M0901ProxyBridgeCloseGuardDoesNotPolluteLastDialError 验证 M09-01：
// 代理桥主动关桥（bridge.Close）强制关闭上游流时，Hysteria2（closed stream / 立即写超时）与 smux（io.ErrClosedPipe）
// 产生的写错误绝不能反向污染 bridge.LastDialError()；同时真实懒握手写错仍须完整保留。
func TestS55M0901ProxyBridgeCloseGuardDoesNotPolluteLastDialError(t *testing.T) {
	cases := []struct {
		name     string
		writeErr error
	}{
		{"Hysteria2_closed_stream纯字符串错误", errors.New("write on closed stream 4")},
		{"Hysteria2_关流触发立即写超时", os.ErrDeadlineExceeded},
		{"smux_关流返回io.ErrClosedPipe", io.ErrClosedPipe},
		{"os.ErrClosed关流错误", os.ErrClosed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upConn := newS55CloseTriggeredWriteErrConn(tc.writeErr)
			bridge, err := startCLIProxyBridge(func(_ context.Context, _, _ string) (net.Conn, error) {
				return upConn, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			c, _ := s55BridgeConnect(t, bridge)
			_, _ = io.WriteString(c, "IN_FLIGHT_REQUEST\n")
			select {
			case <-upConn.writeEntered:
			case <-time.After(3 * time.Second):
				_ = c.Close()
				_ = bridge.Close()
				t.Fatal("写协程未及时进入上游 Write")
			}
			// 模拟 CLI 遇非代理故障退出并立即关桥。
			_ = c.Close()
			_ = bridge.Close()

			if got := bridge.LastDialError(); got != nil {
				t.Fatalf("代理桥主动关流引起的上游写错（%v）不得反向污染 LastDialError，实际 got=%v", tc.writeErr, got)
			}
		})
	}

	t.Run("对照正例_关桥前自然发生的真实懒握手写错仍须保留", func(t *testing.T) {
		wantErr := errors.New("upstream TLS handshake failed before bridge close")
		bridge, err := startCLIProxyBridge(func(_ context.Context, _, _ string) (net.Conn, error) {
			return &s54EOFThenLazyWriteConn{readDone: make(chan struct{}), writeErr: wantErr}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		c, br := s55BridgeConnect(t, bridge)
		_, _ = io.WriteString(c, "CLIENT_HELLO\n")
		_, _ = io.ReadAll(br)
		_ = c.Close()
		_ = bridge.Close()

		got := bridge.LastDialError()
		if got == nil || !strings.Contains(got.Error(), wantErr.Error()) {
			t.Fatalf("真实懒握手写错不得被关桥守卫吞弃，期望包含 %q，实际 got=%v", wantErr.Error(), got)
		}
	})
}

type s55NetTimeoutErr struct{ msg string }

func (e s55NetTimeoutErr) Error() string   { return e.msg }
func (e s55NetTimeoutErr) Timeout() bool   { return true }
func (e s55NetTimeoutErr) Temporary() bool { return true }

// s55ReadEOFSlowWriteConn 模拟读端立即 EOF 后写端延迟返回超时错或自定义错误，并真实响应 SetDeadline/SetWriteDeadline。
type s55ReadEOFSlowWriteConn struct {
	readDone             chan struct{}
	writeDelay           time.Duration
	writeErr             error
	writeDeadlineCalled  atomic.Bool
	mu                   sync.Mutex
	writeDeadline        time.Time
	writeDeadlineUpdated chan struct{}
}

func newS55ReadEOFSlowWriteConn(delay time.Duration, writeErr error) *s55ReadEOFSlowWriteConn {
	return &s55ReadEOFSlowWriteConn{
		readDone:             make(chan struct{}),
		writeDelay:           delay,
		writeErr:             writeErr,
		writeDeadlineUpdated: make(chan struct{}, 4),
	}
}

func (c *s55ReadEOFSlowWriteConn) Read(_ []byte) (int, error) {
	select {
	case <-c.readDone:
	default:
		close(c.readDone)
	}
	return 0, io.EOF
}

func (c *s55ReadEOFSlowWriteConn) Write(_ []byte) (int, error) {
	<-c.readDone
	finishTimer := time.NewTimer(c.writeDelay)
	defer finishTimer.Stop()
	for {
		c.mu.Lock()
		dl := c.writeDeadline
		c.mu.Unlock()
		var dlCh <-chan time.Time
		var dlTimer *time.Timer
		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			dlTimer = time.NewTimer(rem)
			dlCh = dlTimer.C
		}
		select {
		case <-finishTimer.C:
			if dlTimer != nil {
				dlTimer.Stop()
			}
			return 0, c.writeErr
		case <-dlCh:
			return 0, os.ErrDeadlineExceeded
		case <-c.writeDeadlineUpdated:
			if dlTimer != nil {
				dlTimer.Stop()
			}
		}
	}
}

func (c *s55ReadEOFSlowWriteConn) Close() error { return nil }
func (c *s55ReadEOFSlowWriteConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}
func (c *s55ReadEOFSlowWriteConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(1, 1, 1, 1), Port: 443}
}
func (c *s55ReadEOFSlowWriteConn) SetDeadline(t time.Time) error {
	return c.SetWriteDeadline(t)
}
func (c *s55ReadEOFSlowWriteConn) SetReadDeadline(_ time.Time) error { return nil }
func (c *s55ReadEOFSlowWriteConn) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() {
		c.writeDeadlineCalled.Store(true)
	}
	c.mu.Lock()
	c.writeDeadline = t
	c.mu.Unlock()
	select {
	case c.writeDeadlineUpdated <- struct{}{}:
	default:
	}
	return nil
}

// s55WriteFirstThenReadTimeoutConn 模拟客户端写完触发 CloseWrite 后，上游读端一直阻塞直到读死线超时的正常收尾场景。
type s55WriteFirstThenReadTimeoutConn struct {
	mu                  sync.Mutex
	readDeadline        time.Time
	readDeadlineUpdated chan struct{}
	closedCh            chan struct{}
	closeOnce           sync.Once
}

func newS55WriteFirstThenReadTimeoutConn() *s55WriteFirstThenReadTimeoutConn {
	return &s55WriteFirstThenReadTimeoutConn{
		readDeadlineUpdated: make(chan struct{}, 4),
		closedCh:            make(chan struct{}),
	}
}

func (c *s55WriteFirstThenReadTimeoutConn) Read(_ []byte) (int, error) {
	for {
		c.mu.Lock()
		dl := c.readDeadline
		c.mu.Unlock()
		var dlCh <-chan time.Time
		var dlTimer *time.Timer
		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			dlTimer = time.NewTimer(rem)
			dlCh = dlTimer.C
		}
		select {
		case <-c.closedCh:
			if dlTimer != nil {
				dlTimer.Stop()
			}
			return 0, net.ErrClosed
		case <-dlCh:
			return 0, os.ErrDeadlineExceeded
		case <-c.readDeadlineUpdated:
			if dlTimer != nil {
				dlTimer.Stop()
			}
		}
	}
}

func (c *s55WriteFirstThenReadTimeoutConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *s55WriteFirstThenReadTimeoutConn) CloseWrite() error           { return nil }
func (c *s55WriteFirstThenReadTimeoutConn) Close() error {
	c.closeOnce.Do(func() { close(c.closedCh) })
	return nil
}
func (c *s55WriteFirstThenReadTimeoutConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}
func (c *s55WriteFirstThenReadTimeoutConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(1, 1, 1, 1), Port: 443}
}
func (c *s55WriteFirstThenReadTimeoutConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}
func (c *s55WriteFirstThenReadTimeoutConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	c.mu.Unlock()
	select {
	case c.readDeadlineUpdated <- struct{}{}:
	default:
	}
	return nil
}
func (c *s55WriteFirstThenReadTimeoutConn) SetWriteDeadline(_ time.Time) error { return nil }

// TestS55M0902ReadEOFBeforeWriteDoesNotSwallowWriteTimeoutOrCutSlowHandshake 验证 M09-02：
// 1）读协程先 EOF 后，写协程返回的各类超时错误（os.ErrDeadlineExceeded/context.DeadlineExceeded/net.Error.Timeout）绝不得被 deadlineArmed 吞弃；
// 2）读先 EOF 且 0 字节发往上游时，不得对 upstream 强施 200ms 短写死线砍断慢懒握手；
// 3）对照正例：写协程先正常结束后，读协程因 200ms 读收尾死线返回超时仍被安全豁免，不污染 LastDialError。
func TestS55M0902ReadEOFBeforeWriteDoesNotSwallowWriteTimeoutOrCutSlowHandshake(t *testing.T) {
	timeoutCases := []struct {
		name     string
		writeErr error
	}{
		{"os.ErrDeadlineExceeded写超时", os.ErrDeadlineExceeded},
		{"context.DeadlineExceeded写超时", context.DeadlineExceeded},
		{"net.Error.Timeout写超时", s55NetTimeoutErr{msg: "upstream handshake i/o timeout"}},
	}

	for _, tc := range timeoutCases {
		t.Run("读先EOF不吞写超时_"+tc.name, func(t *testing.T) {
			upConn := newS55ReadEOFSlowWriteConn(40*time.Millisecond, tc.writeErr)
			bridge, err := startCLIProxyBridge(func(_ context.Context, _, _ string) (net.Conn, error) {
				return upConn, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			c, br := s55BridgeConnect(t, bridge)
			_, _ = io.WriteString(c, "CLIENT_HELLO\n")
			_, _ = io.ReadAll(br)
			_ = c.Close()
			_ = bridge.Close()

			got := bridge.LastDialError()
			if got == nil || !strings.Contains(got.Error(), tc.writeErr.Error()) {
				t.Fatalf("读先 EOF 后写协程超时错不得被吞弃，期望包含 %q，实际 got=%v", tc.writeErr.Error(), got)
			}
		})
	}

	t.Run("读先EOF且0字节发往上游_不对upstream施200ms写死线砍断320ms慢懒握手", func(t *testing.T) {
		wantErr := errors.New("slow lazy handshake refused after 320ms")
		upConn := newS55ReadEOFSlowWriteConn(320*time.Millisecond, wantErr)
		bridge, err := startCLIProxyBridge(func(_ context.Context, _, _ string) (net.Conn, error) {
			return upConn, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		c, br := s55BridgeConnect(t, bridge)
		_, _ = io.WriteString(c, "CLIENT_HELLO\n")
		_, _ = io.ReadAll(br)
		// 等慢懒握手在客户端未关桥前自然完成，验证不被 200ms 短写死线提前截断。
		time.Sleep(420 * time.Millisecond)
		_ = c.Close()
		_ = bridge.Close()

		if upConn.writeDeadlineCalled.Load() {
			t.Fatal("读协程先 EOF 且尚未转发字节时，不得对 upstream 施加写死线")
		}
		got := bridge.LastDialError()
		if got == nil || !strings.Contains(got.Error(), wantErr.Error()) {
			t.Fatalf("慢懒握手真实写错不得被 200ms 短死线砍断，期望 %q，实际 got=%v", wantErr.Error(), got)
		}
	})

	t.Run("对照正例_写协程先正常结束后读收尾200ms超时仍安全豁免", func(t *testing.T) {
		upConn := newS55WriteFirstThenReadTimeoutConn()
		bridge, err := startCLIProxyBridge(func(_ context.Context, _, _ string) (net.Conn, error) {
			return upConn, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		c, _ := s55BridgeConnect(t, bridge)
		_, _ = io.WriteString(c, "NORMAL_REQUEST\n")
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		// 等待 200ms 读收尾死线触发完毕后再关客户端与代理桥。
		time.Sleep(320 * time.Millisecond)
		_ = c.Close()
		_ = bridge.Close()

		if got := bridge.LastDialError(); got != nil {
			t.Fatalf("写协程先正常结束触发的 200ms 读收尾超时应被安全豁免，实际 got=%v", got)
		}
	})
}

// s55HalfCloseResetConn 模拟上游不支持半关闭：一旦收到 CloseWrite()，Read 立刻返回 ECONNRESET。
type s55HalfCloseResetConn struct {
	closeWriteCh chan struct{}
	closedCh     chan struct{}
	closeOnce    sync.Once
	cwOnce       sync.Once
}

func newS55HalfCloseResetConn() *s55HalfCloseResetConn {
	return &s55HalfCloseResetConn{
		closeWriteCh: make(chan struct{}),
		closedCh:     make(chan struct{}),
	}
}

func (c *s55HalfCloseResetConn) Read(_ []byte) (int, error) {
	select {
	case <-c.closeWriteCh:
		return 0, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	case <-c.closedCh:
		return 0, net.ErrClosed
	}
}
func (c *s55HalfCloseResetConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *s55HalfCloseResetConn) CloseWrite() error {
	c.cwOnce.Do(func() { close(c.closeWriteCh) })
	return nil
}
func (c *s55HalfCloseResetConn) Close() error {
	c.closeOnce.Do(func() { close(c.closedCh) })
	return nil
}
func (c *s55HalfCloseResetConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}
func (c *s55HalfCloseResetConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(1, 1, 1, 1), Port: 443}
}
func (c *s55HalfCloseResetConn) SetDeadline(_ time.Time) error      { return nil }
func (c *s55HalfCloseResetConn) SetReadDeadline(_ time.Time) error  { return nil }
func (c *s55HalfCloseResetConn) SetWriteDeadline(_ time.Time) error { return nil }

// s55ResponseThenWriteResetConn 模拟上游先正常返回响应字节并 EOF，随后客户端收尾写（如 TLS close_notify）遇 EPIPE/ECONNRESET。
type s55ResponseThenWriteResetConn struct {
	mu           sync.Mutex
	responseSent bool
	eofDelivered bool
	reqReceived  chan struct{}
	eofCh        chan struct{}
	writeErr     error
	writes       int
}

func newS55ResponseThenWriteResetConn(writeErr error) *s55ResponseThenWriteResetConn {
	return &s55ResponseThenWriteResetConn{
		reqReceived: make(chan struct{}),
		eofCh:       make(chan struct{}),
		writeErr:    writeErr,
	}
}

func (c *s55ResponseThenWriteResetConn) Read(p []byte) (int, error) {
	<-c.reqReceived
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.responseSent {
		c.responseSent = true
		n := copy(p, "HTTP/1.1 200 OK\r\n\r\n")
		return n, nil
	}
	if !c.eofDelivered {
		c.eofDelivered = true
		close(c.eofCh)
	}
	return 0, io.EOF
}

func (c *s55ResponseThenWriteResetConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.writes++
	w := c.writes
	c.mu.Unlock()
	if w == 1 {
		close(c.reqReceived)
		return len(p), nil
	}
	<-c.eofCh
	// 稍等读协程置位 upstreamReadEOF，模拟客户端收到响应 EOF 后发送 TLS close_notify 撞上对端 RST/EPIPE。
	time.Sleep(30 * time.Millisecond)
	return 0, &net.OpError{Op: "write", Net: "tcp", Err: c.writeErr}
}

func (c *s55ResponseThenWriteResetConn) Close() error { return nil }
func (c *s55ResponseThenWriteResetConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}
func (c *s55ResponseThenWriteResetConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(1, 1, 1, 1), Port: 443}
}
func (c *s55ResponseThenWriteResetConn) SetDeadline(_ time.Time) error      { return nil }
func (c *s55ResponseThenWriteResetConn) SetReadDeadline(_ time.Time) error  { return nil }
func (c *s55ResponseThenWriteResetConn) SetWriteDeadline(_ time.Time) error { return nil }

// s55MidStreamReadResetConn 模拟客户端尚未关写端时，上游中途异常 RST 读协程。
type s55MidStreamReadResetConn struct {
	reqReceived chan struct{}
	once        sync.Once
}

func newS55MidStreamReadResetConn() *s55MidStreamReadResetConn {
	return &s55MidStreamReadResetConn{reqReceived: make(chan struct{})}
}

func (c *s55MidStreamReadResetConn) Read(_ []byte) (int, error) {
	<-c.reqReceived
	return 0, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
}
func (c *s55MidStreamReadResetConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.reqReceived) })
	return len(p), nil
}
func (c *s55MidStreamReadResetConn) Close() error { return nil }
func (c *s55MidStreamReadResetConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}
func (c *s55MidStreamReadResetConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(1, 1, 1, 1), Port: 443}
}
func (c *s55MidStreamReadResetConn) SetDeadline(_ time.Time) error      { return nil }
func (c *s55MidStreamReadResetConn) SetReadDeadline(_ time.Time) error  { return nil }
func (c *s55MidStreamReadResetConn) SetWriteDeadline(_ time.Time) error { return nil }

// TestS55M0903HalfCloseAndNormalTeardownResetDoNotPolluteLastDialError 验证 M09-03：
// 1）客户端先关写端（clientReadDone=true）触发 upstream.CloseWrite() 后上游回 RST，不得在关桥前污染 LastDialError；
// 2）上游正常回包（downstreamForwarded=true）并 EOF 后，客户端收尾写（如 TLS close_notify）遇 EPIPE/ECONNRESET 不得污染 LastDialError；
// 3）对照正例：0 字节回包懒握手 ECONNRESET 与客户端未关写端时的中途读 RST 仍须严格记入 LastDialError。
func TestS55M0903HalfCloseAndNormalTeardownResetDoNotPolluteLastDialError(t *testing.T) {
	t.Run("客户端先关写端触发CloseWrite后上游回RST_不污染LastDialError", func(t *testing.T) {
		upConn := newS55HalfCloseResetConn()
		bridge, err := startCLIProxyBridge(func(_ context.Context, _, _ string) (net.Conn, error) {
			return upConn, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		defer bridge.Close()

		c, br := s55BridgeConnect(t, bridge)
		_, _ = io.WriteString(c, "POST /done HTTP/1.1\r\n\r\n")
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		_, _ = io.ReadAll(br)
		_ = c.Close()
		// 在 bridge.Close() 尚未调用前即校验 LastDialError。
		time.Sleep(50 * time.Millisecond)
		if got := bridge.LastDialError(); got != nil {
			t.Fatalf("客户端先关写端触发 CloseWrite 后对端 RST 不得污染 LastDialError，实际 got=%v", got)
		}
	})

	for _, tc := range []struct {
		name     string
		writeErr error
	}{
		{"正常回包EOF后收尾写遇EPIPE", syscall.EPIPE},
		{"正常回包EOF后收尾写遇ECONNRESET", syscall.ECONNRESET},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upConn := newS55ResponseThenWriteResetConn(tc.writeErr)
			bridge, err := startCLIProxyBridge(func(_ context.Context, _, _ string) (net.Conn, error) {
				return upConn, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer bridge.Close()

			c, br := s55BridgeConnect(t, bridge)
			_, _ = io.WriteString(c, "GET /ok HTTP/1.1\r\n\r\n")
			respBytes, rErr := io.ReadAll(br)
			if rErr != nil || !strings.Contains(string(respBytes), "200 OK") {
				t.Fatalf("应完整读到上游正常响应，got=%q err=%v", string(respBytes), rErr)
			}
			// 模拟客户端在收到服务端 EOF 后发送 TLS close_notify 警报。
			_, _ = io.WriteString(c, "TLS_CLOSE_NOTIFY")
			_ = c.Close()
			time.Sleep(80 * time.Millisecond)
			if got := bridge.LastDialError(); got != nil {
				t.Fatalf("服务端已正常回包并 EOF 后的收尾写 %v 不得污染 LastDialError，实际 got=%v", tc.writeErr, got)
			}
		})
	}

	t.Run("对照正例_上游0字节EOF后懒握手写遇ECONNRESET仍记入LastDialError", func(t *testing.T) {
		resetErr := &net.OpError{Op: "write", Net: "tcp", Err: syscall.ECONNRESET}
		bridge, err := startCLIProxyBridge(func(_ context.Context, _, _ string) (net.Conn, error) {
			return &s54EOFThenLazyWriteConn{readDone: make(chan struct{}), writeErr: resetErr}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		c, br := s55BridgeConnect(t, bridge)
		_, _ = io.WriteString(c, "CLIENT_HELLO\n")
		_, _ = io.ReadAll(br)
		_ = c.Close()
		_ = bridge.Close()

		got := bridge.LastDialError()
		if !errors.Is(got, syscall.ECONNRESET) {
			t.Fatalf("上游未回包即 EOF 时的懒握手写 ECONNRESET 必须记入 LastDialError，实际 got=%v", got)
		}
	})

	t.Run("对照正例_客户端未关写端时上游中途读RST仍记入LastDialError", func(t *testing.T) {
		upConn := newS55MidStreamReadResetConn()
		bridge, err := startCLIProxyBridge(func(_ context.Context, _, _ string) (net.Conn, error) {
			return upConn, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		c, br := s55BridgeConnect(t, bridge)
		_, _ = io.WriteString(c, "REQ\n")
		_, _ = io.ReadAll(br)
		_ = c.Close()
		_ = bridge.Close()

		got := bridge.LastDialError()
		if !errors.Is(got, syscall.ECONNRESET) {
			t.Fatalf("客户端未关写端时上游中途异常 RST 必须记入 LastDialError，实际 got=%v", got)
		}
	})
}

// TestS55M0904WrapCLIProxyBridgeErrorZeroByteRespectsBridgeErr 验证 M09-04：
// 1）0 字节发往白名单上游且存在桥错（403 拦截或拨号失败）时，wrapCLIProxyBridgeError 对 ErrAuth、ErrRateLimit、*APIError 须包装为 ErrCLIProxyFailed；
// 2）已向白名单上游转发字节时，上述业务错误保持原样放行；
// 3）context.Canceled、context.DeadlineExceeded、ErrCLIAllocationTimeout、ErrCLILoginRequired 始终无条件放行。
func TestS55M0904WrapCLIProxyBridgeErrorZeroByteRespectsBridgeErr(t *testing.T) {
	t.Run("0字节发往上游且有桥错_改写ErrAuth_ErrRateLimit_APIError为ErrCLIProxyFailed", func(t *testing.T) {
		bridge := &cliProxyBridge{lastDialErr: errors.New("dial proxy hk-01 refused")}
		for _, inErr := range []error{
			ErrAuth,
			ErrRateLimit,
			&APIError{StatusCode: 502, Message: "上游网关返回 HTTP 502"},
			&APIError{StatusCode: 403, Message: "HTTP 403 Forbidden"},
		} {
			got := wrapCLIProxyBridgeError(bridge, inErr)
			if !errors.Is(got, ErrCLIProxyFailed) || !strings.Contains(got.Error(), "dial proxy hk-01 refused") {
				t.Fatalf("0 字节发往上游且存在桥错时，%v 应改写为 ErrCLIProxyFailed，实际：%v", inErr, got)
			}
		}
	})

	t.Run("已向白名单上游转发字节_放行ErrAuth_ErrRateLimit_APIError", func(t *testing.T) {
		bridge := &cliProxyBridge{lastDialErr: errors.New("subsequent transient err")}
		bridge.forwardedUpstream.Store(true)
		for _, inErr := range []error{
			ErrAuth,
			ErrRateLimit,
			&APIError{StatusCode: 502, Message: "上游网关返回 HTTP 502"},
		} {
			got := wrapCLIProxyBridgeError(bridge, inErr)
			if errors.Is(got, ErrCLIProxyFailed) || got != inErr {
				t.Fatalf("已转发字节给白名单上游时，%v 应原样放行，实际：%v", inErr, got)
			}
		}
	})

	t.Run("0字节有桥错但属无条件放行集合_保持原错", func(t *testing.T) {
		bridge := &cliProxyBridge{lastDialErr: errors.New("dial proxy hk-01 refused")}
		for _, inErr := range []error{
			context.Canceled,
			context.DeadlineExceeded,
			ErrCLIAllocationTimeout,
			ErrCLILoginRequired,
		} {
			got := wrapCLIProxyBridgeError(bridge, inErr)
			if errors.Is(got, ErrCLIProxyFailed) || !errors.Is(got, inErr) {
				t.Fatalf("无条件放行错误 %v 不得被改写为 ErrCLIProxyFailed，实际：%v", inErr, got)
			}
		}
	})

	t.Run("端到端sessionsVia_明文403拦截与502拨号失败无ProxyError关键字仍归类为ErrCLIProxyFailed", func(t *testing.T) {
		p403 := fixtureCLIProfile(t)
		writeCLIState(t, p403, "s53", "s55-m0904-http403")
		_, err403 := p403.sessionsVia(t.Context(), func(_ context.Context, _, _ string) (net.Conn, error) {
			return nil, errors.New("should not dial blocked host")
		})
		if !errors.Is(err403, ErrCLIProxyFailed) || errors.Is(err403, ErrAuth) {
			t.Fatalf("本地代理桥 403 非白名单拦截在 0 字节上游下应返回 ErrCLIProxyFailed 而非 ErrAuth，实际：%v", err403)
		}

		p502 := fixtureCLIProfile(t)
		writeCLIState(t, p502, "s53", "s55-m0904-http502")
		_, err502 := p502.sessionsVia(t.Context(), func(_ context.Context, _, _ string) (net.Conn, error) {
			return nil, errors.New("proxy sg-02 dial refused")
		})
		var apiErr *APIError
		if !errors.Is(err502, ErrCLIProxyFailed) || errors.As(err502, &apiErr) || !strings.Contains(err502.Error(), "proxy sg-02 dial refused") {
			t.Fatalf("本地代理桥 502 拨号失败在 0 字节上游下应返回 ErrCLIProxyFailed 且附脱敏桥错，实际：%v", err502)
		}
	})
}
