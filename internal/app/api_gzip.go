// 本文件实现控制面 /api/* 白名单按需 Gzip 响应压缩中间件：
// 使用 sync.Pool 复用 BestSpeed 压缩器，严格绕开 SSE 实时流、WebSocket 交互终端、/v1/* 数据面与静态 SPA，
// 既把 80.5KB 配方列表等大 JSON 压至约 12~16KB，又绝不破坏 http.Hijacker 与流式 Flush。
package app

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const (
	apiGzipMinBytes           = 512
	maxAuthErrorSanitizeBytes = 64 * 1024
)

func isSensitiveAuthErrorSanitizeRequest(r *http.Request) bool {
	if r == nil || r.Method != http.MethodPost {
		return false
	}
	switch r.URL.Path {
	case "/api/auth/login", "/api/auth/setup", "/api/auth/change-password":
		return true
	default:
		return false
	}
}

// authErrorSanitizingResponseWriter 拦截口令类认证接口的 400/415/422 校验错误响应，
// 剥离框架默认回显在 errors[].value 中的原始请求体文本，防止畸形 JSON 或错媒体类型将明文口令反射给客户端与日志。
type authErrorSanitizingResponseWriter struct {
	http.ResponseWriter
	statusCode  int
	wroteHeader bool
	capture     bool
	overflow    bool
	buf         bytes.Buffer
}

func (w *authErrorSanitizingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *authErrorSanitizingResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.statusCode = code
	if code == http.StatusBadRequest || code == http.StatusUnsupportedMediaType || code == http.StatusUnprocessableEntity {
		w.capture = true
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *authErrorSanitizingResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if !w.capture {
		return w.ResponseWriter.Write(p)
	}
	if !w.overflow {
		if w.buf.Len()+len(p) <= maxAuthErrorSanitizeBytes {
			_, _ = w.buf.Write(p)
		} else {
			w.overflow = true
			w.buf.Reset()
		}
	}
	return len(p), nil
}

func (w *authErrorSanitizingResponseWriter) finish() {
	if !w.capture {
		return
	}
	var out []byte
	if w.overflow {
		fallback, _ := json.Marshal(map[string]any{
			"title":  "请求参数无效",
			"status": w.statusCode,
			"detail": "请求体格式或媒体类型不符合要求，请检查后重试",
		})
		out = fallback
		w.Header().Set("Content-Type", "application/problem+json")
	} else {
		raw := w.buf.Bytes()
		out = stripErrorsValueField(raw)
	}
	w.Header().Del("Content-Length")
	w.ResponseWriter.WriteHeader(w.statusCode)
	_, _ = w.ResponseWriter.Write(out)
}

func stripErrorsValueField(raw []byte) []byte {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw
	}
	errs, ok := doc["errors"].([]any)
	if !ok || len(errs) == 0 {
		return raw
	}
	changed := false
	for _, item := range errs {
		if m, ok := item.(map[string]any); ok {
			if _, exists := m["value"]; exists {
				delete(m, "value")
				changed = true
			}
		}
	}
	if !changed {
		return raw
	}
	sanitized, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return sanitized
}

var apiGzipWriterPool = sync.Pool{
	New: func() any {
		gw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return gw
	},
}

func (a *Application) apiGzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveInner := func(dst http.ResponseWriter) {
			if isSensitiveAuthErrorSanitizeRequest(r) {
				sw := &authErrorSanitizingResponseWriter{ResponseWriter: dst}
				next.ServeHTTP(sw, r)
				sw.finish()
				return
			}
			next.ServeHTTP(dst, r)
		}
		if !isAPIGzipEligibleRequest(r) {
			serveInner(w)
			return
		}
		if !requestAcceptsGzip(strings.Join(r.Header.Values("Accept-Encoding"), ",")) {
			// 未携带压缩协商头时仅对白名单内容类型与 304 对称补齐 Vary: Accept-Encoding，
			// 避免二进制下载等非压缩白名单响应两端策略不对称，同时防止反代按非压缩副本误复用缓存分桶。
			vw := &apiVaryResponseWriter{ResponseWriter: w}
			serveInner(vw)
			return
		}
		gw := &apiGzipResponseWriter{
			ResponseWriter: w,
			statusCode:     http.StatusOK,
		}
		completed := false
		defer func() {
			if completed {
				gw.finish()
				return
			}
			// 下游发生未捕获异常时严禁刷出半截缓冲或默认 200 状态码，仅回收压缩器，交由外层异常恢复中间件返回 500 或中止连接。
			gw.abort()
		}()
		serveInner(gw)
		completed = true
	})
}

