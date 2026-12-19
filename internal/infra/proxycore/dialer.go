// 包 proxycore 的原生零外部子进程拨号器：代码级内嵌 sing-box v1.14.8，直接提供 DialContext 与 HTTPTransport。
package proxycore

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
)

const (
	// maxDialerFallbackOutbounds 限制单域名最多保留的候补出站数（含主出站共最多 5 个公网出口，IPv4 优先），
	// 防止大型 CDN 返回 16 个双栈 IP 时盲目实例化出站并切碎单次拨号预算。
	maxDialerFallbackOutbounds = 4
	// defaultDialAttemptBudget 为无外部 deadline 时单次多 IP 候补尝试的默认超时预算。
	defaultDialAttemptBudget = 5 * time.Second
	// minDialAttemptBudget 为剩余总预算充裕时单次拨号尝试的保底超时下限，防止多 IP 均分误杀健康首 IP。
	minDialAttemptBudget = 2 * time.Second
)

// ErrDialerClosed 标识当前原生代理拨号器已关闭，上层抢卡拨号器池可据此识别并驱逐僵尸缓存。
var ErrDialerClosed = errors.New("代理拨号器已关闭")

// DialerOption 控制原生拨号器的安全边界与测试行为。
type DialerOption func(*dialerOptions)

type dialerOptions struct {
	allowPrivateServerForTest  bool
	allowPrivateTargetForTest  bool
	enableHysteria2PortHopping bool
	resolver                   DNSResolver
}

// WithAllowPrivateServerForTest 仅允许离线单测将代理服务器指向 127.0.0.1 模拟代理，生产严禁调用。
func WithAllowPrivateServerForTest() DialerOption {
	return func(o *dialerOptions) { o.allowPrivateServerForTest = true }
}

// WithAllowPrivateTargetForTest 仅允许离线单测经由代理访问本地 httptest 目标服务，生产严禁调用。
func WithAllowPrivateTargetForTest() DialerOption {
	return func(o *dialerOptions) { o.allowPrivateTargetForTest = true }
}

// WithHysteria2PortHopping 显式启用 Hysteria2 端口跳跃（默认关闭，严格回退主 server_port）。
func WithHysteria2PortHopping() DialerOption {
	return func(o *dialerOptions) { o.enableHysteria2PortHopping = true }
}

// WithDNSResolver 注入自定义 DNS 解析器供离线单测验证 SSRF DNS 复核。
func WithDNSResolver(r DNSResolver) DialerOption {
	return func(o *dialerOptions) { o.resolver = r }
}

// Dialer 封装单出站轻量级原生 sing-box 实例，彻底消除外部二进制子进程与端口抢占开销。
type Dialer struct {
	mu               sync.RWMutex
	instance         *box.Box
	outbound         adapter.Outbound
	fallbacks        []adapter.Outbound
	cfg              NodeConfig
	scrubHosts       []string
	resolver         DNSResolver
	allowPrivateDest bool
	closed           bool
}

