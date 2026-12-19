// 包 colab 的出口代理安全校验与拨号锁址模块：
// 1）解析代理或目标主机后核验全部返回 IP，阻断云元数据（169.254.169.254/100.100.100.200/fd00:ec2::254）、链路本地、未指定与组播段；
// 2）按已验 IP 直接拨号建连，彻底消除 DNS 重绑定（TOCTOU）绕过；
// 3）提供支持 HTTP/HTTPS/SOCKS5/SOCKS5H 的上游代理锁址隧道拨号器，供本地临时回环代理桥隔离 CLI 子进程二次解析。
package colab

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrProxyAddressBlocked 表示出口代理或连接目标命中云元数据、链路本地或其他受阻网段。
var ErrProxyAddressBlocked = errors.New("安全拦截：代理或目标地址命中云元数据、链路本地或受阻网段")

const (
	maxPinnedProxyDialAddrs      = 6
	defaultProxyAttemptLimit     = 5 * time.Second
	minProxyAttemptBudget        = 2 * time.Second
	defaultProxyTotalDialBudget  = 20 * time.Second
	maxProxyConnectResponseBytes = 64 << 10
)

type proxyHostResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

var (
	proxyResolverMu sync.RWMutex
	proxyResolver   proxyHostResolver = net.DefaultResolver

	outboundProxyBlockedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("100.100.100.200/32"), netip.MustParsePrefix("192.0.0.192/32"),
		netip.MustParsePrefix("192.88.99.0/24"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("255.255.255.255/32"),
		netip.MustParsePrefix("::/96"),
		netip.MustParsePrefix("::ffff:0:0:0/96"),
		netip.MustParsePrefix("2001::/32"),
		netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("fec0::/10"),
		netip.MustParsePrefix("ff00::/8"),
		netip.MustParsePrefix("fd00:ec2::254/128"),
	}
)

func setProxyResolverForTest(r proxyHostResolver) func() {
	proxyResolverMu.Lock()
	prev := proxyResolver
	if r == nil {
		proxyResolver = net.DefaultResolver
	} else {
		proxyResolver = r
	}
	proxyResolverMu.Unlock()
	return func() {
		proxyResolverMu.Lock()
		proxyResolver = prev
		proxyResolverMu.Unlock()
	}
}

func currentProxyResolver() proxyHostResolver {
	proxyResolverMu.RLock()
	r := proxyResolver
	proxyResolverMu.RUnlock()
	if r == nil {
		return net.DefaultResolver
	}
	return r
}

// validateOutboundProxyAddrAllowed 核验解析出的单个 IP 是否允许作为出口代理或直连目标地址：
// 严格拦截云元数据（169.254/16、100.100.100.200、fd00:ec2::254）、链路本地、未指定、组播及可内嵌元数据 IP 的 IPv6 过渡段；
// 保留合法本机回环代理（如 127.0.0.1:7890）与局域网私网代理。
func validateOutboundProxyAddrAllowed(addr netip.Addr) error {
	a := addr.Unmap().WithZone("")
	if !a.IsValid() {
		return fmt.Errorf("%w：网络地址无效", ErrProxyAddressBlocked)
	}
	if a.IsUnspecified() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() || a.IsInterfaceLocalMulticast() {
		return fmt.Errorf("%w（%s）", ErrProxyAddressBlocked, a.String())
	}
	// 与标准 IPv4 回环代理相同，本机 IPv6 隧道也允许；不能把 ::1 当成 IPv4 兼容过渡地址。
	if a == netip.IPv6Loopback() {
		return nil
	}
	for _, pfx := range outboundProxyBlockedPrefixes {
		if pfx.Contains(a) {
			return fmt.Errorf("%w（%s）", ErrProxyAddressBlocked, a.String())
		}
	}
	return nil
}