func isAPIGzipEligibleRequest(r *http.Request) bool {
	if r == nil || r.Method == http.MethodHead {
		return false
	}
	p := r.URL.Path
	// 仅覆盖控制面 /api/*，彻底绕开静态 SPA、/v1/* 推理数据面与 /mcp。
	if !strings.HasPrefix(p, "/api/") {
		return false
	}
	// 显式绕开 SSE 抢卡实时事件流与 WebSocket 远程交互终端（保护 http.Hijacker 与零缓冲实时推流）。
	if p == "/api/racer/stream" ||
		strings.HasPrefix(p, "/api/workbench/ws/") ||
		strings.HasSuffix(p, "/terminal") {
		return false
	}
	for _, v := range r.Header.Values("Upgrade") {
		if strings.TrimSpace(v) != "" {
			return false
		}
	}
	for _, v := range r.Header.Values("Accept") {
		if strings.Contains(strings.ToLower(v), "text/event-stream") {
			return false
		}
	}
	return true
}

func shouldTryAPIGzip(r *http.Request) bool {
	return isAPIGzipEligibleRequest(r) && requestAcceptsGzip(strings.Join(r.Header.Values("Accept-Encoding"), ","))
}

func addVaryAcceptEncoding(h http.Header) {
	for _, existing := range h.Values("Vary") {
		for _, part := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}

func requestAcceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		fields := strings.Split(strings.TrimSpace(part), ";")
		if len(fields) == 0 {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(fields[0]), "gzip") {
			continue
		}
		rejected := false
		for _, param := range fields[1:] {
			kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
			if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
				v := strings.TrimSpace(kv[1])
				q, err := strconv.ParseFloat(v, 64)
				if err != nil || math.IsNaN(q) || math.IsInf(q, 0) || q <= 0 {
					rejected = true
				}
			}
		}
		if !rejected {
			return true
		}
	}
	return false
}

func isAPIWhiteListedContentType(ct string) bool {
	base := strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	switch base {
	case "application/json", "application/problem+json", "text/csv", "text/plain":
		return true
	default:
		return false
	}
}

type apiVaryResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *apiVaryResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *apiVaryResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	// 101 切换协议即终态。其他临时头不占用正式响应的状态位。
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.wroteHeader = true
	if code == http.StatusNotModified {
		addVaryAcceptEncoding(w.Header())
	} else if w.Header().Get("Content-Encoding") == "" && isAPIWhiteListedContentType(w.Header().Get("Content-Type")) {
		addVaryAcceptEncoding(w.Header())
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *apiVaryResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		if w.Header().Get("Content-Type") == "" && len(p) > 0 {
			w.Header().Set("Content-Type", http.DetectContentType(p))
		}
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *apiVaryResponseWriter) Flush() { _ = w.FlushError() }
func (w *apiVaryResponseWriter) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

type apiGzipResponseWriter struct {
	http.ResponseWriter
	statusCode  int
	wroteHeader bool
	decided     bool
	useGzip     bool
	buf         bytes.Buffer
	gz          *gzip.Writer
}

