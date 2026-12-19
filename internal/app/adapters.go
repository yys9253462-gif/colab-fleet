// 包 app 的跨领域最小解耦适配器集合（原生谷歌协议、多候选零泄漏代理池、自有 SSH 直连与精确端口隧道桥接）。
package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// colabRuntimeBridge 统一桥接原生谷歌协议、WebSocket-SSH 隧道与自有 SSH 主机，满足算力池、抢卡、配方与工作台最小接口。
type colabRuntimeBridge struct {
	store    *db.Store
	vault    *core.Vault
	accounts *accounts.Service
	tunnels  *colab.TunnelManager

	cliVerifyMu        sync.Mutex
	cliVerifyClosed    bool
	cliVerifyWG        sync.WaitGroup
	cliVerifyInflight  map[string]*cliVerifyFlight
	cliVerifyCache     map[string]cliVerifyCacheEntry
	asyncQuotaInflight map[string]*asyncQuotaFlight

	publicRuntimeMu    sync.Mutex
	publicRuntimeIDs   map[string]string
	publicRuntimeOrder map[string][]string
	quotaBootstrapFn   func(ctx context.Context, profile *colab.CLIProfile, preferredProjectID string) (*colab.QuotaProjectBootstrapResult, error)
	asyncQuotaRunFn    func(ctx context.Context, accountID string)

	routeCache  routeCache
	driveMounts driveMounts
}

const cliVerifyCacheTTL = 60 * time.Second

type cliVerifyCacheEntry struct {
	profile      *colab.CLIProfile
	dir          string
	email        string
	proxyURL     string
	quotaProject string
	expiresAt    time.Time
}

type cliVerifyFlight struct {
	cancel       context.CancelFunc
	done         chan struct{}
	profile      *colab.CLIProfile
	dir          string
	email        string
	quotaProject string
	err          error
}

type asyncQuotaFlight struct {
	cancel context.CancelFunc
}

func newColabRuntimeBridge(store *db.Store, vault *core.Vault, accSvc *accounts.Service, tunnels *colab.TunnelManager) *colabRuntimeBridge {
	return &colabRuntimeBridge{
		store:              store,
		vault:              vault,
		accounts:           accSvc,
		tunnels:            tunnels,
		cliVerifyInflight:  make(map[string]*cliVerifyFlight),
		cliVerifyCache:     make(map[string]cliVerifyCacheEntry),
		asyncQuotaInflight: make(map[string]*asyncQuotaFlight),
		publicRuntimeIDs:   make(map[string]string),
		publicRuntimeOrder: make(map[string][]string),
	}
}

var (
	appOutboundBlockedProxyPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("100.100.100.200/32"),
		netip.MustParsePrefix("192.0.0.192/32"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("255.255.255.255/32"),
		netip.MustParsePrefix("::/96"),
		netip.MustParsePrefix("2001::/32"),
		netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("ff00::/8"),
		netip.MustParsePrefix("fd00:ec2::254/128"),
	}
)

// validateAppOutboundProxyURL 与账号域保持一致的出口代理静态安全校验：
// 拒绝控制字符、空白、非法协议、路径/查询/锚点、云元数据/链路本地/过渡网段及混淆回环；
// 标准本机回环（127.0.0.1 / ::1 / localhost）须显式指定 1024-65535 非特权端口。
func validateAppOutboundProxyURL(raw string) (string, error) {
	for _, r := range raw {
		if unicode.IsControl(r) {
			return "", errors.New("代理地址包含非法控制字符或换行符")
		}
	}
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return "", nil
	}
	if len(clean) > 512 {
		return "", errors.New("代理地址长度不能超过 512 个字符")
	}
	if strings.IndexFunc(clean, unicode.IsSpace) >= 0 {
		return "", errors.New("代理地址不允许包含空白字符")
	}
	parsed, err := url.Parse(clean)
	if err != nil || parsed.Host == "" || parsed.Opaque != "" {
		return "", errors.New("代理地址格式无效")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", errors.New("代理协议仅支持 http、https、socks5 或 socks5h")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", errors.New("代理地址不允许包含路径、查询参数或锚点片段")
	}
	if strings.HasSuffix(parsed.Host, ":") {
		return "", errors.New("代理端口不能为空")
	}
	rawHost := strings.TrimSpace(parsed.Hostname())
	if strings.Contains(rawHost, "%") {
		return "", errors.New("代理主机名不允许包含区域标识（%）")
	}
	host := strings.TrimSuffix(strings.ToLower(strings.Trim(rawHost, "[]")), ".")
	if host == "" || len(host) > 255 {
		return "", errors.New("代理地址缺少有效主机名")
	}
	if isAppCloudMetadataProxyHost(host) {
		return "", errors.New("安全策略禁止将云厂商元数据、链路本地或未指定地址配置为出口代理")
	}
	var portNum int
	hasPort := false
	if portStr := parsed.Port(); portStr != "" {
		p, pErr := strconv.Atoi(portStr)
		if pErr != nil || p < 1 || p > 65535 {
			return "", errors.New("代理端口必须在 1 至 65535 之间")
		}
		portNum = p
		hasPort = true
	}
	isStdLoopback := host == "127.0.0.1" || host == "::1" || host == "localhost"
	if isStdLoopback {
		if !hasPort || portNum < 1024 {
			return "", errors.New("本机回环代理必须显式指定 1024 至 65535 的非特权代理端口")
		}
		return clean, nil
	}
	if host == "ip6-localhost" || host == "ip6-loopback" || host == "localhost.localdomain" ||
		strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".localdomain") {
		return "", errors.New("安全策略禁止使用混淆或非标准回环地址作为出口代理")
	}
	if addr, ok := proxycore.ParseObfuscatedIP(host); ok {
		a := addr.Unmap()
		if a.IsLoopback() {
			return "", errors.New("安全策略禁止使用混淆或非标准回环地址作为出口代理")
		}
		if isAppBlockedProxyIP(a) {
			return "", errors.New("安全策略禁止将云厂商元数据、链路本地或未指定地址配置为出口代理")
		}
	}
	return clean, nil
}

func isAppBlockedProxyIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	a := addr.Unmap()
	if a.IsLoopback() {
		return false
	}
	if a.IsUnspecified() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsMulticast() || a.IsInterfaceLocalMulticast() {
		return true
	}
	for _, pfx := range appOutboundBlockedProxyPrefixes {
		if pfx.Contains(a) {
			return true
		}
	}
	return false
}

func isAppCloudMetadataProxyHost(host string) bool {
	switch host {
	case "metadata", "metadata.google.internal", "metadata.goog", "instance-data",
		"instance-data.ec2.internal", "metadata.azure.internal", "metadata.tencentyun.com",
		"metadata.nic.internal", "metadata.packet.net", "metadata.aliyuncs.com", "metadata.aliyun.com",
		"169.254.169.254", "169.254.170.2", "100.100.100.200", "192.0.0.192", "fd00:ec2::254":
		return true
	}
	for _, suf := range []string{
		".metadata", ".metadata.google.internal", ".metadata.goog",
		".instance-data", ".instance-data.ec2.internal",
		".metadata.azure.internal", ".metadata.tencentyun.com",
	} {
		if strings.HasSuffix(host, suf) {
			return true
		}
	}
	for _, marker := range []string{
		"169.254.169.254", "169-254-169-254",
		"169.254.170.2", "169-254-170-2",
		"100.100.100.200", "100-100-100-200",
	} {
		if strings.Contains(host, marker) {
			return true
		}
	}
	if addr, ok := proxycore.ParseObfuscatedIP(host); ok {
		return isAppBlockedProxyIP(addr)
	}
	return false
}

