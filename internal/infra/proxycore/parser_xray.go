// 包 proxycore 的 Xray / V2Ray JSON 出站解析器。
package proxycore

import "strings"

func parseXrayOutboundEntry(entry map[string]any) (*NormalizedNode, string) {
	rawProto := strings.ToLower(anyString(entry["protocol"]))
	if rawProto == "" {
		return nil, skipUnsupported
	}
	if _, skip := xraySkipTypes[rawProto]; skip {
		return nil, skipPolicyGroup
	}
	name := firstNonEmpty(anyString(entry["tag"]), anyString(entry["name"]))
	settings, _ := entry["settings"].(map[string]any)
	cfg := NodeConfig{Network: "tcp"}
	if !extractXrayStreamSettings(&cfg, entry) {
		return nil, skipUnsupported
	}

	switch rawProto {
	case "vless", "vmess":
		vnext, _ := settings["vnext"].([]any)
		first, _ := firstSliceMap(vnext)
		server := anyString(first["address"])
		port, portOK := anyPort(first["port"])
		users, _ := first["users"].([]any)
		u0, _ := firstSliceMap(users)
		uid := anyString(u0["id"])
		if server == "" || !portOK || uid == "" {
			if name != "" && IsFakeInfoNode(name, server) {
				return nil, skipFake
			}
			if server != "" && ValidateServerSafe(server) != nil {
				return nil, skipUnsafe
			}
			return nil, skipUnsupported
		}
		cfg.Protocol = rawProto
		cfg.Server = server
		cfg.Port = port
		cfg.UUID = uid
		if rawProto == "vless" {
			if IsUnsupportedVLESSEncryption(anyString(u0["encryption"])) {
				return nil, skipVLESSEncryption
			}
			cfg.Flow = SanitizeVLESSFlow(anyString(u0["flow"]))
		} else {
			cfg.AlterID = maxInt(0, anyInt(u0["alterId"], 0))
			cfg.Security = firstNonEmpty(anyString(u0["security"]), "auto")
		}
		return buildNormalizedNode(name, rawProto, server, port, cfg)

	case "trojan", "shadowsocks", "socks", "socks5", "http", "https":
		servers, _ := settings["servers"].([]any)
		first, _ := firstSliceMap(servers)
		server := firstNonEmpty(anyString(first["address"]), anyString(settings["address"]))
		portVal := first["port"]
		if portVal == nil {
			portVal = settings["port"]
		}
		port, portOK := anyPort(portVal)
		if server == "" || !portOK {
			if name != "" && IsFakeInfoNode(name, server) {
				return nil, skipFake
			}
			if server != "" && ValidateServerSafe(server) != nil {
				return nil, skipUnsafe
			}
			return nil, skipUnsupported
		}
		cfg.Server = server
		cfg.Port = port
		switch rawProto {
		case "trojan":
			cfg.Password = anyString(first["password"])
			if cfg.Password == "" {
				return nil, skipUnsupported
			}
			cfg.Protocol = "trojan"
			if entry["streamSettings"] == nil {
				cfg.TLS = true
			}
			return buildNormalizedNode(name, "trojan", server, port, cfg)
		case "shadowsocks":
			cfg.Method = anyString(first["method"])
			cfg.Password = anyString(first["password"])
			if cfg.Method == "" || cfg.Password == "" {
				return nil, skipUnsupported
			}
			cfg.Protocol = "shadowsocks"
			return buildNormalizedNode(name, "shadowsocks", server, port, cfg)
		default:
			users, _ := first["users"].([]any)
			u0, _ := firstSliceMap(users)
			cfg.Username = firstNonEmpty(anyString(u0["user"]), anyString(u0["username"]))
			cfg.Password = firstNonEmpty(anyString(u0["pass"]), anyString(u0["password"]))
			if rawProto == "socks" || rawProto == "socks5" {
				if cfg.TLS {
					return nil, skipUnsupported
				}
				ver := strings.ToLower(firstNonEmpty(anyString(settings["version"]), anyString(first["version"])))
				if ver != "" && ver != "5" {
					return nil, skipUnsupported
				}
				cfg.Protocol = "socks5"
				return buildNormalizedNode(name, "socks5", server, port, cfg)
			}
			tlsOn := rawProto == "https" || cfg.TLS
			cfg.TLS = tlsOn
			proto := "http"
			if tlsOn {
				proto = "https"
			}
			cfg.Protocol = proto
			return buildNormalizedNode(name, proto, server, port, cfg)
		}
	}
	return nil, skipUnsupported
}