// validateOutboundProxyHostStatic 静态拦截云元数据主机名与混淆数值 IP（如 0xa9fea9fe / 2852039166 / 169.254.43518）。
func validateOutboundProxyHostStatic(host string) error {
	raw := strings.TrimSpace(host)
	if raw == "" || len(raw) > 255 || strings.ContainsAny(raw, " \t\r\n\x00") {
		return errors.New("代理主机地址为空或包含非法字符")
	}
	clean := strings.TrimSuffix(strings.ToLower(strings.Trim(raw, "[]")), ".")
	if clean == "" {
		return errors.New("代理主机地址不能为空")
	}
	if proxycore.IsCloudMetadataHost(clean) {
		return fmt.Errorf("%w（%s）", ErrProxyAddressBlocked, clean)
	}
	if addr, isIP := parseSSHObfuscatedIP(clean); isIP {
		return validateOutboundProxyAddrAllowed(addr)
	}
	return nil
}

// parseAndValidateOutboundProxyURL 统一校验并规范化外部出口代理地址（支持 http/https/socks5/socks5h），
// 同步完成协议校验、主机非空、端口范围、云元数据与混淆 IP 拦截，返回解析对象及是否纯 IP 字面量标志。
func parseAndValidateOutboundProxyURL(raw string) (*url.URL, string, bool, error) {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return nil, "", false, errors.New("代理地址不能为空")
	}
	for _, r := range clean {
		if r < 0x20 || r == 0x7f || r == ' ' || r == '\t' {
			return nil, "", false, errors.New("代理地址包含非法空白或控制字符")
		}
	}
	parsed, err := url.Parse(clean)
	if err != nil {
		// 剥离 *url.Error 中携带的原始 URL，防止含账密或非法字符的代理字符串明文外泄至日志与前端。
		var urlErr *url.Error
		if errors.As(err, &urlErr) && urlErr.Err != nil {
			return nil, "", false, fmt.Errorf("代理地址格式无效: %s", RedactSecrets(urlErr.Err.Error()))
		}
		return nil, "", false, errors.New("代理地址格式无效")
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, "", false, fmt.Errorf("不支持的代理协议：%s（仅支持 http/https/socks5/socks5h）", scheme)
	}
	host := strings.TrimSpace(parsed.Hostname())
	if host == "" {
		return nil, "", false, errors.New("代理地址缺少有效主机名")
	}
	if strings.HasSuffix(parsed.Host, ":") {
		return nil, "", false, errors.New("代理端口号不能为空")
	}
	if portStr := parsed.Port(); portStr != "" {
		p, pErr := strconv.Atoi(portStr)
		if pErr != nil || p < 1 || p > 65535 {
			return nil, "", false, fmt.Errorf("代理端口号超出合法范围（1~65535）：%s", portStr)
		}
	}
	if err := validateOutboundProxyHostStatic(host); err != nil {
		return nil, "", false, err
	}
	cleanHost := strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	addr, isIP := parseSSHObfuscatedIP(cleanHost)
	normURL := *parsed
	normURL.Scheme = scheme
	if isIP {
		canonIP := addr.Unmap().String()
		if p := parsed.Port(); p != "" {
			normURL.Host = net.JoinHostPort(canonIP, p)
		} else if strings.Contains(canonIP, ":") {
			normURL.Host = "[" + canonIP + "]"
		} else {
			normURL.Host = canonIP
		}
		// 若原输入为标准 IP 字面量（非混淆数值），保留原始字符串确保兼容调用方精确比对；混淆数值 IP 强制替换为规范 IP。
		if stdAddr, stdErr := netip.ParseAddr(cleanHost); stdErr == nil && stdAddr.Unmap() == addr.Unmap() {
			return &normURL, clean, true, nil
		}
		return &normURL, normURL.String(), true, nil
	}
	return &normURL, clean, false, nil
}

// wrapProxyHandshakeErr 在代理 DNS/TLS/CONNECT/SOCKS5 握手阶段优先保留上下文取消与超时哨兵，其余错误脱敏返回。
func wrapProxyHandshakeErr(ctx context.Context, action string, err error) error {
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return fmt.Errorf("%s已取消：%w", action, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return fmt.Errorf("%s超时：%w", action, context.DeadlineExceeded)
	}
	return fmt.Errorf("%s：%s", action, RedactSecrets(err.Error()))
}