// resolveDefaultProxyForAccount 按「账号专属代理 > 系统全局默认代理」优先级解析出口代理地址。
// 遵循失效关闭原则：已配置非空账号专属代理或系统默认代理时，若读库、JSON 解析、主密钥解密或安全校验任一环节失败，
// 一律记录脱敏告警并返回显式错误，绝不静默返回空串退化为服务器直连谷歌。
func (b *colabRuntimeBridge) resolveDefaultProxyForAccount(ctx context.Context, accountID string) (string, error) {
	if b == nil || b.store == nil || b.store.SQL == nil {
		return "", nil
	}
	cleanAccountID := strings.TrimSpace(accountID)
	if cleanAccountID != "" {
		var accEnc sql.NullString
		err := b.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(proxy_encrypted, '') FROM accounts WHERE id = ?`, cleanAccountID).Scan(&accEnc)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			slog.Warn("读取账号专属出口代理配置失败，已拒绝退回直连谷歌", "account_id", cleanAccountID, "error", colab.RedactSecrets(err.Error()))
			return "", fmt.Errorf("读取账号 %s 专属出口代理失败，已拒绝直连谷歌: %w", cleanAccountID, err)
		}
		if err == nil {
			if raw := strings.TrimSpace(accEnc.String); raw != "" {
				if b.vault == nil {
					slog.Warn("主密钥保险箱未初始化，无法解密账号专属出口代理，已拒绝退回直连谷歌", "account_id", cleanAccountID)
					return "", fmt.Errorf("主密钥保险箱未初始化，无法解密账号 %s 专属出口代理，已拒绝直连谷歌", cleanAccountID)
				}
				plain, decErr := b.vault.Decrypt(raw)
				if decErr != nil {
					slog.Warn("账号专属出口代理解密失败，已拒绝退回直连谷歌", "account_id", cleanAccountID, "error", colab.RedactSecrets(decErr.Error()))
					return "", fmt.Errorf("账号 %s 专属出口代理解密失败，已拒绝直连谷歌: %w", cleanAccountID, decErr)
				}
				if clean := strings.TrimSpace(plain); clean != "" {
					validated, valErr := validateAppOutboundProxyURL(clean)
					if valErr != nil {
						slog.Warn("账号专属出口代理未通过安全校验，已拒绝退回直连谷歌", "account_id", cleanAccountID, "error", colab.RedactSecrets(valErr.Error()))
						return "", fmt.Errorf("账号 %s 专属出口代理未通过安全校验，已拒绝直连谷歌: %w", cleanAccountID, valErr)
					}
					return validated, nil
				}
			}
		}
	}

	var sysRaw string
	err := b.store.Reader().QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'default_proxy_encrypted'`).Scan(&sysRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		slog.Warn("读取系统默认出口代理配置失败，已拒绝退回直连谷歌", "error", colab.RedactSecrets(err.Error()))
		return "", fmt.Errorf("读取系统默认出口代理配置失败，已拒绝直连谷歌: %w", err)
	}
	trimmed := strings.TrimSpace(sysRaw)
	if trimmed == "" || trimmed == `""` || trimmed == "null" {
		return "", nil
	}
	var enc string
	if unmarshalErr := json.Unmarshal([]byte(trimmed), &enc); unmarshalErr != nil {
		slog.Warn("解析系统默认出口代理配置失败，已拒绝退回直连谷歌", "error", colab.RedactSecrets(unmarshalErr.Error()))
		return "", fmt.Errorf("系统默认出口代理配置已损坏（无法解析），已拒绝直连谷歌: %w", unmarshalErr)
	}
	enc = strings.TrimSpace(enc)
	if enc == "" {
		return "", nil
	}
	if b.vault == nil {
		slog.Warn("主密钥保险箱未初始化，无法解密系统默认出口代理，已拒绝退回直连谷歌")
		return "", errors.New("主密钥保险箱未初始化，无法解密系统默认出口代理，已拒绝直连谷歌")
	}
	plain, decErr := b.vault.Decrypt(enc)
	if decErr != nil {
		slog.Warn("系统默认出口代理解密失败，已拒绝退回直连谷歌", "error", colab.RedactSecrets(decErr.Error()))
		return "", fmt.Errorf("系统默认出口代理解密失败，已拒绝直连谷歌: %w", decErr)
	}
	clean := strings.TrimSpace(plain)
	if clean == "" {
		return "", nil
	}
	validated, valErr := validateAppOutboundProxyURL(clean)
	if valErr != nil {
		slog.Warn("系统默认出口代理未通过安全校验，已拒绝退回直连谷歌", "error", colab.RedactSecrets(valErr.Error()))
		return "", fmt.Errorf("系统默认出口代理未通过安全校验，已拒绝直连谷歌: %w", valErr)
	}
	return validated, nil
}

func (b *colabRuntimeBridge) newColabClientForAccount(ctx context.Context, accountID string, dial racer.DialFunc) (*colab.Client, string, error) {
	tok, proxyPlain, publicV1Beta, err := b.accounts.EnsureAccountAccess(ctx, accountID)
	if err != nil {
		return nil, "", err
	}
	if dial == nil && strings.TrimSpace(proxyPlain) == "" {
		resolved, pErr := b.resolveDefaultProxyForAccount(ctx, accountID)
		if pErr != nil {
			return nil, "", pErr
		}
		proxyPlain = resolved
	}
	opts := colab.ClientOptions{ProxyURL: proxyPlain, Timeout: 45 * time.Second, PublicV1Beta: publicV1Beta}
	if publicV1Beta && b.accounts != nil {
		if qp, _, _ := b.accounts.ResolveAccountQuotaProject(ctx, accountID); qp != "" {
			opts.QuotaProject = qp
		}
	}
	// 公开异步接口（colaboratory.googleapis.com/v1beta/*）与传统隧道均支持经由多区域代理拨号器并发请求。
	if dial != nil {
		opts.DialContext = colab.DialContextFunc(dial)
		opts.ProxyURL = ""
	}
	cli, err := colab.NewClient(opts)
	if err != nil {
		return nil, "", err
	}
	return cli, tok, nil
}

var (
	_ gateway.EndpointResolver      = (*colabRuntimeBridge)(nil).ResolveEndpoint
	_ racer.RuntimeAllocator        = (*colabRuntimeBridge)(nil)
	_ racer.MultiSlotRegionProvider = (*proxyRegionAdapter)(nil)
)
