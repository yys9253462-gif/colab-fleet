// 包 proxycore 实现零外部子进程的原生代理拨号、全格式订阅解析、地区识别与安全防护。
package proxycore

import (
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// EngineName 为原生内嵌代理内核名称。
	EngineName = "sing-box"
	// EngineVersion 为当前代码级集成的 sing-box 版本号。
	EngineVersion = "1.14.8"

	// MaxSubscriptionBytes 限制远程订阅响应最大下载体积为 4 MB，防范内存耗尽攻击。
	MaxSubscriptionBytes = 4 * 1024 * 1024
	// SubscriptionFetchTimeout 为远程订阅拉取总超时上限。
	SubscriptionFetchTimeout = 15 * time.Second
	// MaxSubscriptionRedirects 限制远程订阅手工重定向最大跳数（每跳均复核 SSRF）。
	MaxSubscriptionRedirects = 3
	// MaxNodesPerSubscription 限制单条订阅源最多入库节点数。
	MaxNodesPerSubscription = 600
	// ColabHealthTestURL 为默认谷歌 Colab 连通性测活地址。
	ColabHealthTestURL = "https://colab.research.google.com/favicon.ico"

	ssPluginOptsMaxLen = 512
)

// BuildInfo 描述原生代理内核的编译特性与版本信息。
type BuildInfo struct {
	EngineName    string `json:"engine_name"`
	EngineVersion string `json:"engine_version"`
	QUICEnabled   bool   `json:"quic_enabled"`
	UTLSEnabled   bool   `json:"utls_enabled"`
}

// CurrentBuildInfo 返回当前二进制内置代理内核的版本与特性标签状态。
func CurrentBuildInfo() BuildInfo {
	return BuildInfo{
		EngineName:    EngineName,
		EngineVersion: EngineVersion,
		QUICEnabled:   HasQUICSupport,
		UTLSEnabled:   HasUTLSSupport,
	}
}