func (w *apiGzipResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *apiGzipResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	// 101 切换协议即终态。其他临时头不占用正式响应的状态位。
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.statusCode = code
	w.wroteHeader = true
	// 无响应体状态码（1xx / 204 / 304）直接透传不缓冲；304 遵循 RFC 9110 §15.4.5 补齐 Vary: Accept-Encoding。
	if (code >= 100 && code < 200) || code == http.StatusNoContent || code == http.StatusNotModified {
		if code == http.StatusNotModified {
			addVaryAcceptEncoding(w.Header())
		}
		w.decided = true
		w.useGzip = false
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *apiGzipResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.statusCode = http.StatusOK
		w.wroteHeader = true
	}
	if !w.decided {
		// 提前判定不可压缩场景（已有编码或非白名单内容类型），立即直通不额外缓冲。
		if w.Header().Get("Content-Encoding") != "" {
			w.commitPlainHeader()
			return w.ResponseWriter.Write(p)
		}
		ct := w.Header().Get("Content-Type")
		if ct != "" && !isAPIWhiteListedContentType(ct) {
			w.commitPlainHeader()
			return w.ResponseWriter.Write(p)
		}
		if _, err := w.buf.Write(p); err != nil {
			return 0, err
		}
		if w.buf.Len() >= apiGzipMinBytes {
			if err := w.decideAndFlushBuffer(); err != nil {
				return 0, err
			}
		}
		return len(p), nil
	}
	if w.useGzip && w.gz != nil {
		return w.gz.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *apiGzipResponseWriter) commitPlainHeader() {
	w.wroteHeader = true
	w.decided = true
	w.useGzip = false
	w.ResponseWriter.WriteHeader(w.statusCode)
}

func (w *apiGzipResponseWriter) decideAndFlushBuffer() error {
	if w.decided {
		return nil
	}
	w.wroteHeader = true
	w.decided = true
	ct := w.Header().Get("Content-Type")
	if ct == "" && w.buf.Len() > 0 {
		ct = http.DetectContentType(w.buf.Bytes())
		w.Header().Set("Content-Type", ct)
	}
	if w.Header().Get("Content-Encoding") == "" && isAPIWhiteListedContentType(ct) && w.buf.Len() >= apiGzipMinBytes {
		w.useGzip = true
		w.Header().Del("Content-Length")
		w.Header().Set("Content-Encoding", "gzip")
		addVaryAcceptEncoding(w.Header())
		w.ResponseWriter.WriteHeader(w.statusCode)

		gz := apiGzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(w.ResponseWriter)
		w.gz = gz
		if w.buf.Len() > 0 {
			_, err := w.gz.Write(w.buf.Bytes())
			w.buf.Reset()
			return err
		}
		return nil
	}

	w.useGzip = false
	if isAPIWhiteListedContentType(ct) {
		addVaryAcceptEncoding(w.Header())
	}
	w.ResponseWriter.WriteHeader(w.statusCode)
	if w.buf.Len() > 0 {
		_, err := w.ResponseWriter.Write(w.buf.Bytes())
		w.buf.Reset()
		return err
	}
	return nil
}

func (w *apiGzipResponseWriter) Flush() { _ = w.FlushError() }
func (w *apiGzipResponseWriter) FlushError() error {
	if !w.decided {
		if err := w.decideAndFlushBuffer(); err != nil {
			return err
		}
	}
	if w.useGzip && w.gz != nil {
		if err := w.gz.Flush(); err != nil {
			return err
		}
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *apiGzipResponseWriter) finish() {
	if !w.decided && (w.wroteHeader || w.buf.Len() > 0) {
		_ = w.decideAndFlushBuffer()
	}
	if w.gz != nil {
		_ = w.gz.Close()
		w.gz.Reset(io.Discard)
		apiGzipWriterPool.Put(w.gz)
		w.gz = nil
	}
}

// abort 在下游发生异常时中止收尾：不刷出未提交缓冲，也不写出压缩尾帧，仅将压缩器重置后归还对象池。
func (w *apiGzipResponseWriter) abort() {
	w.buf.Reset()
	if w.gz != nil {
		w.gz.Reset(io.Discard)
		apiGzipWriterPool.Put(w.gz)
		w.gz = nil
	}
}
