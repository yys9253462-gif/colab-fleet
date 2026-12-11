// 包 colab 的自有 SSH 显卡服务器直连隧道支持：复用 TunnelManager 生命周期、25 秒保活与本机端口转发。
package colab

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// SSHDirectOptions 描述直连自有 SSH 显卡服务器所需的连接与认证参数。
type SSHDirectOptions struct {
	NodeID               string
	Host                 string
	Port                 int
	User                 string
	AuthType             string // password 或 key
	Credential           string // 已解密的口令或 PEM 私钥
	HandshakeTimeout     time.Duration
	KeepAliveInterval    time.Duration
	KeepAliveTimeout     time.Duration
	KeepAliveMaxFailures int

	// allowLoopbackForTest 仅允许同包离线单测直连本机回环模拟 SSH 端口，包外与生产不可触达。
	allowLoopbackForTest bool
}

// ProbeSSHReachable 对自有 SSH 节点执行短超时一次性真实 TCP+SSH 握手与认证探活（不缓存持久隧道，用完即关）。
func (m *TunnelManager) ProbeSSHReachable(ctx context.Context, opts SSHDirectOptions) error {
	if m.allowLoopbackSSH() {
		opts.allowLoopbackForTest = true
	}
	if err := validateSSHDirectOptions(opts); err != nil {
		return err
	}
	probeCtx := ctx
	if probeCtx == nil {
		probeCtx = context.Background()
	}
	if opts.HandshakeTimeout <= 0 {
		opts.HandshakeTimeout = 3 * time.Second
	}
	tun, err := openDirectSSHTunnel(probeCtx, opts, "probe")
	if err != nil {
		return err
	}
	tun.close()
	return nil
}

// EnsureForwardSSH 为自有 SSH 显卡服务器建立或复用本地回环端口转发（127.0.0.1:<local_port> -> 127.0.0.1:<remotePort>）。
func (m *TunnelManager) EnsureForwardSSH(ctx context.Context, opts SSHDirectOptions, remotePort int) (string, error) {
	if remotePort < 1 || remotePort > 65535 {
		return "", fmt.Errorf("非法远端模型端口：%d", remotePort)
	}
	if m.allowLoopbackSSH() {
		opts.allowLoopbackForTest = true
	}
	if err := validateSSHDirectOptions(opts); err != nil {
		return "", err
	}

	unlock, err := m.acquireNodeLockContext(ctx, opts.NodeID)
	if err != nil {
		return "", err
	}
	defer unlock()

	tun, err := m.getOrOpenSSHLocked(ctx, opts, false)
	if err != nil {
		return "", err
	}

	tun.mu.Lock()
	if existing, ok := tun.forwards[remotePort]; ok && tun.isAlive() {
		tun.lastUsed = time.Now()
		localPort := existing.localPort
		tun.mu.Unlock()
		return fmt.Sprintf("http://127.0.0.1:%d", localPort), nil
	}
	tun.mu.Unlock()

	if !tun.isAlive() {
		tun, err = m.getOrOpenSSHLocked(ctx, opts, true)
		if err != nil {
			return "", err
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("绑定本机回环转发端口失败: %w", err)
	}
	localPort := ln.Addr().(*net.TCPAddr).Port

	tun.mu.Lock()
	if !tun.isAlive() {
		tun.mu.Unlock()
		_ = ln.Close()
		return "", fmt.Errorf("自有 SSH 隧道已被回收，请重试")
	}
	tun.forwards[remotePort] = &forwardEntry{listener: ln, localPort: localPort}
	tun.lastUsed = time.Now()
	tun.mu.Unlock()

	go serveLocalForward(tun, ln, remotePort)
	return fmt.Sprintf("http://127.0.0.1:%d", localPort), nil
}

// ExecCommandSSH 复用自有 SSH 显卡服务器持久连接执行单条远端命令，返回标准输出、错误输出与退出码。
func (m *TunnelManager) ExecCommandSSH(ctx context.Context, opts SSHDirectOptions, command string) (*ExecResult, error) {
	return m.ExecCommandSSHIO(ctx, opts, command, nil, nil)
}

// ExecCommandSSHIO 与 ExecCommandSSH 相同，但可把 stdin 流式送入远端命令、把 stdout 直接写到调用方（用于大文件传输，不受 16 MiB 输出缓冲限制）。
func (m *TunnelManager) ExecCommandSSHIO(ctx context.Context, opts SSHDirectOptions, command string, stdin io.Reader, stdout io.Writer) (*ExecResult, error) {
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("待执行的远端命令不能为空")
	}
	if m.allowLoopbackSSH() {
		opts.allowLoopbackForTest = true
	}
	if err := validateSSHDirectOptions(opts); err != nil {
		return nil, err
	}

	unlock, err := m.acquireNodeLockContext(ctx, opts.NodeID)
	if err != nil {
		return nil, err
	}
	tun, err := m.getOrOpenSSHLocked(ctx, opts, false)
	if err != nil {
		unlock()
		return nil, err
	}
	sess, err := tun.sshClient.NewSession()
	var chanErr *ssh.OpenChannelError
	if err != nil && errors.As(err, &chanErr) {
		// 对端只是拒绝新通道（如 MaxSessions 已满），连接本身健康；重建会打断同隧道上的其他命令与端口转发。
		unlock()
		return nil, fmt.Errorf("远端拒绝新建会话通道（可能已达并发会话上限，请稍后重试）: %w", err)
	}
	if err != nil {
		tun, err = m.getOrOpenSSHLocked(ctx, opts, true)
		if err != nil {
			unlock()
			return nil, err
		}
		sess, err = tun.sshClient.NewSession()
		if err != nil {
			unlock()
			return nil, fmt.Errorf("在自有 SSH 主机上打开会话失败: %w", err)
		}
	}
	tun.adjustActiveChannels(1)
	unlock()
	defer tun.adjustActiveChannels(-1)
	defer sess.Close()

	stdoutBuf := newLimitedOutputBuffer(maxTunnelExecOutputBytes)
	stderrBuf := newLimitedOutputBuffer(maxTunnelExecOutputBytes)
	sess.Stdout = stdoutBuf
	if stdout != nil {
		sess.Stdout = stdout
	}
	sess.Stderr = stderrBuf
	if stdin != nil {
		sess.Stdin = stdin
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = sess.Signal(ssh.SIGKILL)
			_ = sess.Close()
		case <-done:
		}
	}()

	start := time.Now()
	runErr := sess.Run(command)
	durationMS := time.Since(start).Milliseconds()

	exitCode := 0
	if runErr != nil {
		var exitErr *ssh.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitStatus()
		} else if ctx.Err() != nil {
			return &ExecResult{
				Stdout:     stdoutBuf.String(),
				Stderr:     stderrBuf.String(),
				ExitCode:   -1,
				DurationMS: durationMS,
			}, fmt.Errorf("自有 SSH 命令执行超时或已取消: %w", ctx.Err())
		} else {
			return nil, fmt.Errorf("自有 SSH 命令执行失败: %w", runErr)
		}
	}
	return &ExecResult{
		Stdout:     stdoutBuf.String(),
		Stderr:     stderrBuf.String(),
		ExitCode:   exitCode,
		DurationMS: durationMS,
	}, nil
}

