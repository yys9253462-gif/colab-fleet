// 包 web 通过编译期内嵌托管 Vue 3 前端正式静态构建产物（实现零外部资源单二进制交付，内置预压缩 Gzip 与 ETag 304 协商）。
package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
)

//go:embed all:dist
var rawDistFS embed.FS

// DistFS 返回指向前端 dist 根目录的只读内嵌文件系统。
func DistFS() (fs.FS, error) {
	return fs.Sub(rawDistFS, "dist")
}

type prebuiltAsset struct {
	raw         []byte
	gz          []byte
	contentType string
	etag        string
	gzEtag      string
}

const minGzipBytes = 512

const defaultFaviconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><defs><linearGradient id="g" x1="0" y1="0" x2="1" y2="1"><stop offset="0%" stop-color="#38bdf8"/><stop offset="100%" stop-color="#6366f1"/></linearGradient></defs><rect width="64" height="64" rx="14" fill="#0b1120"/><path d="M32 11l6.4 14.6L53 32l-14.6 6.4L32 53l-6.4-14.6L11 32l14.6-6.4z" fill="url(#g)"/></svg>`

const defaultRobotsTxt = "User-agent: *\nDisallow: /api/\nDisallow: /v1/\nDisallow: /mcp\n"

// NewSPAHandler 构建同源单页静态处理器：首页采用 no-cache + 强 ETag 支持浏览器 304 零字节复访，
// 带哈希静态资源启用长缓存，隔离 /favicon.ico、/robots.txt 及未知静态扩展名防止落入 SPA 路由污染。
func NewSPAHandler() http.Handler {
	sub, err := DistFS()
	if err != nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "前端内嵌资源未构建", http.StatusServiceUnavailable)
		})
	}
	assets := buildAssetCache(sub)
	fallbackFavicon := buildInlineAsset([]byte(defaultFaviconSVG), "image/svg+xml")
	fallbackRobots := buildInlineAsset([]byte(defaultRobotsTxt), "text/plain; charset=utf-8")

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		cleaned := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if cleaned == ".keep" {
			http.NotFound(w, r)
			return
		}
		if cleaned == "" || cleaned == "." {
			servePrebuiltAsset(w, r, assets["index.html"], true)
			return
		}

		if asset, ok := assets[cleaned]; ok {
			isIndex := cleaned == "index.html"
			servePrebuiltAsset(w, r, asset, isIndex)
			return
		}

		switch cleaned {
		case "favicon.ico":
			serveInlineAssetWithCache(w, r, fallbackFavicon, "public, max-age=86400")
			return
		case "robots.txt":
			serveInlineAssetWithCache(w, r, fallbackRobots, "public, max-age=86400")
			return
		}

		if strings.HasPrefix(cleaned, "assets/") || hasStaticAssetExtension(cleaned) {
			w.Header().Set("Cache-Control", "no-store")
			http.NotFound(w, r)
			return
		}
		servePrebuiltAsset(w, r, assets["index.html"], true)
	})
}

func buildInlineAsset(raw []byte, contentType string) *prebuiltAsset {
	sum := sha256.Sum256(raw)
	return &prebuiltAsset{
		raw:         raw,
		contentType: contentType,
		etag:        `"` + hex.EncodeToString(sum[:8]) + `"`,
	}
}

func serveInlineAssetWithCache(w http.ResponseWriter, r *http.Request, asset *prebuiltAsset, cacheControl string) {
	w.Header().Set("Content-Type", asset.contentType)
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	w.Header().Set("ETag", asset.etag)
	if matchIfNoneMatch(r.Header.Get("If-None-Match"), asset.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(asset.raw)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(asset.raw)
}

func hasStaticAssetExtension(cleaned string) bool {
	switch strings.ToLower(path.Ext(cleaned)) {
	case ".ico", ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg",
		".js", ".mjs", ".css", ".map", ".woff", ".woff2", ".ttf", ".eot",
		".txt", ".xml", ".webmanifest", ".json":
		return true
	default:
		return false
	}
}

func buildAssetCache(sub fs.FS) map[string]*prebuiltAsset {
	out := make(map[string]*prebuiltAsset, 64)
	_ = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || p == ".keep" {
			return nil
		}
		raw, readErr := fs.ReadFile(sub, p)
		if readErr != nil {
			return nil
		}
		sum := sha256.Sum256(raw)
		hashHex := hex.EncodeToString(sum[:8])
		etag := `"` + hashHex + `"`
		ct := detectAssetContentType(p, raw)

		var gz []byte
		var gzEtag string
		if len(raw) >= minGzipBytes && isCompressibleAsset(p) {
			var buf bytes.Buffer
			gw, gwErr := gzip.NewWriterLevel(&buf, gzip.BestCompression)
			if gwErr == nil {
				if _, wErr := gw.Write(raw); wErr == nil && gw.Close() == nil {
					if buf.Len() < len(raw) {
						gz = buf.Bytes()
						// RFC 9110 §8.8.3.3：gzip 压缩表示与未压缩表示字节序列不同，改用带编码后缀的弱 ETag 避免强比较串用。
						gzEtag = `W/"` + hashHex + `-gz"`
					}
				}
			}
		}
		out[p] = &prebuiltAsset{
			raw:         raw,
			gz:          gz,
			contentType: ct,
			etag:        etag,
			gzEtag:      gzEtag,
		}
		return nil
	})
	return out
}

func servePrebuiltAsset(w http.ResponseWriter, r *http.Request, asset *prebuiltAsset, isIndex bool) {
	if asset == nil {
		http.Error(w, "前端首页缺失，请先执行前端构建", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", asset.contentType)
	if isIndex {
		w.Header().Set("Cache-Control", "no-cache, must-revalidate")
	} else if strings.HasPrefix(strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/"), "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		// dist 根目录其他静态资源（非 index.html、非哈希 assets/）显式下发 1 小时可校验缓存，避免依赖浏览器启发式缓存。
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	if len(asset.gz) > 0 {
		w.Header().Add("Vary", "Accept-Encoding")
	}

	useGzip := len(asset.gz) > 0 && acceptsGzip(r.Header.Get("Accept-Encoding"))
	selectedETag := asset.etag
	body := asset.raw
	if useGzip && asset.gzEtag != "" {
		selectedETag = asset.gzEtag
		body = asset.gz
	}
	w.Header().Set("ETag", selectedETag)

	if matchIfNoneMatch(r.Header.Get("If-None-Match"), selectedETag) {
		if useGzip {
			w.Header().Set("Content-Encoding", "gzip")
		}
		w.WriteHeader(http.StatusNotModified)
		return
	}

	if useGzip {
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

func detectAssetContentType(name string, raw []byte) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json":
		return "application/json; charset=utf-8"
	case ".ico":
		return "image/x-icon"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".woff2":
		return "font/woff2"
	}
	if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
		return ct
	}
	return http.DetectContentType(raw)
}

func isCompressibleAsset(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".html", ".htm", ".js", ".mjs", ".css", ".svg", ".json", ".txt", ".xml", ".map":
		return true
	default:
		return false
	}
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		fields := strings.Split(strings.TrimSpace(part), ";")
		if len(fields) == 0 {
			continue
		}
		enc := strings.ToLower(strings.TrimSpace(fields[0]))
		if enc != "gzip" {
			continue
		}
		qZero := false
		for _, param := range fields[1:] {
			kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
			if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
				v := strings.TrimSpace(kv[1])
				if v == "0" || v == "0.0" || v == "0.00" || v == "0.000" {
					qZero = true
				}
			}
		}
		if !qZero {
			return true
		}
	}
	return false
}

func matchIfNoneMatch(header, etag string) bool {
	if strings.TrimSpace(header) == "" || etag == "" {
		return false
	}
	target := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	for _, item := range strings.Split(header, ",") {
		cand := strings.TrimSpace(item)
		if cand == "*" || cand == etag || strings.TrimPrefix(cand, "W/") == target {
			return true
		}
	}
	return false
}
