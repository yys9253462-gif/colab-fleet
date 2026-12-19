package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	defaultContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' data: blob:; font-src 'self' data:; connect-src 'self'; form-action 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'self'"
	docsContentSecurityPolicy    = "default-src 'self'; script-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net; style-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net; img-src 'self' data: blob:; font-src 'self' data: https://cdn.jsdelivr.net; connect-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'self'"
	defaultPermissionsPolicy     = "camera=(), microphone=(self), geolocation=(), payment=()"
	defaultStrictTransportHeader = "max-age=31536000; includeSubDomains"
	maxRequestIDLen              = 64

	// authLoginAnonymousLockedCap 为 2048 槽防爆破表预留 32 个直连回环与已认证管理员急救槽位，防止公网泛洪锁死管理员入口。
	authLoginAnonymousLockedCap = 2016

	// v1InvalidKey* 控制公网 /v1/* 无效密钥来源 IP 限流参数，将恶意爆破挡在鉴权查库之前且不限制正常长流并发。
	v1InvalidKeyWindow     = time.Minute
	v1InvalidKeyThreshold  = 20
	v1InvalidKeyBlockFor   = time.Minute
	v1InvalidKeyMaxTracked = 4096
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

// statusCaptureResponseWriter 轻量记录响应状态码，同时完整透传 Unwrap、Flush、FlushError 与 Hijack，
// 保证零缓冲 SSE 流式推理、错误探测与 WebSocket 交互终端完全不受影响。
type statusCaptureResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusCaptureResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusCaptureResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *statusCaptureResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusCaptureResponseWriter) FlushError() error {
	if fe, ok := w.ResponseWriter.(interface{ FlushError() error }); ok {
		return fe.FlushError()
	}
	w.Flush()
	return nil
}

func (w *statusCaptureResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("底层响应写入器不支持连接劫持")
	}
	w.wroteHeader = true
	if w.status == 0 {
		w.status = http.StatusSwitchingProtocols
	}
	return h.Hijack()
}

// isDirectLoopbackWithoutProxyHeaders 严格判定请求是否真正来自本机回环直连：
// 对端必须为 127.0.0.1 / ::1 且绝不能携带任何反向代理转发头，防止未开启 TrustProxyHeaders 时反代公网流量伪装本机回环。
func isDirectLoopbackWithoutProxyHeaders(r *http.Request) bool {
	if r == nil {
		return false
	}
	peer := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	peer = strings.Trim(peer, "[]")
	ip := net.ParseIP(peer)
	if ip == nil || !ip.IsLoopback() {
		return false
	}
	for _, hdr := range []string{"X-Forwarded-For", "X-Real-IP", "Forwarded", "CF-Connecting-IP", "True-Client-IP"} {
		if len(r.Header.Values(hdr)) > 0 {
			return false
		}
	}
	return true
}

// authLockoutGuardMiddleware 为管理员防爆破 2048 槽预留最后 32 个直连回环与已认证管理员改密急救槽，
// 防止公网分布式爆破占满 2048 槽后将管理员本机急救登录或已认证改密一并锁死。
func (a *Application) authLockoutGuardMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a == nil || a.Auth == nil || r.Method != http.MethodPost || r.URL.Path != "/api/auth/login" {
			next.ServeHTTP(w, r)
			return
		}
		if isDirectLoopbackWithoutProxyHeaders(r) {
			next.ServeHTTP(w, r)
			return
		}
		locked := 0
		for _, item := range a.Auth.LockoutsSnapshot() {
			if item.IsLocked {
				locked++
			}
		}
		if locked >= authLoginAnonymousLockedCap {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"title":"请求过于频繁","status":429,"detail":"登录防爆破保护已启动，请稍后重试"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

type v1InvalidKeyBucket struct {
	windowStart  time.Time
	failures     int
	blockedUntil time.Time
}

type v1InvalidKeyLimiter struct {
	mu      sync.Mutex
	buckets map[string]*v1InvalidKeyBucket
}

func newV1InvalidKeyLimiter() *v1InvalidKeyLimiter {
	return &v1InvalidKeyLimiter{buckets: make(map[string]*v1InvalidKeyBucket)}
}

func (l *v1InvalidKeyLimiter) checkBlocked(source string, now time.Time) int {
	key := strings.TrimSpace(source)
	if l == nil || key == "" {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok {
		return 0
	}
	if b.blockedUntil.After(now) {
		sec := int(b.blockedUntil.Sub(now).Seconds()) + 1
		if sec < 1 {
			sec = 1
		}
		return sec
	}
	if now.Sub(b.windowStart) >= v1InvalidKeyWindow {
		delete(l.buckets, key)
	}
	return 0
}

func (l *v1InvalidKeyLimiter) recordFailure(source string, now time.Time) {
	key := strings.TrimSpace(source)
	if l == nil || key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = make(map[string]*v1InvalidKeyBucket)
	}
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= v1InvalidKeyMaxTracked {
			l.evictLocked(now)
		}
		b = &v1InvalidKeyBucket{windowStart: now}
		l.buckets[key] = b
	} else if now.Sub(b.windowStart) >= v1InvalidKeyWindow && !b.blockedUntil.After(now) {
		b.windowStart = now
		b.failures = 0
		b.blockedUntil = time.Time{}
	}
	b.failures++
	if b.failures >= v1InvalidKeyThreshold {
		b.blockedUntil = now.Add(v1InvalidKeyBlockFor)
	}
}