// NewDialer 基于单个节点配置初始化原生内嵌 sing-box 拨号器（拨号层再次执行全量安全与协议红线校验）。
func NewDialer(ctx context.Context, cfg NodeConfig, opts ...DialerOption) (*Dialer, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var dOpts dialerOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&dOpts)
		}
	}

	// 拨号层（第三层防线）：严格拦杀 VLESS 非法后量子加密与不安全代理主机地址。
	if strings.EqualFold(strings.TrimSpace(cfg.Protocol), "vless") && IsUnsupportedVLESSEncryption(cfg.Encryption) {
		return nil, ErrUnsupportedVLESSEncryption
	}

	buildOpts := OutboundBuildOptions{
		AllowPrivateServerForTest:  dOpts.allowPrivateServerForTest,
		EnableHysteria2PortHopping: dOpts.enableHysteria2PortHopping,
	}
	normCfg, err := ValidateAndNormalizeConfig(cfg, buildOpts)
	if err != nil {
		return nil, err
	}
	var alternatives []string
	var rawScrubHosts []string
	rawScrubHosts = append(rawScrubHosts, cfg.Server, normCfg.Server)
	if !dOpts.allowPrivateServerForTest {
		// 生产环境无条件执行公网 IP / DNS SSRF 实解析复核（未注入自定义 resolver 时默认走系统解析器），
		// 并将域名节点锁死为经校验的公网 IP 建连，彻底杜绝 DNS 重绑定 TOCTOU 绕过。
		pinnedAddrs, ssrfErr := AssertHostDNSSSRFSafe(ctx, normCfg.Server, dOpts.resolver)
		if ssrfErr != nil {
			return nil, ssrfErr
		}
		for _, a := range pinnedAddrs {
			rawScrubHosts = append(rawScrubHosts, a.Unmap().String())
		}
		if _, isIP := ParseObfuscatedIP(normCfg.Server); isIP && len(pinnedAddrs) > 0 {
			// 规范化混淆公网 IP（如十进制 IPv4 或带 zone 的 IPv6），保证底层 sing-box 稳定建连。
			normCfg.Server = pinnedAddrs[0].Unmap().String()
		} else if !isIP && len(pinnedAddrs) > 0 {
			origHost := normCfg.Server
			needsTLS := normCfg.TLS ||
				normCfg.Protocol == "trojan" ||
				normCfg.Protocol == "hysteria2" ||
				normCfg.Protocol == "tuic" ||
				normCfg.Protocol == "anytls" ||
				normCfg.Protocol == "https" ||
				strings.TrimSpace(normCfg.RealityPublicKey) != ""
			if needsTLS && strings.TrimSpace(normCfg.SNI) == "" {
				normCfg.SNI = origHost
			}
			switch strings.ToLower(strings.TrimSpace(normCfg.Network)) {
			case "ws":
				if strings.TrimSpace(normCfg.WSHost) == "" {
					if hdrHost := findHeaderIgnoreCase(normCfg.WSHeaders, "host"); hdrHost != "" {
						normCfg.WSHost = hdrHost
					} else {
						normCfg.WSHost = origHost
					}
				}
			case "httpupgrade":
				if strings.TrimSpace(normCfg.HTTPUpgradeHost) == "" {
					if hdrHost := findHeaderIgnoreCase(normCfg.HTTPUpgradeHeaders, "host"); hdrHost != "" {
						normCfg.HTTPUpgradeHost = hdrHost
					} else {
						normCfg.HTTPUpgradeHost = origHost
					}
				}
			case "http", "h2":
				if len(normCfg.HTTPHosts) == 0 {
					if hdrHost := findHeaderIgnoreCase(normCfg.HTTPHeaders, "host"); hdrHost != "" {
						normCfg.HTTPHosts = splitCommaList(hdrHost)
					} else {
						normCfg.HTTPHosts = []string{origHost}
					}
				}
			}
			if normCfg.Protocol == "shadowsocks" && strings.TrimSpace(normCfg.Plugin) != "" {
				normCfg.Plugin, normCfg.PluginOpts = backfillShadowsocksPluginHost(normCfg.Plugin, normCfg.PluginOpts, origHost)
			}
			ordered := orderPublicAddrsIPv4First(pinnedAddrs)
			if len(ordered) > 0 {
				normCfg.Server = ordered[0].String()
				for _, ip := range ordered[1:] {
					if len(alternatives) >= maxDialerFallbackOutbounds {
						break
					}
					alternatives = append(alternatives, ip.String())
				}
			}
		}
	}

	proxyOut, err := BuildSingboxOutbound("proxy", normCfg, buildOpts)
	if err != nil {
		return nil, err
	}

	boxOpts := option.Options{
		Log: &option.LogOptions{
			Disabled: true,
		},
		DNS: &option.DNSOptions{
			RawDNSOptions: option.RawDNSOptions{
				Servers: []option.DNSServerOptions{
					{
						Type:    C.DNSTypeLocal,
						Tag:     "dns-local",
						Options: &option.LocalDNSServerOptions{},
					},
				},
				Final: "dns-local",
			},
		},
		Outbounds: []option.Outbound{
			proxyOut,
			{
				Type:    C.TypeDirect,
				Tag:     "direct",
				Options: &option.DirectOutboundOptions{},
			},
		},
		Route: &option.RouteOptions{
			Final: "proxy",
			DefaultDomainResolver: &option.DomainResolveOptions{
				Server: "dns-local",
			},
		},
	}

	// 复用同一组已完成安全校验的解析结果，所有出口均沿用原始 SNI 和 Host。
	for i, ip := range alternatives {
		rawScrubHosts = append(rawScrubHosts, ip)
		next := normCfg
		next.Server = ip
		proxy, err := BuildSingboxOutbound(fmt.Sprintf("proxy-%d", i+1), next, buildOpts)
		if err != nil {
			return nil, err
		}
		boxOpts.Outbounds = append(boxOpts.Outbounds, proxy)
	}
	// 启动内嵌代理内核前再次响应上下文取消，杜绝已取消请求触发无谓的内核启停抖动。
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scrubHosts := collectScrubHosts(normCfg.Server, rawScrubHosts...)
	// 采用独立根上下文托管 sing-box 生命周期，避免单次调用 ctx 取消拖死复用的拨号器实例。
	boxCtx := buildBoxContext(context.Background())
	inst, err := startSingboxInstance(boxCtx, boxOpts, normCfg, scrubHosts)
	if err != nil {
		return nil, err
	}

	out, loaded := inst.Outbound().Outbound("proxy")
	if !loaded || out == nil {
		_ = inst.Close()
		return nil, errors.New("内嵌代理出站初始化失败：未找到主出站句柄")
	}

	var fallbacks []adapter.Outbound
	for i := range alternatives {
		next, ok := inst.Outbound().Outbound(fmt.Sprintf("proxy-%d", i+1))
		if !ok || next == nil {
			_ = inst.Close()
			return nil, errors.New("未找到候补代理出站")
		}
		fallbacks = append(fallbacks, next)
	}
	return &Dialer{
		instance:         inst,
		fallbacks:        fallbacks,
		outbound:         out,
		cfg:              normCfg,
		scrubHosts:       scrubHosts,
		resolver:         dOpts.resolver,
		allowPrivateDest: dOpts.allowPrivateTargetForTest,
	}, nil
}

