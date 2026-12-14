// 包 proxycore 的防服务端请求伪造（SSRF）核心模块：混淆地址解析、公网网段校验与 DNS 实解析复核。
package proxycore

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrSSRFBlocked 标识目标主机或解析结果触碰回环、私网、云元数据或保留地址而被安全拦截。
var ErrSSRFBlocked = errors.New("安全拦截")

// DNSResolver 定义供单元测试替换的域名解析抽象。
type DNSResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

var (
	blockedHostExact = map[string]struct{}{
		"localhost":                {},
		"localhost.localdomain":    {},
		"ip6-localhost":            {},
		"ip6-loopback":             {},
		"metadata":                 {},
		"metadata.google.internal": {},
		"metadata.goog":            {}, "metadata.aliyuncs.com": {}, "metadata.aliyun.com": {}, "192.0.0.192": {}, "metadata.nic.internal": {}, "metadata.packet.net": {}, "instance-data.ec2.internal": {},
		"instance-data":           {},
		"metadata.azure.internal": {},
		"metadata.tencentyun.com": {},
		"fd00:ec2::254":           {},
		"169.254.169.254":         {},
		"169.254.170.2":           {},
		"100.100.100.200":         {},
	}

	blockedHostSuffixes = []string{
		".localhost",
		".local",
		".localdomain",
		".internal",
		".home.arpa",
		".lan",
	}

	blockedPrefixes = mustParsePrefixes(
		"0.0.0.0/8",
		"10.0.0.0/8",
		"100.64.0.0/10",
		"127.0.0.0/8",
		"169.254.0.0/16",
		"172.16.0.0/12",
		"192.0.0.0/24",
		"192.0.2.0/24",
		"192.168.0.0/16",
		"198.18.0.0/15",
		"198.51.100.0/24",
		"203.0.113.0/24",
		"224.0.0.0/4",
		"240.0.0.0/4",
		"255.255.255.255/32",
		"::/96", "2001::/32",
		"::1/128",
		"64:ff9b::/96",
		"64:ff9b:1::/48", // 本地 NAT64，可映射到内网 IPv4
		"2002::/16",      // 6to4，可内嵌回环或私网 IPv4
		"100::/64",
		"2001:db8::/32",
		"fc00::/7",
		"fe80::/10",
		"ff00::/8",
	)

	validHostRE     = regexp.MustCompile(`^[a-z0-9._-]+$`)
	singleIntHostRE = regexp.MustCompile(`^(?:0x[0-9a-f]+|0[0-7]+|[0-9]+)$`)
	dottedNumHostRE = regexp.MustCompile(`^[0-9a-fx.]+$`)
)

func mustParsePrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

// ParseObfuscatedIP 识别标准 IPv4/IPv6 以及十进制、十六进制、八进制和点分简写伪装 IP（防 SSRF 绕过）。
func ParseObfuscatedIP(host string) (netip.Addr, bool) {
	clean := strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	if clean == "" {
		return netip.Addr{}, false
	}
	if idx := strings.IndexByte(clean, '%'); idx > 0 {
		clean = clean[:idx]
	}
	if addr, err := netip.ParseAddr(clean); err == nil {
		return addr.Unmap(), true
	}

	if singleIntHostRE.MatchString(clean) {
		val, err := parseIPv4IntPart(clean)
		if err == nil && val <= 0xFFFFFFFF {
			return ipv4FromUint32(uint32(val)), true
		}
	}

	if strings.Contains(clean, ".") && dottedNumHostRE.MatchString(clean) {
		parts := strings.Split(clean, ".")
		if len(parts) >= 2 && len(parts) <= 4 {
			nums := make([]uint64, len(parts))
			allValid := true
			for i, p := range parts {
				v, err := parseIPv4IntPart(p)
				if err != nil {
					allValid = false
					break
				}
				nums[i] = v
			}
			if allValid {
				if addr, ok := assembleInetAton(nums); ok {
					return addr, true
				}
			}
		}
	}

	return netip.Addr{}, false
}

func parseIPv4IntPart(raw string) (uint64, error) {
	if raw == "" {
		return 0, errors.New("空数字段")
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

func assembleInetAton(parts []uint64) (netip.Addr, bool) {
	var v uint32
	switch len(parts) {
	case 2:
		if parts[0] > 0xFF || parts[1] > 0xFFFFFF {
			return netip.Addr{}, false
		}
		v = uint32(parts[0]<<24 | parts[1])
	case 3:
		if parts[0] > 0xFF || parts[1] > 0xFF || parts[2] > 0xFFFF {
			return netip.Addr{}, false
		}
		v = uint32(parts[0]<<24 | parts[1]<<16 | parts[2])
	case 4:
		if parts[0] > 0xFF || parts[1] > 0xFF || parts[2] > 0xFF || parts[3] > 0xFF {
			return netip.Addr{}, false
		}
		v = uint32(parts[0]<<24 | parts[1]<<16 | parts[2]<<8 | parts[3])
	default:
		return netip.Addr{}, false
	}
	return ipv4FromUint32(v), true
}

func ipv4FromUint32(v uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{
		byte(v >> 24),
		byte(v >> 16),
		byte(v >> 8),
		byte(v),
	})
}

// IsPublicSafeIP 严格判定单个 IP 是否为允许连接的公网地址（拦杀回环、私网、云元数据、链路本地、CGNAT 与保留段）。
func IsPublicSafeIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	a := addr.Unmap()
	if _, hit := blockedHostExact[strings.ToLower(a.String())]; hit {
		return false
	}
	if a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() || a.IsUnspecified() || a.IsInterfaceLocalMulticast() {
		return false
	}
	for _, pfx := range blockedPrefixes {
		if pfx.Contains(a) {
			return false
		}
	}
	return a.IsGlobalUnicast()
}

