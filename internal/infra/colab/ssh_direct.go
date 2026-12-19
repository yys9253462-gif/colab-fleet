// 包 colab 的自有 SSH 显卡服务器直连隧道支持：复用 TunnelManager 生命周期、25 秒保活与本机端口转发。
package colab

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
	"io"
	"net"
	"net/netip"
	"slices"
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
	verifyHost           SSHHostVerifier
	preferredKeyAlgo     func(context.Context, string) string
	// HostKeyAlgorithms 可选：显式覆盖本次 SSH 握手允许的主机密钥算法顺序；留空时使用稳定默认顺序并置顶已钉扎算法。
	HostKeyAlgorithms []string
}

type (
	sshHostKeyTypeCtxKey  struct{}
	sshLegacyTargetCtxKey struct{}
)

const (
	// maxDirectSSHDialAddrs 限制自有 SSH 域名单次握手最多尝试的解析地址数（IPv4 优先并保留 IPv6 席位），防多 IP 域名切碎预算。
	maxDirectSSHDialAddrs = 5
	// minDirectSSHAttemptBudget 为自有 SSH 多地址回退时单次 TCP 拨号的保底超时下限。
	minDirectSSHAttemptBudget = 1500 * time.Millisecond
	// maxDirectSSHAttemptBudget 为自有 SSH 多地址回退时单次 TCP 拨号的上限，防首黑洞地址吞尽总预算。
	maxDirectSSHAttemptBudget = 5 * time.Second
)

// WithSSHHostKeyType 将当前 SSH 握手协商得到的服务端公钥算法类型写入上下文，供上层指纹校验器持久化。
func WithSSHHostKeyType(ctx context.Context, keyType string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	clean := strings.TrimSpace(keyType)
	if clean == "" {
		return ctx
	}
	return context.WithValue(ctx, sshHostKeyTypeCtxKey{}, clean)
}

// SSHHostKeyTypeFromContext 从上下文读取当前 SSH 握手协商得到的服务端公钥算法类型（未设置时返回空串）。
func SSHHostKeyTypeFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(sshHostKeyTypeCtxKey{}).(string)
	return strings.TrimSpace(v)
}

// LegacySSHHostTarget 返回旧版未剥离 IPv6 方括号或未规范化 IP 时落库的原始 host:port 目标键；
// 若与 NormalizeSSHHostTarget 规范化结果相同或输入非法则返回空串，供上层兼容旧键查表与平滑迁移。
func LegacySSHHostTarget(host string, port int) string {
	if port <= 0 {
		port = 22
	}
	if port > 65535 {
		return ""
	}
	canonical, err := NormalizeSSHHostTarget(host, port)
	if err != nil {
		return ""
	}
	rawHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if rawHost == "" {
		return ""
	}
	legacy := net.JoinHostPort(rawHost, strconv.Itoa(port))
	if legacy == canonical {
		return ""
	}
	return legacy
}

// WithSSHLegacyHostTarget 将历史未规范化 SSH 目标键写入上下文，供上层 VerifyHost 与 PreferredHostKeyAlgorithm 兼容旧键查表。
func WithSSHLegacyHostTarget(ctx context.Context, legacyTarget string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	clean := strings.TrimSpace(legacyTarget)
	if clean == "" {
		return ctx
	}
	return context.WithValue(ctx, sshLegacyTargetCtxKey{}, clean)
}

// SSHLegacyHostTargetFromContext 从上下文读取历史未规范化 SSH 目标键（若无差异或未注入则返回空串）。
func SSHLegacyHostTargetFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(sshLegacyTargetCtxKey{}).(string)
	return strings.TrimSpace(v)
}