func extractXrayStreamSettings(cfg *NodeConfig, entry map[string]any) bool {
	ss, ok := entry["streamSettings"].(map[string]any)
	if !ok {
		return true
	}
	switch strings.ToLower(anyString(ss["security"])) {
	case "tls":
		cfg.TLS = true
		if ts, ok := ss["tlsSettings"].(map[string]any); ok {
			cfg.SNI = firstNonEmpty(anyString(ts["serverName"]), anyString(ts["sni"]))
			cfg.Insecure = anyBool(ts["allowInsecure"], false)
			cfg.ALPN = anyStringSlice(ts["alpn"])
			cfg.Fingerprint = anyString(ts["fingerprint"])
		}
	case "reality":
		rs, ok := ss["realitySettings"].(map[string]any)
		if !ok {
			return false
		}
		pbk := firstNonEmpty(anyString(rs["publicKey"]), anyString(rs["password"]))
		if pbk == "" {
			return false
		}
		cfg.TLS = true
		cfg.SNI = firstNonEmpty(anyString(rs["serverName"]), anyString(rs["sni"]))
		cfg.RealityPublicKey = pbk
		cfg.RealityShortID = anyString(rs["shortId"])
		cfg.Fingerprint = anyString(rs["fingerprint"])
	}
	netType := strings.ToLower(firstNonEmpty(anyString(ss["network"]), "tcp"))
	switch netType {
	case "tcp":
		cfg.Network = "tcp"
	case "ws":
		cfg.Network = "ws"
		if ws, ok := ss["wsSettings"].(map[string]any); ok {
			cfg.WSPath = firstNonEmpty(anyString(ws["path"]), "/")
			cfg.WSHeaders = anyHeadersMap(ws["headers"])
			cfg.WSHost = firstNonEmpty(anyString(ws["host"]), findHeaderIgnoreCase(cfg.WSHeaders, "host"))
		}
	case "grpc":
		cfg.Network = "grpc"
		if g, ok := ss["grpcSettings"].(map[string]any); ok {
			cfg.GRPCServiceName = anyString(g["serviceName"])
		}
	case "httpupgrade":
		cfg.Network = "httpupgrade"
		if hu, ok := ss["httpupgradeSettings"].(map[string]any); ok {
			cfg.HTTPUpgradePath = firstNonEmpty(anyString(hu["path"]), "/")
			cfg.HTTPUpgradeHeaders = anyHeadersMap(hu["headers"])
			cfg.HTTPUpgradeHost = firstNonEmpty(anyString(hu["host"]), findHeaderIgnoreCase(cfg.HTTPUpgradeHeaders, "host"))
		}
	case "http", "h2":
		cfg.Network = "http"
		if h, ok := ss["httpSettings"].(map[string]any); ok {
			cfg.HTTPPath = firstNonEmpty(anyString(h["path"]), "/")
			cfg.HTTPHosts = anyStringSlice(h["host"])
			cfg.HTTPMethod = sanitizeHTTPMethod(anyString(h["method"]))
			cfg.HTTPHeaders = anyHeadersMap(h["headers"])
			if len(cfg.HTTPHosts) == 0 {
				cfg.HTTPHosts = extractHeaderValuesIgnoreCase(h["headers"], "host")
			}
		}
	default:
		// 保留未实现传输层名称（如 xhttp/splithttp/kcp/quic），交由统一校验层拦截。
		cfg.Network = netType
	}
	return true
}