// ValidateServerSafe 静态校验代理节点或订阅地址主机名是否符合公网安全边界。
func ValidateServerSafe(server string) error {
	host := strings.TrimSuffix(strings.ToLower(strings.Trim(strings.TrimSpace(server), "[]")), ".")
	if host == "" || len(host) > 255 {
		return fmt.Errorf("%w：主机地址为空或超长", ErrSSRFBlocked)
	}
	if hasControlChars(host) || strings.ContainsAny(host, " \t\r\n") {
		return fmt.Errorf("%w：主机地址包含非法空白或控制字符", ErrSSRFBlocked)
	}
	if _, hit := blockedHostExact[host]; hit {
		return fmt.Errorf("%w：禁止指向本机、内网或云元数据地址（%s）", ErrSSRFBlocked, MaskServer(host))
	}
	for _, suf := range blockedHostSuffixes {
		if strings.HasSuffix(host, suf) {
			return fmt.Errorf("%w：禁止指向本地域或内网后缀地址（%s）", ErrSSRFBlocked, MaskServer(host))
		}
	}
	if addr, ok := ParseObfuscatedIP(host); ok {
		if !IsPublicSafeIP(addr) {
			return fmt.Errorf("%w：禁止指向回环、私网、链路本地或云元数据网段（%s）", ErrSSRFBlocked, MaskServer(host))
		}
		return nil
	}
	if !strings.Contains(host, ".") {
		return fmt.Errorf("%w：禁止指向无公网后缀的内网短主机名", ErrSSRFBlocked)
	}
	if !validHostRE.MatchString(host) {
		return fmt.Errorf("%w：主机名包含非法字符", ErrSSRFBlocked)
	}
	return nil
}

// ValidateSubscriptionURLStatic 静态校验订阅链接协议、端口、控制字符与主机安全边界。
func ValidateSubscriptionURLStatic(rawURL string) (*url.URL, error) {
	clean := strings.TrimSpace(rawURL)
	if clean == "" || hasControlChars(clean) {
		return nil, fmt.Errorf("%w：订阅链接为空或包含非法控制字符", ErrSSRFBlocked)
	}
	u, err := url.Parse(clean)
	if err != nil {
		return nil, fmt.Errorf("订阅链接格式不合法，仅允许公网 http:// 或 https:// 地址")
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("订阅链接格式不合法，仅允许公网 http:// 或 https:// 地址")
	}
	if pStr := u.Port(); pStr != "" {
		if _, ok := parsePortString(pStr); !ok {
			return nil, fmt.Errorf("订阅链接端口号超出合法范围（1~65535）")
		}
	}
	if err := ValidateServerSafe(u.Hostname()); err != nil {
		return nil, err
	}
	return u, nil
}

// AssertHostDNSSSRFSafe 对主机名执行 DNS 实解析复核，确保全部解析 IP 均属于安全公网段（防 DNS 重绑定）。
func AssertHostDNSSSRFSafe(ctx context.Context, host string, resolver DNSResolver) ([]netip.Addr, error) {
	clean := strings.TrimSuffix(strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]")), ".")
	if addr, ok := ParseObfuscatedIP(clean); ok {
		if !IsPublicSafeIP(addr) {
			return nil, fmt.Errorf("%w：禁止向非公网或云元数据地址发起连接（%s）", ErrSSRFBlocked, MaskServer(clean))
		}
		return []netip.Addr{addr.Unmap()}, nil
	}
	if err := ValidateServerSafe(clean); err != nil {
		return nil, err
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	addrs, err := resolver.LookupNetIP(lookupCtx, "ip", clean)
	if err != nil {
		return nil, fmt.Errorf("域名解析失败（%s）：%s", MaskServer(clean), SanitizeError(err.Error(), 140))
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("域名未解析到有效地址（%s）", MaskServer(clean))
	}
	safeAddrs := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		unmapped := a.Unmap()
		if !IsPublicSafeIP(unmapped) {
			return nil, fmt.Errorf("%w：域名解析到了回环、私网或云元数据地址，已阻断连接（%s）", ErrSSRFBlocked, MaskServer(clean))
		}
		safeAddrs = append(safeAddrs, unmapped)
	}
	return safeAddrs, nil
}