// defaultSSHHostKeyAlgorithms 固定自有 SSH 握手的主机密钥算法顺序，避免依赖库升级导致多密钥主机协商算法漂移。
var defaultSSHHostKeyAlgorithms = []string{
	ssh.KeyAlgoED25519,
	ssh.KeyAlgoECDSA256,
	ssh.KeyAlgoECDSA384,
	ssh.KeyAlgoECDSA521,
	ssh.KeyAlgoRSASHA512,
	ssh.KeyAlgoRSASHA256,
	ssh.KeyAlgoRSA,
}

// sshHostKeyAlgorithmsForPinned 根据历史已钉扎的公钥类型构造稳定算法优先级列表：
// 已钉扎算法排在首位确保同主机多密钥场景优先协商回原公钥；其余安全算法保底留在后位，便于彻底轮换密钥时进入校验回调给出清晰过渡提示。
func sshHostKeyAlgorithmsForPinned(pinnedKeyType string) []string {
	clean := strings.TrimSpace(pinnedKeyType)
	if clean == "" {
		return slices.Clone(defaultSSHHostKeyAlgorithms)
	}
	var preferred []string
	switch clean {
	case ssh.KeyAlgoRSA:
		// RSA 公钥的 PublicKey.Type 为 ssh-rsa，但现代服务端优先以 rsa-sha2-512/256 签名同一把 RSA 主机密钥。
		preferred = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	default:
		preferred = []string{clean}
	}
	out := make([]string, 0, len(defaultSSHHostKeyAlgorithms)+len(preferred))
	for _, algo := range preferred {
		if algo != "" && !slices.Contains(out, algo) {
			out = append(out, algo)
		}
	}
	for _, algo := range defaultSSHHostKeyAlgorithms {
		if !slices.Contains(out, algo) {
			out = append(out, algo)
		}
	}
	return out
}

// NormalizeSSHHostTarget 将自有 SSH 主机地址与端口规范化为统一的 host:port 钉扎目标键：
// 去除空白与末尾点号、剥离 IPv6 方括号、规范化合法 IP（含 IPv4 映射 IPv6 与进制写法），端口 <=0 回退 22。
func NormalizeSSHHostTarget(host string, port int) (string, error) {
	if port <= 0 {
		port = 22
	}
	if port > 65535 {
		return "", fmt.Errorf("SSH 端口号非法：%d", port)
	}
	clean := strings.ToLower(strings.TrimSpace(host))
	clean = strings.TrimSuffix(clean, ".")
	clean = strings.Trim(clean, "[]")
	clean = strings.TrimSuffix(clean, ".")
	if clean == "" {
		return "", errors.New("SSH 主机地址不能为空")
	}
	if addr, isIP := parseSSHObfuscatedIP(clean); isIP {
		clean = addr.Unmap().String()
	}
	return net.JoinHostPort(clean, strconv.Itoa(port)), nil
}

// NormalizeSSHHostTargetString 将已拼接的 host:port（或仅 host）字符串规范化为统一钉扎目标键。
func NormalizeSSHHostTargetString(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("SSH 主机目标不能为空")
	}
	if h, pStr, err := net.SplitHostPort(s); err == nil {
		p, pErr := strconv.Atoi(strings.TrimSpace(pStr))
		if pErr != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("SSH 端口号非法：%s", pStr)
		}
		return NormalizeSSHHostTarget(h, p)
	}
	// 兼容历史上未剥离方括号误拼出的双括号形式（如 [[2001:db8::1]]:22）。
	if idx := strings.LastIndexByte(s, ':'); idx > 0 && strings.HasPrefix(s[:idx], "[") && strings.HasSuffix(s[:idx], "]") {
		if p, pErr := strconv.Atoi(strings.TrimSpace(s[idx+1:])); pErr == nil && p >= 1 && p <= 65535 {
			return NormalizeSSHHostTarget(s[:idx], p)
		}
	}
	return NormalizeSSHHostTarget(s, 22)
}

