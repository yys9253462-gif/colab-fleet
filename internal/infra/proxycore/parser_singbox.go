// 包 proxycore 的 sing-box JSON 出站解析器。
package proxycore

import "strings"

func parseSingboxOutboundEntry(entry map[string]any) (*NormalizedNode, string) {
	rawType := strings.ToLower(anyString(entry["type"]))
	if rawType == "" {
		return nil, skipUnsupported
	}
	if _, skip := singboxSkipTypes[rawType]; skip {
		return nil, skipPolicyGroup
	}
	protocol, ok := clashProtoMap[rawType]
	if !ok {
		return nil, skipUnsupported
	}

	name := firstNonEmpty(anyString(entry["tag"]), anyString(entry["name"]))
	server := anyString(entry["server"])
	portVal := entry["server_port"]
	if portVal == nil {
		portVal = entry["port"]
	}
	port, portOK := anyPort(portVal)

	if protocol == "hysteria2" && !portOK {
		_, firstPort := ParseServerPortsList(anyStringSlice(entry["server_ports"]))
		if firstPort > 0 {
			port, portOK = firstPort, true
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
	if !extractSingboxTLSAndTransport(&cfg, entry) {
		return nil, skipUnsupported
	}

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
		if pe := strings.ToLower(anyString(entry["packet_encoding"])); pe == "packetaddr" || pe == "xudp" {
			cfg.PacketEncoding = pe
		}
	case "vmess":
		cfg.UUID = anyString(entry["uuid"])
		if cfg.UUID == "" {
			return nil, skipUnsupported
		}
		cfg.Security = firstNonEmpty(anyString(entry["security"]), "auto")
		cfg.AlterID = maxInt(0, anyInt(entry["alter_id"], 0))
	case "trojan":
		cfg.Password = anyString(entry["password"])
		if cfg.Password == "" {
			return nil, skipUnsupported
		}
		if entry["tls"] == nil {
			cfg.TLS = true
		}
	case "shadowsocks":
		cfg.Method = firstNonEmpty(anyString(entry["method"]), anyString(entry["cipher"]))
		cfg.Password = anyString(entry["password"])
		if cfg.Method == "" || cfg.Password == "" {
			return nil, skipUnsupported
		}
		pluginName := anyString(entry["plugin"])
		cfg.Plugin, cfg.PluginOpts = SanitizeSSPlugin(pluginName, formatSSPluginOpts(pluginName, entry["plugin_opts"]))
	case "hysteria2":
		cfg.Password = firstNonEmpty(anyString(entry["password"]), anyString(entry["auth"]))
		if cfg.Password == "" {
			return nil, skipUnsupported
		}
		cfg.TLS = true
		// QUIC 协议（Hysteria2）底层使用 quic-go TLS，sing-box 严禁附加 uTLS 或 Reality，解析阶段即彻底剥离。
		cfg.Fingerprint = ""
		cfg.RealityPublicKey = ""
		cfg.RealityShortID = ""
		if obfs, ok := entry["obfs"].(map[string]any); ok {
			oType := strings.ToLower(anyString(obfs["type"]))
			oPass := anyString(obfs["password"])
			if oType != "" && oPass != "" {
				cfg.Obfs = oType
				cfg.ObfsPassword = oPass
			}
		}
		cfg.UpMbps = anyPositiveMbps(entry["up_mbps"])
		cfg.DownMbps = anyPositiveMbps(entry["down_mbps"])
		// 严格继承红线：存在主端口时将 server_ports 存为备用 HopPorts，默认回退主 server_port，严防跳跃到未放行端口假死。
		if hopPorts, _ := ParseServerPortsList(anyStringSlice(entry["server_ports"])); len(hopPorts) > 0 {
			cfg.HopPorts = hopPorts
			if iv := sanitizeHopInterval(anyString(entry["hop_interval"])); iv != "" {
				cfg.HopInterval = iv
			}
		}
	case "tuic":
		cfg.UUID = anyString(entry["uuid"])
		if cfg.UUID == "" {
			return nil, skipUnsupported
		}
		cfg.Password = anyString(entry["password"])
		cfg.CongestionControl = sanitizeTUICCC(anyString(entry["congestion_control"]))
		cfg.UDPRelayMode = sanitizeTUICUDPMode(anyString(entry["udp_relay_mode"]))
		cfg.ZeroRTTHandshake = anyBool(entry["zero_rtt_handshake"], false)
		cfg.TLS = true
		// QUIC 协议（TUIC）不支持 uTLS 与 Reality，解析阶段即彻底剥离防止拨号构造报错。
		cfg.Fingerprint = ""
		cfg.RealityPublicKey = ""
		cfg.RealityShortID = ""
		if len(cfg.ALPN) == 0 {
			cfg.ALPN = []string{"h3"}
		}
	case "anytls":
		cfg.Password = anyString(entry["password"])
		if cfg.Password == "" {
			return nil, skipUnsupported
		}
		cfg.TLS = true
	case "socks5":
		if cfg.TLS {
			return nil, skipUnsupported
		}
		if ver := strings.ToLower(anyString(entry["version"])); ver != "" && ver != "5" {
			return nil, skipUnsupported
		}
		cfg.Username = anyString(entry["username"])
		cfg.Password = anyString(entry["password"])
	case "http", "https":
		cfg.Username = anyString(entry["username"])
		cfg.Password = anyString(entry["password"])
		cfg.HTTPPath = anyString(entry["path"])
		cfg.HTTPHeaders = anyHeadersMap(entry["headers"])
		if protocol == "https" || cfg.TLS {
			cfg.TLS = true
			protocol = "https"
			cfg.Protocol = "https"
		}
	}

	return buildNormalizedNode(name, protocol, server, port, cfg)
}

func extractSingboxTLSAndTransport(cfg *NodeConfig, entry map[string]any) bool {
	if tlsMap, ok := entry["tls"].(map[string]any); ok {
		if _, hasEn := tlsMap["enabled"]; hasEn {
			cfg.TLS = anyBool(tlsMap["enabled"], false)
		} else if tlsMap["server_name"] != nil || tlsMap["sni"] != nil || tlsMap["reality"] != nil || tlsMap["utls"] != nil || tlsMap["alpn"] != nil {
			cfg.TLS = true
		}
		// 仅在 TLS 启用时才解析 SNI/ALPN/uTLS/Reality；显式 tls.enabled=false 时绝不因模板残余空 reality 误拒或强置开启 TLS。
		if cfg.TLS {
			cfg.SNI = firstNonEmpty(anyString(tlsMap["server_name"]), anyString(tlsMap["sni"]))
			cfg.Insecure = anyBool(tlsMap["insecure"], false)
			cfg.ALPN = anyStringSlice(tlsMap["alpn"])
			if utlsMap, ok := tlsMap["utls"].(map[string]any); ok && anyBool(utlsMap["enabled"], true) {
				cfg.Fingerprint = anyString(utlsMap["fingerprint"])
			}
			if rMap, ok := tlsMap["reality"].(map[string]any); ok {
				if anyBool(rMap["enabled"], true) {
					pbk := anyString(rMap["public_key"])
					if pbk == "" {
						return false
					}
					cfg.RealityPublicKey = pbk
					cfg.RealityShortID = anyString(rMap["short_id"])
				}
			}
			cfg.Fingerprint = SanitizeUTLSFingerprint(cfg.Fingerprint, cfg.RealityPublicKey != "")
		}
	}

	cfg.Network = "tcp"
	trMap, ok := entry["transport"].(map[string]any)
	if !ok {
		return true
	}
	trType := strings.ToLower(anyString(trMap["type"]))
	switch trType {
	case "", "tcp":
		cfg.Network = "tcp"
	case "ws":
		cfg.Network = "ws"
		cfg.WSPath = firstNonEmpty(anyString(trMap["path"]), "/")
		cfg.WSHeaders = anyHeadersMap(trMap["headers"])
		cfg.WSHost = findHeaderIgnoreCase(cfg.WSHeaders, "host")
		cfg.WSMaxEarlyData = maxInt(0, anyInt(trMap["max_early_data"], 0))
		cfg.WSEarlyDataHeaderName = anyString(trMap["early_data_header_name"])
	case "grpc":
		cfg.Network = "grpc"
		cfg.GRPCServiceName = anyString(trMap["service_name"])
	case "httpupgrade":
		cfg.Network = "httpupgrade"
		cfg.HTTPUpgradePath = firstNonEmpty(anyString(trMap["path"]), "/")
		cfg.HTTPUpgradeHeaders = anyHeadersMap(trMap["headers"])
		hosts := anyStringSlice(trMap["host"])
		if len(hosts) > 0 {
			cfg.HTTPUpgradeHost = hosts[0]
		}
		if cfg.HTTPUpgradeHost == "" {
			cfg.HTTPUpgradeHost = findHeaderIgnoreCase(cfg.HTTPUpgradeHeaders, "host")
		}
	case "http", "h2":
		cfg.Network = "http"
		cfg.HTTPPath = firstNonEmpty(anyString(trMap["path"]), "/")
		cfg.HTTPHosts = anyStringSlice(trMap["host"])
		cfg.HTTPMethod = sanitizeHTTPMethod(anyString(trMap["method"]))
		cfg.HTTPHeaders = anyHeadersMap(trMap["headers"])
		if len(cfg.HTTPHosts) == 0 {
			cfg.HTTPHosts = extractHeaderValuesIgnoreCase(trMap["headers"], "host")
		}
	default:
		// 保留未实现传输层名称（如 xhttp/quic），交由统一校验层明确拒绝而绝不静默退化裸 TCP。
		cfg.Network = trType
	}
	return true
}
