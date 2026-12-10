package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestAppEndToEndAuthReadyAndEmbeddedSPA(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	settings := core.Settings{
		Host:                 "127.0.0.1",
		Port:                 18799,
		Role:                 core.RoleAll,
		Mode:                 core.ModeSimulation,
		DataDir:              tmp,
		DBPath:               filepath.Join(tmp, "e2e.db"),
		VaultDir:             filepath.Join(tmp, "vault"),
		AdminSessionTTLHours: 24,
	}

	application, err := New(ctx, settings)
	if err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	defer application.Close()

	for _, tc := range []struct {
		query   string
		status  int
		message string
	}{
		{"?code=TEST_ONLY_CODE&state=test-state", http.StatusOK, "完整链接"},
		{"?error=access_denied", http.StatusBadRequest, "Google 未授予访问权限"},
		{"?error=server_error", http.StatusBadRequest, "Google 未能完成授权"},
		{"?code=TEST_ONLY_CODE", http.StatusBadRequest, "回调链接缺少"},
	} {
		w := httptest.NewRecorder()
		application.Router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/oauth/callback"+tc.query, nil))
		if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" ||
			strings.Contains(w.Body.String(), "TEST_ONLY_CODE") || !strings.Contains(w.Body.String(), tc.message) {
			t.Fatalf("OAuth callback response: HTTP %d, headers=%v", w.Code, w.Header())
		}
		success := tc.status == http.StatusOK
		if strings.Contains(w.Body.String(), "复制完整回调链接") != success ||
			strings.Contains(w.Header().Get("Content-Security-Policy"), "script-src 'sha256-") != success {
			t.Fatalf("OAuth callback copy control differs from HTTP status %d", w.Code)
		}
	}

	// 1. 公开探针与安全响应头校验
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	rec := httptest.NewRecorder()
	application.Router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/health 状态码异常: %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Request-ID") == "" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("缺少追踪标识或安全响应头: %+v", rec.Header())
	}

	// 2. 就绪探针正常返回 200
	rec = httptest.NewRecorder()
	application.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ready", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/ready 正常态应返回 200，实际 %d", rec.Code)
	}

	// 3. 首次设置管理员口令 -> 查询活跃会话 -> 签发一次性流票据
	setupBody := bytes.NewBufferString(`{"password":"Fake-E2E-Password-99!"}`)
	setupReq := httptest.NewRequest(http.MethodPost, "/api/auth/setup", setupBody)
	setupReq.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	application.Router.ServeHTTP(rec, setupReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/auth/setup 失败: %d body=%s", rec.Code, rec.Body.String())
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tokenResp); err != nil || !strings.HasPrefix(tokenResp.AccessToken, "nxs_") {
		t.Fatalf("签发令牌格式异常: %s", rec.Body.String())
	}

	// 未携带令牌访问受保护接口必须返回 401
	rec = httptest.NewRecorder()
	application.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/sessions", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无令牌访问 /api/auth/sessions 应返回 401，实际 %d", rec.Code)
	}

	// 携带令牌访问成功
	sessReq := httptest.NewRequest(http.MethodGet, "/api/auth/sessions", nil)
	sessReq.Header.Set("Authorization", "Bearer "+tokenResp.AccessToken)
	rec = httptest.NewRecorder()
	application.Router.ServeHTTP(rec, sessReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total":1`) {
		t.Fatalf("带令牌查询会话失败: %d body=%s", rec.Code, rec.Body.String())
	}

	// 4. 校验内嵌前端首页托管与条件缓存响应头（no-cache + must-revalidate 且不含 no-store，保证 304 生效）
	rec = httptest.NewRecorder()
	application.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "星穹算力台") || !strings.Contains(rec.Body.String(), `id="app"`) {
		t.Fatalf("内嵌前端首页异常: %d body=%s", rec.Code, rec.Body.String())
	}
	homeCC := rec.Header().Get("Cache-Control")
	if homeCC != "no-cache, must-revalidate" || strings.Contains(homeCC, "no-store") {
		t.Fatalf("前端首页应采用 no-cache, must-revalidate 以允许强 ETag 304 协商，实际: %q", homeCC)
	}

	// 5. 校验停机排水标记生效后 /api/ready 立刻返回 503
	application.MarkShuttingDown()
	rec = httptest.NewRecorder()
	application.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ready", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("停机排水态 /api/ready 应返回 503，实际 %d", rec.Code)
	}
}