func isLoopbackSSHHost(host string) bool {
	clean := strings.ToLower(strings.TrimSpace(host))
	clean = strings.TrimSuffix(clean, ".")
	clean = strings.Trim(clean, "[]")
	clean = strings.TrimSuffix(clean, ".")
	if clean == "localhost" || clean == "ip6-localhost" || clean == "ip6-loopback" {
		return true
	}
	if addr, ok := parseSSHObfuscatedIP(clean); ok {
		return addr.Unmap().IsLoopback()
	}
	return false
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
	m.mu.Lock()
	opts.verifyHost = m.VerifyHost
	opts.preferredKeyAlgo = m.PreferredHostKeyAlgorithm
	m.mu.Unlock()
	tun, err := openDirectSSHTunnelWithWatchers(probeCtx, opts, "probe", false)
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

	tun, session, err := m.acquireCommandSession(ctx, opts.NodeID, "自有 SSH 主机", func(rebuild bool) (*nodeTunnel, error) {
		return m.getOrOpenSSHLocked(ctx, opts, rebuild)
	})
	if err != nil {
		return nil, err
	}
	return runCommandSession(ctx, tun, session, "自有 SSH 命令", command, stdin, stdout)
}

func (m *TunnelManager) getOrOpenSSHLocked(ctx context.Context, opts SSHDirectOptions, forceRebuild bool) (*nodeTunnel, error) {
	port := opts.Port
	if port <= 0 {
		port = 22
	}
	authKind := strings.ToLower(strings.TrimSpace(opts.AuthType))
	if authKind == "" {
		authKind = "password"
	} else if authKind == "private_key" {
		authKind = "key"
	}
	credRaw := opts.Credential
	if authKind == "key" {
		credRaw = strings.TrimSpace(credRaw)
	}
	credDigest := sha256.Sum256([]byte(credRaw))
	normTarget, normErr := NormalizeSSHHostTarget(opts.Host, port)
	if normErr != nil {
		normTarget = fmt.Sprintf("%s:%d", strings.TrimSpace(opts.Host), port)
	}
	key := fmt.Sprintf("ssh:%s@%s|%s|%x|%s",
		strings.TrimSpace(opts.User), normTarget, authKind, credDigest[:8], strings.Join(opts.HostKeyAlgorithms, ","))

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, net.ErrClosed
	}
	existing := m.tunnels[opts.NodeID]
	verifyHost := m.VerifyHost
	preferredKeyAlgo := m.PreferredHostKeyAlgorithm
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

	opts.verifyHost = verifyHost
	opts.preferredKeyAlgo = preferredKeyAlgo
	tun, err := openDirectSSHTunnelWithWatchers(ctx, opts, key, true)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		tun.close()
		return nil, net.ErrClosed
	}
	m.tunnels[opts.NodeID] = tun
	m.mu.Unlock()
	return tun, nil
}

func openDirectSSHTunnel(ctx context.Context, opts SSHDirectOptions, targetKey string) (*nodeTunnel, error) {
	return openDirectSSHTunnelWithWatchers(ctx, opts, targetKey, true)
}

