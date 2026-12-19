// 包 proxycore 的远程订阅安全拉取模块：逐跳防 SSRF、锁死已核验公网 IP 建连、禁用环境代理、限 3 跳与 4MB。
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
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// FetchOptions 控制远程订阅安全拉取时的可选超时、大小限制与测试注入解析器。
type FetchOptions struct {
	Timeout      time.Duration
	MaxBytes     int64
	MaxRedirects int
	Resolver     DNSResolver
	// AllowPrivateForTest 仅限离线单元测试连接本地 httptest 服务时显式开启，生产严禁开启。
	AllowPrivateForTest bool
}

const (
	// maxFetchDialAddrs 限制远程订阅拉取单跳最多尝试的已核验公网 IP 数量（IPv4 优先），避免多 IP 双栈域名拖垮总预算。
	maxFetchDialAddrs = 6
)

var (
	cdUTF8RE  = regexp.MustCompile(`(?i)filename\*=UTF-8''([^;\s]+)`)
	cdPlainRE = regexp.MustCompile(`(?i)filename="?([^";\r\n]+)"?`)
)

// FetchSubscription 安全拉取远程机场订阅内容（逐跳防 SSRF、锁死已核验公网 IP 建连、禁用环境代理、限 3 跳与 4MB）。
func FetchSubscription(ctx context.Context, rawURL string, opts FetchOptions) (string, string, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = SubscriptionFetchTimeout
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = MaxSubscriptionBytes
	}
	maxRedirects := opts.MaxRedirects
	if maxRedirects <= 0 {
		maxRedirects = MaxSubscriptionRedirects
	}

	var currentURL *url.URL
	var err error
	if opts.AllowPrivateForTest {
		currentURL, err = url.Parse(strings.TrimSpace(rawURL))
		if err != nil || (currentURL.Scheme != "http" && currentURL.Scheme != "https") || currentURL.Hostname() == "" {
			return "", "", errors.New("订阅链接格式不合法")
		}
	} else {
		currentURL, err = ValidateSubscriptionURLStatic(rawURL)
		if err != nil {
			return "", "", err
		}
	}

	stickySingbox := isSingboxTargetURL(currentURL)
	wasHTTPS := strings.EqualFold(currentURL.Scheme, "https")

	// 对整个重定向链路施加总超时预算（默认 25 秒；若显式传入更短超时则取其值），杜绝按跳乘法放大拖死请求。
	totalBudget := 25 * time.Second
	if opts.Timeout > 0 && opts.Timeout < totalBudget {
		totalBudget = opts.Timeout
	}
	fetchCtx, cancelFetch := context.WithTimeout(ctx, totalBudget)
	defer cancelFetch()

	for hop := 0; hop <= maxRedirects; hop++ {
		if fetchCtx.Err() != nil {
			if errors.Is(fetchCtx.Err(), context.DeadlineExceeded) {
				return "", "", fmt.Errorf("拉取远程订阅总耗时超出 %.0f 秒预算，已中止拉取", totalBudget.Seconds())
			}
			return "", "", errors.New("拉取远程订阅已取消")
		}
		var pinnedAddrs []netip.Addr
		if !opts.AllowPrivateForTest {
			pinnedAddrs, err = AssertHostDNSSSRFSafe(fetchCtx, currentURL.Hostname(), opts.Resolver)
			if err != nil {
				return "", "", err
			}
		}

		hopTimeout := timeout
		if dl, hasDL := fetchCtx.Deadline(); hasDL {
			rem := time.Until(dl)
			if rem <= 0 {
				return "", "", fmt.Errorf("拉取远程订阅总耗时超出 %.0f 秒预算，已中止拉取", totalBudget.Seconds())
			}
			hopTimeout = minDuration(timeout, rem)
		}

		body, suggested, nextLoc, statusCode, reqErr := fetchSingleHop(fetchCtx, currentURL, pinnedAddrs, stickySingbox, hopTimeout, maxBytes, opts.AllowPrivateForTest)
		if reqErr != nil {
			return "", "", reqErr
		}
		if statusCode == http.StatusMovedPermanently || statusCode == http.StatusFound || statusCode == http.StatusSeeOther || statusCode == http.StatusTemporaryRedirect || statusCode == http.StatusPermanentRedirect {
			if nextLoc == "" {
				return "", "", errors.New("订阅地址返回空重定向目标，已中止拉取")
			}
			if hop >= maxRedirects {
				return "", "", fmt.Errorf("订阅地址重定向次数超过 %d 次上限，已中止拉取", maxRedirects)
			}
			nextRef, parseErr := url.Parse(nextLoc)
			if parseErr != nil {
				return "", "", errors.New("订阅重定向目标格式不合法，已中止拉取")
			}
			resolved := currentURL.ResolveReference(nextRef)
			if wasHTTPS {
				if err := validateRedirectSchemeTransition("https", resolved.Scheme); err != nil {
					return "", "", err
				}
			}
			if opts.AllowPrivateForTest {
				if resolved.Scheme != "http" && resolved.Scheme != "https" {
					return "", "", errors.New("订阅重定向目标协议不合法")
				}
				currentURL = resolved
			} else {
				validated, valErr := ValidateSubscriptionURLStatic(resolved.String())
				if valErr != nil {
					return "", "", valErr
				}
				currentURL = validated
			}
			if strings.EqualFold(currentURL.Scheme, "https") {
				wasHTTPS = true
			}
			if isSingboxTargetURL(currentURL) {
				stickySingbox = true
			}
			continue
		}
		return body, suggested, nil
	}

	return "", "", errors.New("订阅拉取未获有效响应")
}

