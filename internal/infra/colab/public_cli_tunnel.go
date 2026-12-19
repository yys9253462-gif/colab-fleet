package colab

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	// Google Colab CLI 0.8.1 checks its Google account when a runtime token has
	// less than five minutes left. The application's own REST client refreshes it.
	cliTokenRefreshMargin = 5 * time.Minute
	// PublicCLITokenRefreshMargin 声明公开接口运行时代理令牌推荐提前主动刷新阈值（6 分钟），
	// 为官方 CLI 5 分钟续期阈值与单次隧道握手预留安全缓冲。
	PublicCLITokenRefreshMargin = 6 * time.Minute
	// maxPublicCLIHandshakeReserve 限制计入令牌过期校验的握手预留上限，避免超大超时与 6 分钟提前刷新窗口冲突。
	maxPublicCLIHandshakeReserve = 55 * time.Second
)

// NeedsPublicCLITokenRefresh 判断公开接口运行时代理令牌是否缺失、已过期或已落入 6 分钟提前刷新边界。
func NeedsPublicCLITokenRefresh(expiresAt, now time.Time) bool {
	if expiresAt.IsZero() {
		return true
	}
	if now.IsZero() {
		now = time.Now()
	}
	return !expiresAt.After(now.Add(PublicCLITokenRefreshMargin))
}

type cliSession struct {
	Name           string    `json:"name"`
	Endpoint       string    `json:"endpoint"`
	URL            string    `json:"url"`
	Token          string    `json:"token"`
	TokenExpiresAt time.Time `json:"token_expires_at"`
}

// cliDiagnostic 并发安全地保留子进程标准错误的末尾 4096 字节，防止前置海量警告裁掉末尾关键的 HTTP 401/403/404/429 诊断行。
type cliDiagnostic struct {
	mu  sync.Mutex
	buf []byte
}

func (d *cliDiagnostic) Write(p []byte) (int, error) {
	const maxKeep = 4096
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(p) >= maxKeep {
		d.buf = append(d.buf[:0], p[len(p)-maxKeep:]...)
		return len(p), nil
	}
	if overflow := len(d.buf) + len(p) - maxKeep; overflow > 0 {
		copy(d.buf, d.buf[overflow:])
		d.buf = d.buf[:len(d.buf)-overflow]
	}
	d.buf = append(d.buf, p...)
	return len(p), nil
}

func (d *cliDiagnostic) handshakeError() error {
	d.mu.Lock()
	snapshot := string(d.buf)
	d.mu.Unlock()
	lastDetail := ""
	for _, rawLine := range strings.Split(snapshot, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		lastDetail = line
		switch {
		case strings.HasPrefix(line, "[colab] Authentication failed (HTTP 401)"), strings.HasPrefix(line, "[colab] Forbidden (HTTP 403)"):
			return ErrTunnelAuth
		case strings.HasPrefix(line, "[colab] Endpoint not found (HTTP 404)"):
			return ErrTunnelUnsupported
		case strings.HasPrefix(line, "[colab] SSH session limit reached (HTTP 429)"), strings.HasPrefix(line, "[colab] Already-active SSH session (HTTP 429)"):
			return ErrTunnelTooMany
		}
	}
	if lastDetail != "" {
		safe := strings.TrimSpace(RedactSecrets(lastDetail))
		runes := []rune(safe)
		if len(runes) > 160 {
			safe = string(runes[:160]) + "…"
		}
		if safe != "" {
			return errors.New("官方 Colab CLI 未能连接所选运行时的 SSH 服务（" + safe + "）")
		}
	}
	return errors.New("官方 Colab CLI 未能连接所选运行时的 SSH 服务")
}

// beforePublicCLITunnelCommand 仅供包内单测注入并发时序，生产路径恒为 nil。
var beforePublicCLITunnelCommand func()

