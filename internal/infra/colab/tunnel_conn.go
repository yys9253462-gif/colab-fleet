// 包 colab 实现 Colab WebSocket-SSH 隧道的底层密钥生成、连接握手与双向字节流桥接。
package colab

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

const (
	colabSSHClientAgent         = "vscode"
	defaultTunnelTimeout        = 20 * time.Second
	defaultSSHKeepAliveInterval = 25 * time.Second
	defaultSSHKeepAliveTimeout  = 8 * time.Second
	defaultSSHKeepAliveMaxFails = 2
	sshKeepAliveRequestName     = "keepalive@openssh.com"
)

var (
	// ErrTunnelAuth 表示 Colab 隧道鉴权失败（HTTP 401/403），需要刷新运行时代理令牌。
	ErrTunnelAuth = errors.New("Colab 隧道鉴权失败，需要刷新运行时代理令牌")
	// ErrTunnelTooMany 表示 Colab 运行时并发 SSH 隧道数触达上限（HTTP 429）。
	ErrTunnelTooMany = errors.New("Colab 运行时 SSH 并发隧道数达到上限（HTTP 429），请关闭多余远程连接后重试")
	// ErrTunnelUnsupported 表示当前 Colab 运行时未开放 /colab/ssh 端点（HTTP 404）。
	ErrTunnelUnsupported = errors.New("当前 Colab 运行时未开放官方 /colab/ssh 隧道（HTTP 404），请重新分配新显卡节点")
)

var (
	ephemeralKeyOnce   sync.Once
	ephemeralSSHSigner ssh.Signer
	ephemeralSSHPubKey string
	ephemeralKeyErr    error
)

func getEphemeralSSHKey() (ssh.Signer, string, error) {
	ephemeralKeyOnce.Do(func() {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			ephemeralKeyErr = fmt.Errorf("生成内存级 Ed25519 隧道密钥失败: %w", err)
			return
		}
		signer, err := ssh.NewSignerFromKey(priv)
		if err != nil {
			ephemeralKeyErr = fmt.Errorf("构造 SSH 签名器失败: %w", err)
			return
		}
		ephemeralSSHSigner = signer
		ephemeralSSHPubKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	})
	return ephemeralSSHSigner, ephemeralSSHPubKey, ephemeralKeyErr
}

// 只允许官方加密入口，离线测试可使用回环模拟服务。
func trustedRuntimeOrigin(u *url.URL) bool {
	if u == nil || u.User != nil || u.Hostname() == "" || u.Fragment != "" || u.RawQuery != "" || (u.Path != "" && u.Path != "/") {
		return false
	}
	name := strings.ToLower(u.Hostname())
	if testing.Testing() && net.ParseIP(name).IsLoopback() {
		return u.Scheme == "http" || u.Scheme == "https"
	}
	return u.Scheme == "https" && (u.Port() == "" || u.Port() == "443") && (strings.HasSuffix(name, ".colab.dev") || strings.HasSuffix(name, ".googleusercontent.com"))
}

// BuildSSHWSURL 构造 Google Colab 官方 /colab/ssh WebSocket 隧道连接地址。
func BuildSSHWSURL(proxyURL, proxyToken string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(proxyURL))
	if err != nil || !trustedRuntimeOrigin(parsed) {
		return "", errors.New("Colab 运行时代理地址无效，无法建立模型端口隧道")
	}
	wsScheme := "ws"
	if strings.EqualFold(parsed.Scheme, "https") || strings.EqualFold(parsed.Scheme, "wss") {
		wsScheme = "wss"
	}
	safeToken := url.QueryEscape(strings.TrimSpace(proxyToken))
	return fmt.Sprintf(
		"%s://%s/colab/ssh?colab-runtime-proxy-token=%s&colab-client-agent=%s&colab-client-agent=ssh-mode-proxy",
		wsScheme,
		parsed.Host,
		safeToken,
		colabSSHClientAgent,
	), nil
}

// RedactWSTarget 返回不含任何查询令牌的脱敏隧道目标，专供日志与报错展示。
func RedactWSTarget(proxyURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(proxyURL))
	if err != nil || strings.TrimSpace(parsed.Host) == "" {
		return "<unknown-colab-runtime>"
	}
	wsScheme := "ws"
	if strings.EqualFold(parsed.Scheme, "https") || strings.EqualFold(parsed.Scheme, "wss") {
		wsScheme = "wss"
	}
	return fmt.Sprintf("%s://%s/colab/ssh", wsScheme, parsed.Host)
}

