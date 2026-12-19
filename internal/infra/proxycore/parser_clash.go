// 包 proxycore 的 Clash / Mihomo 单条节点字典解析器。
package proxycore

import "strings"

var clashProtoMap = map[string]string{
	"vless":       "vless",
	"vmess":       "vmess",
	"trojan":      "trojan",
	"ss":          "shadowsocks",
	"shadowsocks": "shadowsocks",
	"hysteria2":   "hysteria2",
	"hy2":         "hysteria2",
	"tuic":        "tuic",
	"anytls":      "anytls",
	"socks5":      "socks5",
	"socks":       "socks5",
	"http":        "http",
	"https":       "https",
}

// parseClashProxyEntry 解析单条 Clash / Mihomo 节点字典并返回跳过原因码。
func parseClashProxyEntry(entry map[string]any) (*NormalizedNode, string) {
	if entry == nil {
		return nil, skipUnsupported
	}
	protocol, ok := clashProtoMap[strings.ToLower(anyString(entry["type"]))]
	if !ok {
		return nil, skipUnsupported
	}

	name := anyString(entry["name"])
	server := anyString(entry["server"])
	port, portOK := anyPort(entry["port"])

	var hy2HopPorts []string
	if protocol == "hysteria2" {
		var rawHop []string
		rawHop = append(rawHop, anyStringSlice(entry["ports"])...)
		rawHop = append(rawHop, anyStringSlice(entry["mport"])...)
		hy2HopPorts, _ = ParseServerPortsList(rawHop)
		hy2HopPorts = dedupeStringSlice(hy2HopPorts)
		if !portOK && len(hy2HopPorts) > 0 {
			_, first := ParseServerPortsList(hy2HopPorts)
			if first > 0 {
				port, portOK = first, true
			}
		}
	}

	if server == "" || !portOK {
		if name != "" && IsFakeInfoNode(name, server) {
			return nil, skipFake
		}
		if server != "" && ValidateServerSafe(server) != nil {
			return nil, skipUnsafe
		}
		return nil, skipUnsupported
	}

	cfg := NodeConfig{Protocol: protocol, Server: server, Port: port}
	switch protocol {
	case "vless":
		if IsUnsupportedVLESSEncryption(anyString(entry["encryption"])) {
			return nil, skipVLESSEncryption
		}
		cfg.UUID = anyString(entry["uuid"])
		if cfg.UUID == "" {
			return nil, skipUnsupported
		}
		cfg.Flow = SanitizeVLESSFlow(anyString(entry["flow"]))
		cfg.SNI = firstNonEmpty(anyString(entry["servername"]), anyString(entry["sni"]))
		cfg.Insecure = anyBool(entry["skip-cert-verify"], false)
		cfg.Fingerprint = anyString(entry["client-fingerprint"])
		cfg.ALPN = anyStringSlice(entry["alpn"])
		hasRealityOrSNI := entry["reality-opts"] != nil || cfg.SNI != ""
		cfg.TLS = anyBool(entry["tls"], hasRealityOrSNI)
		if entry["reality-opts"] != nil {
			rOpts, ok := entry["reality-opts"].(map[string]any)
			if !ok {
				return nil, skipUnsupported
			}
			cfg.RealityPublicKey = anyString(rOpts["public-key"])
			cfg.RealityShortID = anyString(rOpts["short-id"])
			if cfg.RealityPublicKey == "" {
				return nil, skipUnsupported
			}
			cfg.TLS = true
		}
		applyClashTransport(&cfg, entry)

	case "vmess":
		cfg.UUID = anyString(entry["uuid"])
		if cfg.UUID == "" {
			return nil, skipUnsupported
		}
		cfg.AlterID = maxInt(0, anyInt(entry["alterId"], 0))
		cfg.Security = firstNonEmpty(anyString(entry["cipher"]), "auto")
		cfg.TLS = anyBool(entry["tls"], false)
		if cfg.TLS {
			cfg.SNI = firstNonEmpty(anyString(entry["servername"]), anyString(entry["sni"]))
		}
		cfg.Insecure = anyBool(entry["skip-cert-verify"], false)
		cfg.Fingerprint = anyString(entry["client-fingerprint"])
		cfg.ALPN = anyStringSlice(entry["alpn"])
		applyClashTransport(&cfg, entry)

	case "trojan":
		cfg.Password = anyString(entry["password"])
		if cfg.Password == "" {
			return nil, skipUnsupported
		}
		cfg.TLS = true
		cfg.SNI = firstNonEmpty(anyString(entry["sni"]), anyString(entry["servername"]))
		cfg.Insecure = anyBool(entry["skip-cert-verify"], false)
		cfg.Fingerprint = anyString(entry["client-fingerprint"])
		cfg.ALPN = anyStringSlice(entry["alpn"])
		applyClashTransport(&cfg, entry)

	case "shadowsocks":
		cfg.Method = firstNonEmpty(anyString(entry["cipher"]), anyString(entry["method"]))
		cfg.Password = anyString(entry["password"])
		if cfg.Method == "" || cfg.Password == "" {
			return nil, skipUnsupported
		}
		rawOpts := entry["plugin-opts"]
		if rawOpts == nil {
			rawOpts = entry["plugin_opts"]
		}
		pluginName := anyString(entry["plugin"])
		cfg.Plugin, cfg.PluginOpts = SanitizeSSPlugin(pluginName, formatSSPluginOpts(pluginName, rawOpts))

	case "hysteria2":
		cfg.Password = firstNonEmpty(anyString(entry["password"]), anyString(entry["auth-str"]), anyString(entry["auth"]))
		if cfg.Password == "" {
			return nil, skipUnsupported
		}
		cfg.TLS = true
		cfg.SNI = firstNonEmpty(anyString(entry["sni"]), anyString(entry["servername"]))
		cfg.Insecure = anyBool(entry["skip-cert-verify"], false)
		cfg.Obfs = strings.ToLower(anyString(entry["obfs"]))
		cfg.ObfsPassword = anyString(entry["obfs-password"])
		cfg.ALPN = anyStringSlice(entry["alpn"])
		cfg.UpMbps = anyPositiveMbps(entry["up"])
		cfg.DownMbps = anyPositiveMbps(entry["down"])
		cfg.HopInterval = sanitizeHopInterval(firstNonEmpty(anyString(entry["hop-interval"]), anyString(entry["hop_interval"])))
		// 严格继承红线：ports/mport 跳跃区间仅存为备用 HopPorts，默认始终回退主 server_port 直连。
		if len(hy2HopPorts) > 0 {
			cfg.HopPorts = hy2HopPorts
		}

	case "tuic":
		cfg.UUID = anyString(entry["uuid"])
		if cfg.UUID == "" {
			return nil, skipUnsupported
		}
		cfg.Password = anyString(entry["password"])
		cfg.TLS = true
		cfg.SNI = firstNonEmpty(anyString(entry["sni"]), anyString(entry["servername"]))
		cfg.Insecure = anyBool(entry["skip-cert-verify"], false)
		cfg.CongestionControl = sanitizeTUICCC(firstNonEmpty(anyString(entry["congestion-controller"]), anyString(entry["congestion_control"])))
		cfg.UDPRelayMode = sanitizeTUICUDPMode(firstNonEmpty(anyString(entry["udp-relay-mode"]), anyString(entry["udp_relay_mode"])))
		cfg.ZeroRTTHandshake = anyBool(entry["reduce-rtt"], anyBool(entry["zero_rtt_handshake"], false))
		cfg.ALPN = anyStringSlice(entry["alpn"])
		if len(cfg.ALPN) == 0 {
			cfg.ALPN = []string{"h3"}
		}

	case "anytls":
		cfg.Password = anyString(entry["password"])
		if cfg.Password == "" {
			return nil, skipUnsupported
		}
		cfg.TLS = true
		cfg.SNI = firstNonEmpty(anyString(entry["sni"]), anyString(entry["servername"]))
		cfg.Insecure = anyBool(entry["skip-cert-verify"], false)
		cfg.Fingerprint = anyString(entry["client-fingerprint"])
		cfg.ALPN = anyStringSlice(entry["alpn"])

	case "socks5", "http", "https":
		cfg.Username = anyString(entry["username"])
		cfg.Password = anyString(entry["password"])
		cfg.TLS = protocol == "https" || anyBool(entry["tls"], false)
		if protocol == "socks5" && cfg.TLS {
			return nil, skipUnsupported
		}
		if protocol == "http" && cfg.TLS {
			protocol = "https"
			cfg.Protocol = "https"
		}
		cfg.SNI = firstNonEmpty(anyString(entry["sni"]), anyString(entry["servername"]))
		cfg.Insecure = anyBool(entry["skip-cert-verify"], false)
	}

	return buildNormalizedNode(name, protocol, server, port, cfg)
}

