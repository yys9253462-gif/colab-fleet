// 包 proxycore 的主流多协议分享链接解析器（vless/vmess/trojan/ss/hysteria2/hy2/tuic/anytls/socks5/http）。
package proxycore

import (
	"encoding/json"
	"net/url"
	"strings"
)

// parseShareURI 解析单行主流节点分享链接并返回跳过原因码。
func parseShareURI(rawLine string) (*NormalizedNode, string) {
	line := strings.TrimSpace(rawLine)
	idx := strings.Index(line, "://")
	if idx <= 0 {
		return nil, skipUnsupported
	}
	scheme := strings.ToLower(strings.TrimSpace(line[:idx]))

	switch scheme {
	case "vmess":
		return parseVMessURI(line[idx+3:])
	case "ss":
		return parseShadowsocksURI(line[idx+3:])
	}

	if _, ok := clashProtoMap[scheme]; !ok {
		return nil, skipUnsupported
	}
	var hostHopPorts []string
	parseTarget := line
	if scheme == "hy2" || scheme == "hysteria2" {
		parseTarget, hostHopPorts = preprocessHy2PortRangeURI(line)
	}
	u, err := url.Parse(parseTarget)
	if err != nil {
		return nil, skipUnsupported
	}
	server := strings.TrimSpace(u.Hostname())
	rawPort := strings.TrimSpace(u.Port())
	port, portOK := parsePortString(rawPort)
	isHy2Scheme := scheme == "hy2" || scheme == "hysteria2"
	if server == "" || (!portOK && !(isHy2Scheme && rawPort == "")) {
		if server != "" && ValidateServerSafe(server) != nil {
			return nil, skipUnsafe
		}
		return nil, skipUnsupported
	}
	// url.Parse 已对 Fragment 执行过一次百分号解码，直接去空白即可，避免对含 %2520 的节点名发生二次解码。
	name := strings.TrimSpace(u.Fragment)
	qs, qErr := url.ParseQuery(u.RawQuery)
	if qErr != nil {
		if scheme == "vless" && rawQueryHasUnsupportedVLESSEncryption(u.RawQuery) {
			return nil, skipVLESSEncryption
		}
		return nil, skipUnsupported
	}
	// Hysteria2 URI 规范允许省略主端口（默认 443），若提供 mport/ports 跳跃区间则优先取首个合法端口作为主端口。
	if isHy2Scheme && !portOK {
		var hopCandidates []string
		hopCandidates = append(hopCandidates, hostHopPorts...)
		if mport := firstQS(qs, "mport", "ports"); mport != "" {
			hopCandidates = append(hopCandidates, mport)
		}
		if len(hopCandidates) > 0 {
			if _, firstPort := ParseServerPortsList(hopCandidates); firstPort > 0 {
				port, portOK = firstPort, true
			}
		}
		if !portOK {
			port, portOK = 443, true
		}
	}
	user, pass := "", ""
	if u.User != nil {
		rawUser := u.User.Username()
		user = strings.TrimSpace(rawUser)
		if p, hasP := u.User.Password(); hasP {
			pass = strings.TrimSpace(p)
			if scheme == "anytls" || scheme == "trojan" || scheme == "hysteria2" || scheme == "hy2" {
				user = rawUser + ":" + p
			}
		} else if scheme == "anytls" || scheme == "trojan" || scheme == "hysteria2" || scheme == "hy2" {
			user = rawUser
		}
	}

	switch scheme {
	case "vless":
		for _, encVal := range qs["encryption"] {
			if IsUnsupportedVLESSEncryption(encVal) {
				return nil, skipVLESSEncryption
			}
		}
		if user == "" {
			return nil, skipUnsupported
		}
		sec := strings.ToLower(firstQS(qs, "security"))
		pbk := firstQS(qs, "pbk")
		if sec == "reality" && strings.TrimSpace(pbk) == "" {
			return nil, skipUnsupported
		}
		netType := strings.ToLower(firstNonEmpty(firstQS(qs, "type"), "tcp"))
		cfg := NodeConfig{
			Protocol:         "vless",
			Server:           server,
			Port:             port,
			UUID:             user,
			Flow:             SanitizeVLESSFlow(firstQS(qs, "flow")),
			TLS:              sec == "tls" || sec == "reality" || pbk != "",
			SNI:              firstQS(qs, "sni", "peer"),
			Insecure:         anyBool(firstQS(qs, "allowInsecure", "insecure"), false),
			Fingerprint:      firstQS(qs, "fp"),
			RealityPublicKey: pbk,
			RealityShortID:   firstQS(qs, "sid"),
			ALPN:             splitCommaList(firstQS(qs, "alpn")),
			Network:          netType,
			WSPath:           firstNonEmpty(firstQS(qs, "path"), "/"),
			WSHost:           firstQS(qs, "host"),
			GRPCServiceName:  firstQS(qs, "serviceName"),
		}
		if netType == "h2" || netType == "http" {
			cfg.Network = "http"
			cfg.HTTPPath = cfg.WSPath
			cfg.HTTPHosts = splitCommaList(cfg.WSHost)
		}
		if netType == "httpupgrade" {
			cfg.HTTPUpgradePath = firstNonEmpty(firstQS(qs, "path"), "/")
			cfg.HTTPUpgradeHost = firstQS(qs, "host")
		}
		return buildNormalizedNode(name, "vless", server, port, cfg)

	case "trojan":
		if user == "" {
			return nil, skipUnsupported
		}
		netType := strings.ToLower(firstNonEmpty(firstQS(qs, "type"), "tcp"))
		cfg := NodeConfig{
			Protocol:        "trojan",
			Server:          server,
			Port:            port,
			Password:        user,
			TLS:             true,
			SNI:             firstQS(qs, "sni", "peer"),
			Insecure:        anyBool(firstQS(qs, "allowInsecure", "insecure"), false),
			Fingerprint:     firstQS(qs, "fp"),
			ALPN:            splitCommaList(firstQS(qs, "alpn")),
			Network:         netType,
			WSPath:          firstNonEmpty(firstQS(qs, "path"), "/"),
			WSHost:          firstQS(qs, "host"),
			GRPCServiceName: firstQS(qs, "serviceName"),
		}
		if netType == "h2" || netType == "http" {
			cfg.Network = "http"
			cfg.HTTPPath = cfg.WSPath
			cfg.HTTPHosts = splitCommaList(cfg.WSHost)
		}
		if netType == "httpupgrade" {
			cfg.HTTPUpgradePath = firstNonEmpty(firstQS(qs, "path"), "/")
			cfg.HTTPUpgradeHost = firstQS(qs, "host")
		}
		return buildNormalizedNode(name, "trojan", server, port, cfg)

	case "hysteria2", "hy2":
		password := user
		if strings.TrimSpace(password) == "" {
			return nil, skipUnsupported
		}
		cfg := NodeConfig{
			Protocol:     "hysteria2",
			Server:       server,
			Port:         port,
			Password:     password,
			TLS:          true,
			SNI:          firstQS(qs, "sni", "peer"),
			Insecure:     anyBool(firstQS(qs, "insecure", "allowInsecure"), false),
			Obfs:         strings.ToLower(firstQS(qs, "obfs")),
			ObfsPassword: firstQS(qs, "obfs-password"),
			ALPN:         splitCommaList(firstQS(qs, "alpn")),
			HopInterval:  sanitizeHopInterval(firstQS(qs, "hop-interval", "hop_interval")),
		}
		var hopRaw []string
		hopRaw = append(hopRaw, hostHopPorts...)
		if mport := firstQS(qs, "mport", "ports"); mport != "" {
			hopRaw = append(hopRaw, mport)
		}
		if len(hopRaw) > 0 {
			if hopPorts, _ := ParseServerPortsList(hopRaw); len(hopPorts) > 0 {
				cfg.HopPorts = dedupeStringSlice(hopPorts)
			}
		}
		return buildNormalizedNode(name, "hysteria2", server, port, cfg)

	case "tuic":
		if user == "" {
			return nil, skipUnsupported
		}
		alpn := splitCommaList(firstQS(qs, "alpn"))
		if len(alpn) == 0 {
			alpn = []string{"h3"}
		}
		cfg := NodeConfig{
			Protocol:          "tuic",
			Server:            server,
			Port:              port,
			UUID:              user,
			Password:          pass,
			TLS:               true,
			SNI:               firstQS(qs, "sni", "peer"),
			Insecure:          anyBool(firstQS(qs, "allowInsecure", "allow_insecure", "insecure"), false),
			CongestionControl: sanitizeTUICCC(firstQS(qs, "congestion_control", "congestion-controller")),
			UDPRelayMode:      sanitizeTUICUDPMode(firstQS(qs, "udp_relay_mode", "udp-relay-mode")),
			ZeroRTTHandshake:  anyBool(firstQS(qs, "reduce-rtt", "reduce_rtt", "zero_rtt_handshake"), false),
			ALPN:              alpn,
		}
		return buildNormalizedNode(name, "tuic", server, port, cfg)

	case "anytls":
		if user == "" {
			return nil, skipUnsupported
		}
		cfg := NodeConfig{
			Protocol:    "anytls",
			Server:      server,
			Port:        port,
			Password:    user,
			TLS:         true,
			SNI:         firstQS(qs, "sni", "peer"),
			Insecure:    anyBool(firstQS(qs, "insecure", "allowInsecure"), false),
			Fingerprint: firstQS(qs, "fp"),
			ALPN:        splitCommaList(firstQS(qs, "alpn")),
		}
		return buildNormalizedNode(name, "anytls", server, port, cfg)

	default:
		proto := scheme
		if scheme == "socks" || scheme == "socks5" {
			proto = "socks5"
		}
		tlsEnabled := scheme == "https" || anyBool(firstQS(qs, "tls"), false) || strings.EqualFold(firstQS(qs, "security"), "tls")
		if proto == "socks5" && tlsEnabled {
			return nil, skipUnsupported
		}
		cfg := NodeConfig{
			Protocol: proto,
			Server:   server,
			Port:     port,
			Username: user,
			Password: pass,
			TLS:      tlsEnabled,
			SNI:      firstQS(qs, "sni"),
			Insecure: anyBool(firstQS(qs, "insecure", "allowInsecure"), false),
		}
		return buildNormalizedNode(name, proto, server, port, cfg)
	}
}