func (l *v1InvalidKeyLimiter) recordSuccess(source string) {
	key := strings.TrimSpace(source)
	if l == nil || key == "" {
		return
	}
	l.mu.Lock()
	delete(l.buckets, key)
	l.mu.Unlock()
}

func (l *v1InvalidKeyLimiter) evictLocked(now time.Time) {
	for k, b := range l.buckets {
		if !b.blockedUntil.After(now) && now.Sub(b.windowStart) >= v1InvalidKeyWindow {
			delete(l.buckets, k)
		}
	}
	for len(l.buckets) >= v1InvalidKeyMaxTracked {
		victim := ""
		var victimFailures int
		var victimStart time.Time
		for k, b := range l.buckets {
			if b.blockedUntil.After(now) {
				continue
			}
			if victim == "" || b.failures < victimFailures || (b.failures == victimFailures && b.windowStart.Before(victimStart)) {
				victim = k
				victimFailures = b.failures
				victimStart = b.windowStart
			}
		}
		if victim == "" {
			for k, b := range l.buckets {
				if victim == "" || b.blockedUntil.Before(victimStart) {
					victim = k
					victimStart = b.blockedUntil
				}
			}
		}
		if victim == "" {
			return
		}
		delete(l.buckets, victim)
	}
}

// v1InvalidKeyRateLimitMiddleware 为公网 /v1/* 数据面提供无效网关密钥来源 IP 限流，
// 连续出现多次 401 后直接短路返回 429 与 Retry-After，减轻公网暴力枚举密钥对数据库的读压，且不影响合法来源与长流推理。
func (a *Application) v1InvalidKeyRateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a == nil || a.v1KeyLimiter == nil || !strings.HasPrefix(r.URL.Path, "/v1/") {
			next.ServeHTTP(w, r)
			return
		}
		source := appClientSourceFromCtx(r.Context())
		if source == "" {
			source = extractClientSource(r, a.Settings)
		}
		now := time.Now()
		if retryAfter := a.v1KeyLimiter.checkBlocked(source, now); retryAfter > 0 {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			w.WriteHeader(http.StatusTooManyRequests)
			if r.URL.Path == "/v1/messages" || strings.HasPrefix(r.URL.Path, "/v1/messages/") {
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"无效网关密钥尝试过于频繁，请稍后重试"}}`))
			} else {
				_, _ = w.Write([]byte(`{"error":{"message":"无效网关密钥尝试过于频繁，请稍后重试","type":"rate_limit_error","code":"invalid_key_rate_limited"}}`))
			}
			return
		}
		sw := &statusCaptureResponseWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		switch {
		case sw.status == http.StatusUnauthorized:
			a.v1KeyLimiter.recordFailure(source, time.Now())
		case sw.status >= 200 && sw.status < 300:
			a.v1KeyLimiter.recordSuccess(source)
		}
	})
}

// classifyHighRiskControlAction 将高危控制面路由映射为统一安全审计动作与资源标识，绝不记录密钥、文件或命令正文。
func classifyHighRiskControlAction(method, rawPath string) (action, resource, summary string, ok bool) {
	p := strings.TrimSuffix(strings.TrimSpace(rawPath), "/")
	if !strings.HasPrefix(p, "/api/") {
		return "", "", "", false
	}
	segs := strings.Split(strings.TrimPrefix(p, "/api/"), "/")
	if len(segs) < 2 {
		return "", "", "", false
	}
	switch segs[0] {
	case "gateway":
		switch {
		case len(segs) == 2 && segs[1] == "keys" && method == http.MethodPost:
			return "gateway.key_create", "gateway_keys", "管理员创建网关接口密钥", true
		case len(segs) == 3 && segs[1] == "keys" && segs[2] == "disabled" && method == http.MethodDelete:
			return "gateway.key_prune_disabled", "gateway_keys", "管理员清理已停用网关接口密钥", true
		case len(segs) == 3 && segs[1] == "keys" && method == http.MethodPatch:
			return "gateway.key_update", segs[2], "管理员更新网关接口密钥配置", true
		case len(segs) == 3 && segs[1] == "keys" && method == http.MethodDelete:
			return "gateway.key_delete", segs[2], "管理员删除网关接口密钥", true
		case len(segs) == 4 && segs[1] == "keys" && segs[3] == "rotate" && method == http.MethodPost:
			return "gateway.key_rotate", segs[2], "管理员轮换网关接口密钥", true
		case len(segs) == 2 && segs[1] == "config" && (method == http.MethodPatch || method == http.MethodPut):
			return "gateway.config_update", "gateway_config", "管理员更新统一网关全局配置", true
		case len(segs) == 3 && segs[1] == "requests" && segs[2] == "prune" && method == http.MethodDelete:
			return "gateway.requests_prune", "gateway_requests", "管理员清理网关请求调用流水", true
		case len(segs) >= 3 && (segs[1] == "circuit-breakers" || segs[1] == "circuits") && segs[len(segs)-1] == "reset" && method == http.MethodPost:
			return "gateway.circuit_reset", p, "管理员重置网关节点熔断状态", true
		}
	case "racer":
		if len(segs) == 4 && segs[1] == "tasks" && segs[3] == "abandon-winner" && method == http.MethodPost {
			return "racer.abandon_winner", segs[2], "管理员显式放弃待登记抢卡胜卡", true
		}
	case "training":
		switch {
		case len(segs) == 4 && segs[1] == "jobs" && segs[3] == "lora" && method == http.MethodGet:
			return "training.lora_download", segs[2], "管理员下载训练产出音色权重文件", true
		case len(segs) == 2 && segs[1] == "jobs" && method == http.MethodPost:
			return "training.job_create", "training_jobs", "管理员发起语音模型训练任务", true
		case len(segs) == 4 && segs[1] == "jobs" && segs[3] == "cancel" && method == http.MethodPost:
			return "training.job_cancel", segs[2], "管理员取消语音模型训练任务", true
		case len(segs) == 3 && segs[1] == "jobs" && method == http.MethodDelete:
			return "training.job_delete", segs[2], "管理员删除语音模型训练任务记录", true
		case len(segs) == 3 && segs[1] == "drive" && segs[2] == "mount" && method == http.MethodPost:
			return "training.drive_mount", "google_drive", "管理员触发训练云盘挂载", true
		}
	case "workbench":
		if len(segs) >= 3 {
			if len(segs) == 3 && segs[1] == "ws" && method == http.MethodGet {
				return "workbench.terminal_open", segs[2], "管理员打开工作台远端交互终端", true
			}
			nodeID := segs[1]
			switch {
			case len(segs) == 4 && segs[2] == "files" && segs[3] == "content" && method == http.MethodPut:
				return "workbench.file_write", nodeID, "管理员改写工作台远端节点文件", true
			case len(segs) == 4 && segs[2] == "files" && segs[3] == "mkdir" && method == http.MethodPost:
				return "workbench.file_mkdir", nodeID, "管理员在工作台远端节点新建目录", true
			case len(segs) == 3 && segs[2] == "files" && method == http.MethodDelete:
				return "workbench.file_delete", nodeID, "管理员删除工作台远端节点文件或目录", true
			case len(segs) == 3 && segs[2] == "exec" && method == http.MethodPost:
				return "workbench.exec_code", nodeID, "管理员在工作台远端节点执行命令或代码", true
			case len(segs) == 3 && segs[2] == "terminal" && method == http.MethodGet:
				return "workbench.terminal_open", nodeID, "管理员打开工作台远端交互终端", true
			}
		}
	}
	return "", "", "", false
}

// highRiskAuditMiddleware 为高危控制面动作（网关密钥/配置/流水、远端文件/命令/终端、训练任务/权重下载/云盘、放弃胜卡）
// 补齐统一 audit_logs 安全审计，严禁记录密钥明文与文件/命令正文。
func (a *Application) highRiskAuditMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a == nil || !a.Settings.HasControl() || a.Store == nil || a.Store.SQL == nil {
			next.ServeHTTP(w, r)
			return
		}
		action, resource, summary, tracked := classifyHighRiskControlAction(r.Method, r.URL.Path)
		if !tracked {
			next.ServeHTTP(w, r)
			return
		}
		sw := &statusCaptureResponseWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		// 未通过鉴权（401）或路由不存在（404/405）的请求不污染已认证操作审计。
		if sw.status == 0 || sw.status == http.StatusUnauthorized || sw.status == http.StatusNotFound || sw.status == http.StatusMethodNotAllowed {
			return
		}
		auditStatus := "ok"
		if sw.status >= 400 {
			auditStatus = "error"
		}
		source := auth.MaskClientSource(appClientSourceFromCtx(r.Context()))
		metaRaw, _ := json.Marshal(map[string]any{
			"method":      r.Method,
			"path":        r.URL.Path,
			"http_status": sw.status,
			"source":      source,
		})
		detail := fmt.Sprintf("%s（资源=%s，状态码=%d）", summary, resource, sw.status)
		auditID := "aud-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		auditCtx, auditCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
		defer auditCancel()
		if err := db.RunWithRetry(auditCtx, 3, func() error {
			_, execErr := a.Store.SQL.ExecContext(
				auditCtx,
				`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
				 VALUES (?, 'admin', ?, ?, ?, ?, ?, ?)`,
				auditID, action, resource, auditStatus, detail, string(metaRaw), core.UTCNowISO(),
			)
			return execErr
		}); err != nil {
			log.Printf("[星穹二代] 写入高危操作安全审计失败（动作=%s，资源=%s，来源=%s）：%v", action, resource, source, err)
		}
	})
}