func (m *TunnelManager) getOrOpenSSHLocked(ctx context.Context, opts SSHDirectOptions, forceRebuild bool) (*nodeTunnel, error) {
	port := opts.Port
	if port <= 0 {
		port = 22
	}
	authKind := strings.ToLower(strings.TrimSpace(opts.AuthType))
	if authKind == "" {
		authKind = "password"
	}
	credDigest := sha256.Sum256([]byte(strings.TrimSpace(opts.Credential)))
	key := fmt.Sprintf("ssh:%s@%s:%d|%s|%x",
		strings.TrimSpace(opts.User), strings.TrimSpace(opts.Host), port, authKind, credDigest[:8])

	m.mu.Lock()
	existing := m.tunnels[opts.NodeID]
	m.mu.Unlock()

	if existing != nil {
		if !forceRebuild && existing.targetKey == key && existing.isAlive() {
			return existing, nil
		}
		m.mu.Lock()
		if m.tunnels[opts.NodeID] == existing {
			delete(m.tunnels, opts.NodeID)
		}
		m.mu.Unlock()
		existing.close()
	}

	tun, err := openDirectSSHTunnel(ctx, opts, key)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.tunnels[opts.NodeID] = tun
	m.mu.Unlock()
	return tun, nil
}

func openDirectSSHTunnel(ctx context.Context, opts SSHDirectOptions, targetKey string) (*nodeTunnel, error) {
	authMethod, err := buildDirectSSHAuthMethod(opts.AuthType, opts.Credential)
	if err != nil {
		return nil, err
	}
	port := opts.Port
	if port <= 0 {
		port = 22
	}
	timeout := opts.HandshakeTimeout
	if timeout <= 0 {
		timeout = defaultTunnelTimeout
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, timeout)
	defer dialCancel()

	// 拨号前二次复核主机与 DNS 实解析结果，阻断云元数据、回环、未指定与链路本地地址（保留合法局域网私网段）。
	pinnedHost, hostErr := resolveAndAssertSSHHost(dialCtx, opts.Host, opts.allowLoopbackForTest)
	if hostErr != nil {
		return nil, hostErr
	}
	addr := net.JoinHostPort(pinnedHost, fmt.Sprintf("%d", port))

	rawConn, err := (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext(dialCtx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("连接自有 SSH 服务器 %s 失败: %s", net.JoinHostPort(strings.TrimSpace(opts.Host), fmt.Sprintf("%d", port)), RedactSecrets(err.Error()))
	}
	if dl, ok := dialCtx.Deadline(); ok {
		_ = rawConn.SetDeadline(dl)
	}

	// 监听外层上下文取消，握手卡死时毫秒级关闭底层连接，绝不硬卡 20 秒并霸占节点锁。
	handshakeDone := make(chan struct{})
	go func() {
		select {
		case <-dialCtx.Done():
			_ = rawConn.Close()
		case <-handshakeDone:
		}
	}()

	sshCfg := &ssh.ClientConfig{
		User:            strings.TrimSpace(opts.User),
		Auth:            []ssh.AuthMethod{authMethod},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // 用户自纳管多台云主机与容器环境动态重建密钥
		Timeout:         timeout,
	}
	sshConn, chans, reqs, err := ssh.NewClientConn(rawConn, addr, sshCfg)
	close(handshakeDone)
	if err != nil {
		_ = rawConn.Close()
		if dialCtx.Err() != nil {
			return nil, fmt.Errorf("自有 SSH 服务器 %s 握手超时或已取消: %v", net.JoinHostPort(strings.TrimSpace(opts.Host), fmt.Sprintf("%d", port)), dialCtx.Err())
		}
		return nil, fmt.Errorf("自有 SSH 服务器 %s 认证或握手失败: %s", net.JoinHostPort(strings.TrimSpace(opts.Host), fmt.Sprintf("%d", port)), RedactSecrets(err.Error()))
	}
	_ = rawConn.SetDeadline(time.Time{})
	client := ssh.NewClient(sshConn, chans, reqs)
	lifeCtx, lifeCancel := context.WithCancel(context.Background())

	tun := &nodeTunnel{
		nodeID:    opts.NodeID,
		proxyURL:  targetKey,
		targetKey: targetKey,
		ctx:       lifeCtx,
		cancel:    lifeCancel,
		sshClient: client,
		closed:    make(chan struct{}),
		forwards:  make(map[int]*forwardEntry),
		lastUsed:  time.Now(),
	}
	startTunnelWatchers(tun, opts.KeepAliveInterval, opts.KeepAliveTimeout, opts.KeepAliveMaxFailures)
	return tun, nil
}

// ValidateSSHPrivateKey 校验 PEM 私钥格式合法性，并对带密码短语的加密私钥返回清晰中文提示。
func ValidateSSHPrivateKey(rawKey string) error {
	cred := strings.TrimSpace(rawKey)
	if cred == "" {
		return errors.New("自有 SSH 私钥内容不能为空")
	}
	if _, err := ssh.ParsePrivateKey([]byte(cred)); err != nil {
		var passMissing *ssh.PassphraseMissingError
		if errors.As(err, &passMissing) {
			return errors.New("暂不支持带密码短语的加密私钥，请先解密为无口令私钥后重试")
		}
		return errors.New("SSH 私钥格式不合法，请粘贴完整的无口令 PEM 私钥内容")
	}
	return nil
}

func buildDirectSSHAuthMethod(authType, credential string) (ssh.AuthMethod, error) {
	kind := strings.ToLower(strings.TrimSpace(authType))
	cred := strings.TrimSpace(credential)
	if cred == "" {
		return nil, errors.New("自有 SSH 节点缺少认证凭据（口令或私钥）")
	}
	switch kind {
	case "key", "private_key":
		signer, err := ssh.ParsePrivateKey([]byte(cred))
		if err != nil {
			var passMissing *ssh.PassphraseMissingError
			if errors.As(err, &passMissing) {
				return nil, errors.New("暂不支持带密码短语的加密私钥，请先解密为无口令私钥后重试")
			}
			return nil, fmt.Errorf("解析自有 SSH 私钥失败，请确认粘贴了完整的无口令 PEM 私钥内容: %w", err)
		}
		return ssh.PublicKeys(signer), nil
	case "password", "":
		return ssh.Password(cred), nil
	default:
		return nil, fmt.Errorf("不支持的自有 SSH 认证方式：%s", kind)
	}
}

const sshUnsafeMetaChars = " \t\r\n\x00;|&$`'\"()<>\\*?{}#!"

var (
	sshBlockedExactHosts = map[string]struct{}{
		"localhost":                {},
		"localhost.localdomain":    {},
		"ip6-localhost":            {},
		"ip6-loopback":             {},
		"metadata":                 {},
		"metadata.google.internal": {},
		"metadata.goog":            {},
		"instance-data":            {},
		"metadata.azure.internal":  {},
		"metadata.tencentyun.com":  {},
		"fd00:ec2::254":            {},
		"169.254.169.254":          {},
		"169.254.170.2":            {},
		"100.100.100.200":          {},
	}
	sshBlockedIPPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("255.255.255.255/32"),
		netip.MustParsePrefix("100.100.100.200/32"),
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("ff00::/8"),
		netip.MustParsePrefix("fd00:ec2::254/128"),
	}
)