// watchSSHHandshake 在建连与复用之间移交连接所有权。取消已触发时绝不复用，
// 成功摘除监护后，拨号上下文的延迟取消不再影响长期连接。
func watchSSHHandshake(ctx context.Context, interrupt func()) func() error {
	stop := context.AfterFunc(ctx, interrupt)
	return func() error {
		if !stop() {
			if err := ctx.Err(); err != nil {
				return err
			}
			return context.Canceled
		}
		return ctx.Err()
	}
}

func openNodeTunnel(ctx context.Context, opts TunnelConnectOptions) (*nodeTunnel, error) {
	if opts.CLIProfile != nil || opts.PublicV1Beta {
		return openPublicCLITunnel(ctx, opts)
	}
	signer, pubKey, err := getEphemeralSSHKey()
	if err != nil {
		return nil, err
	}
	wsURL, err := BuildSSHWSURL(opts.ProxyURL, opts.ProxyToken)
	if err != nil {
		return nil, err
	}
	safeTarget := RedactWSTarget(opts.ProxyURL)

	timeout := opts.HandshakeTimeout
	if timeout <= 0 {
		timeout = defaultTunnelTimeout
	}
	hc := opts.HTTPClient
	ownedHTTPClient := false
	if hc == nil {
		outboundProxy := opts.OutboundProxyURL
		if opts.DialContext != nil {
			// 自定义拨号器（如区域代理池）生效时屏蔽静态代理地址，杜绝双代理叠加。
			outboundProxy = ""
		}
		hc, err = BuildHTTPClient(opts.DialContext, outboundProxy, timeout)
		if err != nil {
			return nil, err
		}
		ownedHTTPClient = true
	}

	dialCtx, dialCancel := context.WithTimeout(ctx, timeout)
	defer dialCancel()

	wsConn, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient: hc,
		HTTPHeader: http.Header{
			"X-Colab-Ssh-Pubkey":   []string{pubKey},
			HeaderColabClientAgent: []string{colabSSHClientAgent},
		},
	})
	if err != nil {
		if ownedHTTPClient {
			hc.CloseIdleConnections()
		}
		if resp != nil {
			switch resp.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden:
				return nil, fmt.Errorf("%w（HTTP %d，目标 %s）", ErrTunnelAuth, resp.StatusCode, safeTarget)
			case http.StatusTooManyRequests:
				return nil, fmt.Errorf("%w（目标 %s）", ErrTunnelTooMany, safeTarget)
			case http.StatusNotFound:
				return nil, fmt.Errorf("%w（目标 %s）", ErrTunnelUnsupported, safeTarget)
			}
		}
		return nil, wrapTunnelContextErr(dialCtx, fmt.Sprintf("连接 Colab 官方隧道 %s 超时或已取消", safeTarget), fmt.Sprintf("连接 Colab 官方隧道 %s 失败", safeTarget), err)
	}
	// 将 WebSocket 单帧大小上限设为 64 MiB，既兼容大模型输出与文件流，又防止恶意超大帧触发内存溢出。
	wsConn.SetReadLimit(64 << 20)

	// 隧道生命周期绑定独立背景上下文，避免单次调用 ctx 结束时误杀复用隧道。
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	netConn := websocket.NetConn(lifeCtx, wsConn, websocket.MessageBinary)

	sshUser := strings.TrimSpace(opts.SSHUser)
	if sshUser == "" {
		sshUser = "root"
	}
	sshCfg := &ssh.ClientConfig{
		User:            sshUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // Colab 临时运行时每次重建均动态生成主机密钥
		Timeout:         timeout,
	}

	// ssh.ClientConfig.Timeout 只作用于 ssh.Dial 的 TCP 拨号，对 NewClientConn 无效；运行时 sshd 卡住时握手会永久阻塞并占住节点锁。
	if dl, ok := dialCtx.Deadline(); ok {
		_ = netConn.SetDeadline(dl)
	}
	stopWatch := watchSSHHandshake(dialCtx, func() { _ = netConn.SetDeadline(time.Now()) })
	sshConn, chans, reqs, err := ssh.NewClientConn(netConn, "colab-runtime", sshCfg)
	if watchErr := stopWatch(); watchErr != nil && err == nil {
		lifeCancel()
		_ = sshConn.Close()
		err = watchErr
	}
	if err == nil {
		_ = netConn.SetDeadline(time.Time{})
	}
	if err != nil {
		lifeCancel()
		_ = wsConn.Close(websocket.StatusInternalError, "ssh handshake failed")
		if ownedHTTPClient {
			hc.CloseIdleConnections()
		}
		return nil, wrapTunnelContextErr(dialCtx, fmt.Sprintf("Colab 官方 SSH 隧道握手超时或已取消（%s）", safeTarget), fmt.Sprintf("Colab 官方 SSH 隧道握手失败（%s）", safeTarget), err)
	}
	client := ssh.NewClient(sshConn, chans, reqs)

	tun := &nodeTunnel{
		nodeID:    opts.NodeID,
		proxyURL:  strings.TrimRight(strings.TrimSpace(opts.ProxyURL), "/"),
		targetKey: tunnelTargetKey(opts),
		ctx:       lifeCtx,
		cancel:    lifeCancel,
		wsConn:    wsConn,
		sshClient: client,
		closed:    make(chan struct{}),
		forwards:  make(map[int]*forwardEntry),
		lastUsed:  time.Now(),
	}
	startTunnelWatchers(tun, opts.KeepAliveInterval, opts.KeepAliveTimeout, opts.KeepAliveMaxFailures)
	return tun, nil
}