func openDirectSSHTunnelWithWatchers(ctx context.Context, opts SSHDirectOptions, targetKey string, startWatchers bool) (*nodeTunnel, error) {
	authMethod, err := buildDirectSSHAuthMethod(opts.AuthType, opts.Credential)
	if err != nil {
		return nil, err
	}
	port := opts.Port
	if port <= 0 {
		port = 22
	}
	target, normErr := NormalizeSSHHostTarget(opts.Host, port)
	if normErr != nil {
		return nil, normErr
	}
	legacyTarget := LegacySSHHostTarget(opts.Host, port)

	timeout := opts.HandshakeTimeout
	if timeout <= 0 {
		timeout = defaultTunnelTimeout
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, timeout)
	defer dialCancel()

	// 拨号前二次复核主机与 DNS 实解析结果，阻断云元数据、回环、未指定与链路本地地址（保留合法局域网私网段）。
	pinnedHosts, hostErr := resolveAndAssertSSHHost(dialCtx, opts.Host, opts.allowLoopbackForTest)
	if hostErr != nil {
		return nil, hostErr
	}
	// 仅允许在握手前对已校验的备用地址进行 TCP 回退。不得重试主机指纹或认证失败。
	var addr string
	var rawConn net.Conn
	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	for i, host := range pinnedHosts {
		addr = net.JoinHostPort(host, strconv.Itoa(port))
		attemptCtx := dialCtx
		var stop context.CancelFunc
		if left := len(pinnedHosts) - 1 - i; left > 0 {
			if deadline, ok := dialCtx.Deadline(); ok {
				remaining := time.Until(deadline)
				if remaining <= 0 {
					err = context.DeadlineExceeded
					break
				}
				budget := computeSSHAttemptBudget(remaining, left)
				attemptCtx, stop = context.WithTimeout(dialCtx, budget)
			}
		}
		rawConn, err = dialer.DialContext(attemptCtx, "tcp", addr)
		if stop != nil {
			stop()
		}
		if err == nil || dialCtx.Err() != nil {
			break
		}
	}
	if err != nil {
		return nil, wrapTunnelContextErr(dialCtx, fmt.Sprintf("连接自有 SSH 服务器 %s 超时或已取消", target), fmt.Sprintf("连接自有 SSH 服务器 %s 失败", target), err)
	}
	if dl, ok := dialCtx.Deadline(); ok {
		_ = rawConn.SetDeadline(dl)
	}

	// 监听外层上下文取消，握手卡死时毫秒级关闭底层连接，绝不硬卡 20 秒并霸占节点锁。
	stopWatch := watchSSHHandshake(dialCtx, func() { _ = rawConn.Close() })

	// 将历史未规范化目标键注入回调上下文，确保上层 ssh_identity 在算法查表与指纹校验环节可平滑回退核验旧键并迁移。
	lookupCtx := WithSSHLegacyHostTarget(dialCtx, legacyTarget)
	hostKeyAlgos := slices.Clone(opts.HostKeyAlgorithms)
	if len(hostKeyAlgos) == 0 {
		pinnedAlgo := ""
		if opts.preferredKeyAlgo != nil {
			pinnedAlgo = opts.preferredKeyAlgo(lookupCtx, target)
		}
		hostKeyAlgos = sshHostKeyAlgorithmsForPinned(pinnedAlgo)
	}
	sshCfg := &ssh.ClientConfig{
		User: strings.TrimSpace(opts.User),
		Auth: []ssh.AuthMethod{authMethod},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if opts.verifyHost == nil {
				if opts.allowLoopbackForTest && isLoopbackSSHHost(opts.Host) {
					return nil
				}
				return errors.New("未配置自有主机指纹校验")
			}
			verifyCtx := WithSSHHostKeyType(lookupCtx, key.Type())
			return opts.verifyHost(verifyCtx, target, ssh.FingerprintSHA256(key))
		},
		HostKeyAlgorithms: hostKeyAlgos,
		Timeout:           timeout,
	}
	sshConn, chans, reqs, err := ssh.NewClientConn(rawConn, addr, sshCfg)
	if watchErr := stopWatch(); watchErr != nil && err == nil {
		_ = sshConn.Close()
		err = watchErr
	}
	if err != nil {
		_ = rawConn.Close()
		return nil, wrapTunnelContextErr(dialCtx, fmt.Sprintf("自有 SSH 服务器 %s 握手超时或已取消", target), fmt.Sprintf("自有 SSH 服务器 %s 认证或握手失败", target), err)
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
	if startWatchers {
		startTunnelWatchers(tun, opts.KeepAliveInterval, opts.KeepAliveTimeout, opts.KeepAliveMaxFailures)
	}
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
	if strings.TrimSpace(credential) == "" {
		return nil, errors.New("自有 SSH 节点缺少认证凭据（口令或私钥）")
	}
	switch kind {
	case "key", "private_key":
		cred := strings.TrimSpace(credential)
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
		// 严格保留合法口令中的首尾空格，禁止 TrimSpace 破坏真实密码。
		return ssh.Password(credential), nil
	default:
		return nil, fmt.Errorf("不支持的自有 SSH 认证方式：%s", kind)
	}
}

