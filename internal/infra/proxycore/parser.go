// 包 proxycore 的统一订阅解析入口：自动探测并分发 JSON、Clash YAML 与分享链接解析。
package proxycore

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const (
	skipPolicyGroup     = "policy_group"
	skipFake            = "fake"
	skipUnsafe          = "unsafe"
	skipUnsupported     = "unsupported"
	skipVLESSEncryption = "unsupported_vless_encryption"
)

var (
	singboxSkipTypes = map[string]struct{}{
		"direct": {}, "block": {}, "dns": {}, "selector": {},
		"urltest": {}, "fallback": {}, "loadbalance": {},
	}
	xraySkipTypes = map[string]struct{}{
		"freedom": {}, "blackhole": {}, "dns": {}, "loopback": {},
	}
	b64TokenRE   = regexp.MustCompile(`^[A-Za-z0-9+/=_\-]+$`)
	leadingNumRE = regexp.MustCompile(`^\s*(\d+)`)
	newlineTabRE = regexp.MustCompile(`[\r\n\t]+`)
)

// ParseSubscription 统一解析任意受支持订阅文本，返回合法去重节点与分项跳过诊断。
func ParseSubscription(rawText string) ParseResult {
	text := strings.TrimSpace(strings.TrimPrefix(rawText, "\ufeff"))
	if text == "" {
		return ParseResult{DetectedFormat: "empty", DetectedFormatLabel: "空内容"}
	}
	if isHTMLDocument(text) {
		return ParseResult{DetectedFormat: "html", DetectedFormatLabel: "HTML 网页内容"}
	}

	candidates := text
	if !strings.HasPrefix(text, "{") && !strings.HasPrefix(text, "[") &&
		!strings.Contains(text, "://") && !strings.Contains(text, "proxies:") {
		if decoded, ok := safeBase64Decode(text); ok {
			dec := strings.TrimSpace(strings.TrimPrefix(decoded, "\ufeff"))
			if isHTMLDocument(dec) {
				return ParseResult{DetectedFormat: "html", DetectedFormatLabel: "Base64 封装 HTML 网页"}
			}
			if strings.HasPrefix(dec, "{") || strings.HasPrefix(dec, "[") ||
				strings.Contains(dec, "://") || strings.Contains(dec, "proxies:") {
				candidates = dec
			}
		}
	}

	res := ParseResult{DetectedFormat: "unknown", DetectedFormatLabel: "未识别文本格式"}
	var parsed []NormalizedNode
	handled := false

	if strings.HasPrefix(candidates, "{") || strings.HasPrefix(candidates, "[") {
		var doc any
		if err := json.Unmarshal([]byte(candidates), &doc); err == nil {
			handled = true
			parseJSONDocument(doc, &res, &parsed)
		}
	}

	if !handled && strings.Contains(candidates, "proxies:") {
		if entries, ok := ParseClashYAMLProxies(candidates); ok {
			handled = true
			res.DetectedFormat = "clash_yaml"
			res.DetectedFormatLabel = "Clash/Mihomo YAML"
			res.TotalCandidates = len(entries)
			for _, entry := range entries {
				if len(parsed) >= MaxNodesPerSubscription {
					break
				}
				if node, reason := parseClashProxyEntry(entry); node != nil {
					parsed = append(parsed, *node)
				} else {
					tallySkip(&res, reason)
				}
			}
		}
	}

	if !handled {
		uriSeen := 0
		for _, rawLine := range strings.Split(strings.ReplaceAll(candidates, "\r\n", "\n"), "\n") {
			if len(parsed) >= MaxNodesPerSubscription {
				break
			}
			line := strings.TrimSpace(rawLine)
			if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "://") {
				continue
			}
			uriSeen++
			if node, reason := parseShareURI(line); node != nil {
				parsed = append(parsed, *node)
			} else {
				tallySkip(&res, reason)
			}
		}
		if uriSeen > 0 {
			res.DetectedFormat = "share_uri"
			res.DetectedFormatLabel = "多行节点分享链接"
			res.TotalCandidates = uriSeen
		}
	}

	type dedupKey struct {
		proto  string
		server string
		port   int
		name   string
	}
	seen := make(map[dedupKey]struct{}, len(parsed))
	deduped := make([]NormalizedNode, 0, len(parsed))
	for _, n := range parsed {
		k := dedupKey{n.Protocol, strings.ToLower(n.Server), n.Port, n.Name}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		deduped = append(deduped, n)
	}
	res.Nodes = deduped
	return res
}

func parseJSONDocument(doc any, res *ParseResult, parsed *[]NormalizedNode) {
	switch root := doc.(type) {
	case map[string]any:
		if outbounds, ok := root["outbounds"].([]any); ok {
			res.TotalCandidates = len(outbounds)
			detectJSONFormatLabel(outbounds, res, false)
			for _, raw := range outbounds {
				if len(*parsed) >= MaxNodesPerSubscription {
					break
				}
				if node, reason := parseJSONEntryAuto(raw); node != nil {
					*parsed = append(*parsed, *node)
				} else {
					tallySkip(res, reason)
				}
			}
			return
		}
		if proxies, ok := root["proxies"].([]any); ok {
			res.TotalCandidates = len(proxies)
			res.DetectedFormat = "clash_yaml"
			res.DetectedFormatLabel = "Clash JSON"
			for _, raw := range proxies {
				if len(*parsed) >= MaxNodesPerSubscription {
					break
				}
				m, _ := raw.(map[string]any)
				if node, reason := parseClashProxyEntry(m); node != nil {
					*parsed = append(*parsed, *node)
				} else {
					tallySkip(res, reason)
				}
			}
			return
		}
		res.DetectedFormat = "unknown_json"
		res.DetectedFormatLabel = "非节点 JSON 响应"

	case []any:
		res.TotalCandidates = len(root)
		detectJSONFormatLabel(root, res, true)
		for _, raw := range root {
			if len(*parsed) >= MaxNodesPerSubscription {
				break
			}
			if node, reason := parseJSONEntryAuto(raw); node != nil {
				*parsed = append(*parsed, *node)
			} else {
				tallySkip(res, reason)
			}
		}
	default:
		res.DetectedFormat = "unknown_json"
		res.DetectedFormatLabel = "非节点 JSON 响应"
	}
}

