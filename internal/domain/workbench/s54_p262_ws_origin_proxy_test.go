package workbench

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P262WSOriginTrustedProxyAndNoPath 验证 P2-62：
// 1. 反向代理（可信代理如 127.0.0.1）终止 TLS 并透传 X-Forwarded-Proto: https 时，拒绝明文 http:// 同主机降级来源；
// 2. 带路径的畸形 Origin 头（如 https://panel.example.com/unexpected/path 或尾部 /）一律拒绝；
// 3. 合法 https:// 同源来源与非可信代理场景按预期放行或忽略伪造协议头。
func TestS54P262WSOriginTrustedProxyAndNoPath(t *testing.T) {
	t.Setenv("COLAB_NEXUS_TRUST_PROXY_HEADERS", "true")
	t.Setenv("COLAB_NEXUS_TRUSTED_PROXIES", "127.0.0.1,::1")

	_, _, svc, router, token := newR45TestEnv(t, core.ModeSimulation, nil)

	// 1. 带路径的 Origin 必须被 parseExactOrigin 与 validateWSOrigin 拒绝。
	for _, bad := range []string{
		"https://panel.example.com/unexpected/path",
		"https://panel.example.com/",
		"http://127.0.0.1:8080/ws",
	} {
		if _, _, _, ok := parseExactOrigin(bad); ok {
			t.Fatalf("带路径的畸形 Origin %q 不应通过 parseExactOrigin", bad)
		}
		req := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/workbench/ws/node-r45-a", nil)
		req.Host = "panel.example.com"
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("Origin", bad)
		if _, allowed := svc.validateWSOrigin(req); allowed {
			t.Fatalf("带路径的畸形 Origin %q 必须被 validateWSOrigin 拒绝", bad)
		}
	}

	// 2. 可信反代（127.0.0.1）+ X-Forwarded-Proto: https 时，必须拒绝 http:// 明文降级来源，仅放行 https://。
	reqDowngrade := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/workbench/ws/node-r45-a", nil)
	reqDowngrade.Host = "panel.example.com"
	reqDowngrade.RemoteAddr = "127.0.0.1:54321"
	reqDowngrade.Header.Set("X-Forwarded-Proto", "https")
	reqDowngrade.Header.Set("Origin", "http://panel.example.com")
	if _, allowed := svc.validateWSOrigin(reqDowngrade); allowed {
		t.Fatal("可信反代透传 X-Forwarded-Proto=https 时必须拒绝明文 http:// 同主机降级来源")
	}

	// HTTP 端到端应返 403 且前置在鉴权前。
	reqDowngrade.Header.Set("Authorization", "Bearer "+token)
	recDowngrade := httptest.NewRecorder()
	router.ServeHTTP(recDowngrade, reqDowngrade)
	if recDowngrade.Code != http.StatusForbidden {
		t.Fatalf("反代加密场景明文降级 Origin 期望 403，实际 %d body=%s", recDowngrade.Code, recDowngrade.Body.String())
	}

	// 同条件下合法 https:// 同源应放行。
	reqHTTPS := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/workbench/ws/node-r45-a", nil)
	reqHTTPS.Host = "panel.example.com"
	reqHTTPS.RemoteAddr = "127.0.0.1:54321"
	reqHTTPS.Header.Set("X-Forwarded-Proto", "https")
	reqHTTPS.Header.Set("Origin", "https://panel.example.com")
	if pats, allowed := svc.validateWSOrigin(reqHTTPS); !allowed || len(pats) != 1 {
		t.Fatalf("可信反代透传 X-Forwarded-Proto=https 且 Origin 为 https 同源应放行，实际 allowed=%v pats=%v", allowed, pats)
	}

	// 3. 多跳 X-Forwarded-Proto（与全站 http_middleware.go 一致，从右向左取最靠近后端可信代理追加的最右非空协议段）。
	reqMulti := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/workbench/ws/node-r45-a", nil)
	reqMulti.Host = "panel.example.com"
	reqMulti.RemoteAddr = "[::1]:54321"
	reqMulti.Header.Set("X-Forwarded-Proto", "http, https")
	reqMulti.Header.Set("Origin", "http://panel.example.com")
	if _, allowed := svc.validateWSOrigin(reqMulti); allowed {
		t.Fatal("IPv6 回环可信反代多跳最右有效段为 https（防伪造前置 http）时必须拒绝明文 http:// 降级来源")
	}

	// 4. 来自非可信代理地址（公网 IP）伪造 X-Forwarded-Proto: https 时，不采信该头。
	reqUntrusted := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/workbench/ws/node-r45-a", nil)
	reqUntrusted.Host = "panel.example.com"
	reqUntrusted.RemoteAddr = "203.0.113.9:54321"
	reqUntrusted.Header.Set("X-Forwarded-Proto", "https")
	reqUntrusted.Header.Set("Origin", "http://panel.example.com")
	if _, allowed := svc.validateWSOrigin(reqUntrusted); !allowed {
		t.Fatal("非可信代理地址伪造的 X-Forwarded-Proto 不应被采信，明文直连同源应维持原行为")
	}

	// 5. 通过 WithOriginSettings 显式注入自定义可信代理 CIDR 与带子路径 PublicBaseURL。
	_, _, svcInjected, _, _ := newR45TestEnv(t, core.ModeSimulation, nil, WithOriginSettings(core.Settings{
		PublicBaseURL:     "https://public.example.com/nexus",
		TrustProxyHeaders: true,
		TrustedProxies:    []string{"10.0.0.0/8"},
	}))
	reqCIDR := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/workbench/ws/node-r45-a", nil)
	reqCIDR.Host = "panel.example.com"
	reqCIDR.RemoteAddr = "10.1.2.3:4567"
	reqCIDR.Header.Set("X-Forwarded-Proto", "https")
	reqCIDR.Header.Set("Origin", "http://panel.example.com")
	if _, allowed := svcInjected.validateWSOrigin(reqCIDR); allowed {
		t.Fatal("自定义可信代理 CIDR 下透传 X-Forwarded-Proto=https 时必须拒绝明文降级 Origin")
	}
	reqBaseOK := httptest.NewRequest(http.MethodGet, "http://internal:8765/api/workbench/ws/node-r45-a", nil)
	reqBaseOK.Host = "internal:8765"
	reqBaseOK.Header.Set("Origin", "https://public.example.com")
	if _, allowed := svcInjected.validateWSOrigin(reqBaseOK); !allowed {
		t.Fatal("带子路径配置的 PublicBaseURL 应放行对应的纯协议+主机 Origin")
	}
	reqBaseWithPath := httptest.NewRequest(http.MethodGet, "http://internal:8765/api/workbench/ws/node-r45-a", nil)
	reqBaseWithPath.Host = "internal:8765"
	reqBaseWithPath.Header.Set("Origin", "https://public.example.com/nexus")
	if _, allowed := svcInjected.validateWSOrigin(reqBaseWithPath); allowed {
		t.Fatal("即便 PublicBaseURL 含子路径，带路径的请求 Origin 头仍必须被拒绝")
	}
}

