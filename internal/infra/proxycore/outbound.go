// 包 proxycore 的规范化校验层与 sing-box v1.14.8 强类型出站构造器（三层安全红线第二层）。
package proxycore

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json/badoption"
)

var (
	// ErrUnsupportedVLESSEncryption 标识拦截了当前内核不支持的 VLESS 后量子或非 none 原生加密。
	ErrUnsupportedVLESSEncryption = errors.New("安全与兼容性拦截：VLESS 非法或后量子原生加密（encryption != none）暂不支持")
	// ErrUnsupportedProtocol 标识节点协议不受支持或必填凭据不完整。
	ErrUnsupportedProtocol = errors.New("节点协议不受支持或必填配置缺失")
	// ErrUnsupportedTransport 标识当前代理内核暂不支持节点配置的传输层协议（如 xhttp/kcp/quic）。
	ErrUnsupportedTransport = errors.New("当前代理内核暂不支持该传输层协议")
)

// isSupportedV2RayNetwork 判定 VLESS/VMess/Trojan 节点声明的传输层协议是否受当前内嵌内核支持。
func isSupportedV2RayNetwork(raw string) (string, bool) {
	netType := strings.ToLower(strings.TrimSpace(raw))
	switch netType {
	case "", "tcp":
		return "tcp", true
	case "ws", "grpc", "httpupgrade":
		return netType, true
	case "http", "h2":
		return "http", true
	default:
		return netType, false
	}
}

// OutboundBuildOptions 控制 sing-box 出站构造时的安全与回退行为。
type OutboundBuildOptions struct {
	// AllowPrivateServerForTest 仅限本地单元测试指向 127.0.0.1 模拟代理时显式开启，生产严禁开启。
	AllowPrivateServerForTest bool
	// EnableHysteria2PortHopping 默认为 false：强制回退主 server_port，严防随机跳跃到未放行端口导致 100% 假死。
	EnableHysteria2PortHopping bool
}

// isValidRealityPublicKey 校验 Reality 公钥是否为合法的 32 字节 RawURL Base64 编码且不含控制字符。
func isValidRealityPublicKey(raw string) bool {
	pbk := strings.TrimSpace(raw)
	if pbk == "" || hasControlChars(pbk) {
		return false
	}
	dec, err := base64.RawURLEncoding.DecodeString(pbk)
	return err == nil && len(dec) == 32
}

// isValidRealityShortID 校验 Reality 短标识：空串允许，非空时仅允许偶数位十六进制字符且不超过 16 字符（8 字节），
// 防止传入上游 sing-box 的 hex.Decode([8]byte) 发生越界崩溃。
func isValidRealityShortID(raw string) bool {
	sid := strings.TrimSpace(raw)
	if sid == "" {
		return true
	}
	if len(sid) > 16 || len(sid)%2 != 0 {
		return false
	}
	for i := 0; i < len(sid); i++ {
		ch := sid[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')) {
			return false
		}
	}
	return true
}

// validateRealityOptions 统一校验 Reality 公钥与短标识组合合法性。
func validateRealityOptions(pbkRaw, sidRaw string) error {
	pbk := strings.TrimSpace(pbkRaw)
	sid := strings.TrimSpace(sidRaw)
	if pbk != "" && !isValidRealityPublicKey(pbk) {
		return fmt.Errorf("%w：Reality 公钥格式非法（须为 32 字节 Base64URL）", ErrUnsupportedProtocol)
	}
	if sid != "" {
		if pbk == "" {
			return fmt.Errorf("%w：配置了 Reality 短标识但缺少公钥", ErrUnsupportedProtocol)
		}
		if !isValidRealityShortID(sid) {
			return fmt.Errorf("%w：Reality 短标识格式非法（仅允许不超过 16 位偶数十六进制字符）", ErrUnsupportedProtocol)
		}
	}
	return nil
}