func detectJSONFormatLabel(items []any, res *ParseResult, isArray bool) {
	xrayVotes, sbVotes := 0, 0
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if _, hasP := m["protocol"]; hasP {
			if _, hasT := m["type"]; !hasT {
				xrayVotes++
				continue
			}
		}
		if _, hasT := m["type"]; hasT {
			sbVotes++
		}
	}
	if xrayVotes > sbVotes {
		res.DetectedFormat = "xray_json"
		if isArray {
			res.DetectedFormatLabel = "Xray/V2Ray JSON 节点数组"
		} else {
			res.DetectedFormatLabel = "Xray/V2Ray JSON"
		}
		return
	}
	res.DetectedFormat = "singbox_json"
	if isArray {
		res.DetectedFormatLabel = "sing-box JSON 节点数组"
	} else {
		res.DetectedFormatLabel = "sing-box JSON"
	}
}

func parseJSONEntryAuto(raw any) (*NormalizedNode, string) {
	entry, ok := raw.(map[string]any)
	if !ok {
		return nil, skipUnsupported
	}
	_, hasProtocol := entry["protocol"]
	_, hasType := entry["type"]
	if hasProtocol && !hasType {
		return parseXrayOutboundEntry(entry)
	}
	if hasType {
		rawType := strings.ToLower(anyString(entry["type"]))
		_, hasName := entry["name"]
		_, hasTag := entry["tag"]
		_, hasPort := entry["port"]
		_, hasSrvPort := entry["server_port"]
		_, isSkip := singboxSkipTypes[rawType]
		clashHint := entry["cipher"] != nil || entry["skip-cert-verify"] != nil ||
			entry["ws-opts"] != nil || entry["reality-opts"] != nil ||
			entry["alterId"] != nil || entry["servername"] != nil
		if hasName && !hasTag && hasPort && !hasSrvPort && !isSkip && clashHint {
			return parseClashProxyEntry(entry)
		}
		return parseSingboxOutboundEntry(entry)
	}
	return nil, skipUnsupported
}

func buildNormalizedNode(name, protocol, server string, port int, cfg NodeConfig) (*NormalizedNode, string) {
	cleanName := trimRunes(strings.TrimSpace(newlineTabRE.ReplaceAllString(name, " ")), 120)
	cleanServer := strings.Trim(strings.TrimSpace(server), "[]")
	if cleanServer == "" || port < 1 || port > 65535 {
		if cleanServer != "" && ValidateServerSafe(cleanServer) != nil {
			return nil, skipUnsafe
		}
		return nil, skipUnsupported
	}
	if cleanName == "" {
		cleanName = fmt.Sprintf("%s-%s:%d", strings.ToUpper(protocol), MaskServer(cleanServer), port)
	}
	if IsFakeInfoNode(cleanName, cleanServer) {
		return nil, skipFake
	}
	if ValidateServerSafe(cleanServer) != nil {
		return nil, skipUnsafe
	}
	region := DetectRegion(cleanName)
	cfg.Protocol = protocol
	cfg.Server = cleanServer
	cfg.Port = port
	return &NormalizedNode{
		Name:             cleanName,
		Protocol:         protocol,
		RegionCode:       region.Code,
		RegionLabel:      region.Label,
		RegionFlag:       region.Flag,
		ColabRecommended: region.ColabRecommended,
		Server:           cleanServer,
		Port:             port,
		Config:           cfg,
	}, ""
}

func tallySkip(res *ParseResult, reason string) {
	res.SkippedTotal++
	switch reason {
	case skipPolicyGroup:
		res.SkippedPolicyGroups++
	case skipFake:
		res.SkippedFakeNodes++
	case skipUnsafe:
		res.SkippedUnsafeNodes++
	case skipVLESSEncryption:
		res.SkippedVLESSEncryption++
		res.SkippedUnsupported++
	default:
		res.SkippedUnsupported++
	}
}

func isHTMLDocument(raw string) bool {
	head := strings.ToLower(strings.TrimLeft(raw, "\ufeff \t\r\n"))
	if len(head) > 1024 {
		head = head[:1024]
	}
	if head == "" {
		return false
	}
	for _, p := range []string{"<!doctype html", "<html", "<head", "<body"} {
		if strings.HasPrefix(head, p) {
			return true
		}
	}
	if strings.HasPrefix(head, "<!--") && (strings.Contains(head, "<html") || strings.Contains(head, "<!doctype html")) {
		return true
	}
	return strings.Contains(head, "<html") && (strings.Contains(head, "<head") || strings.Contains(head, "<body") || strings.Contains(head, "<title") || strings.Contains(head, "</html>"))
}