func openPublicCLITunnel(ctx context.Context, opts TunnelConnectOptions) (*nodeTunnel, error) {
	timeout := opts.HandshakeTimeout
	if timeout <= 0 {
		if opts.CLIProfile != nil {
			timeout = 30 * time.Second
		} else {
			timeout = defaultTunnelTimeout
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var bin string
	var err error
	if p := opts.CLIProfile; p != nil {
		if p.UsesWebADC() {
			return nil, errCLIWebCommand
		}
		// ssh --proxy-mode can create an absent name. Keep competing profile
		// operations out until this bridge is attached to the observed assignment.
		check, done := context.WithTimeout(ctx, timeout)
		defer done()
		unlock, err := p.lock(check)
		if err != nil {
			return nil, err
		}
		defer unlock()
		rows, err := p.sessionsVia(check, opts.DialContext)
		if err != nil {
			return nil, err
		}
		owned, err := cliOwner(rows, opts.CLISessionName, opts.RuntimeID)
		if err != nil || !owned {
			return nil, errCLIWrongSession
		}
	} else {
		if err := validatePublicCLITokenExpiry(opts.ProxyTokenExpiresAt, timeout, time.Now()); err != nil {
			return nil, err
		}
		target, err := url.Parse(opts.ProxyURL)
		if err != nil || target.Scheme != "https" || !trustedRuntimeOrigin(target) ||
			!publicResourceSegment.MatchString(opts.RuntimeID) || strings.TrimSpace(opts.ProxyToken) == "" {
			return nil, errors.New("所选 Colab REST 运行时的连接信息无效")
		}
		bin = strings.TrimSpace(os.Getenv("COLAB_NEXUS_CLI_BIN"))
		if bin == "" {
			bin, err = exec.LookPath("colab")
		}
		if err != nil || !filepath.IsAbs(bin) {
			return nil, errors.New("请安装官方 Colab CLI，并将 COLAB_NEXUS_CLI_BIN 设为可执行文件绝对路径")
		}
	}
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "colab-runtime-")
	if err != nil {
		return nil, err
	}
	configFile := filepath.Join(dir, "sessions.json")
	keyFile := filepath.Join(dir, "runtime.pub")
	const name = "nexus"
	if opts.CLIProfile == nil {
		session := cliSession{name, opts.RuntimeID, opts.ProxyURL, opts.ProxyToken, opts.ProxyTokenExpiresAt.UTC()}
		var data []byte
		data, err = json.Marshal(map[string]cliSession{name: session})
		if err == nil {
			err = os.WriteFile(configFile, data, 0600)
		}
	}
	if err == nil {
		err = os.WriteFile(keyFile, ssh.MarshalAuthorizedKey(signer.PublicKey()), 0600)
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	// --config selects one existing runtime session. The private directory
	// contains only its REST connectionInfo and the per-connection public key.
	lifeCtx, cancel := context.WithCancel(context.Background())
	var cmd *exec.Cmd
	var cliCmd *cliCommand
	var proxyBridge *cliProxyBridge
	if p := opts.CLIProfile; p != nil {
		var extraEnv []string
		if opts.DialContext != nil {
			bridge, bErr := startCLIProxyBridge(opts.DialContext)
			if bErr != nil {
				cancel()
				_ = os.RemoveAll(dir)
				return nil, bErr
			}
			proxyBridge = bridge
			extraEnv = buildCLIProxyOverrideEnv(bridge.ProxyURL())
		} else if dp, configErr := p.defaultProxyConfig(); configErr != nil {
			cancel()
			_ = os.RemoveAll(dir)
			return nil, configErr
		} else if dp != "" {
			effectiveProxy, bridge, pErr := prepareCLIOutboundProxy(ctx, dp)
			if pErr != nil {
				cancel()
				_ = os.RemoveAll(dir)
				return nil, pErr
			}
			proxyBridge = bridge
			if effectiveProxy != "" {
				extraEnv = buildCLIProxyOverrideEnv(effectiveProxy)
			}
		}
		if beforePublicCLITunnelCommand != nil {
			beforePublicCLITunnelCommand()
		}
		cliCmd = p.commandWithEnv(lifeCtx, extraEnv, "ssh", "--proxy-mode", "-s", opts.CLISessionName, "-i", keyFile)
		if cliCmd.Err != nil {
			cmdErr := cliCmd.Err
			cancel()
			cliCmd.closeBridge()
			if proxyBridge != nil {
				_ = proxyBridge.Close()
			}
			_ = os.RemoveAll(dir)
			return nil, cmdErr
		}
		cmd = cliCmd.Cmd
	} else {
		effectiveProxy := ""
		if opts.DialContext != nil {
			bridge, bErr := startCLIProxyBridge(opts.DialContext)
			if bErr != nil {
				cancel()
				_ = os.RemoveAll(dir)
				return nil, bErr
			}
			proxyBridge = bridge
			effectiveProxy = bridge.ProxyURL()
		} else if rawProxy := strings.TrimSpace(opts.OutboundProxyURL); rawProxy != "" {
			resolvedProxy, bridge, pErr := prepareCLIOutboundProxy(ctx, rawProxy)
			if pErr != nil {
				cancel()
				_ = os.RemoveAll(dir)
				return nil, pErr
			}
			proxyBridge = bridge
			effectiveProxy = resolvedProxy
		}
		cmd = exec.CommandContext(lifeCtx, bin, "--config", configFile, "ssh", "--proxy-mode", "-s", name, "-i", keyFile)
		// 与 profile 路径一致：主进程崩溃时随之退出，且关闭时不因孙进程继承 stdout 而卡死在 Wait。
		bindCLIToParent(cmd)
		cmd.WaitDelay = time.Second
		cmd.Dir = dir
		cmd.Env = buildPublicCLITunnelEnv(dir, effectiveProxy)
	}
	diag := &cliDiagnostic{}
	cmd.Stderr = diag
	socket, done, err := startCLIProxy(cmd, dir)
	if err != nil {
		cancel()
		if cliCmd != nil {
			cliCmd.closeBridge()
		}
		if proxyBridge != nil {
			_ = proxyBridge.Close()
		}
		_ = os.RemoveAll(dir)
		return nil, errors.New("无法启动官方 Colab CLI，请检查可执行文件及服务权限")
	}
	stop := func() {
		cancel()
		_ = socket.Close()
		if cliCmd != nil {
			cliCmd.closeBridge()
		}
		if proxyBridge != nil {
			_ = proxyBridge.Close()
		}
		<-done
	}
	handshake, endHandshake := context.WithTimeout(ctx, timeout)
	defer endHandshake()
	stopOnCancel := context.AfterFunc(handshake, func() { _ = socket.Close() })
	user := strings.TrimSpace(opts.SSHUser)
	if user == "" {
		user = "root"
	}
	// The official CLI verifies TLS for the REST-issued endpoint. Its temporary
	// SSH host key changes between runtime instances.
	conn, channels, requests, err := ssh.NewClientConn(socket, "colab-runtime", &ssh.ClientConfig{
		User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if !stopOnCancel() || err != nil {
		if conn != nil {
			_ = conn.Close()
		}
		stop()
		if handshake.Err() != nil {
			return nil, handshake.Err()
		}
		return nil, diag.handshakeError()
	}
	if p := opts.CLIProfile; p != nil {
		// 握手后的二次归属复查须使用受外层 ctx 约束的独立有界子上下文，避免被已耗尽预算的握手上下文饿死；
		// 仅在清单查询成功且真实归属失配时返回会话不匹配，超时/取消/鉴权/限流/代理故障必须原样透传。
		verifyCtx, endVerify := context.WithTimeout(ctx, timeout)
		defer endVerify()
		rows, err := p.sessionsVia(verifyCtx, opts.DialContext)
		if err != nil {
			_ = conn.Close()
			stop()
			return nil, err
		}
		owned, ownerErr := cliOwner(rows, opts.CLISessionName, opts.RuntimeID)
		if ownerErr != nil || !owned {
			_ = conn.Close()
			stop()
			return nil, errCLIWrongSession
		}
	}
	// The established bridge no longer needs either file. Its remaining log
	// and locks stay in the private directory until the CLI exits.
	_ = os.Remove(configFile)
	_ = os.Remove(keyFile)
	tun := &nodeTunnel{
		nodeID: opts.NodeID, targetKey: tunnelTargetKey(opts), ctx: lifeCtx, cancel: stop,
		sshClient: ssh.NewClient(conn, channels, requests), closed: make(chan struct{}),
		forwards: make(map[int]*forwardEntry), lastUsed: time.Now(),
	}
	startTunnelWatchers(tun, opts.KeepAliveInterval, opts.KeepAliveTimeout, opts.KeepAliveMaxFailures)
	return tun, nil
}

func startCLIProxy(cmd *exec.Cmd, directory string) (net.Conn, <-chan struct{}, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	// 由 os/exec 管理输出复制，进程退出后 WaitDelay 可收口继承 stdout 的孙进程。
	socket, bridge := net.Pipe()
	cmd.Stdout = bridge
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = time.Second
	}
	cleanupTree, err := startCLICmd(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = socket.Close()
		_ = bridge.Close()
		return nil, nil, err
	}
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(stdin, bridge)
		_ = stdin.Close()
	}()
	go func() {
		_ = cmd.Wait()
		cleanupTree()
		_ = bridge.Close()
		_ = os.RemoveAll(directory)
		close(done)
	}()
	return socket, done, nil
}

// validatePublicCLITokenExpiry 核验公开接口运行时代理令牌过期时间：
// 对零值、已过期或已落入 5 分钟官方 CLI 刷新阈值与握手预留边界内返回包装 ErrTunnelAuth 的清晰中文错误。
func validatePublicCLITokenExpiry(expiresAt time.Time, timeout time.Duration, now time.Time) error {
	if expiresAt.IsZero() {
		return fmt.Errorf("%w：缺少公开接口运行时代理令牌过期时间（ProxyTokenExpiresAt 为零值），请先刷新运行时代理令牌", ErrTunnelAuth)
	}
	if now.IsZero() {
		now = time.Now()
	}
	reserve := timeout
	if reserve < 0 {
		reserve = 0
	}
	if reserve > maxPublicCLIHandshakeReserve {
		reserve = maxPublicCLIHandshakeReserve
	}
	requiredMargin := cliTokenRefreshMargin + reserve
	if !expiresAt.After(now.Add(requiredMargin)) {
		remaining := expiresAt.Sub(now)
		if remaining <= 0 {
			return fmt.Errorf("%w：公开接口运行时代理令牌已过期，请刷新令牌后重试", ErrTunnelAuth)
		}
		if remaining < time.Second {
			return fmt.Errorf("%w：公开接口运行时代理令牌即将过期（剩余不足 1 秒，低于 5 分钟安全余量与握手预留），请先触发 6 分钟提前刷新", ErrTunnelAuth)
		}
		return fmt.Errorf("%w：公开接口运行时代理令牌即将进入刷新边界（剩余 %d 秒，低于 5 分钟安全余量与握手预留），请先触发 6 分钟提前刷新", ErrTunnelAuth, int(remaining.Seconds()))
	}
	return nil
}

// buildCLIProxyOverrideEnv 生成单次覆盖 CLI 子进程出口代理的全套大小写环境变量与回环白名单。
func buildCLIProxyOverrideEnv(proxyURL string) []string {
	clean := strings.TrimSpace(proxyURL)
	if clean == "" {
		return nil
	}
	return []string{
		"HTTP_PROXY=" + clean,
		"HTTPS_PROXY=" + clean,
		"ALL_PROXY=" + clean,
		"http_proxy=" + clean,
		"https_proxy=" + clean,
		"all_proxy=" + clean,
		"NO_PROXY=localhost,127.0.0.1,::1",
		"no_proxy=localhost,127.0.0.1,::1",
	}
}

// prepareCLIOutboundProxy 校验供外部 CLI 子进程使用的出口代理：
// 1）IP 字面量（含混淆 IP 规范化）经云元数据/链路本地拦截后无 DNS 重绑定风险，可直接透传；
// 2）外部域名代理先执行解析后 IP 安全核验，再拉起本地临时回环代理桥由宿主锁址转发，彻底杜绝子进程二次解析绕过。
func prepareCLIOutboundProxy(ctx context.Context, rawProxy string) (string, *cliProxyBridge, error) {
	parsed, cleanProxy, isLiteralIP, err := parseAndValidateOutboundProxyURL(rawProxy)
	if err != nil {
		if errors.Is(err, ErrProxyAddressBlocked) {
			return "", nil, err
		}
		return "", nil, fmt.Errorf("Colab 隧道出口代理地址格式无效，请检查账号代理或系统默认代理配置：%w", err)
	}
	if isLiteralIP {
		return cleanProxy, nil, nil
	}
	if _, err := resolveAndPinSafeProxyAddrs(ctx, parsed.Hostname()); err != nil {
		return "", nil, err
	}
	upstreamDial, err := newPinnedUpstreamProxyDialer(parsed)
	if err != nil {
		return "", nil, err
	}
	bridge, err := startCLIProxyBridge(upstreamDial)
	if err != nil {
		return "", nil, err
	}
	return bridge.ProxyURL(), bridge, nil
}

// sanitizeCLIProxyURL 校验并规范化用于注入官方 CLI 子进程环境的出口代理地址，拦截控制字符、空主机名、非法协议与云元数据地址。
func sanitizeCLIProxyURL(raw string) (string, bool) {
	_, clean, _, err := parseAndValidateOutboundProxyURL(raw)
	if err != nil {
		return "", false
	}
	return clean, true
}

// buildPublicCLITunnelEnv 为公开接口模式下的官方 CLI 隧道子进程构造隔离环境变量白名单：
// 显式指定出口代理时强制注入大小写代理变量与回环直连白名单，未指定时继承宿主机代理变量。
func buildPublicCLITunnelEnv(dir, effectiveProxy string) []string {
	env := []string{
		"HOME=" + dir, "USERPROFILE=" + dir, "APPDATA=" + dir, "LOCALAPPDATA=" + dir,
		"XDG_CONFIG_HOME=" + dir, "XDG_DATA_HOME=" + dir, "XDG_CACHE_HOME=" + dir,
		"TMPDIR=" + dir, "TMP=" + dir, "TEMP=" + dir,
		"COLAB_CLI_NO_BROWSER=1", "PYTHON_KEYRING_BACKEND=keyring.backends.null.Keyring", "PYTHONUTF8=1", "PYTHONNOUSERSITE=1", "PYTHONSAFEPATH=1",
	}
	for _, name := range []string{"PATH", "SYSTEMROOT", "WINDIR", "SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE", "WEBSOCKET_CLIENT_CA_BUNDLE"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	if clean := strings.TrimSpace(effectiveProxy); clean != "" {
		env = append(env,
			"HTTP_PROXY="+clean,
			"HTTPS_PROXY="+clean,
			"ALL_PROXY="+clean,
			"http_proxy="+clean,
			"https_proxy="+clean,
			"all_proxy="+clean,
			"NO_PROXY=localhost,127.0.0.1,::1",
			"no_proxy=localhost,127.0.0.1,::1",
		)
	} else {
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy"} {
			if value, ok := os.LookupEnv(name); ok && strings.TrimSpace(value) != "" {
				env = append(env, name+"="+value)
			}
		}
	}
	return env
}