// rawQueryHasUnsupportedVLESSEncryption 在 url.ParseQuery 因裸分号等畸形报错时，
// 按 '&' 粗拆原始查询串核查是否藏有非 none 的 encryption 参数，防止裸分号绕过后量子加密专项拦截统计。
func rawQueryHasUnsupportedVLESSEncryption(rawQuery string) bool {
	for _, seg := range strings.Split(rawQuery, "&") {
		if seg == "" {
			continue
		}
		kRaw, vRaw, ok := strings.Cut(seg, "=")
		if !ok {
			continue
		}
		k, err := url.QueryUnescape(kRaw)
		if err != nil {
			k = safePathUnescape(kRaw)
		}
		if !strings.EqualFold(strings.TrimSpace(k), "encryption") {
			continue
		}
		v, err := url.QueryUnescape(vRaw)
		if err != nil {
			v = safePathUnescape(vRaw)
		}
		if IsUnsupportedVLESSEncryption(v) {
			return true
		}
	}
	return false
}

func parseVMessURI(body string) (*NormalizedNode, string) {
	fragName := ""
	if hashIdx := strings.IndexByte(body, '#'); hashIdx >= 0 {
		fragName = strings.TrimSpace(safePathUnescape(body[hashIdx+1:]))
		body = body[:hashIdx]
	}
	decoded, ok := safeBase64Decode(body)
	if !ok {
		return nil, skipUnsupported
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(decoded), &obj); err != nil {
		return nil, skipUnsupported
	}
	server := anyString(obj["add"])
	port, portOK := anyPort(obj["port"])
	uid := anyString(obj["id"])
	if server == "" || !portOK || uid == "" {
		if server != "" && ValidateServerSafe(server) != nil {
			return nil, skipUnsafe
		}
		return nil, skipUnsupported
	}
	netType := strings.ToLower(firstNonEmpty(anyString(obj["net"]), "tcp"))
	tlsVal := strings.ToLower(anyString(obj["tls"]))
	tlsEnabled := tlsVal == "tls" || tlsVal == "1" || tlsVal == "true"
	cfg := NodeConfig{
		Protocol:    "vmess",
		Server:      server,
		Port:        port,
		UUID:        uid,
		AlterID:     maxInt(0, anyInt(obj["aid"], 0)),
		Security:    firstNonEmpty(anyString(obj["scy"]), "auto"),
		Network:     netType,
		TLS:         tlsEnabled,
		Fingerprint: firstNonEmpty(anyString(obj["fp"]), anyString(obj["client-fingerprint"])),
		ALPN:        anyStringSlice(obj["alpn"]),
		Insecure:    anyBool(obj["allowInsecure"], anyBool(obj["insecure"], anyBool(obj["skip-cert-verify"], false))),
	}
	// 非加密连接严禁误填 SNI，防止明文传输错误触发主机名指示；多域名 host 仅回填首个域名。
	if tlsEnabled {
		fallbackHost := ""
		if hosts := splitCommaList(anyString(obj["host"])); len(hosts) > 0 {
			fallbackHost = hosts[0]
		}
		cfg.SNI = firstNonEmpty(anyString(obj["sni"]), fallbackHost)
	}
	switch netType {
	case "ws":
		cfg.WSPath = firstNonEmpty(anyString(obj["path"]), "/")
		cfg.WSHost = anyString(obj["host"])
	case "grpc":
		cfg.GRPCServiceName = anyString(obj["path"])
	case "httpupgrade":
		cfg.HTTPUpgradePath = firstNonEmpty(anyString(obj["path"]), "/")
		cfg.HTTPUpgradeHost = anyString(obj["host"])
	case "h2", "http":
		cfg.Network = "http"
		cfg.HTTPPath = firstNonEmpty(anyString(obj["path"]), "/")
		cfg.HTTPHosts = splitCommaList(anyString(obj["host"]))
	}
	nodeName := firstNonEmpty(anyString(obj["ps"]), fragName)
	return buildNormalizedNode(nodeName, "vmess", server, port, cfg)
}