// ValidateSSHUserStatic 静态校验自有 SSH 登录用户名，拦截空白、控制字符与命令注入元字符。
func ValidateSSHUserStatic(user string) error {
	clean := strings.TrimSpace(user)
	if clean == "" || len(clean) > 64 {
		return errors.New("SSH 用户名不能为空且长度不能超过 64 个字符")
	}
	for _, r := range clean {
		if r < 0x20 || r == 0x7f {
			return errors.New("SSH 用户名包含非法控制字符")
		}
	}
	if strings.ContainsAny(clean, sshUnsafeMetaChars+"/@:") {
		return errors.New("SSH 用户名包含非法空白或命令注入字符")
	}
	return nil
}

// ValidateSSHHostStatic 静态校验自有 SSH 主机地址：
// 严格阻断云元数据、本机回环、未指定、链路本地、进制混淆危险地址及命令注入字符；保留 10/8、172.16/12、192.168/16 等局域网私网段供自建显卡机使用。
func ValidateSSHHostStatic(host string, allowLoopbackForTest bool) error {
	raw := strings.TrimSpace(host)
	if raw == "" || len(raw) > 255 {
		return errors.New("SSH 主机地址不能为空且长度不能超过 255 个字符")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return errors.New("SSH 主机地址包含非法控制字符")
		}
	}
	if strings.ContainsAny(raw, sshUnsafeMetaChars+"/@") {
		return errors.New("SSH 主机地址包含非法空白或命令注入字符")
	}
	clean := strings.TrimSuffix(strings.ToLower(strings.Trim(raw, "[]")), ".")
	if clean == "" {
		return errors.New("SSH 主机地址不合法")
	}
	if !allowLoopbackForTest {
		if clean == "localhost" || strings.HasSuffix(clean, ".localhost") ||
			clean == "localhost.localdomain" || clean == "ip6-localhost" || clean == "ip6-loopback" {
			return errors.New("安全拦截：禁止将自有 SSH 主机指向本机回环地址")
		}
	}
	if _, blocked := sshBlockedExactHosts[clean]; blocked {
		if !(allowLoopbackForTest && (clean == "localhost" || clean == "ip6-localhost" || clean == "ip6-loopback")) {
			return errors.New("安全拦截：禁止将自有 SSH 主机指向云元数据或本机保留地址")
		}
	}
	if addr, isIP := parseSSHObfuscatedIP(clean); isIP {
		return validateSSHAddrAllowed(addr, allowLoopbackForTest)
	}
	return nil
}