const sshUnsafeMetaChars = " \t\r\n\x00;|&$`'\"()<>\\*?{}#!"

var (
	sshBlockedExactHosts = map[string]struct{}{
		"localhost":             {},
		"localhost.localdomain": {},
		"ip6-localhost":         {},
		"ip6-loopback":          {},
	}
	sshBlockedIPPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("255.255.255.255/32"),
		netip.MustParsePrefix("100.100.100.200/32"), netip.MustParsePrefix("192.0.0.192/32"),
		netip.MustParsePrefix("192.88.99.0/24"),
		netip.MustParsePrefix("::/96"), netip.MustParsePrefix("::ffff:0:0:0/96"), netip.MustParsePrefix("2001::/32"), netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("fec0::/10"),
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
	if strings.HasPrefix(clean, "-") {
		return errors.New("SSH 用户名不能以连字符（-）开头")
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
	if _, blocked := sshBlockedExactHosts[clean]; blocked || proxycore.IsCloudMetadataHost(clean) {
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
	a := addr.Unmap().WithZone("")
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

func resolveAndAssertSSHHost(ctx context.Context, host string, allowLoopbackForTest bool) ([]string, error) {
	if err := ValidateSSHHostStatic(host, allowLoopbackForTest); err != nil {
		return nil, err
	}
	clean := strings.TrimSuffix(strings.Trim(strings.TrimSpace(host), "[]"), ".")
	if addr, isIP := parseSSHObfuscatedIP(strings.ToLower(clean)); isIP {
		if err := validateSSHAddrAllowed(addr, allowLoopbackForTest); err != nil {
			return nil, err
		}
		return []string{addr.Unmap().String()}, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(lookupCtx, "ip", clean)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, wrapTunnelContextErr(ctx, "解析自有 SSH 主机域名超时或已取消", "解析自有 SSH 主机域名失败", err)
		}
		if errors.Is(lookupCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("解析自有 SSH 主机域名超时（5 秒）：%w", context.DeadlineExceeded)
		}
		return nil, wrapTunnelContextErr(ctx, "解析自有 SSH 主机域名超时或已取消", "解析自有 SSH 主机域名失败", err)
	}
	if len(addrs) == 0 {
		return nil, errors.New("自有 SSH 主机域名未解析到有效网络地址")
	}
	var v4, v6 []string
	for _, a := range addrs {
		u := a.Unmap()
		if err := validateSSHAddrAllowed(u, allowLoopbackForTest); err != nil {
			return nil, err
		}
		dst := &v6
		if u.Is4() {
			dst = &v4
		}
		if !slices.Contains(*dst, u.String()) {
			*dst = append(*dst, u.String())
		}
	}
	return mergeDualStackAddrs(v4, v6, maxDirectSSHDialAddrs), nil
}

// computeSSHAttemptBudget 为多 IP 自有 SSH 域名计算单次 TCP 拨号超时预算，
// 在剩余预算充裕时保障首地址至少 1.5 秒、上限 5 秒（防止首黑洞地址吞尽全部时间或 3 秒探活被切碎）。
func computeSSHAttemptBudget(remaining time.Duration, fallbacksLeft int) time.Duration {
	if remaining <= 0 {
		return 0
	}
	if fallbacksLeft <= 0 {
		return remaining
	}
	budget := remaining / 2
	if remaining > minDirectSSHAttemptBudget && budget < minDirectSSHAttemptBudget {
		budget = minDirectSSHAttemptBudget
	}
	if budget > maxDirectSSHAttemptBudget {
		budget = maxDirectSSHAttemptBudget
	}
	if budget > remaining {
		budget = remaining
	}
	return budget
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