// validateRedirectSchemeTransition 禁止已使用 HTTPS 的远程订阅重定向降级为明文 HTTP，防止路径与查询串令牌在公网裸奔。
func validateRedirectSchemeTransition(prevScheme, nextScheme string) error {
	if strings.EqualFold(prevScheme, "https") && !strings.EqualFold(nextScheme, "https") {
		return errors.New("安全拦截：HTTPS 订阅链接禁止重定向降级至明文 HTTP 地址")
	}
	return nil
}

// isSingboxTargetURL 仅检查订阅路径与查询串是否显式指向 sing-box 格式，避免因域名偶然包含关键字误切请求头。
func isSingboxTargetURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	target := strings.ToLower(u.Path + "?" + u.RawQuery)
	return strings.Contains(target, "singbox") || strings.Contains(target, "sing-box")
}

func fetchSingleHop(
	ctx context.Context,
	target *url.URL,
	pinnedAddrs []netip.Addr,
	stickySingbox bool,
	timeout time.Duration,
	maxBytes int64,
	allowPrivate bool,
) (string, string, string, int, error) {
	dialer := &net.Dialer{Timeout: minDuration(timeout, 8*time.Second)}
	transport := &http.Transport{
		Proxy:               nil, // 严禁读取环境变量代理，防止绕过本机 SSRF 防线
		ForceAttemptHTTP2:   true,
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: 8 * time.Second,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		DialContext: func(dCtx context.Context, network, addr string) (net.Conn, error) {
			if allowPrivate || len(pinnedAddrs) == 0 {
				return dialer.DialContext(dCtx, network, addr)
			}
			_, port, splitErr := net.SplitHostPort(addr)
			if splitErr != nil {
				return nil, splitErr
			}
			return dialPinnedAddrs(dCtx, dialer.DialContext, network, port, pinnedAddrs, timeout)
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return "", "", "", 0, fmt.Errorf("构造订阅请求失败：%s", sanitizeFetchError(err, target, 140))
	}
	if stickySingbox {
		req.Header.Set("User-Agent", "sing-box/"+EngineVersion)
		req.Header.Set("Accept", "application/json, text/plain, */*")
	} else {
		req.Header.Set("User-Agent", "clash-verge/v2.0.0")
		req.Header.Set("Accept", "text/plain, application/yaml, application/x-yaml, application/json, */*")
	}

	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || osTimeout(err) {
			if timeout < time.Second {
				return "", "", "", 0, fmt.Errorf("拉取远程订阅超时（超过 %.1f 秒未响应），请检查订阅链接可达性", timeout.Seconds())
			}
			return "", "", "", 0, fmt.Errorf("拉取远程订阅超时（超过 %.0f 秒未响应），请检查订阅链接可达性", timeout.Seconds())
		}
		return "", "", "", 0, fmt.Errorf("拉取远程订阅网络异常：%s", sanitizeFetchError(err, target, 160))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusMovedPermanently || resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusSeeOther || resp.StatusCode == http.StatusTemporaryRedirect || resp.StatusCode == http.StatusPermanentRedirect {
		return "", "", strings.TrimSpace(resp.Header.Get("Location")), resp.StatusCode, nil
	}
	if resp.StatusCode >= 400 {
		return "", "", "", resp.StatusCode, fmt.Errorf("拉取订阅失败，远端返回状态码 HTTP %d", resp.StatusCode)
	}

	suggested := extractSuggestedName(resp.Header.Get("Content-Disposition"))
	limited := io.LimitReader(resp.Body, maxBytes+1)
	rawBytes, err := io.ReadAll(limited)
	if err != nil {
		return "", "", "", resp.StatusCode, fmt.Errorf("读取订阅响应内容失败：%s", sanitizeFetchError(err, target, 140))
	}
	if int64(len(rawBytes)) > maxBytes {
		return "", "", "", resp.StatusCode, errors.New("订阅内容超过 4 MB 安全体积上限，已中止下载")
	}
	return string(rawBytes), suggested, "", resp.StatusCode, nil
}

// dialPinnedAddrs 对已通过 SSRF 校验的公网地址执行 IPv4 优先排序与上限截断后依次尝试建连，
// 避免无 IPv6 出口的宿主机优先撞上黑洞 IPv6 导致整跳拉取超时。
func dialPinnedAddrs(
	ctx context.Context,
	dialFn func(context.Context, string, string) (net.Conn, error),
	network, port string,
	pinnedAddrs []netip.Addr,
	hopTimeout time.Duration,
) (net.Conn, error) {
	ordered := orderPublicAddrsIPv4First(pinnedAddrs)
	if len(ordered) > maxFetchDialAddrs {
		ordered = ordered[:maxFetchDialAddrs]
	}
	var lastErr error
	for i, ip := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attemptCtx := ctx
		var cancel context.CancelFunc
		if left := len(ordered) - 1 - i; left > 0 {
			attemptTimeout := minDuration(hopTimeout, defaultDialAttemptBudget)
			if attemptTimeout <= 0 {
				attemptTimeout = defaultDialAttemptBudget
			}
			if dl, ok := ctx.Deadline(); ok {
				remaining := time.Until(dl)
				if remaining <= 0 {
					return nil, context.DeadlineExceeded
				}
				if b := computeDialAttemptBudget(remaining, left); b > 0 {
					attemptTimeout = minDuration(attemptTimeout, b)
				}
			}
			attemptCtx, cancel = context.WithTimeout(ctx, attemptTimeout)
		}
		conn, dErr := dialFn(attemptCtx, network, net.JoinHostPort(ip.String(), port))
		if cancel != nil {
			cancel()
		}
		if dErr == nil {
			return conn, nil
		}
		lastErr = dErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("无可用安全公网目标地址")
}

func extractSuggestedName(cd string) string {
	if cd == "" {
		return ""
	}
	if m := cdUTF8RE.FindStringSubmatch(cd); len(m) == 2 {
		if decoded, err := url.PathUnescape(m[1]); err == nil {
			return trimRunes(strings.TrimSpace(decoded), 80)
		}
	}
	if m := cdPlainRE.FindStringSubmatch(cd); len(m) == 2 {
		return trimRunes(strings.TrimSpace(m[1]), 80)
	}
	return ""
}

func trimRunes(s string, max int) string {
	s = strings.Map(func(ch rune) rune {
		if unicode.IsControl(ch) {
			return -1
		}
		return ch
	}, s)
	r := []rune(s)
	if len(r) > max {
		return string(r[:max])
	}
	return s
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func osTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// sanitizeFetchError 解包嵌套的 *url.Error 剥离原始及重定向后的订阅地址，
// 并将可能残留的明文链接替换为脱敏展示后再交给 SanitizeError，严防令牌落库或经接口回显。
func sanitizeFetchError(err error, target *url.URL, maxLen int) string {
	if err == nil {
		return ""
	}
	var rawURLs []string
	if target != nil {
		if s := strings.TrimSpace(target.String()); s != "" {
			rawURLs = append(rawURLs, s)
		}
	}
	cur := err
	var lastOp string
	for {
		var ue *url.Error
		if !errors.As(cur, &ue) || ue == nil {
			break
		}
		if s := strings.TrimSpace(ue.URL); s != "" {
			rawURLs = append(rawURLs, s)
		}
		if ue.Op != "" {
			lastOp = ue.Op
		}
		if ue.Err == nil || ue.Err == cur {
			cur = nil
			break
		}
		cur = ue.Err
	}
	var msg string
	if cur != nil {
		msg = cur.Error()
	} else if len(rawURLs) > 0 {
		masked := MaskSubscriptionURL(rawURLs[len(rawURLs)-1])
		if lastOp != "" {
			msg = lastOp + " " + masked
		} else {
			msg = masked
		}
	} else {
		msg = err.Error()
	}
	for _, raw := range rawURLs {
		if raw != "" && strings.Contains(msg, raw) {
			msg = strings.ReplaceAll(msg, raw, MaskSubscriptionURL(raw))
		}
	}
	return SanitizeError(msg, maxLen)
}