func parseShadowsocksURI(rest string) (*NormalizedNode, string) {
	fragName := ""
	if hashIdx := strings.IndexByte(rest, '#'); hashIdx >= 0 {
		fragName = strings.TrimSpace(safePathUnescape(rest[hashIdx+1:]))
		rest = rest[:hashIdx]
	}
	rawQuery := ""
	if qIdx := strings.IndexByte(rest, '?'); qIdx >= 0 {
		rawQuery = rest[qIdx+1:]
		rest = rest[:qIdx]
	}
	rest = strings.TrimSpace(rest)

	var method, password, hostPort string
	if atIdx := strings.LastIndexByte(rest, '@'); atIdx >= 0 {
		// 使用 PathUnescape 保留 Base64 与密码中的合法 '+' 号，彻底根除 QueryUnescape 把 '+' 转空格导致的凭据静默篡改。
		userRaw := safePathUnescape(rest[:atIdx])
		hostPort = rest[atIdx+1:]
		decodedUI := userRaw
		if dec, ok := safeBase64Decode(userRaw); ok && strings.Contains(dec, ":") {
			decodedUI = dec
		}
		colonIdx := strings.IndexByte(decodedUI, ':')
		if colonIdx <= 0 {
			return nil, skipUnsupported
		}
		method = strings.TrimSpace(decodedUI[:colonIdx])
		password = decodedUI[colonIdx+1:]
	} else {
		decFull, ok := safeBase64Decode(rest)
		if !ok {
			return nil, skipUnsupported
		}
		atIdx := strings.LastIndexByte(decFull, '@')
		if atIdx <= 0 {
			return nil, skipUnsupported
		}
		ui := decFull[:atIdx]
		hostPort = decFull[atIdx+1:]
		colonIdx := strings.IndexByte(ui, ':')
		if colonIdx <= 0 {
			return nil, skipUnsupported
		}
		method = strings.TrimSpace(ui[:colonIdx])
		password = ui[colonIdx+1:]
	}

	parsedHP, err := url.Parse("ss://" + hostPort)
	if err != nil {
		return nil, skipUnsupported
	}
	server := strings.TrimSpace(parsedHP.Hostname())
	port, portOK := parsePortString(parsedHP.Port())
	if method == "" || password == "" || server == "" || !portOK {
		if server != "" && ValidateServerSafe(server) != nil {
			return nil, skipUnsafe
		}
		return nil, skipUnsupported
	}
	cfg := NodeConfig{
		Protocol: "shadowsocks",
		Server:   server,
		Port:     port,
		Method:   method,
		Password: password,
	}
	if rawQuery != "" {
		if rawPlugin := extractSSQueryParam(rawQuery, "plugin"); rawPlugin != "" {
			pName, pOpts, _ := strings.Cut(rawPlugin, ";")
			cfg.Plugin, cfg.PluginOpts = SanitizeSSPlugin(pName, pOpts)
		}
	}
	return buildNormalizedNode(fragName, "shadowsocks", server, port, cfg)
}