// mergeDualStackAddrs 将已校验的 IPv4 与 IPv6 候选按 IPv4 优先合并，并在双栈均存在时至少为 IPv6 保留一个席位。
func mergeDualStackAddrs(v4, v6 []string, limit int) []string {
	if limit <= 0 {
		return append(v4, v6...)
	}
	if len(v4)+len(v6) <= limit {
		return append(v4, v6...)
	}
	if len(v6) == 0 {
		return v4[:min(len(v4), limit)]
	}
	if len(v4) == 0 {
		return v6[:min(len(v6), limit)]
	}
	maxV4 := limit - 1
	if len(v4) < maxV4 {
		maxV4 = len(v4)
	}
	remV6 := limit - maxV4
	out := make([]string, 0, limit)
	out = append(out, v4[:maxV4]...)
	out = append(out, v6[:min(len(v6), remV6)]...)
	return out
}

// resolveAndPinSafeProxyAddrs 对主机执行 DNS 实解析并逐一校验全部返回 IP（阻断云元数据/链路本地/未指定/组播），
// 返回按 IPv4 优先并保留 IPv6 席位的安全地址列表，用于拨号锁址彻底阻断 DNS 重绑定绕过。
func resolveAndPinSafeProxyAddrs(ctx context.Context, host string) ([]string, error) {
	if err := validateOutboundProxyHostStatic(host); err != nil {
		return nil, err
	}
	clean := strings.TrimSuffix(strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]")), ".")
	if addr, isIP := parseSSHObfuscatedIP(clean); isIP {
		if err := validateOutboundProxyAddrAllowed(addr); err != nil {
			return nil, err
		}
		return []string{addr.Unmap().String()}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := currentProxyResolver().LookupNetIP(lookupCtx, "ip", clean)
	if err != nil {
		return nil, wrapProxyHandshakeErr(ctx, "解析主机地址失败", err)
	}
	if len(addrs) == 0 {
		return nil, errors.New("域名未解析到有效网络地址")
	}
	var v4, v6 []string
	for _, a := range addrs {
		u := a.Unmap()
		if err := validateOutboundProxyAddrAllowed(u); err != nil {
			return nil, err
		}
		ipStr := u.String()
		if u.Is4() {
			if !slices.Contains(v4, ipStr) {
				v4 = append(v4, ipStr)
			}
		} else {
			if !slices.Contains(v6, ipStr) {
				v6 = append(v6, ipStr)
			}
		}
	}
	return mergeDualStackAddrs(v4, v6, maxPinnedProxyDialAddrs), nil
}

func filterPinnedIPsForNetwork(network string, ips []string) []string {
	switch strings.ToLower(strings.TrimSpace(network)) {
	case "tcp4", "udp4", "ip4":
		out := make([]string, 0, len(ips))
		for _, ip := range ips {
			if a, err := netip.ParseAddr(ip); err == nil && a.Unmap().Is4() {
				out = append(out, ip)
			}
		}
		return out
	case "tcp6", "udp6", "ip6":
		out := make([]string, 0, len(ips))
		for _, ip := range ips {
			if a, err := netip.ParseAddr(ip); err == nil && a.Unmap().Is6() {
				out = append(out, ip)
			}
		}
		return out
	default:
		return ips
	}
}

// ValidateServiceHost 用于允许本机隧道或内网的受管目标，禁止云服务保留地址。
func ValidateServiceHost(host string) error { return validateOutboundProxyHostStatic(host) }

// NewServiceDialer 解析、逐个核验并仅连接本次解析的地址，保留 TLS 的原始域名。
func NewServiceDialer(timeout time.Duration) DialContextFunc {
	return newPinnedSafeDialContext(&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second})
}