// NodeConfig 存储单个代理节点规范化后的完整协议与传输配置（加密落库，绝不明文回传前端）。
type NodeConfig struct {
	Protocol string `json:"protocol"`
	Server   string `json:"server"`
	Port     int    `json:"port"`

	UUID           string `json:"uuid,omitempty"`
	Flow           string `json:"flow,omitempty"`
	Encryption     string `json:"encryption,omitempty"`
	PacketEncoding string `json:"packet_encoding,omitempty"`

	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`

	Method     string `json:"method,omitempty"`
	Plugin     string `json:"plugin,omitempty"`
	PluginOpts string `json:"plugin_opts,omitempty"`

	Security string `json:"security,omitempty"`
	AlterID  int    `json:"alter_id,omitempty"`

	TLS              bool     `json:"tls,omitempty"`
	SNI              string   `json:"sni,omitempty"`
	Insecure         bool     `json:"insecure,omitempty"`
	ALPN             []string `json:"alpn,omitempty"`
	Fingerprint      string   `json:"fingerprint,omitempty"`
	RealityPublicKey string   `json:"reality_public_key,omitempty"`
	RealityShortID   string   `json:"reality_short_id,omitempty"`

	Network               string            `json:"network,omitempty"`
	WSPath                string            `json:"ws_path,omitempty"`
	WSHost                string            `json:"ws_host,omitempty"`
	WSHeaders             map[string]string `json:"ws_headers,omitempty"`
	WSMaxEarlyData        int               `json:"ws_max_early_data,omitempty"`
	WSEarlyDataHeaderName string            `json:"ws_early_data_header_name,omitempty"`

	GRPCServiceName string `json:"grpc_service_name,omitempty"`

	HTTPUpgradePath    string            `json:"httpupgrade_path,omitempty"`
	HTTPUpgradeHost    string            `json:"httpupgrade_host,omitempty"`
	HTTPUpgradeHeaders map[string]string `json:"httpupgrade_headers,omitempty"`

	HTTPPath    string            `json:"http_path,omitempty"`
	HTTPHosts   []string          `json:"http_hosts,omitempty"`
	HTTPMethod  string            `json:"http_method,omitempty"`
	HTTPHeaders map[string]string `json:"http_headers,omitempty"`

	Obfs                  string   `json:"obfs,omitempty"`
	ObfsPassword          string   `json:"obfs_password,omitempty"`
	UpMbps                int      `json:"up_mbps,omitempty"`
	DownMbps              int      `json:"down_mbps,omitempty"`
	ServerPorts           []string `json:"server_ports,omitempty"`
	HopPorts              []string `json:"hop_ports,omitempty"`
	HopInterval           string   `json:"hop_interval,omitempty"`
	Hy2SinglePortFallback bool     `json:"hy2_single_port_fallback,omitempty"`

	CongestionControl string `json:"congestion_control,omitempty"`
	UDPRelayMode      string `json:"udp_relay_mode,omitempty"`
	ZeroRTTHandshake  bool   `json:"zero_rtt_handshake,omitempty"`
}

// NormalizedNode 表示通过安全校验与地区归类后的统一代理节点模型。
type NormalizedNode struct {
	Name             string     `json:"name"`
	Protocol         string     `json:"protocol"`
	RegionCode       string     `json:"region_code"`
	RegionLabel      string     `json:"region_label"`
	RegionFlag       string     `json:"region_flag"`
	ColabRecommended bool       `json:"colab_recommended"`
	Server           string     `json:"server"`
	Port             int        `json:"port"`
	Config           NodeConfig `json:"config"`
}

// ParseResult 汇总一次订阅解析的节点列表与分项跳过统计，用于精准中文诊断。
type ParseResult struct {
	Nodes                  []NormalizedNode
	NodeLimitExceeded      bool // 超限的订阅不会返回部分节点
	DetectedFormat         string
	DetectedFormatLabel    string
	TotalCandidates        int
	SkippedTotal           int
	SkippedPolicyGroups    int
	SkippedFakeNodes       int
	SkippedUnsafeNodes     int
	SkippedUnsupported     int
	SkippedVLESSEncryption int
}

var (
	validDurationRE = regexp.MustCompile(`^\d+(?:ms|s|m|h)$`)
	portRangeRE     = regexp.MustCompile(`^(\d{1,5})\s*[:\-]\s*(\d{1,5})$`)
	httpMethodRE    = regexp.MustCompile(`^[A-Z]{2,12}$`)

	sensitiveErrRules = []struct {
		re   *regexp.Regexp
		repl string
	}{
		{regexp.MustCompile(`(?i)((?:https?|socks5h?|vless|vmess|trojan|ss|hysteria2|hy2|tuic|anytls)://)[^\s"'<>()（）\[\]{}/?#，。；,;]+@`), `${1}***:***@`},
		// 通用 HTTP(S) 网络地址路径、查询串与片段脱敏兜底：保留协议与主机端口，隐去路径令牌与非标查询参数。
		{regexp.MustCompile(`(?i)(https?://(?:[^\s"'<>()（）\[\]{}/?#，。；,;]+@)?(?:[^\s"'<>()（）\[\]{}/?#，。；,;]+|\[[0-9a-fA-F:]+\](?::\d+)?))(?:/[^\s"'<>()（）\[\]{}?#，。；]+(?:\?[^\s"'<>()（）\[\]{}，。；]*)?(?:#[^\s"'<>()（）\[\]{}，。；]*)?|/?\?[^\s"'<>()（）\[\]{}，。；]*|/?#[^\s"'<>()（）\[\]{}，。；]*)`), `${1}/***`},
		{regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`), `***-uuid-***`},
		{regexp.MustCompile(`(?i)\b((?:Bearer|Basic|Token)\s+)[A-Za-z0-9\-_.=+/]{6,}`), `${1}***`},
		{regexp.MustCompile(`(?i)\b((?:password|passwd|pwd|secret|token|uuid|pbk|auth|key|api[_-]?key)\s*[:=]\s*['"]?)([^\s'",;&}{]+)`), `${1}***`},
		{regexp.MustCompile(`(密码\s*[:：]?\s*)([^\s'",;，。]+)`), `${1}***`},
		{regexp.MustCompile(`[A-Za-z]:\\[^\s'",;]+`), `[已脱敏路径]`},
		{regexp.MustCompile(`(?:/opt/colab-nexus|/root|/home/[^/\s'",;]+|/Users/[^/\s'",;]+|/etc|/proc|/var/lib|/var/run)(?:/[^\s'",;]*)?`), `[已脱敏路径]`},
	}
)

// IsUnsupportedVLESSEncryption 判定 VLESS 节点是否配置了不支持的后量子或非 none 原生加密。
func IsUnsupportedVLESSEncryption(raw string) bool {
	cleaned := strings.TrimSpace(raw)
	return cleaned != "" && !strings.EqualFold(cleaned, "none")
}

// SanitizeVLESSFlow 严格按白名单校验 VLESS 流控参数，放行大小写无关的 xtls-rprx-vision 及 xtls-rprx-vision-udp443 并统一归一化。
func SanitizeVLESSFlow(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "xtls-rprx-vision", "xtls-rprx-vision-udp443":
		return "xtls-rprx-vision"
	default:
		return ""
	}
}

// SanitizeUTLSFingerprint 按 sing-box v1.14.8 uTLSClientHelloID 官方白名单归一化客户端指纹。
// 禁用词（none/disable/false/0）或未知非法值在普通 TLS 场景下安全剥离为空串（退回标准 TLS），
// 在 Reality 场景（forReality=true）下自动回退至 "chrome"，杜绝 unknown uTLS fingerprint 启动失败。
func SanitizeUTLSFingerprint(raw string, forReality bool) string {
	cleaned := strings.ToLower(strings.TrimSpace(raw))
	switch cleaned {
	case "", "none", "disable", "disabled", "false", "0":
		if forReality {
			return "chrome"
		}
		return ""
	case "chrome", "chrome_psk", "chrome_psk_shuffle", "chrome_padding_psk_shuffle", "chrome_pq", "chrome_pq_psk",
		"firefox", "edge", "safari", "360", "qq", "ios", "android", "random", "randomized":
		return cleaned
	case "chrome_auto":
		return "chrome"
	case "firefox_auto":
		return "firefox"
	case "edge_auto":
		return "edge"
	case "safari_auto":
		return "safari"
	case "360_auto":
		return "360"
	case "qq_auto":
		return "qq"
	case "ios_auto":
		return "ios"
	case "randomizedalpn", "randomizednoalpn":
		return "randomized"
	default:
		if forReality {
			return "chrome"
		}
		return ""
	}
}

// SanitizeSSPlugin 严格按白名单校验 Shadowsocks SIP003 插件，严防任意可执行路径与本地证书路径注入。
// 同时兼容 Clash 常见的 plugin: obfs / simple-obfs 写法与 v2ray-plugin 全入口参数清洗，
// 统一规范化为 sing-box 内置插件名与安全参数白名单。
func SanitizeSSPlugin(pluginRaw, optsRaw string) (string, string) {
	plugin := strings.ToLower(strings.TrimSpace(pluginRaw))
	switch plugin {
	case "obfs", "simple-obfs", "obfs-local":
		plugin = "obfs-local"
	case "v2ray-plugin":
		plugin = "v2ray-plugin"
	default:
		return "", ""
	}
	opts := strings.TrimSpace(optsRaw)
	if opts == "" || len(opts) > ssPluginOptsMaxLen || hasControlChars(opts) {
		return plugin, ""
	}
	switch plugin {
	case "obfs-local":
		opts = normalizeObfsPluginOpts(opts)
	case "v2ray-plugin":
		opts = normalizeV2RayPluginOpts(opts)
	}
	if len(opts) > ssPluginOptsMaxLen {
		return plugin, ""
	}
	return plugin, opts
}

type sip003OptPair struct {
	key    string
	val    string
	hasVal bool
}

// parseSIP003PluginOpts 严格按 SIP003 反斜杠转义语义解析插件参数串，
// 彻底杜绝攻击者使用 c\ert=/etc/passwd 或转义分号绕过参数键白名单检查。
func parseSIP003PluginOpts(raw string) []sip003OptPair {
	var pairs []sip003OptPair
	n := len(raw)
	for i := 0; i < n; {
		for i < n && (raw[i] == ';' || raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		var kb strings.Builder
		hasEq := false
		malformed := false
		for i < n {
			ch := raw[i]
			if ch == '=' {
				hasEq = true
				i++
				break
			}
			if ch == ';' {
				i++
				break
			}
			if ch == '\\' {
				i++
				if i >= n {
					malformed = true
					break
				}
				ch = raw[i]
			}
			kb.WriteByte(ch)
			i++
		}
		if malformed {
			break
		}
		key := strings.TrimSpace(kb.String())
		if !hasEq {
			if key != "" {
				pairs = append(pairs, sip003OptPair{key: key, hasVal: false})
			}
			continue
		}
		var vb strings.Builder
		for i < n {
			ch := raw[i]
			if ch == ';' {
				i++
				break
			}
			if ch == '\\' {
				i++
				if i >= n {
					malformed = true
					break
				}
				ch = raw[i]
			}
			vb.WriteByte(ch)
			i++
		}
		if malformed {
			break
		}
		if key != "" {
			pairs = append(pairs, sip003OptPair{key: key, val: strings.TrimSpace(vb.String()), hasVal: true})
		}
	}
	return pairs
}

// escapeSIP003Value 按 SIP003 约定转义值中的反斜杠、分号与等号，防止单字段值注出伪造新键（如 host=a;cert=/etc/passwd）。
func escapeSIP003Value(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if ch == '\\' || ch == ';' || ch == '=' {
			b.WriteByte('\\')
		}
		b.WriteByte(ch)
	}
	return b.String()
}

// normalizeV2RayPluginOpts 对 Shadowsocks v2ray-plugin 实施严格参数键白名单与值规范化：
// 明确禁止 cert / certRaw 等任意本地文件读取或自定义证书注入参数；
// 仅放行 mode（限 websocket）、host、path、tls、mux，并在全入口统一省略 tls=false 与规范化 mux 布尔值为 1/0。
func normalizeV2RayPluginOpts(raw string) string {
	pairs := parseSIP003PluginOpts(raw)
	if len(pairs) == 0 {
		return ""
	}
	var (
		modeVal string
		hostVal string
		pathVal string
		tlsOn   bool
		hasMux  bool
		muxVal  string
	)
	for _, p := range pairs {
		lk := strings.ToLower(strings.TrimSpace(p.key))
		switch lk {
		case "mode":
			if p.hasVal && strings.EqualFold(strings.TrimSpace(p.val), "websocket") {
				modeVal = "websocket"
			}
		case "host":
			if p.hasVal {
				v := strings.TrimSpace(p.val)
				if v != "" && !hasControlChars(v) {
					hostVal = v
				}
			}
		case "path":
			if p.hasVal {
				v := strings.TrimSpace(p.val)
				if v != "" && !hasControlChars(v) {
					pathVal = v
				}
			}
		case "tls":
			if !p.hasVal {
				tlsOn = true
				continue
			}
			switch strings.ToLower(strings.TrimSpace(p.val)) {
			case "1", "true", "yes", "on":
				tlsOn = true
			case "", "0", "false", "no", "off":
				// sing-box v2ray-plugin 只要存在 tls 键即强制启用加密，假值必须彻底清除该键。
				tlsOn = false
			}
		case "mux":
			if !p.hasVal {
				hasMux = true
				muxVal = "1"
				continue
			}
			lv := strings.ToLower(strings.TrimSpace(p.val))
			switch lv {
			case "true", "yes", "on":
				hasMux = true
				muxVal = "1"
			case "false", "no", "off":
				hasMux = true
				muxVal = "0"
			default:
				if iv, err := strconv.Atoi(lv); err == nil && iv >= 0 && iv <= 1024 {
					hasMux = true
					muxVal = strconv.Itoa(iv)
				}
			}
		default:
			// 非白名单键（含 cert、certRaw、loglevel 等）一律静默剥离，严防本地文件探测与非法选项注入。
		}
	}

	out := make([]string, 0, 5)
	if hostVal != "" {
		out = append(out, "host="+escapeSIP003Value(hostVal))
	}
	if modeVal != "" {
		out = append(out, "mode="+modeVal)
	}
	if hasMux {
		out = append(out, "mux="+muxVal)
	}
	if pathVal != "" {
		out = append(out, "path="+escapeSIP003Value(pathVal))
	}
	if tlsOn {
		out = append(out, "tls=true")
	}
	return strings.Join(out, ";")
}

// normalizeObfsPluginOpts 按白名单将 Clash/SIP003 obfs 选项键（mode/host）规范化为 obfs-local 键名（obfs/obfs-host）。
func normalizeObfsPluginOpts(raw string) string {
	pairs := parseSIP003PluginOpts(raw)
	if len(pairs) == 0 {
		return ""
	}
	var (
		explicitObfs     string
		fallbackObfs     string
		explicitObfsHost string
		fallbackObfsHost string
	)
	for _, p := range pairs {
		if !p.hasVal {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(p.key))
		v := strings.TrimSpace(p.val)
		if v == "" || hasControlChars(v) {
			continue
		}
		switch lk {
		case "obfs":
			if lv := strings.ToLower(v); lv == "http" || lv == "tls" {
				explicitObfs = lv
			}
		case "mode":
			if lv := strings.ToLower(v); lv == "http" || lv == "tls" {
				fallbackObfs = lv
			}
		case "obfs-host":
			explicitObfsHost = v
		case "host":
			fallbackObfsHost = v
		}
	}
	obfsMode := explicitObfs
	if obfsMode == "" {
		obfsMode = fallbackObfs
	}
	obfsHost := explicitObfsHost
	if obfsHost == "" {
		obfsHost = fallbackObfsHost
	}
	out := make([]string, 0, 2)
	if obfsMode != "" {
		out = append(out, "obfs="+obfsMode)
	}
	if obfsHost != "" {
		out = append(out, "obfs-host="+escapeSIP003Value(obfsHost))
	}
	return strings.Join(out, ";")
}

// ParseServerPortsList 解析 Hysteria2 端口跳跃区间列表，返回规范化区间（start:end）及首个合法端口。
func ParseServerPortsList(items []string) ([]string, int) {
	var valid []string
	firstPort := 0
	for _, raw := range items {
		for _, seg := range strings.Split(raw, ",") {
			item := strings.TrimSpace(seg)
			if item == "" {
				continue
			}
			if m := portRangeRE.FindStringSubmatch(item); len(m) == 3 {
				p1, ok1 := parsePortString(m[1])
				p2, ok2 := parsePortString(m[2])
				if ok1 && ok2 && p1 <= p2 {
					valid = append(valid, fmt.Sprintf("%d:%d", p1, p2))
					if firstPort == 0 {
						firstPort = p1
					}
				}
				continue
			}
			if single, ok := parsePortString(item); ok {
				valid = append(valid, fmt.Sprintf("%d:%d", single, single))
				if firstPort == 0 {
					firstPort = single
				}
			}
		}
	}
	return valid, firstPort
}

// SanitizeError 对代理拉取、校验、拨号或测活中的异常文案执行强脱敏，严防敏感凭据和路径泄露。
func SanitizeError(raw string, maxLen int) string {
	if maxLen <= 0 {
		maxLen = 220
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range strings.TrimSpace(raw) {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	text := strings.Join(strings.Fields(b.String()), " ")
	if text == "" {
		return ""
	}
	for _, rule := range sensitiveErrRules {
		text = rule.re.ReplaceAllString(text, rule.repl)
	}
	runes := []rune(text)
	if len(runes) > maxLen {
		if maxLen > 3 {
			return string(runes[:maxLen-3]) + "..."
		}
		return string(runes[:maxLen])
	}
	return text
}

// ScrubSecrets 从错误文本中主动抹除节点自身凭据与服务器地址后再执行通用脱敏。
func ScrubSecrets(raw string, cfg NodeConfig) string {
	return scrubErrorWithHosts(raw, cfg)
}

// scrubErrorWithHosts 擦除节点敏感凭据、节点原始主机及全部已锁定公网地址（替换为 MaskServer 脱敏形式）。
func scrubErrorWithHosts(raw string, cfg NodeConfig, extraHosts ...string) string {
	text := raw
	for _, secret := range []string{
		cfg.Password,
		cfg.UUID,
		cfg.Username,
		cfg.ObfsPassword,
		cfg.RealityPublicKey,
		cfg.RealityShortID,
	} {
		s := strings.TrimSpace(secret)
		if len(s) >= 3 {
			text = strings.ReplaceAll(text, s, "***")
		}
	}

	scrubHostCandidates := append([]string(nil), extraHosts...)
	if strings.TrimSpace(cfg.PluginOpts) != "" {
		for _, pair := range parseSIP003PluginOpts(cfg.PluginOpts) {
			if !pair.hasVal {
				continue
			}
			lk := strings.ToLower(strings.TrimSpace(pair.key))
			if (lk == "host" || lk == "obfs-host") && strings.TrimSpace(pair.val) != "" {
				scrubHostCandidates = append(scrubHostCandidates, pair.val)
			}
		}
	}
	hosts := collectScrubHosts(cfg.Server, scrubHostCandidates...)
	for _, host := range hosts {
		masked := MaskServer(host)
		if masked != "" && masked != host {
			text = replaceHostToken(text, host, masked)
		}
	}
	return SanitizeError(text, 220)
}

// collectScrubHosts 收集节点原始主机及所有已解析/锁定公网地址并按长度降序去重，避免短串误伤长地址。
func collectScrubHosts(primary string, extra ...string) []string {
	seen := make(map[string]struct{}, len(extra)+2)
	out := make([]string, 0, len(extra)+2)
	add := func(raw string) {
		clean := strings.TrimSuffix(strings.Trim(strings.TrimSpace(raw), "[]"), ".")
		if clean == "" {
			return
		}
		key := strings.ToLower(clean)
		if _, dup := seen[key]; !dup {
			seen[key] = struct{}{}
			out = append(out, clean)
		}
		if addr, err := netip.ParseAddr(clean); err == nil {
			norm := addr.Unmap().String()
			nKey := strings.ToLower(norm)
			if _, dup := seen[nKey]; !dup {
				seen[nKey] = struct{}{}
				out = append(out, norm)
			}
		}
	}
	add(primary)
	for _, h := range extra {
		add(h)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

// replaceHostToken 在保留主机词边界的前提下将错误文本中的完整主机名或公网地址替换为脱敏文本（ASCII 不区分大小写）。
func replaceHostToken(text, host, repl string) string {
	if text == "" || host == "" {
		return text
	}
	isV6 := strings.Contains(host, ":")
	asciiHost := true
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			asciiHost = false
			break
		}
	}
	if !asciiHost {
		return strings.ReplaceAll(text, host, repl)
	}

	hLen := len(host)
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		if i+hLen <= len(text) && asciiEqualFold(text[i:i+hLen], host) && hostBoundaryOK(text, i, i+hLen, isV6) {
			b.WriteString(repl)
			i += hLen
			continue
		}
		b.WriteByte(text[i])
		i++
	}
	return b.String()
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func isASCIIAlphaNum(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
}

func isHexOrColon(ch byte) bool {
	return (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F') || ch == ':'
}

func hostBoundaryOK(text string, start, end int, isV6 bool) bool {
	if start > 0 {
		prev := text[start-1]
		if isV6 {
			if isHexOrColon(prev) {
				return false
			}
		} else if isASCIIAlphaNum(prev) || prev == '.' || prev == '-' {
			return false
		}
	}
	if end < len(text) {
		next := text[end]
		if isV6 {
			if isHexOrColon(next) {
				return false
			}
		} else {
			if isASCIIAlphaNum(next) || next == '-' {
				return false
			}
			// 若紧随句点且句点后仍有字母数字（如更大域名或更长地址），说明当前仅为前缀片段，跳过误伤。
			if next == '.' && end+1 < len(text) && isASCIIAlphaNum(text[end+1]) {
				return false
			}
		}
	}
	return true
}

// MaskSubscriptionURL 脱敏订阅链接：保留协议与主机，隐去内嵌账密、查询令牌与敏感路径段。
func MaskSubscriptionURL(rawURL string) string {
	clean := strings.TrimSpace(rawURL)
	if clean == "" {
		return ""
	}
	u, err := url.Parse(clean)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return "***"
	}
	host := u.Hostname()
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	portPart := ""
	if p := u.Port(); p != "" {
		portPart = ":" + p
	}
	maskedPath := ""
	if u.Path != "" && u.Path != "/" {
		var segs []string
		for _, s := range strings.Split(u.Path, "/") {
			if s != "" {
				segs = append(segs, s)
			}
		}
		if len(segs) >= 2 && isSafeSubscriptionPathPrefix(segs[0]) {
			maskedPath = "/" + segs[0] + "/***"
		} else if len(segs) >= 1 {
			maskedPath = "/***"
		}
	}
	queryHint := ""
	if u.RawQuery != "" {
		queryHint = "?***"
	}
	return fmt.Sprintf("%s://%s%s%s%s", u.Scheme, host, portPart, maskedPath, queryHint)
}

// MaskServer 脱敏代理服务器地址：IPv4 隐去后两段，IPv6 隐去后段，域名隐去前缀主机段。
func MaskServer(server string) string {
	clean := strings.Trim(strings.TrimSpace(server), "[]")
	if clean == "" {
		return ""
	}
	if addr, err := netip.ParseAddr(clean); err == nil {
		if addr.Is4() {
			b := addr.As4()
			return fmt.Sprintf("%d.%d.*.*", b[0], b[1])
		}
		segs := strings.Split(addr.String(), ":")
		if len(segs) >= 2 {
			return segs[0] + ":" + segs[1] + ":****"
		}
		return "****"
	}
	labels := strings.Split(clean, ".")
	if len(labels) >= 3 {
		head := maskHead(labels[0])
		return head + "." + strings.Join(labels[len(labels)-2:], ".")
	}
	if len(labels) == 2 {
		return maskHead(labels[0]) + "." + labels[1]
	}
	return maskHead(clean)
}

// BuildEmptySubscriptionDiagnostic 为空解析结果生成可读中文诊断文案，帮助快速定位原因。
func BuildEmptySubscriptionDiagnostic(res ParseResult, isSync bool) string {
	prefix := ""
	if isSync {
		prefix = "远程订阅同步失败："
	}
	if res.NodeLimitExceeded {
		return fmt.Sprintf("%s每个订阅最多支持 %d 个有效节点。去重后仍超出上限，本次未更改节点列表。请精简或拆分订阅后重试。", prefix, MaxNodesPerSubscription)
	}
	switch res.DetectedFormat {
	case "empty":
		return prefix + "订阅返回内容为空，未获取到任何节点。请检查订阅链接是否有效、套餐是否过期或网络是否被阻断。"
	case "html":
		return prefix + "订阅地址返回了 HTML 网页内容而非节点配置（常见原因：机场开启防爬校验、链接需登录或订阅已失效）。请先在浏览器核对订阅链接，或直接复制节点文本粘贴导入。"
	case "unknown_json":
		return prefix + "识别为非节点 JSON 响应（未包含 sing-box/Xray 的 outbounds 节点列表或节点数组），疑似订阅令牌失效或机场返回错误提示。"
	}

	var parts []string
	if res.SkippedPolicyGroups > 0 {
		parts = append(parts, fmt.Sprintf("策略组/内置出站 %d 条", res.SkippedPolicyGroups))
	}
	if res.SkippedFakeNodes > 0 {
		parts = append(parts, fmt.Sprintf("机场公告/流量伪节点 %d 条", res.SkippedFakeNodes))
	}
	if res.SkippedUnsafeNodes > 0 {
		parts = append(parts, fmt.Sprintf("私网/回环/云元数据安全拦截 %d 条", res.SkippedUnsafeNodes))
	}
	if res.SkippedVLESSEncryption > 0 {
		parts = append(parts, fmt.Sprintf("VLESS 原生后量子加密（encryption 参数）暂不支持 %d 条", res.SkippedVLESSEncryption))
	}
	other := res.SkippedUnsupported - res.SkippedVLESSEncryption
	if other > 0 {
		parts = append(parts, fmt.Sprintf("不支持协议或畸形条目 %d 条", other))
	}
	if len(parts) > 0 {
		return fmt.Sprintf(
			"%s未解析到任何安全可用的公网代理节点（识别格式：%s；已跳过：%s）。支持格式：sing-box JSON、Xray JSON、Clash YAML、Base64 订阅及主流分享链接。",
			prefix,
			res.DetectedFormatLabel,
			strings.Join(parts, "、"),
		)
	}
	return fmt.Sprintf(
		"%s未解析到任何安全可用的公网代理节点（识别格式：%s，有效节点列表为空）。请确认订阅格式为 sing-box JSON、Xray JSON、Clash YAML、Base64 或主流节点分享链接。",
		prefix,
		res.DetectedFormatLabel,
	)
}

// isSafeSubscriptionPathPrefix 仅放行不含私密令牌语义的固定公共路径前缀，防止首段令牌明文暴露。
func isSafeSubscriptionPathPrefix(seg string) bool {
	switch strings.ToLower(strings.TrimSpace(seg)) {
	case "api", "v1", "v2", "sub", "subscribe", "client", "link", "clash", "singbox", "sing-box", "v2ray", "nodes", "config", "profile":
		return true
	default:
		return false
	}
}

func maskHead(s string) string {
	runes := []rune(s)
	if len(runes) > 2 {
		return string(runes[:2]) + "***"
	}
	return "***"
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func parsePortString(raw string) (int, bool) {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < 1 || v > 65535 {
		return 0, false
	}
	return v, true
}