// extractSSQueryParam 从 Shadowsocks 分享链接查询串中提取指定参数值，
// 兼容未将分号编码为 %3B 的机场链接（避免 Go 1.17+ url.ParseQuery 遇裸分号整段报错丢弃 plugin）。
func extractSSQueryParam(rawQuery, key string) string {
	for _, seg := range strings.Split(rawQuery, "&") {
		if seg == "" {
			continue
		}
		kRaw, vRaw, ok := strings.Cut(seg, "=")
		if !ok {
			continue
		}
		k, err := url.QueryUnescape(kRaw)
		if err != nil {
			k = safePathUnescape(kRaw)
		}
		if !strings.EqualFold(strings.TrimSpace(k), key) {
			continue
		}
		v, err := url.QueryUnescape(vRaw)
		if err != nil {
			v = safePathUnescape(vRaw)
		}
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// preprocessHy2PortRangeURI 在标准 url.Parse 前安全提取 hy2://pass@host:20000-30000 主机位端口跳跃范围，
// 替换为首个合法主端口供 url.Parse 解析，并将完整范围保留为 HopPorts。
func preprocessHy2PortRangeURI(rawLine string) (string, []string) {
	schemeIdx := strings.Index(rawLine, "://")
	if schemeIdx < 0 {
		return rawLine, nil
	}
	authStart := schemeIdx + 3
	authEnd := len(rawLine)
	for i := authStart; i < len(rawLine); i++ {
		if rawLine[i] == '/' || rawLine[i] == '?' || rawLine[i] == '#' {
			authEnd = i
			break
		}
	}
	authority := rawLine[authStart:authEnd]
	hostPortStart := authStart
	if atIdx := strings.LastIndexByte(authority, '@'); atIdx >= 0 {
		hostPortStart = authStart + atIdx + 1
	}
	hostPort := rawLine[hostPortStart:authEnd]
	colonIdx := -1
	if strings.HasPrefix(hostPort, "[") {
		if closeIdx := strings.IndexByte(hostPort, ']'); closeIdx > 0 && closeIdx+1 < len(hostPort) && hostPort[closeIdx+1] == ':' {
			colonIdx = closeIdx + 1
		}
	} else {
		colonIdx = strings.LastIndexByte(hostPort, ':')
	}
	if colonIdx <= 0 || colonIdx+1 >= len(hostPort) {
		return rawLine, nil
	}
	portSpec := hostPort[colonIdx+1:]
	if !strings.ContainsAny(portSpec, "-,") {
		return rawLine, nil
	}
	hopPorts, firstPort := ParseServerPortsList([]string{portSpec})
	if firstPort <= 0 || len(hopPorts) == 0 {
		return rawLine, nil
	}
	replaced := rawLine[:hostPortStart+colonIdx+1] + anyString(firstPort) + rawLine[authEnd:]
	return replaced, hopPorts
}
