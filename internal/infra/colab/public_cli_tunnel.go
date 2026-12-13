package colab

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// Google Colab CLI 0.8.1 checks its Google account when a runtime token has
// less than five minutes left. The application's own REST client refreshes it.
const cliTokenRefreshMargin = 5 * time.Minute

type cliSession struct {
	Name           string    `json:"name"`
	Endpoint       string    `json:"endpoint"`
	URL            string    `json:"url"`
	Token          string    `json:"token"`
	TokenExpiresAt time.Time `json:"token_expires_at"`
}

// Only fixed upstream status messages may leave the subprocess.
type cliDiagnostic struct{ text strings.Builder }

func (d *cliDiagnostic) Write(p []byte) (int, error) {
	available := 4096 - d.text.Len()
	if available > 0 {
		d.text.Write(p[:min(available, len(p))])
	}
	return len(p), nil
}

func (d *cliDiagnostic) handshakeError() error {
	lastDetail := ""
	for _, rawLine := range strings.Split(d.text.String(), "\n") {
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
		rows, err := p.sessions(check)
		if err != nil {
			return nil, err
		}
		owned, err := cliOwner(rows, opts.CLISessionName, opts.RuntimeID)
		if err != nil || !owned {
			return nil, errCLIWrongSession
		}
	} else {
		if !opts.ProxyTokenExpiresAt.After(time.Now().Add(cliTokenRefreshMargin + timeout)) {
			return nil, ErrTunnelAuth
		}
		target, err := url.Parse(opts.ProxyURL)
		if err != nil || target.Scheme != "https" || target.Hostname() == "" || target.User != nil ||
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
	var proxyBridge *cliProxyBridge
	if p := opts.CLIProfile; p != nil {
		cmd = p.command(lifeCtx, "ssh", "--proxy-mode", "-s", opts.CLISessionName, "-i", keyFile)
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
			cleanProxy, ok := sanitizeCLIProxyURL(rawProxy)
			if !ok {
				cancel()
				_ = os.RemoveAll(dir)
				return nil, errors.New("Colab 隧道出口代理地址格式无效，请检查账号代理或系统默认代理配置")
			}
			effectiveProxy = cleanProxy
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
		if proxyBridge != nil {
			_ = proxyBridge.Close()
		}
		_ = os.RemoveAll(dir)
		return nil, errors.New("无法启动官方 Colab CLI，请检查可执行文件及服务权限")
	}
	stop := func() {
		cancel()
		_ = socket.Close()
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
		stop()
		if handshake.Err() != nil {
			return nil, handshake.Err()
		}
		return nil, diag.handshakeError()
	}
	if p := opts.CLIProfile; p != nil {
		rows, err := p.sessions(handshake)
		owned, ownerErr := cliOwner(rows, opts.CLISessionName, opts.RuntimeID)
		if err != nil || ownerErr != nil || !owned {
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
	if err := cmd.Start(); err != nil {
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
		_ = bridge.Close()
		_ = os.RemoveAll(directory)
		close(done)
	}()
	return socket, done, nil
}

// sanitizeCLIProxyURL 校验并规范化用于注入官方 CLI 子进程环境的出口代理地址，拦截控制字符与不支持的协议。
func sanitizeCLIProxyURL(raw string) (string, bool) {
	clean := strings.TrimSpace(raw)
	if clean == "" || strings.ContainsAny(clean, "\r\n\x00 ") {
		return "", false
	}
	parsed, err := url.Parse(clean)
	if err != nil || strings.TrimSpace(parsed.Host) == "" {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(parsed.Scheme)) {
	case "http", "https", "socks5", "socks5h":
		return clean, true
	default:
		return "", false
	}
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
