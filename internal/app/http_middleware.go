package app

import (
	"context"
	"net"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

const (
	defaultContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' data: blob:; font-src 'self' data:; connect-src 'self'; form-action 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'self'"
	docsContentSecurityPolicy    = "object-src 'none'; base-uri 'self'; frame-ancestors 'self'"
	defaultPermissionsPolicy     = "camera=(), microphone=(self), geolocation=(), payment=()"
	defaultStrictTransportHeader = "max-age=31536000; includeSubDomains"
	maxRequestIDLen              = 64
)

type appClientSourceCtxKey struct{}

func withAppClientSource(ctx context.Context, source string) context.Context {
	return context.WithValue(ctx, appClientSourceCtxKey{}, strings.TrimSpace(source))
}

func appClientSourceFromCtx(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(appClientSourceCtxKey{}).(string)
	return strings.TrimSpace(v)
}

// isValidRequestID 校验外部传入 X-Request-ID 仅含安全白名单字符 [A-Za-z0-9._-] 且长度在 1~64 之间，防日志伪造与终端控制字符注入。
func isValidRequestID(raw string) bool {
	if len(raw) == 0 || len(raw) > maxRequestIDLen {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// isHTTPSRequest 判定当前请求是否经 HTTPS 传输：
// 在信任反向代理且直连对端命中可信代理白名单时，统一与 extractClientSource 采用从右向左解析 X-Forwarded-Proto，
// 取最靠近后端的可信代理追加的最右有效协议段，避免多级追加代理下被伪造首段误判或剥离。
func isHTTPSRequest(r *http.Request, settings core.Settings) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	peer := strings.TrimSpace(r.RemoteAddr)
	if h, _, err := net.SplitHostPort(peer); err == nil {
		peer = h
	}
	peer = strings.Trim(peer, "[]")
	if !settings.TrustProxyHeaders || !settings.IsTrustedProxyAddr(peer) {
		return false
	}
	lines := r.Header.Values("X-Forwarded-Proto")
	if len(lines) == 0 {
		return false
	}
	for i := len(lines) - 1; i >= 0; i-- {
		parts := strings.Split(lines[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			proto := strings.TrimSpace(parts[j])
			if proto == "" {
				continue
			}
			return strings.EqualFold(proto, "https")
		}
	}
	return false
}

func isPublicDocsPagePath(p string) bool {
	return p == "/api/docs" || p == "/api/docs/"
}

func isNoStorePath(p string) bool {
	return strings.HasPrefix(p, "/api/") ||
		strings.HasPrefix(p, "/v1/") ||
		p == "/mcp" ||
		strings.HasPrefix(p, "/mcp/")
}

func (a *Application) requestIDAndSecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if !isValidRequestID(reqID) {
			reqID = uuid.NewString()
		}
		w.Header().Set("X-Request-ID", reqID)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Permissions-Policy", defaultPermissionsPolicy)
		if isHTTPSRequest(r, a.Settings) {
			w.Header().Set("Strict-Transport-Security", defaultStrictTransportHeader)
		}
		if a.isPublicDocsEnabled() && isPublicDocsPagePath(r.URL.Path) {
			w.Header().Set("Content-Security-Policy", docsContentSecurityPolicy)
		} else {
			w.Header().Set("Content-Security-Policy", defaultContentSecurityPolicy)
		}
		// 动态 /api/*、推理数据面 /v1/* 与智能体协议 /mcp 默认禁止中间层或浏览器缓存；
		// 具名条件缓存接口（如 /api/recipes 与 SSE）可在下层按需覆盖。
		if isNoStorePath(r.URL.Path) {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Application) clientSourceMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		source := extractClientSource(r, a.Settings)
		ctx := auth.WithClientSource(r.Context(), source)
		ctx = withAppClientSource(ctx, source)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// parseForwardedIP 解析单跳代理头中的地址，兼容纯 IPv4/IPv6、带方括号 IPv6 及带端口的 host:port / [ipv6]:port 写法。
func parseForwardedIP(raw string) (string, bool) {
	cand := strings.TrimSpace(raw)
	if cand == "" {
		return "", false
	}
	unbracketed := strings.Trim(cand, "[]")
	if ip := net.ParseIP(unbracketed); ip != nil {
		return ip.String(), true
	}
	if host, _, err := net.SplitHostPort(cand); err == nil {
		if ip := net.ParseIP(strings.Trim(strings.TrimSpace(host), "[]")); ip != nil {
			return ip.String(), true
		}
	}
	return "", false
}

// extractClientSource 安全解析真实客户端来源 IP：
// 仅当 TrustProxyHeaders 为真且直连对端命中 TrustedProxies 时才采信转发头，
// 且对 X-Forwarded-For 严格从右向左剥离可信代理跳点取首个非可信合法 IP，彻底堵死伪造首段绕过防爆破锁定。
// 当 X-Forwarded-For 全为空白时安全回退检查 X-Real-IP，同时兼容带端口跳点格式。
func extractClientSource(r *http.Request, settings core.Settings) string {
	peer := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	peer = strings.Trim(peer, "[]")
	if !settings.TrustProxyHeaders || !settings.IsTrustedProxyAddr(peer) {
		return peer
	}
	if lines := r.Header.Values("X-Forwarded-For"); len(lines) > 0 {
		fwd := strings.Join(lines, ",")
		parts := strings.Split(fwd, ",")
		hasNonEmpty := false
		for _, p := range parts {
			if strings.TrimSpace(p) != "" {
				hasNonEmpty = true
				break
			}
		}
		if hasNonEmpty {
			for i := len(parts) - 1; i >= 0; i-- {
				norm, ok := parseForwardedIP(parts[i])
				if !ok {
					return peer
				}
				if settings.IsTrustedProxyAddr(norm) {
					continue
				}
				return norm
			}
			return peer
		}
	}
	if lines := r.Header.Values("X-Real-IP"); len(lines) > 0 {
		raw := strings.Join(lines, ",")
		parts := strings.Split(raw, ",")
		hasNonEmpty := false
		for _, p := range parts {
			if strings.TrimSpace(p) != "" {
				hasNonEmpty = true
				break
			}
		}
		if hasNonEmpty {
			for i := len(parts) - 1; i >= 0; i-- {
				if strings.TrimSpace(parts[i]) == "" {
					continue
				}
				norm, ok := parseForwardedIP(parts[i])
				if !ok {
					return peer
				}
				if settings.IsTrustedProxyAddr(norm) {
					continue
				}
				return norm
			}
			return peer
		}
	}
	return peer
}