// isValidHTTPHeaderName 按 RFC 9110 tchar 字符集校验 HTTP 请求头键名合法性，拦截冒号、空格与控制字符。
func isValidHTTPHeaderName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') {
			continue
		}
		switch ch {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

// validateHeadersMap 严格校验传输层请求头字典键名符合 RFC 9110 且值不含控制字符。
func validateHeadersMap(label string, headers map[string]string) error {
	for k, v := range headers {
		if !isValidHTTPHeaderName(k) {
			return fmt.Errorf("%w：%s 包含非法请求头名称", ErrUnsupportedProtocol, label)
		}
		if hasControlChars(v) {
			return fmt.Errorf("%w：%s 包含非法控制字符", ErrUnsupportedProtocol, label)
		}
	}
	return nil
}

// validateNodeConfigStrings 对节点全部文本配置与切片/字典字段执行统一控制字符与请求头名防线校验。
func validateNodeConfigStrings(cfg NodeConfig) error {
	fields := []struct {
		name string
		val  string
	}{
		{"server", cfg.Server},
		{"uuid", cfg.UUID},
		{"flow", cfg.Flow},
		{"encryption", cfg.Encryption},
		{"packet_encoding", cfg.PacketEncoding},
		{"username", cfg.Username},
		{"password", cfg.Password},
		{"method", cfg.Method},
		{"plugin", cfg.Plugin},
		{"plugin_opts", cfg.PluginOpts},
		{"security", cfg.Security},
		{"sni", cfg.SNI},
		{"fingerprint", cfg.Fingerprint},
		{"reality_public_key", cfg.RealityPublicKey},
		{"reality_short_id", cfg.RealityShortID},
		{"network", cfg.Network},
		{"ws_path", cfg.WSPath},
		{"ws_host", cfg.WSHost},
		{"ws_early_data_header_name", cfg.WSEarlyDataHeaderName},
		{"grpc_service_name", cfg.GRPCServiceName},
		{"httpupgrade_path", cfg.HTTPUpgradePath},
		{"httpupgrade_host", cfg.HTTPUpgradeHost},
		{"http_path", cfg.HTTPPath},
		{"http_method", cfg.HTTPMethod},
		{"obfs", cfg.Obfs},
		{"obfs_password", cfg.ObfsPassword},
		{"hop_interval", cfg.HopInterval},
		{"congestion_control", cfg.CongestionControl},
		{"udp_relay_mode", cfg.UDPRelayMode},
	}
	for _, f := range fields {
		if hasControlChars(f.val) {
			return fmt.Errorf("%w：字段 %s 包含非法控制字符", ErrUnsupportedProtocol, f.name)
		}
	}
	for _, s := range cfg.ALPN {
		if hasControlChars(s) {
			return fmt.Errorf("%w：ALPN 配置包含非法控制字符", ErrUnsupportedProtocol)
		}
	}
	for _, s := range cfg.HTTPHosts {
		if hasControlChars(s) {
			return fmt.Errorf("%w：HTTP 主机配置包含非法控制字符", ErrUnsupportedProtocol)
		}
	}
	for _, s := range cfg.ServerPorts {
		if hasControlChars(s) {
			return fmt.Errorf("%w：端口区间配置包含非法控制字符", ErrUnsupportedProtocol)
		}
	}
	for _, s := range cfg.HopPorts {
		if hasControlChars(s) {
			return fmt.Errorf("%w：备用端口区间配置包含非法控制字符", ErrUnsupportedProtocol)
		}
	}
	if cfg.WSEarlyDataHeaderName != "" && !isValidHTTPHeaderName(strings.TrimSpace(cfg.WSEarlyDataHeaderName)) {
		return fmt.Errorf("%w：WebSocket 早期数据请求头名称非法", ErrUnsupportedProtocol)
	}
	if err := validateHeadersMap("ws_headers", cfg.WSHeaders); err != nil {
		return err
	}
	if err := validateHeadersMap("httpupgrade_headers", cfg.HTTPUpgradeHeaders); err != nil {
		return err
	}
	if err := validateHeadersMap("http_headers", cfg.HTTPHeaders); err != nil {
		return err
	}
	return nil
}

// ValidateAndNormalizeConfig 对单个节点配置执行规范化校验，严守 SSRF、VLESS 后量子加密、白名单与端口回退红线。
func ValidateAndNormalizeConfig(cfg NodeConfig, opts OutboundBuildOptions) (NodeConfig, error) {
	norm := cfg
	norm.Protocol = strings.ToLower(strings.TrimSpace(norm.Protocol))
	norm.Server = strings.Trim(strings.TrimSpace(norm.Server), "[]")
	if norm.Server == "" {
		return NodeConfig{}, fmt.Errorf("%w：缺少代理服务器地址", ErrUnsupportedProtocol)
	}
	if err := validateNodeConfigStrings(norm); err != nil {
		return NodeConfig{}, err
	}
	if !opts.AllowPrivateServerForTest {
		if err := ValidateServerSafe(norm.Server); err != nil {
			return NodeConfig{}, err
		}
	}
	if err := validateRealityOptions(norm.RealityPublicKey, norm.RealityShortID); err != nil {
		return NodeConfig{}, err
	}
	norm.RealityPublicKey = strings.TrimSpace(norm.RealityPublicKey)
	norm.RealityShortID = strings.TrimSpace(norm.RealityShortID)

	// Hysteria2 若仅提供了 server_ports/hop_ports 而无主端口，自动提取首个合法端口作为主 server_port。
	if norm.Protocol == "hysteria2" || norm.Protocol == "hy2" {
		norm.Protocol = "hysteria2"
		if norm.Port < 1 || norm.Port > 65535 {
			_, first := ParseServerPortsList(append(append([]string{}, norm.ServerPorts...), norm.HopPorts...))
			if first > 0 {
				norm.Port = first
			}
		}
	}
	if norm.Port < 1 || norm.Port > 65535 {
		return NodeConfig{}, fmt.Errorf("%w：代理端口号超出合法范围（1~65535）", ErrUnsupportedProtocol)
	}

	switch norm.Protocol {
	case "vless":
		if IsUnsupportedVLESSEncryption(norm.Encryption) {
			return NodeConfig{}, ErrUnsupportedVLESSEncryption
		}
		if netType, ok := isSupportedV2RayNetwork(norm.Network); !ok {
			return NodeConfig{}, fmt.Errorf("%w：%s（仅支持 tcp/ws/grpc/httpupgrade/http/h2）", ErrUnsupportedTransport, netType)
		}
		norm.Encryption = ""
		norm.UUID = strings.TrimSpace(norm.UUID)
		if norm.UUID == "" {
			return NodeConfig{}, fmt.Errorf("%w：VLESS 缺少 uuid", ErrUnsupportedProtocol)
		}
		norm.Flow = SanitizeVLESSFlow(norm.Flow)
		pe := strings.ToLower(strings.TrimSpace(norm.PacketEncoding))
		if pe != "packetaddr" && pe != "xudp" {
			norm.PacketEncoding = ""
		} else {
			norm.PacketEncoding = pe
		}
	case "vmess":
		if netType, ok := isSupportedV2RayNetwork(norm.Network); !ok {
			return NodeConfig{}, fmt.Errorf("%w：%s（仅支持 tcp/ws/grpc/httpupgrade/http/h2）", ErrUnsupportedTransport, netType)
		}
		norm.UUID = strings.TrimSpace(norm.UUID)
		if norm.UUID == "" {
			return NodeConfig{}, fmt.Errorf("%w：VMess 缺少 uuid", ErrUnsupportedProtocol)
		}
		norm.Security = firstNonEmpty(norm.Security, "auto")
		if norm.AlterID < 0 {
			norm.AlterID = 0
		}
	case "trojan":
		if netType, ok := isSupportedV2RayNetwork(norm.Network); !ok {
			return NodeConfig{}, fmt.Errorf("%w：%s（仅支持 tcp/ws/grpc/httpupgrade/http/h2）", ErrUnsupportedTransport, netType)
		}
		if strings.TrimSpace(norm.Password) == "" {
			return NodeConfig{}, fmt.Errorf("%w：Trojan 缺少密码", ErrUnsupportedProtocol)
		}
		norm.TLS = true
	case "shadowsocks", "ss":
		norm.Protocol = "shadowsocks"
		norm.Method = strings.TrimSpace(norm.Method)
		if norm.Method == "" || strings.TrimSpace(norm.Password) == "" {
			return NodeConfig{}, fmt.Errorf("%w：Shadowsocks 缺少加密方式或密码", ErrUnsupportedProtocol)
		}
		norm.Plugin, norm.PluginOpts = SanitizeSSPlugin(norm.Plugin, norm.PluginOpts)
	case "hysteria2":
		if strings.TrimSpace(norm.Password) == "" {
			return NodeConfig{}, fmt.Errorf("%w：Hysteria2 缺少认证密码", ErrUnsupportedProtocol)
		}
		if norm.UpMbps < 0 || norm.UpMbps > maxHysteria2Mbps || norm.DownMbps < 0 || norm.DownMbps > maxHysteria2Mbps {
			return NodeConfig{}, fmt.Errorf("%w：Hysteria2 带宽配置超出安全范围（0~%d Mbps）", ErrUnsupportedProtocol, maxHysteria2Mbps)
		}
		norm.HopInterval = sanitizeHopInterval(norm.HopInterval)
		norm.TLS = true
		norm.Fingerprint = ""
		norm.RealityPublicKey = ""
		norm.RealityShortID = ""
		// 严格执行主端口默认回退红线：把历史 server_ports 转移到备用 hop_ports，清空 server_ports 防盲目跳跃。
		if !opts.EnableHysteria2PortHopping && len(norm.ServerPorts) > 0 {
			valid, _ := ParseServerPortsList(norm.ServerPorts)
			if len(valid) > 0 && len(norm.HopPorts) == 0 {
				norm.HopPorts = valid
			}
			norm.ServerPorts = nil
			norm.Hy2SinglePortFallback = true
		}
	case "tuic":
		norm.UUID = strings.TrimSpace(norm.UUID)
		if norm.UUID == "" {
			return NodeConfig{}, fmt.Errorf("%w：TUIC 缺少 uuid", ErrUnsupportedProtocol)
		}
		norm.CongestionControl = sanitizeTUICCC(norm.CongestionControl)
		norm.UDPRelayMode = sanitizeTUICUDPMode(norm.UDPRelayMode)
		norm.TLS = true
		norm.Fingerprint = ""
		norm.RealityPublicKey = ""
		norm.RealityShortID = ""
	case "anytls":
		if strings.TrimSpace(norm.Password) == "" {
			return NodeConfig{}, fmt.Errorf("%w：AnyTLS 缺少认证密码", ErrUnsupportedProtocol)
		}
		norm.TLS = true
	case "socks5", "socks":
		norm.Protocol = "socks5"
		if norm.TLS {
			return NodeConfig{}, fmt.Errorf("%w：SOCKS5 代理不支持 TLS 加密传输，已拒绝以防降级明文传输", ErrUnsupportedProtocol)
		}
	case "http", "https":
		if norm.Protocol == "https" {
			norm.TLS = true
		}
	default:
		return NodeConfig{}, fmt.Errorf("%w：不支持的代理协议 %s", ErrUnsupportedProtocol, norm.Protocol)
	}

	if norm.Protocol != "hysteria2" && norm.Protocol != "tuic" {
		norm.Fingerprint = SanitizeUTLSFingerprint(norm.Fingerprint, norm.RealityPublicKey != "")
	}
	return norm, nil
}

// BuildSingboxOutbound 将规范化节点配置构造为 sing-box v1.14.8 标准 option.Outbound。
func BuildSingboxOutbound(tag string, cfg NodeConfig, opts OutboundBuildOptions) (option.Outbound, error) {
	norm, err := ValidateAndNormalizeConfig(cfg, opts)
	if err != nil {
		return option.Outbound{}, err
	}
	if tag == "" {
		tag = "proxy"
	}
	srv := option.ServerOptions{
		Server:     norm.Server,
		ServerPort: uint16(norm.Port),
	}

	switch norm.Protocol {
	case "vless":
		tr, trErr := buildV2RayTransport(norm)
		if trErr != nil {
			return option.Outbound{}, trErr
		}
		vOpts := &option.VLESSOutboundOptions{
			ServerOptions: srv,
			UUID:          norm.UUID,
			Flow:          norm.Flow,
			Transport:     tr,
		}
		if norm.PacketEncoding != "" {
			pe := norm.PacketEncoding
			vOpts.PacketEncoding = &pe
		}
		vOpts.TLS = buildOutboundTLS(norm, norm.RealityPublicKey != "")
		return option.Outbound{Type: C.TypeVLESS, Tag: tag, Options: vOpts}, nil

	case "vmess":
		tr, trErr := buildV2RayTransport(norm)
		if trErr != nil {
			return option.Outbound{}, trErr
		}
		mOpts := &option.VMessOutboundOptions{
			ServerOptions: srv,
			UUID:          norm.UUID,
			Security:      norm.Security,
			AlterId:       norm.AlterID,
			Transport:     tr,
		}
		mOpts.TLS = buildOutboundTLS(norm, false)
		return option.Outbound{Type: C.TypeVMess, Tag: tag, Options: mOpts}, nil

	case "trojan":
		tr, trErr := buildV2RayTransport(norm)
		if trErr != nil {
			return option.Outbound{}, trErr
		}
		tOpts := &option.TrojanOutboundOptions{
			ServerOptions: srv,
			Password:      norm.Password,
			Transport:     tr,
		}
		tOpts.TLS = buildOutboundTLS(norm, true)
		return option.Outbound{Type: C.TypeTrojan, Tag: tag, Options: tOpts}, nil

	case "shadowsocks":
		plugin, pluginOpts := SanitizeSSPlugin(norm.Plugin, norm.PluginOpts)
		sOpts := &option.ShadowsocksOutboundOptions{
			ServerOptions: srv,
			Method:        norm.Method,
			Password:      norm.Password,
			Plugin:        plugin,
			PluginOptions: pluginOpts,
		}
		return option.Outbound{Type: C.TypeShadowsocks, Tag: tag, Options: sOpts}, nil

	case "hysteria2":
		hOpts := &option.Hysteria2OutboundOptions{
			ServerOptions: srv,
			Password:      norm.Password,
			UpMbps:        norm.UpMbps,
			DownMbps:      norm.DownMbps,
		}
		// 仅在显式开启端口跳跃且存在合法区间时才切换为 server_ports，默认始终用主 server_port。
		if opts.EnableHysteria2PortHopping {
			ranges, _ := ParseServerPortsList(append(append([]string{}, norm.ServerPorts...), norm.HopPorts...))
			if len(ranges) > 0 {
				hOpts.ServerPort = 0
				hOpts.ServerPorts = badoption.Listable[string](ranges)
				if d, dErr := time.ParseDuration(norm.HopInterval); dErr == nil && d >= minHy2HopInterval && d <= maxHy2HopInterval {
					hOpts.HopInterval = badoption.Duration(d)
				}
			}
		}
		if strings.EqualFold(norm.Obfs, C.Hysteria2ObfsTypeSalamander) && norm.ObfsPassword != "" {
			hOpts.Obfs = &option.Hysteria2Obfs{
				Type:     C.Hysteria2ObfsTypeSalamander,
				Password: norm.ObfsPassword,
			}
		}
		hOpts.TLS = buildOutboundTLS(norm, true)
		return option.Outbound{Type: C.TypeHysteria2, Tag: tag, Options: hOpts}, nil

	case "tuic":
		tuOpts := &option.TUICOutboundOptions{
			ServerOptions:     srv,
			UUID:              norm.UUID,
			Password:          norm.Password,
			CongestionControl: norm.CongestionControl,
			UDPRelayMode:      norm.UDPRelayMode,
			ZeroRTTHandshake:  norm.ZeroRTTHandshake,
		}
		tuOpts.TLS = buildOutboundTLS(norm, true)
		return option.Outbound{Type: C.TypeTUIC, Tag: tag, Options: tuOpts}, nil

	case "anytls":
		aOpts := &option.AnyTLSOutboundOptions{
			ServerOptions: srv,
			Password:      norm.Password,
		}
		aOpts.TLS = buildOutboundTLS(norm, true)
		return option.Outbound{Type: C.TypeAnyTLS, Tag: tag, Options: aOpts}, nil

	case "socks5":
		skOpts := &option.SOCKSOutboundOptions{
			ServerOptions: srv,
			Version:       "5",
			Username:      norm.Username,
			Password:      norm.Password,
		}
		return option.Outbound{Type: C.TypeSOCKS, Tag: tag, Options: skOpts}, nil

	case "http", "https":
		httpOpts := &option.HTTPOutboundOptions{
			ServerOptions: srv,
			Username:      norm.Username,
			Password:      norm.Password,
			Path:          norm.HTTPPath,
			Headers:       toBadHTTPHeader(norm.HTTPHeaders),
		}
		if norm.Protocol == "https" || norm.TLS {
			httpOpts.TLS = buildOutboundTLS(norm, true)
		}
		return option.Outbound{Type: C.TypeHTTP, Tag: tag, Options: httpOpts}, nil
	}

	return option.Outbound{}, fmt.Errorf("%w：不支持的代理协议 %s", ErrUnsupportedProtocol, norm.Protocol)
}

func buildOutboundTLS(cfg NodeConfig, forceEnabled bool) *option.OutboundTLSOptions {
	if !forceEnabled && !cfg.TLS {
		return nil
	}
	tlsOpts := &option.OutboundTLSOptions{
		Enabled:    true,
		ServerName: firstNonEmpty(cfg.SNI, cfg.Server),
		Insecure:   cfg.Insecure,
	}
	if len(cfg.ALPN) > 0 {
		tlsOpts.ALPN = badoption.Listable[string](cfg.ALPN)
	}
	// Hysteria2 / TUIC 基于 QUIC 协议，sing-box 严禁附加 uTLS 或 Reality，构建层亦作兜底隔离以兼容历史存量配置。
	proto := strings.ToLower(strings.TrimSpace(cfg.Protocol))
	if proto == "hysteria2" || proto == "hy2" || proto == "tuic" {
		return tlsOpts
	}
	pbk := strings.TrimSpace(cfg.RealityPublicKey)
	fp := SanitizeUTLSFingerprint(cfg.Fingerprint, pbk != "")
	if fp != "" && HasUTLSSupport {
		tlsOpts.UTLS = &option.OutboundUTLSOptions{
			Enabled:     true,
			Fingerprint: fp,
		}
	}
	if pbk != "" {
		tlsOpts.Reality = &option.OutboundRealityOptions{
			Enabled:   true,
			PublicKey: pbk,
			ShortID:   strings.TrimSpace(cfg.RealityShortID),
		}
		if tlsOpts.UTLS == nil && HasUTLSSupport {
			tlsOpts.UTLS = &option.OutboundUTLSOptions{
				Enabled:     true,
				Fingerprint: "chrome",
			}
		}
	}
	return tlsOpts
}

func buildV2RayTransport(cfg NodeConfig) (*option.V2RayTransportOptions, error) {
	netType := strings.ToLower(strings.TrimSpace(cfg.Network))
	switch netType {
	case "", "tcp":
		return nil, nil
	case "ws":
		headers := cloneHeaders(cfg.WSHeaders)
		if cfg.WSHost != "" && findHeaderIgnoreCase(headers, "host") == "" {
			headers["Host"] = cfg.WSHost
		}
		ws := option.V2RayWebsocketOptions{
			Path:                firstNonEmpty(cfg.WSPath, "/"),
			Headers:             toBadHTTPHeader(headers),
			EarlyDataHeaderName: cfg.WSEarlyDataHeaderName,
		}
		if cfg.WSMaxEarlyData > 0 {
			ws.MaxEarlyData = uint32(cfg.WSMaxEarlyData)
		}
		return &option.V2RayTransportOptions{
			Type:             C.V2RayTransportTypeWebsocket,
			WebsocketOptions: ws,
		}, nil
	case "grpc":
		return &option.V2RayTransportOptions{
			Type: C.V2RayTransportTypeGRPC,
			GRPCOptions: option.V2RayGRPCOptions{
				ServiceName: cfg.GRPCServiceName,
			},
		}, nil
	case "httpupgrade":
		host := firstNonEmpty(cfg.HTTPUpgradeHost, findHeaderIgnoreCase(cfg.HTTPUpgradeHeaders, "host"))
		return &option.V2RayTransportOptions{
			Type: C.V2RayTransportTypeHTTPUpgrade,
			HTTPUpgradeOptions: option.V2RayHTTPUpgradeOptions{
				Host:    host,
				Path:    firstNonEmpty(cfg.HTTPUpgradePath, "/"),
				Headers: toBadHTTPHeader(cfg.HTTPUpgradeHeaders),
			},
		}, nil
	case "http", "h2":
		hosts := cfg.HTTPHosts
		if len(hosts) == 0 {
			if hdrHost := findHeaderIgnoreCase(cfg.HTTPHeaders, "host"); hdrHost != "" {
				hosts = splitCommaList(hdrHost)
			}
		}
		return &option.V2RayTransportOptions{
			Type: C.V2RayTransportTypeHTTP,
			HTTPOptions: option.V2RayHTTPOptions{
				Host:    badoption.Listable[string](hosts),
				Path:    firstNonEmpty(cfg.HTTPPath, "/"),
				Method:  cfg.HTTPMethod,
				Headers: toBadHTTPHeader(cfg.HTTPHeaders),
			},
		}, nil
	default:
		// 严禁把 xhttp/splithttp/kcp/quic 等未实现传输层静默退化为裸 TCP，必须返回明确中文不支持错误。
		return nil, fmt.Errorf("%w：%s（仅支持 tcp/ws/grpc/httpupgrade/http/h2）", ErrUnsupportedTransport, netType)
	}
}

func toBadHTTPHeader(headers map[string]string) badoption.HTTPHeader {
	if len(headers) == 0 {
		return nil
	}
	out := make(badoption.HTTPHeader, len(headers))
	for k, v := range headers {
		out[k] = badoption.Listable[string]{v}
	}
	return out
}

func cloneHeaders(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src)+1)
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// backfillShadowsocksPluginHost 在生产模式执行域名解析钉扎改写服务器地址为数字 IP 之前，
// 为省略主机名参数的 v2ray-plugin / obfs-local 暗影套接口插件补回转义后的原始域名，避免握手 SNI/Host 退化。
func backfillShadowsocksPluginHost(pluginRaw, optsRaw, origHost string) (string, string) {
	plugin, cleanOpts := SanitizeSSPlugin(pluginRaw, optsRaw)
	host := strings.TrimSpace(origHost)
	if plugin == "" || host == "" || hasControlChars(host) {
		return plugin, cleanOpts
	}
	pairs := parseSIP003PluginOpts(cleanOpts)
	var hostKey string
	switch plugin {
	case "v2ray-plugin":
		for _, p := range pairs {
			if p.hasVal && strings.EqualFold(strings.TrimSpace(p.key), "host") && strings.TrimSpace(p.val) != "" {
				return plugin, cleanOpts
			}
		}
		hostKey = "host"
	case "obfs-local":
		for _, p := range pairs {
			if !p.hasVal || strings.TrimSpace(p.val) == "" {
				continue
			}
			lk := strings.ToLower(strings.TrimSpace(p.key))
			if lk == "obfs-host" || lk == "host" {
				return plugin, cleanOpts
			}
		}
		hostKey = "obfs-host"
	default:
		return plugin, cleanOpts
	}
	addition := hostKey + "=" + escapeSIP003Value(host)
	merged := addition
	if cleanOpts != "" {
		merged = cleanOpts + ";" + addition
	}
	if len(merged) > ssPluginOptsMaxLen {
		return plugin, cleanOpts
	}
	return SanitizeSSPlugin(plugin, merged)
}
