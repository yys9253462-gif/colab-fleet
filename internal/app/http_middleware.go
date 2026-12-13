package app

import (
	"net"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

const (
	defaultContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' data: blob:; font-src 'self' data:; connect-src 'self' ws: wss:; object-src 'none'; base-uri 'self'; frame-ancestors 'self'"
	defaultPermissionsPolicy     = "camera=(), microphone=(self), geolocation=(), payment=()"
	defaultStrictTransportHeader = "max-age=31536000; includeSubDomains"
)

func isHTTPSRequest(r *http.Request, settings core.Settings) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	peer := r.RemoteAddr
	if h, _, err := net.SplitHostPort(peer); err == nil {
		peer = h
	}
	if !settings.TrustProxyHeaders || !settings.IsTrustedProxyAddr(peer) {
		return false
	}
	proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if proto == "" {
		return false
	}
	if idx := strings.IndexByte(proto, ','); idx >= 0 {
		proto = strings.TrimSpace(proto[:idx])
	}
	return strings.EqualFold(proto, "https")
}

func (a *Application) requestIDAndSecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if reqID == "" || len(reqID) > 64 {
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
		if !strings.HasPrefix(r.URL.Path, "/api/docs") {
			w.Header().Set("Content-Security-Policy", defaultContentSecurityPolicy)
		}
		// 动态 /api/* 接口默认禁止中间层或浏览器缓存；具名条件缓存接口（如 /api/recipes 与 SSE）可在下层按需覆盖。
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Application) clientSourceMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		source := extractClientSource(r, a.Settings)
		next.ServeHTTP(w, r.WithContext(auth.WithClientSource(r.Context(), source)))
	})
}

// extractClientSource 安全解析真实客户端来源 IP：
// 仅当 TrustProxyHeaders 为真且直连对端命中 TrustedProxies 时才采信转发头，
// 且对 X-Forwarded-For 严格从右向左剥离可信代理跳点取首个非可信合法 IP，彻底堵死伪造首段绕过防爆破锁定。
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
		for i := len(parts) - 1; i >= 0; i-- {
			cand := strings.Trim(strings.TrimSpace(parts[i]), "[]")
			if cand == "" {
				return peer
			}
			parsed := net.ParseIP(cand)
			if parsed == nil {
				return peer
			}
			norm := parsed.String()
			if settings.IsTrustedProxyAddr(norm) {
				continue
			}
			return norm
		}
		return peer
	}
	if xri := strings.Trim(strings.TrimSpace(r.Header.Get("X-Real-IP")), "[]"); xri != "" {
		if parsed := net.ParseIP(xri); parsed != nil {
			norm := parsed.String()
			if !settings.IsTrustedProxyAddr(norm) {
				return norm
			}
		}
	}
	return peer
}