// TestS54REV403WSOriginRightmostForwardedProto 验证 REV4-03：
// isRequestHTTPS 解析多级/多行 X-Forwarded-Proto 时必须与全站 http_middleware.go 保持一致，
// 采用从右向左扫描最右非空有效段，防止客户端伪造前置 http 绕过 HTTPS 降级拦截，也防止伪造前置 https 误拒合法明文同源。
func TestS54REV403WSOriginRightmostForwardedProto(t *testing.T) {
	_, _, svc, router, token := newR45TestEnv(t, core.ModeSimulation, nil, WithOriginSettings(core.Settings{
		TrustProxyHeaders: true,
		TrustedProxies:    []string{"127.0.0.1", "::1"},
	}))

	// 1. 单行追加式代理：伪造前置 http + 反代末尾追加 https（含尾随逗号空白），必须判为 HTTPS 并拒绝 http:// 明文降级。
	for _, xfp := range []string{"http, https", "http, https, ", "http, HTTPS"} {
		req := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/workbench/ws/node-r45-a", nil)
		req.Host = "panel.example.com"
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("X-Forwarded-Proto", xfp)
		req.Header.Set("Origin", "http://panel.example.com")
		if _, allowed := svc.validateWSOrigin(req); allowed {
			t.Fatalf("X-Forwarded-Proto=%q 最右非空段为 https，必须拒绝明文降级 Origin", xfp)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("X-Forwarded-Proto=%q 明文降级握手期望 403，实际 %d body=%s", xfp, rec.Code, rec.Body.String())
		}
	}

	// 2. 多行头追加式代理：["http", "https"] 必须以末尾可信代理追加的 "https" 为准，拒绝明文降级、放行 https 同源。
	reqMultiHeader := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/workbench/ws/node-r45-a", nil)
	reqMultiHeader.Host = "panel.example.com"
	reqMultiHeader.RemoteAddr = "127.0.0.1:54321"
	reqMultiHeader.Header.Add("X-Forwarded-Proto", "http")
	reqMultiHeader.Header.Add("X-Forwarded-Proto", "https")
	reqMultiHeader.Header.Set("Origin", "http://panel.example.com")
	if _, allowed := svc.validateWSOrigin(reqMultiHeader); allowed {
		t.Fatal("多行 X-Forwarded-Proto [\"http\", \"https\"] 最右段为 https，必须拒绝明文降级 Origin")
	}
	reqMultiHeader.Header.Set("Origin", "https://panel.example.com")
	if _, allowed := svc.validateWSOrigin(reqMultiHeader); !allowed {
		t.Fatal("多行 X-Forwarded-Proto [\"http\", \"https\"] 配合 https 同源应放行")
	}

	// 3. 对称一致性：["https", "http"] 或 "https, http" 最右非空段为 http（与全站 HSTS 判定一致），不应误拒合法明文同源。
	reqPlainRight := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/workbench/ws/node-r45-a", nil)
	reqPlainRight.Host = "panel.example.com"
	reqPlainRight.RemoteAddr = "127.0.0.1:54321"
	reqPlainRight.Header.Set("X-Forwarded-Proto", "https, http")
	reqPlainRight.Header.Set("Origin", "http://panel.example.com")
	if _, allowed := svc.validateWSOrigin(reqPlainRight); !allowed {
		t.Fatal("X-Forwarded-Proto=\"https, http\" 最右非空段为 http，不应被伪造前置 https 误拒合法明文同源")
	}
}