// newPinnedSafeDialContext 返回带解析后 IP 核验与拨号锁址的安全拨号函数：
// 先解析主机名并校验全部 IP 非云元数据/链路本地，再直接对已验 IP 发起建连，彻底杜绝 DNS 重绑定绕过。
func newPinnedSafeDialContext(base *net.Dialer) DialContextFunc {
	if base == nil {
		base = &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("连接目标地址格式无效：%s", RedactSecrets(addr))
		}
		pinnedIPs, err := resolveAndPinSafeProxyAddrs(ctx, host)
		if err != nil {
			return nil, err
		}
		filtered := filterPinnedIPsForNetwork(network, pinnedIPs)
		if len(filtered) == 0 {
			return nil, fmt.Errorf("无匹配网络协议族（%s）的安全解析地址", network)
		}
		return dialPinnedIPList(ctx, base.DialContext, network, filtered, port)
	}
}

func dialPinnedIPList(ctx context.Context, dialFn DialContextFunc, network string, ips []string, port string) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	totalCtx := ctx
	var totalCancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		totalCtx, totalCancel = context.WithTimeout(ctx, defaultProxyTotalDialBudget)
		defer totalCancel()
	}
	var lastErr error
	for i, ip := range ips {
		if err := totalCtx.Err(); err != nil {
			return nil, err
		}
		attemptCtx := totalCtx
		var cancel context.CancelFunc
		if left := len(ips) - 1 - i; left > 0 {
			budget := defaultProxyAttemptLimit
			if dl, ok := totalCtx.Deadline(); ok {
				remaining := time.Until(dl)
				if remaining <= 0 {
					return nil, context.DeadlineExceeded
				}
				b := remaining / 2
				if remaining > minProxyAttemptBudget && b < minProxyAttemptBudget {
					b = minProxyAttemptBudget
				}
				if b > defaultProxyAttemptLimit {
					b = defaultProxyAttemptLimit
				}
				if b > remaining {
					b = remaining
				}
				budget = b
			}
			attemptCtx, cancel = context.WithTimeout(totalCtx, budget)
		}
		conn, dErr := dialFn(attemptCtx, network, net.JoinHostPort(ip, port))
		if cancel != nil {
			cancel()
		}
		if dErr == nil {
			return conn, nil
		}
		lastErr = dErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("无可用安全网络地址")
}

// defaultPortForProxyScheme 返回出口代理协议的默认端口。
func defaultPortForProxyScheme(scheme string) string {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "https":
		return "443"
	case "socks5", "socks5h":
		return "1080"
	default:
		return "80"
	}
}

type bufferedProxyConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedProxyConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func (c *bufferedProxyConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// newPinnedUpstreamProxyDialer 构造向上游 HTTP/HTTPS/SOCKS5/SOCKS5H 外部域名代理发起安全锁址隧道建连的 DialContextFunc，
// 供本地回环 cliProxyBridge 转发官方 CLI 子进程流量，彻底消除子进程自行解析外部域名代理导致的二次解析与 DNS 重绑定绕过。
func newPinnedUpstreamProxyDialer(parsedProxy *url.URL) (DialContextFunc, error) {
	if parsedProxy == nil {
		return nil, errors.New("上游代理地址不能为空")
	}
	scheme := strings.ToLower(strings.TrimSpace(parsedProxy.Scheme))
	proxyHost := strings.TrimSpace(parsedProxy.Hostname())
	proxyPort := strings.TrimSpace(parsedProxy.Port())
	if proxyPort == "" {
		proxyPort = defaultPortForProxyScheme(scheme)
	}
	proxyAddr := net.JoinHostPort(proxyHost, proxyPort)

	var username, password string
	var hasAuth bool
	if parsedProxy.User != nil {
		username = parsedProxy.User.Username()
		password, _ = parsedProxy.User.Password()
		hasAuth = true
	}

	safeTCPDial := newPinnedSafeDialContext(&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second})
	return func(ctx context.Context, _, targetAddr string) (net.Conn, error) {
		rawConn, err := safeTCPDial(ctx, "tcp", proxyAddr)
		if err != nil {
			return nil, err
		}
		stop := context.AfterFunc(ctx, func() { _ = rawConn.Close() })
		defer stop()
		if dl, ok := ctx.Deadline(); ok {
			_ = rawConn.SetDeadline(dl)
		} else {
			_ = rawConn.SetDeadline(time.Now().Add(20 * time.Second))
		}

		switch scheme {
		case "http", "https":
			if strings.ContainsAny(targetAddr, " \t\r\n\x00") {
				_ = rawConn.Close()
				return nil, errors.New("代理 CONNECT 目标地址包含非法空白或控制字符")
			}
			conn := rawConn
			if scheme == "https" {
				tlsConn := tls.Client(rawConn, &tls.Config{
					ServerName: proxyHost,
					MinVersion: tls.VersionTLS12,
					NextProtos: []string{"http/1.1"},
				})
				if err := tlsConn.HandshakeContext(ctx); err != nil {
					_ = rawConn.Close()
					return nil, wrapProxyHandshakeErr(ctx, "HTTPS 代理握手失败", err)
				}
				conn = tlsConn
			}
			var reqBuf strings.Builder
			reqBuf.WriteString("CONNECT ")
			reqBuf.WriteString(targetAddr)
			reqBuf.WriteString(" HTTP/1.1\r\nHost: ")
			reqBuf.WriteString(targetAddr)
			reqBuf.WriteString("\r\n")
			if hasAuth {
				cred := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
				reqBuf.WriteString("Proxy-Authorization: Basic ")
				reqBuf.WriteString(cred)
				reqBuf.WriteString("\r\n")
			}
			reqBuf.WriteString("\r\n")
			if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
				_ = conn.Close()
				return nil, wrapProxyHandshakeErr(ctx, "发送代理 CONNECT 请求失败", err)
			}
			// 限制代理 CONNECT 响应头读取不超过 64 KiB 防恶意超长响应头 OOM；
			// 若响应头后已有提前到达的隧道首包字节，无损接回未限流的原始连接。
			br := bufio.NewReader(io.LimitReader(conn, maxProxyConnectResponseBytes))
			resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
			if err != nil {
				_ = conn.Close()
				return nil, wrapProxyHandshakeErr(ctx, "读取代理 CONNECT 响应失败", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				_ = conn.Close()
				return nil, fmt.Errorf("上游代理拒绝建立隧道（HTTP %d）", resp.StatusCode)
			}
			if !stop() || ctx.Err() != nil {
				_ = rawConn.Close()
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, context.Canceled
			}
			_ = conn.SetDeadline(time.Time{})
			if n := br.Buffered(); n > 0 {
				tail, _ := br.Peek(n)
				copied := append([]byte(nil), tail...)
				return &bufferedProxyConn{Conn: conn, r: io.MultiReader(bytes.NewReader(copied), conn)}, nil
			}
			return conn, nil

		case "socks5", "socks5h":
			if err := performSOCKS5Handshake(rawConn, targetAddr, hasAuth, username, password); err != nil {
				_ = rawConn.Close()
				if ctx.Err() != nil {
					return nil, wrapProxyHandshakeErr(ctx, "SOCKS5 代理握手失败", err)
				}
				return nil, err
			}
			if !stop() || ctx.Err() != nil {
				_ = rawConn.Close()
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, context.Canceled
			}
			_ = rawConn.SetDeadline(time.Time{})
			return rawConn, nil

		default:
			_ = rawConn.Close()
			return nil, fmt.Errorf("不支持的上游代理协议：%s", scheme)
		}
	}, nil
}