// isTrustedGoogleProxyTarget 判断经代理访问的目标域名是否属于谷歌官方域名白名单。
// 在本地 DNS 缺失或受污染的环境下，对白名单域名跳过本地 DNS 阻断，由远端代理出口直接解析。
func isTrustedGoogleProxyTarget(host string) bool {
	clean := strings.TrimRight(strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]")), ".")
	for _, suffix := range []string{
		"google.com",
		"googleapis.com",
		"googleusercontent.com",
		"gstatic.com",
		"colab.dev",
		"google.dev",
	} {
		if clean == suffix || strings.HasSuffix(clean, "."+suffix) {
			return true
		}
	}
	return false
}

// validateProxyTargetHost 对经代理发出的目标主机执行静态安全检查与解析后防内网/云元数据纵深校验。
func validateProxyTargetHost(ctx context.Context, host string, resolver DNSResolver) error {
	if err := ValidateServerSafe(host); err != nil {
		return fmt.Errorf("%w：禁止经代理探测内网或云元数据目标地址", err)
	}
	clean := strings.TrimRight(strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]")), ".")
	if _, isIP := ParseObfuscatedIP(clean); isIP {
		return nil
	}
	// 显式注入解析器时对所有域名严格核验；使用系统默认解析器时，跳过谷歌官方受信任域以防本地污染误杀代理。
	if resolver == nil && isTrustedGoogleProxyTarget(clean) {
		return nil
	}
	activeResolver := resolver
	if activeResolver == nil {
		activeResolver = net.DefaultResolver
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	addrs, err := activeResolver.LookupNetIP(lookupCtx, "ip", clean)
	if err != nil {
		// 显式解析器或上下文已取消时按真实失败处理；系统默认解析器仅因本地无直连外网 DNS 失败时交由远端代理解析。
		if resolver != nil {
			return fmt.Errorf("%w：目标域名解析失败（%s）", ErrSSRFBlocked, MaskServer(clean))
		}
		return nil
	}
	for _, a := range addrs {
		if !IsPublicSafeIP(a.Unmap()) {
			return fmt.Errorf("%w：目标域名解析指向回环、私网或云元数据地址，禁止经代理访问（%s）", ErrSSRFBlocked, MaskServer(clean))
		}
	}
	return nil
}

// DialContext 实现标准 net.Dialer / http.Transport.DialContext 接口，经由内嵌代理出站建立加密连接。
func (d *Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if d == nil {
		return nil, errors.New("代理拨号器为空")
	}
	d.mu.RLock()
	if d.closed || d.outbound == nil {
		d.mu.RUnlock()
		return nil, ErrDialerClosed
	}
	out := d.outbound
	fallbacks := d.fallbacks
	cfg := d.cfg
	scrubHosts := d.scrubHosts
	resolver := d.resolver
	allowPrivateDest := d.allowPrivateDest
	d.mu.RUnlock()

	host, _, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		return nil, fmt.Errorf("目标地址格式不合法：%s", SanitizeError(addr, 80))
	}
	if !allowPrivateDest {
		if err := validateProxyTargetHost(ctx, host, resolver); err != nil {
			return nil, err
		}
	}

	dest := M.ParseSocksaddr(addr)
	if !dest.IsValid() {
		return nil, fmt.Errorf("目标连接地址无效：%s", SanitizeError(addr, 80))
	}
	for index := 0; ; index++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if d.IsClosed() {
			return nil, ErrDialerClosed
		}
		attempt := ctx
		var cancel context.CancelFunc
		left := len(fallbacks) - index
		if left > 0 {
			budget := defaultDialAttemptBudget
			if deadline, ok := ctx.Deadline(); ok {
				remaining := time.Until(deadline)
				if remaining <= 0 {
					return nil, context.DeadlineExceeded
				}
				budget = computeDialAttemptBudget(remaining, left)
			}
			if budget > 0 {
				attempt, cancel = context.WithTimeout(ctx, budget)
			}
		} else if len(fallbacks) > 0 {
			// 多候补场景下若外层未设截止时间，对末位出口也施加合理上限，避免遇丢包黑洞长期挂死。
			if _, hasDL := ctx.Deadline(); !hasDL {
				attempt, cancel = context.WithTimeout(ctx, defaultDialAttemptBudget*2)
			}
		}
		conn, err := out.DialContext(attempt, network, dest)
		if cancel != nil {
			cancel()
		}
		if err == nil {
			if d.IsClosed() {
				_ = conn.Close()
				return nil, ErrDialerClosed
			}
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if d.IsClosed() {
			return nil, fmt.Errorf("%w：%s", ErrDialerClosed, scrubErrorWithHosts(err.Error(), cfg, scrubHosts...))
		}
		if index == len(fallbacks) || isNonRetryableProxyDialError(err) {
			if errors.Is(err, ErrDialerClosed) {
				return nil, fmt.Errorf("%w：%s", ErrDialerClosed, scrubErrorWithHosts(err.Error(), cfg, scrubHosts...))
			}
			if errors.Is(err, net.ErrClosed) {
				return nil, fmt.Errorf("经由代理连接失败（%w）：%s", net.ErrClosed, scrubErrorWithHosts(err.Error(), cfg, scrubHosts...))
			}
			return nil, fmt.Errorf("经由代理连接失败：%s", scrubErrorWithHosts(err.Error(), cfg, scrubHosts...))
		}
		out = fallbacks[index]
	}
}