func applyClashTransport(cfg *NodeConfig, entry map[string]any) {
	netType := strings.ToLower(firstNonEmpty(anyString(entry["network"]), "tcp"))
	cfg.Network = netType
	switch netType {
	case "ws":
		if ws, ok := entry["ws-opts"].(map[string]any); ok {
			cfg.WSPath = firstNonEmpty(anyString(ws["path"]), "/")
			headers := anyHeadersMap(ws["headers"])
			if len(headers) > 0 {
				cfg.WSHeaders = headers
				cfg.WSHost = findHeaderIgnoreCase(headers, "host")
			}
			cfg.WSMaxEarlyData = maxInt(0, anyInt(ws["max-early-data"], 0))
			cfg.WSEarlyDataHeaderName = anyString(ws["early-data-header-name"])
		}
	case "grpc":
		if g, ok := entry["grpc-opts"].(map[string]any); ok {
			cfg.GRPCServiceName = anyString(g["grpc-service-name"])
		}
	case "httpupgrade":
		if hu, ok := entry["httpupgrade-opts"].(map[string]any); ok {
			cfg.HTTPUpgradePath = firstNonEmpty(anyString(hu["path"]), "/")
			headers := anyHeadersMap(hu["headers"])
			if len(headers) > 0 {
				cfg.HTTPUpgradeHeaders = headers
			}
			cfg.HTTPUpgradeHost = firstNonEmpty(anyString(hu["host"]), findHeaderIgnoreCase(headers, "host"))
		} else {
			cfg.HTTPUpgradePath = "/"
		}
	case "http", "h2":
		cfg.Network = "http"
		if h, ok := entry["h2-opts"].(map[string]any); ok {
			paths := anyStringSlice(h["path"])
			if len(paths) > 0 {
				cfg.HTTPPath = paths[0]
			} else {
				cfg.HTTPPath = "/"
			}
			cfg.HTTPHosts = anyStringSlice(h["host"])
			cfg.HTTPHeaders = anyHeadersMap(h["headers"])
			if len(cfg.HTTPHosts) == 0 {
				cfg.HTTPHosts = extractHeaderValuesIgnoreCase(h["headers"], "host")
			}
		} else if h, ok := entry["http-opts"].(map[string]any); ok {
			paths := anyStringSlice(h["path"])
			if len(paths) > 0 {
				cfg.HTTPPath = paths[0]
			}
			cfg.HTTPMethod = sanitizeHTTPMethod(anyString(h["method"]))
			cfg.HTTPHeaders = anyHeadersMap(h["headers"])
			cfg.HTTPHosts = anyStringSlice(h["host"])
			if len(cfg.HTTPHosts) == 0 {
				cfg.HTTPHosts = extractHeaderValuesIgnoreCase(h["headers"], "host")
			}
		}
	}
}