// performSOCKS5Handshake 在已锁址建连的上游 TCP 套接字上执行 RFC 1928 SOCKS5 握手与 CONNECT 请求（默认域名远端解析）。
func performSOCKS5Handshake(conn net.Conn, targetAddr string, hasAuth bool, username, password string) error {
	host, portStr, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return fmt.Errorf("SOCKS5 目标地址无效：%s", RedactSecrets(targetAddr))
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum < 1 || portNum > 65535 {
		return fmt.Errorf("SOCKS5 目标端口无效：%s", portStr)
	}

	// 1. 认证方法协商：RFC 1929 用户名与密码各自上限 255 字节，超限时立即报错，严禁静默降级无认证。
	if hasAuth && (len(username) > 255 || len(password) > 255) {
		return errors.New("SOCKS5 代理用户名或密码超过 RFC 1929 允许的 255 字节上限")
	}
	var greet []byte
	if hasAuth {
		greet = []byte{0x05, 0x02, 0x00, 0x02}
	} else {
		greet = []byte{0x05, 0x01, 0x00}
	}
	if _, err := conn.Write(greet); err != nil {
		return fmt.Errorf("SOCKS5 握手发送失败：%s", RedactSecrets(err.Error()))
	}
	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		return fmt.Errorf("SOCKS5 握手应答读取失败：%s", RedactSecrets(err.Error()))
	}
	if methodResp[0] != 0x05 {
		return fmt.Errorf("上游代理返回非 SOCKS5 协议版本（0x%02x）", methodResp[0])
	}
	switch methodResp[1] {
	case 0x00:
		// 无需认证
	case 0x02:
		if !hasAuth || len(username) > 255 || len(password) > 255 {
			return errors.New("SOCKS5 代理要求用户名口令认证，但未配置有效凭据")
		}
		authReq := make([]byte, 0, 3+len(username)+len(password))
		authReq = append(authReq, 0x01, byte(len(username)))
		authReq = append(authReq, username...)
		authReq = append(authReq, byte(len(password)))
		authReq = append(authReq, password...)
		if _, err := conn.Write(authReq); err != nil {
			return fmt.Errorf("SOCKS5 认证发送失败：%s", RedactSecrets(err.Error()))
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil {
			return fmt.Errorf("SOCKS5 认证应答读取失败：%s", RedactSecrets(err.Error()))
		}
		if authResp[1] != 0x00 {
			return errors.New("SOCKS5 代理用户名或密码认证失败")
		}
	default:
		return fmt.Errorf("SOCKS5 代理拒绝支持的认证方式（0x%02x）", methodResp[1])
	}

	// 2. 发送 CONNECT 请求（域名采用 ATYP=0x03 交给代理远端解析，等价于 socks5h）
	req := make([]byte, 0, 7+len(host))
	req = append(req, 0x05, 0x01, 0x00)
	if ip, ipErr := netip.ParseAddr(strings.Trim(host, "[]")); ipErr == nil {
		u := ip.Unmap()
		if u.Is4() {
			a4 := u.As4()
			req = append(req, 0x01)
			req = append(req, a4[:]...)
		} else {
			a16 := u.As16()
			req = append(req, 0x04)
			req = append(req, a16[:]...)
		}
	} else {
		if len(host) == 0 || len(host) > 255 {
			return errors.New("SOCKS5 目标域名长度不合法")
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	var portBytes [2]byte
	binary.BigEndian.PutUint16(portBytes[:], uint16(portNum))
	req = append(req, portBytes[:]...)
	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("SOCKS5 连接命令发送失败：%s", RedactSecrets(err.Error()))
	}

	// 3. 读取 CONNECT 应答与变长绑定地址
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return fmt.Errorf("SOCKS5 连接应答读取失败：%s", RedactSecrets(err.Error()))
	}
	if hdr[0] != 0x05 {
		return fmt.Errorf("SOCKS5 连接应答协议版本非法（0x%02x）", hdr[0])
	}
	if hdr[1] != 0x00 {
		return fmt.Errorf("SOCKS5 代理建立连接失败（错误码 0x%02x）", hdr[1])
	}
	var discardLen int
	switch hdr[3] {
	case 0x01:
		discardLen = 4 + 2
	case 0x04:
		discardLen = 16 + 2
	case 0x03:
		var nameLen [1]byte
		if _, err := io.ReadFull(conn, nameLen[:]); err != nil {
			return fmt.Errorf("SOCKS5 应答域名长度读取失败：%s", RedactSecrets(err.Error()))
		}
		discardLen = int(nameLen[0]) + 2
	default:
		return fmt.Errorf("SOCKS5 应答地址类型非法（0x%02x）", hdr[3])
	}
	if _, err := io.CopyN(io.Discard, conn, int64(discardLen)); err != nil {
		return fmt.Errorf("SOCKS5 应答绑定地址读取失败：%s", RedactSecrets(err.Error()))
	}
	return nil
}