// HTTPTransport 返回已注入本原生拨号器的安全 *http.Transport（严禁读取系统环境代理）。
func (d *Dialer) HTTPTransport(base *http.Transport) *http.Transport {
	var tr *http.Transport
	if base != nil {
		tr = base.Clone()
	} else {
		tr = &http.Transport{
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		}
	}
	tr.Proxy = nil
	tr.DialContext = d.DialContext
	return tr
}

// ProbeHTTP 经由本原生拨号器探测目标网址连通性，返回毫秒延迟、HTTP 状态码与脱敏错误。
func (d *Dialer) ProbeHTTP(ctx context.Context, targetURL string, timeout time.Duration) (int, int, error) {
	latMs, statusCode, _, err := d.ProbeHTTPWithLocation(ctx, targetURL, timeout)
	return latMs, statusCode, err
}

// ProbeHTTPWithLocation 经由本原生拨号器探测目标网址连通性，并额外返回重定向响应头 Location 供上层判别风控或劫持跳转。
func (d *Dialer) ProbeHTTPWithLocation(ctx context.Context, targetURL string, timeout time.Duration) (int, int, string, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	target := strings.TrimSpace(targetURL)
	if target == "" {
		target = ColabHealthTestURL
	}
	tr := d.HTTPTransport(nil)
	tr.DisableKeepAlives = true
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		return 0, 0, "", fmt.Errorf("构造测活请求失败：%s", SanitizeError(err.Error(), 120))
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; colab-nexus-v2-probe/2.0)")

	start := time.Now()
	resp, err := client.Do(req)
	elapsedMs := int(time.Since(start).Milliseconds())
	if elapsedMs < 1 {
		elapsedMs = 1
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || osTimeout(err) {
			return 0, 0, "", fmt.Errorf("经代理探测超时（超过 %.0f 秒）", timeout.Seconds())
		}
		return 0, 0, "", fmt.Errorf("代理连通失败：%s", d.scrubError(err.Error()))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	return elapsedMs, resp.StatusCode, strings.TrimSpace(resp.Header.Get("Location")), nil
}