func validateSSHAddrAllowed(addr netip.Addr, allowLoopbackForTest bool) error {
	a := addr.Unmap()
	if !a.IsValid() {
		return errors.New("SSH 主机地址解析结果无效")
	}
	if a.IsLoopback() {
		if allowLoopbackForTest {
			return nil
		}
		return errors.New("安全拦截：禁止将自有 SSH 主机指向本机回环地址（127.0.0.0/8 或 ::1）")
	}
	if a.IsUnspecified() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() || a.IsInterfaceLocalMulticast() {
		return errors.New("安全拦截：禁止将自有 SSH 主机指向未指定、链路本地或组播地址")
	}
	for _, pfx := range sshBlockedIPPrefixes {
		if pfx.Contains(a) {
			return errors.New("安全拦截：禁止将自有 SSH 主机指向云元数据、链路本地或保留网段")
		}
	}
	return nil
}

func resolveAndAssertSSHHost(ctx context.Context, host string, allowLoopbackForTest bool) (string, error) {
	if err := ValidateSSHHostStatic(host, allowLoopbackForTest); err != nil {
		return "", err
	}
	clean := strings.TrimSuffix(strings.Trim(strings.TrimSpace(host), "[]"), ".")
	if addr, isIP := parseSSHObfuscatedIP(strings.ToLower(clean)); isIP {
		if err := validateSSHAddrAllowed(addr, allowLoopbackForTest); err != nil {
			return "", err
		}
		return addr.Unmap().String(), nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(lookupCtx, "ip", clean)
	if err != nil {
		return "", fmt.Errorf("解析自有 SSH 主机域名失败：%s", RedactSecrets(err.Error()))
	}
	if len(addrs) == 0 {
		return "", errors.New("自有 SSH 主机域名未解析到有效网络地址")
	}
	var chosen netip.Addr
	for _, a := range addrs {
		u := a.Unmap()
		if err := validateSSHAddrAllowed(u, allowLoopbackForTest); err != nil {
			return "", err
		}
		if !chosen.IsValid() || (u.Is4() && !chosen.Is4()) {
			chosen = u
		}
	}
	return chosen.String(), nil
}

func parseSSHObfuscatedIP(clean string) (netip.Addr, bool) {
	if idx := strings.IndexByte(clean, '%'); idx > 0 {
		clean = clean[:idx]
	}
	if addr, err := netip.ParseAddr(clean); err == nil {
		return addr.Unmap(), true
	}
	// 单整型（十进制/十六进制/八进制）混淆 IPv4
	if val, err := parseSSHIntPart(clean); err == nil && val <= 0xFFFFFFFF {
		return sshIPv4FromUint32(uint32(val)), true
	}
	// 2~4 段点分混淆 IPv4（如 127.1、0177.0.0.1、169.254.43518）
	if strings.Contains(clean, ".") {
		parts := strings.Split(clean, ".")
		if len(parts) >= 2 && len(parts) <= 4 {
			nums := make([]uint64, len(parts))
			for i, p := range parts {
				v, err := parseSSHIntPart(p)
				if err != nil {
					return netip.Addr{}, false
				}
				nums[i] = v
			}
			var combined uint32
			switch len(nums) {
			case 2:
				if nums[0] > 0xFF || nums[1] > 0xFFFFFF {
					return netip.Addr{}, false
				}
				combined = uint32(nums[0]<<24 | nums[1])
			case 3:
				if nums[0] > 0xFF || nums[1] > 0xFF || nums[2] > 0xFFFF {
					return netip.Addr{}, false
				}
				combined = uint32(nums[0]<<24 | nums[1]<<16 | nums[2])
			case 4:
				if nums[0] > 0xFF || nums[1] > 0xFF || nums[2] > 0xFF || nums[3] > 0xFF {
					return netip.Addr{}, false
				}
				combined = uint32(nums[0]<<24 | nums[1]<<16 | nums[2]<<8 | nums[3])
			}
			return sshIPv4FromUint32(combined), true
		}
	}
	return netip.Addr{}, false
}

func parseSSHIntPart(raw string) (uint64, error) {
	if raw == "" {
		return 0, errors.New("空段")
	}
	if strings.HasPrefix(raw, "0x") {
		if len(raw) == 2 {
			return 0, errors.New("空十六进制")
		}
		return strconv.ParseUint(raw[2:], 16, 64)
	}
	if len(raw) > 1 && raw[0] == '0' {
		return strconv.ParseUint(raw[1:], 8, 64)
	}
	return strconv.ParseUint(raw, 10, 64)
}

func sshIPv4FromUint32(v uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

func validateSSHDirectOptions(opts SSHDirectOptions) error {
	if strings.TrimSpace(opts.NodeID) == "" {
		return errors.New("节点标识不能为空，无法连接自有 SSH 服务器")
	}
	if err := ValidateSSHHostStatic(opts.Host, opts.allowLoopbackForTest); err != nil {
		return err
	}
	if err := ValidateSSHUserStatic(opts.User); err != nil {
		return err
	}
	if opts.Port < 0 || opts.Port > 65535 {
		return fmt.Errorf("自有 SSH 节点 %s 端口号非法：%d", opts.NodeID, opts.Port)
	}
	if strings.TrimSpace(opts.Credential) == "" {
		return fmt.Errorf("自有 SSH 节点 %s 缺少已加密的登录凭据", opts.NodeID)
	}
	if kind := strings.ToLower(strings.TrimSpace(opts.AuthType)); kind == "key" || kind == "private_key" {
		if err := ValidateSSHPrivateKey(opts.Credential); err != nil {
			return err
		}
	}
	return nil
}
