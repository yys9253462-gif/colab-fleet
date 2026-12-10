// 本文件验证内嵌前端静态处理器的预压缩 Gzip、强 ETag 304 协商、HEAD 零体与 Cache-Control 策略。
package web

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSPAHandlerGzipCompressionETag304AndCacheControl(t *testing.T) {
	handler := NewSPAHandler()

	// 1. 不带 gzip 访问首页：原文返回，带 no-cache, must-revalidate（不含 no-store 以允许浏览器 304）与强 ETag。
	reqPlain := httptest.NewRequest(http.MethodGet, "/", nil)
	recPlain := httptest.NewRecorder()
	handler.ServeHTTP(recPlain, reqPlain)
	if recPlain.Code != http.StatusOK {
		t.Fatalf("请求首页失败: %d", recPlain.Code)
	}
	ccPlain := recPlain.Header().Get("Cache-Control")
	if ccPlain != "no-cache, must-revalidate" || strings.Contains(ccPlain, "no-store") {
		t.Fatalf("首页缓存策略应为 no-cache, must-revalidate（禁止与 ETag 矛盾的 no-store），实际: %q", ccPlain)
	}
	etag := recPlain.Header().Get("ETag")
	if etag == "" || !strings.HasPrefix(etag, `"`) {
		t.Fatalf("首页缺少合法强 ETag: %q", etag)
	}
	if recPlain.Header().Get("Content-Encoding") != "" {
		t.Fatalf("客户端未声明 gzip 时不应返回 Content-Encoding: %q", recPlain.Header().Get("Content-Encoding"))
	}
	plainBody := recPlain.Body.Bytes()

	// 2. 携带 Accept-Encoding: gzip 访问首页：必须返回 gzip 压缩体，且解压后与原文逐字节一致、体积明显小于原文。
	reqGzip := httptest.NewRequest(http.MethodGet, "/", nil)
	reqGzip.Header.Set("Accept-Encoding", "br, gzip, deflate")
	recGzip := httptest.NewRecorder()
	handler.ServeHTTP(recGzip, reqGzip)
	if recGzip.Code != http.StatusOK {
		t.Fatalf("gzip 请求首页失败: %d", recGzip.Code)
	}
	if recGzip.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("开启 gzip 时应返回 Content-Encoding: gzip，实际 %q", recGzip.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(recGzip.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("开启 gzip 时缺少 Vary: Accept-Encoding 头: %q", recGzip.Header().Get("Vary"))
	}
	if recGzip.Body.Len() >= len(plainBody) {
		t.Fatalf("gzip 压缩后体积未缩小: gz=%d plain=%d", recGzip.Body.Len(), len(plainBody))
	}
	gr, err := gzip.NewReader(bytes.NewReader(recGzip.Body.Bytes()))
	if err != nil {
		t.Fatalf("构造 gzip 解压器失败: %v", err)
	}
	decoded, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || !bytes.Equal(decoded, plainBody) {
		t.Fatalf("gzip 解压内容与原文不一致: err=%v len_dec=%d len_plain=%d", err, len(decoded), len(plainBody))
	}

	// 3. 携带匹配 If-None-Match 必须返回 304 Not Modified 且零响应体。
	req304 := httptest.NewRequest(http.MethodGet, "/", nil)
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	handler.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 {
		t.Fatalf("If-None-Match 命中应返 304 无体，实际 code=%d len=%d", rec304.Code, rec304.Body.Len())
	}

	// 4. HEAD 请求返回 200 与正确头但零响应体；gzip;q=0 时不得返回 gzip。
	reqHead := httptest.NewRequest(http.MethodHead, "/", nil)
	reqHead.Header.Set("Accept-Encoding", "gzip;q=0")
	recHead := httptest.NewRecorder()
	handler.ServeHTTP(recHead, reqHead)
	if recHead.Code != http.StatusOK || recHead.Body.Len() != 0 || recHead.Header().Get("Content-Encoding") != "" {
		t.Fatalf("HEAD + gzip;q=0 表现异常: code=%d len=%d enc=%q", recHead.Code, recHead.Body.Len(), recHead.Header().Get("Content-Encoding"))
	}

	// 5. 静态哈希资产（如 dist/assets/*.css）必须同时具备 immutable 长缓存、ETag 与 gzip 压缩。
	sub, err := DistFS()
	if err != nil {
		t.Fatalf("读取内嵌 dist 失败: %v", err)
	}
	assets := buildAssetCache(sub)
	var sampleAssetPath string
	for p, a := range assets {
		if strings.HasPrefix(p, "assets/") && len(a.gz) > 0 {
			sampleAssetPath = "/" + p
			break
		}
	}
	if sampleAssetPath != "" {
		reqAsset := httptest.NewRequest(http.MethodGet, sampleAssetPath, nil)
		reqAsset.Header.Set("Accept-Encoding", "gzip")
		recAsset := httptest.NewRecorder()
		handler.ServeHTTP(recAsset, reqAsset)
		if recAsset.Code != http.StatusOK || recAsset.Header().Get("Content-Encoding") != "gzip" || !strings.Contains(recAsset.Header().Get("Cache-Control"), "immutable") {
			t.Fatalf("静态资产压缩或长缓存异常: path=%s code=%d enc=%q cc=%q", sampleAssetPath, recAsset.Code, recAsset.Header().Get("Content-Encoding"), recAsset.Header().Get("Cache-Control"))
		}
	}
}

func TestSPAHandlerFaviconRobotsAndStaticExtensionNoHTMLPollution(t *testing.T) {
	handler := NewSPAHandler()

	// 1. /favicon.ico 绝不能落入 SPA 返回 text/html，必须返回精简内嵌 SVG 图标、缓存头与 304 协商支持。
	recFav := httptest.NewRecorder()
	handler.ServeHTTP(recFav, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
	if recFav.Code != http.StatusOK {
		t.Fatalf("GET /favicon.ico 应返回 200，实际 %d", recFav.Code)
	}
	if ct := recFav.Header().Get("Content-Type"); !strings.Contains(ct, "image/svg+xml") || strings.Contains(ct, "text/html") {
		t.Fatalf("GET /favicon.ico 绝不能被 SPA 污染为 text/html，实际 Content-Type=%q", ct)
	}
	if !strings.Contains(recFav.Body.String(), "<svg") || strings.Contains(recFav.Body.String(), "<!doctype html") {
		t.Fatalf("GET /favicon.ico 响应体异常: %q", recFav.Body.String())
	}
	favETag := recFav.Header().Get("ETag")
	if favETag == "" {
		t.Fatal("GET /favicon.ico 应具备 ETag 支持复访 304")
	}
	reqFav304 := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
	reqFav304.Header.Set("If-None-Match", favETag)
	recFav304 := httptest.NewRecorder()
	handler.ServeHTTP(recFav304, reqFav304)
	if recFav304.Code != http.StatusNotModified || recFav304.Body.Len() != 0 {
		t.Fatalf("/favicon.ico 命中 ETag 应返回 304 零体，实际 code=%d len=%d", recFav304.Code, recFav304.Body.Len())
	}

	// 2. /robots.txt 应返回纯文本而非 SPA HTML。
	recRobots := httptest.NewRecorder()
	handler.ServeHTTP(recRobots, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
	if recRobots.Code != http.StatusOK || !strings.HasPrefix(recRobots.Header().Get("Content-Type"), "text/plain") || !strings.Contains(recRobots.Body.String(), "Disallow: /api/") {
		t.Fatalf("GET /robots.txt 响应异常: code=%d ct=%q body=%q", recRobots.Code, recRobots.Header().Get("Content-Type"), recRobots.Body.String())
	}

	// 3. 缺失的静态扩展名文件（如 apple-touch-icon.png / sitemap.xml / missing.js）必须返回 404 而非 200 HTML。
	for _, p := range []string{"/apple-touch-icon.png", "/sitemap.xml", "/assets/nonexistent.js", "/manifest.webmanifest"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("缺失静态文件 %s 应返回 404，实际 %d ct=%q", p, rec.Code, rec.Header().Get("Content-Type"))
		}
	}

	// 4. 普通前端 SPA 路由仍正常回退至 index.html 且保持 no-cache, must-revalidate。
	for _, path := range []string{"/accounts", "/gpu-pool"} {
		recSPA := httptest.NewRecorder()
		handler.ServeHTTP(recSPA, httptest.NewRequest(http.MethodGet, path, nil))
		if recSPA.Code != http.StatusOK || !strings.Contains(recSPA.Header().Get("Content-Type"), "text/html") || recSPA.Header().Get("Cache-Control") != "no-cache, must-revalidate" {
			t.Fatalf("前端 SPA 路由 %s 异常: code=%d ct=%q cc=%q", path, recSPA.Code, recSPA.Header().Get("Content-Type"), recSPA.Header().Get("Cache-Control"))
		}
	}
}