func (d *Dialer) scrubError(raw string) string {
	if d == nil {
		return SanitizeError(raw, 220)
	}
	d.mu.RLock()
	cfg := d.cfg
	hosts := d.scrubHosts
	d.mu.RUnlock()
	return scrubErrorWithHosts(raw, cfg, hosts...)
}

// Config 返回当前拨号器正在使用的规范化配置副本。
func (d *Dialer) Config() NodeConfig {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.cfg
}

// IsClosed 返回当前原生代理拨号器是否已关闭，供上层快速识别失效句柄。
func (d *Dialer) IsClosed() bool {
	if d == nil {
		return true
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.closed || d.outbound == nil
}

// Close 幂等关闭内嵌 sing-box 实例并释放所有协程与套接字资源。
func (d *Dialer) Close() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	inst := d.instance
	d.instance = nil
	d.outbound = nil
	d.fallbacks = nil
	d.mu.Unlock()
	if inst != nil {
		return inst.Close()
	}
	return nil
}

// orderPublicAddrsIPv4First 对已通过 SSRF 校验的解析地址执行 Unmap 去重并按 IPv4 优先、IPv6 兜底排序（各自保持原始顺序）。
func orderPublicAddrsIPv4First(addrs []netip.Addr) []netip.Addr {
	if len(addrs) == 0 {
		return nil
	}
	v4 := make([]netip.Addr, 0, len(addrs))
	v6 := make([]netip.Addr, 0, len(addrs))
	seen := make(map[netip.Addr]struct{}, len(addrs))
	for _, a := range addrs {
		u := a.Unmap()
		if !u.IsValid() {
			continue
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		if u.Is4() {
			v4 = append(v4, u)
		} else {
			v6 = append(v6, u)
		}
	}
	return append(v4, v6...)
}

// computeDialAttemptBudget 为多 IP 候补拨号计算单次尝试超时预算：
// 剩余总预算充裕时优先保障当前出口至少获得 2 秒（且不超过剩余一半和 5 秒上限），
// 避免大量候补 IP 均分总时长把健康首 IP 切成几百毫秒误杀；
// 当剩余预算本就低于保底下限时，按剩余一半尝试以便留出时间切换至后续候补出口。
func computeDialAttemptBudget(remaining time.Duration, fallbacksLeft int) time.Duration {
	if remaining <= 0 {
		return 0
	}
	if fallbacksLeft <= 0 {
		return remaining
	}
	budget := remaining / 2
	if remaining > minDialAttemptBudget && budget < minDialAttemptBudget {
		budget = minDialAttemptBudget
	}
	if budget > defaultDialAttemptBudget {
		budget = defaultDialAttemptBudget
	}
	if budget > remaining {
		budget = remaining
	}
	return budget
}

// selectPreferredPublicAddr 从已通过 SSRF 校验的解析结果中严格优先选择公网 IPv4（防止仅 IPv4 云主机锁死 IPv6 秒报 network is unreachable），
// 仅当全部解析地址均为 IPv6 时才退回首个 IPv6 地址。
func selectPreferredPublicAddr(addrs []netip.Addr) (netip.Addr, bool) {
	ordered := orderPublicAddrsIPv4First(addrs)
	if len(ordered) == 0 {
		return netip.Addr{}, false
	}
	return ordered[0], true
}

func translateSingboxError(err error, cfg NodeConfig, extraHosts ...string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, C.ErrQUICNotIncluded) || strings.Contains(err.Error(), "QUIC is not included") {
		return errors.New("当前二进制未启用 with_quic 构建标签，暂无法直接拨号 Hysteria2/TUIC（请使用 -tags \"with_quic,with_utls\" 编译）")
	}
	if strings.Contains(strings.ToLower(err.Error()), "utls") && strings.Contains(strings.ToLower(err.Error()), "not included") {
		return errors.New("当前二进制未启用 with_utls 构建标签，暂不支持 uTLS/Reality 指纹伪装（请使用 -tags \"with_quic,with_utls\" 编译）")
	}
	return fmt.Errorf("初始化原生代理拨号器失败：%s", scrubErrorWithHosts(err.Error(), cfg, extraHosts...))
}