// startTunnelWatchers 启动底层连接退出监听与 25 秒 SSH Keepalive 心跳协程（连续 2 次超时或失败主动关闭死链，退出零协程泄漏）。
func startTunnelWatchers(tun *nodeTunnel, interval, reqTimeout time.Duration, maxFails int) {
	if interval <= 0 {
		interval = defaultSSHKeepAliveInterval
	}
	if reqTimeout <= 0 {
		reqTimeout = defaultSSHKeepAliveTimeout
	}
	if reqTimeout > interval {
		reqTimeout = interval
	}
	if maxFails <= 0 {
		maxFails = defaultSSHKeepAliveMaxFails
	}

	go func() {
		_ = tun.sshClient.Wait()
		tun.close()
	}()

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		consecutiveFails := 0
		for {
			select {
			case <-tun.ctx.Done():
				return
			case <-tun.closed:
				return
			case <-ticker.C:
				if !tun.isAlive() {
					return
				}
				if sendSSHKeepAliveOnce(tun, reqTimeout) {
					consecutiveFails = 0
					continue
				}
				consecutiveFails++
				if consecutiveFails >= maxFails {
					// 连续多次保活失败/超时说明隧道已成半开死链，主动彻底关闭触发上层重建。
					tun.close()
					return
				}
			}
		}
	}()
}

// sendSSHKeepAliveOnce 发送一次带硬超时的标准 OpenSSH 保活探针，防止半开死连接永久阻塞心跳协程。
func sendSSHKeepAliveOnce(tun *nodeTunnel, timeout time.Duration) bool {
	if tun == nil || !tun.isAlive() {
		return false
	}
	errCh := make(chan error, 1)
	go func() {
		_, _, err := tun.sshClient.SendRequest(sshKeepAliveRequestName, true, nil)
		errCh <- err
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-errCh:
		return err == nil
	case <-timer.C:
		return false
	case <-tun.ctx.Done():
		return false
	case <-tun.closed:
		return false
	}
}

const defaultLocalForwardDialTimeout = 10 * time.Second

// tunnelBridgeHalfCloseGrace 控制双向字节流桥接中单端半关闭后对另一端的收尾宽限，防止忽略半关闭导致 2 协程永久泄漏。
var tunnelBridgeHalfCloseGrace = 2 * time.Second

func dialSSHWithTimeout(tun *nodeTunnel, remoteAddr string, timeout time.Duration) (net.Conn, bool, error) {
	if timeout <= 0 {
		timeout = defaultLocalForwardDialTimeout
	}
	type dialRes struct {
		conn net.Conn
		err  error
	}
	ch := make(chan dialRes, 1)
	go func() {
		c, err := tun.sshClient.Dial("tcp", remoteAddr)
		ch <- dialRes{conn: c, err: err}
	}()
	reapLate := func() {
		go func() {
			if res := <-ch; res.conn != nil {
				_ = res.conn.Close()
			}
		}()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.conn, false, res.err
	case <-timer.C:
		reapLate()
		return nil, true, errors.New("经由 SSH 隧道拨号远端端口超时")
	case <-tun.closed:
		reapLate()
		return nil, false, errors.New("SSH 隧道已关闭")
	case <-tun.ctx.Done():
		reapLate()
		return nil, false, tun.ctx.Err()
	}
}

func serveLocalForward(tun *nodeTunnel, ln net.Listener, remotePort int) {
	remoteAddr := fmt.Sprintf("127.0.0.1:%d", remotePort)
	for {
		localConn, err := ln.Accept()
		if err != nil {
			return
		}
		go func(lc net.Conn) {
			defer lc.Close()
			if !tun.isAlive() {
				return
			}
			tun.adjustActiveChannels(1)
			defer tun.adjustActiveChannels(-1)

			remoteConn, timedOut, dialErr := dialSSHWithTimeout(tun, remoteAddr, defaultLocalForwardDialTimeout)
			if dialErr != nil {
				// 若因超时或底层运输层断链失败（而非远端模型端口拒绝 ConnectionFailed），立即关闭旧隧道触发下一次请求秒级重建。
				var openChErr *ssh.OpenChannelError
				if timedOut || !errors.As(dialErr, &openChErr) {
					tun.close()
				}
				return
			}
			defer remoteConn.Close()
			bridgeDuplexWithDone(lc, remoteConn, tun.closed)
		}(localConn)
	}
}

func bridgeDuplex(a, b net.Conn) {
	bridgeDuplexWithDone(a, b, nil)
}

func bridgeDuplexWithDone(a, b net.Conn, doneCh <-chan struct{}) {
	finished := make(chan struct{})
	if doneCh != nil {
		go func() {
			select {
			case <-doneCh:
				now := time.Now()
				_ = a.SetDeadline(now)
				_ = b.SetDeadline(now)
				_ = a.Close()
				_ = b.Close()
			case <-finished:
			}
		}()
	}
	firstDone := make(chan net.Conn, 2)
	copySide := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		firstDone <- dst
	}
	go copySide(a, b)
	go copySide(b, a)

	// 任意一侧读到 EOF 触发半关闭后，既尝试施加读截止也启动真实定时器兜底：
	// *ssh.chanConn 不支持 SetReadDeadline，必须由定时器到期双向关停并限期收口，避免协程与通道永久泄漏。
	otherSrc := <-firstDone
	grace := tunnelBridgeHalfCloseGrace
	if grace <= 0 {
		grace = 2 * time.Second
	}
	_ = otherSrc.SetReadDeadline(time.Now().Add(grace))
	graceTimer := time.NewTimer(grace)
	select {
	case <-firstDone:
		graceTimer.Stop()
	case <-graceTimer.C:
		now := time.Now()
		_ = a.SetDeadline(now)
		_ = b.SetDeadline(now)
		_ = a.Close()
		_ = b.Close()
		reapTimer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-firstDone:
			reapTimer.Stop()
		case <-reapTimer.C:
		}
	}
	close(finished)
}

// wrapTunnelContextErr 在拨号与握手报错时优先保留上下文取消/超时哨兵错误链，其余网络错误继续脱敏输出。
func wrapTunnelContextErr(ctx context.Context, ctxPrefix, failPrefix string, err error) error {
	if ctx != nil {
		if cause := ctx.Err(); cause != nil {
			return fmt.Errorf("%s: %w", ctxPrefix, cause)
		}
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: %w", ctxPrefix, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return fmt.Errorf("%s: %w", ctxPrefix, context.DeadlineExceeded)
	}
	return fmt.Errorf("%s: %s", failPrefix, RedactSecrets(err.Error()))
}

func validateTunnelOptions(opts TunnelConnectOptions) error {
	if strings.TrimSpace(opts.NodeID) == "" {
		return errors.New("节点标识不能为空，无法建立 Colab 隧道")
	}
	if opts.CLIProfile != nil {
		if !cliName.MatchString(opts.CLISessionName) || opts.RuntimeID == "" {
			return errCLIWrongSession
		}
		return nil
	}
	if strings.TrimSpace(opts.ProxyURL) == "" || strings.TrimSpace(opts.ProxyToken) == "" {
		return fmt.Errorf("节点 %s 缺少 Colab 运行时代理地址或访问令牌，无法建立隧道", opts.NodeID)
	}
	return nil
}