// isNonRetryableProxyDialError 判定是否为确定性的代理协议鉴权失败或证书校验错误，
// 命中时不再无谓遍历剩余候补 IP，避免将同一坏凭据请求放大至 5 倍。
func isNonRetryableProxyDialError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, kw := range []string{
		"incorrect user name or password",
		"authentication failed",
		"authentication required",
		"proxy authentication",
		"invalid user",
		"bad password",
		"x509:",
		"unknown authority",
		"certificate has expired",
		"certificate is not valid",
		"tls: bad certificate",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// startSingboxInstance 创建并启动内嵌 sing-box 实例，并兜底拦截上游内核可能抛出的任意异常崩溃，
// 避免畸形节点配置在初始化阶段击穿调用进程。
func startSingboxInstance(boxCtx context.Context, boxOpts option.Options, cfg NodeConfig, scrubHosts []string) (inst *box.Box, err error) {
	defer func() {
		if r := recover(); r != nil {
			if inst != nil {
				_ = inst.Close()
				inst = nil
			}
			err = fmt.Errorf("初始化原生代理拨号器发生异常，已安全拦截：%s", scrubErrorWithHosts(fmt.Sprint(r), cfg, scrubHosts...))
		}
	}()
	inst, err = box.New(box.Options{
		Context: boxCtx,
		Options: boxOpts,
	})
	if err != nil {
		return nil, translateSingboxError(err, cfg, scrubHosts...)
	}
	if err = inst.Start(); err != nil {
		_ = inst.Close()
		return nil, translateSingboxError(err, cfg, scrubHosts...)
	}
	return inst, nil
}
