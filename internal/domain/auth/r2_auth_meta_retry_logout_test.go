// 本文件验证第 2 轮认证域升级：公开元数据合并、未认证态 session_count 硬化、429 Retry-After 头以及 Logout/RevokeOtherSessions 审计与票据清理。
package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestR2AuthStatusMetaRetryAfterHeaderAndLogoutRevokeCleanup(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)

	// 写入自定义站点标题与演练模式以验证公开元数据透出。
	nowISO := core.UTCNowISO()
	_, _ = svc.store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings (key, value_json, updated_at) VALUES ('site_title', '"星穹极速站"', ?)`, nowISO)
	_, _ = svc.store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings (key, value_json, updated_at) VALUES ('runtime_mode', '"simulation"', ?)`, nowISO)

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("认证第2轮测试", "2.0.0"))
	RegisterRoutes(api, svc, ReadinessProvider{
		StartedAt: time.Now(),
		Settings:  core.Settings{Mode: core.ModeLive},
		Store:     svc.store,
	})

	doJSON := func(method, path string, body any, tok string) *httptest.ResponseRecorder {
		t.Helper()
		var rd *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = bytes.NewReader(raw)
		} else {
			rd = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rd)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. Setup 响应同步携带 mode 与 site_title。
	setupRec := doJSON(http.MethodPost, "/api/auth/setup", map[string]any{"password": "FAKE-R2-AUTH-PASS-01"}, "")
	if setupRec.Code != http.StatusOK {
		t.Fatalf("setup 失败: %d %s", setupRec.Code, setupRec.Body.String())
	}
	var setupOut struct {
		AccessToken string `json:"access_token"`
		Mode        string `json:"mode"`
		SiteTitle   string `json:"site_title"`
	}
	_ = json.Unmarshal(setupRec.Body.Bytes(), &setupOut)
	if setupOut.Mode != "simulation" || setupOut.SiteTitle != "星穹极速站" {
		t.Fatalf("setup 未同步返回公开元数据: %+v", setupOut)
	}
	tok1 := setupOut.AccessToken

	// 2. 未登录请求 GET /api/auth/status：返回 mode 与 site_title，且 session_count 强制为 0（防泄露活跃管理终端数）。
	anonRec := doJSON(http.MethodGet, "/api/auth/status", nil, "")
	if anonRec.Code != http.StatusOK {
		t.Fatalf("未登录查 status 失败: %d", anonRec.Code)
	}
	var anonSt AuthStatus
	_ = json.Unmarshal(anonRec.Body.Bytes(), &anonSt)
	if anonSt.Mode != "simulation" || anonSt.SiteTitle != "星穹极速站" || anonSt.SessionCount != 0 || anonSt.Authenticated {
		t.Fatalf("未认证 AuthStatus 字段或硬化异常: %+v", anonSt)
	}

	// 已登录查 status：必须返回真实活跃会话数 1。
	authRec := doJSON(http.MethodGet, "/api/auth/status", nil, tok1)
	var authSt AuthStatus
	_ = json.Unmarshal(authRec.Body.Bytes(), &authSt)
	if !authSt.Authenticated || authSt.SessionCount != 1 {
		t.Fatalf("已认证 AuthStatus 会话数异常: %+v", authSt)
	}

	// 3. 登录第二、第三设备并测试防爆破 429 必须带标准 Retry-After 响应头。
	loginRec2 := doJSON(http.MethodPost, "/api/auth/login", map[string]any{"password": "FAKE-R2-AUTH-PASS-01"}, "")
	if loginRec2.Code != http.StatusOK {
		t.Fatalf("二次登录失败: %d %s", loginRec2.Code, loginRec2.Body.String())
	}
	var loginOut2 struct {
		AccessToken string `json:"access_token"`
		Mode        string `json:"mode"`
		SiteTitle   string `json:"site_title"`
	}
	_ = json.Unmarshal(loginRec2.Body.Bytes(), &loginOut2)
	if loginOut2.Mode != "simulation" || loginOut2.SiteTitle != "星穹极速站" {
		t.Fatalf("login 未同步返回公开元数据: %+v", loginOut2)
	}
	tok2 := loginOut2.AccessToken
	tok3, _, _, err := svc.Login(ctx, "FAKE-R2-AUTH-PASS-01", "198.51.100.3")
	if err != nil {
		t.Fatalf("第三设备登录失败: %v", err)
	}

	// 连续输错达到锁定阈值，下一次必须返回 429 + 正整数 Retry-After 响应头 + 含秒数的中文报错。
	var rec429 *httptest.ResponseRecorder
	for i := 0; i <= loginMaxFailures; i++ {
		rec429 = doJSON(http.MethodPost, "/api/auth/login", map[string]any{"password": "WRONG-PASSWORD-FAKE"}, "")
	}
	if rec429.Code != http.StatusTooManyRequests {
		t.Fatalf("连续失败后应触发 429，实际 %d body=%s", rec429.Code, rec429.Body.String())
	}
	retryHdr := strings.TrimSpace(rec429.Header().Get("Retry-After"))
	retryVal, convErr := strconv.Atoi(retryHdr)
	if convErr != nil || retryVal <= 0 {
		t.Fatalf("429 响应缺失合法正整数 Retry-After 头: got=%q", retryHdr)
	}
	if !strings.Contains(rec429.Body.String(), "秒后重试") {
		t.Fatalf("429 报错正文未包含中文倒计时提示: %s", rec429.Body.String())
	}

	// 4. Logout 与 RevokeOtherSessions：吊销会话、精准清理内存票据并落审计日志。
	t1Ticket, _, _, _ := svc.IssueStreamTicket("racer_sse", tok1)
	t2Ticket, _, _, _ := svc.IssueStreamTicket("racer_sse", tok2)
	t3Ticket, _, _, _ := svc.IssueStreamTicket("workbench_ws", tok3)

	// 4a. Logout tok3 -> 仅清理 tok3 内存票据，不影响 tok1/tok2，且写入 auth.logout 审计。
	if err := svc.Logout(ctx, tok3); err != nil {
		t.Fatalf("Logout tok3 失败: %v", err)
	}
	if svc.ConsumeStreamTicket(ctx, t3Ticket, "workbench_ws") {
		t.Fatal("Logout 后该会话对应的内存流票据应被立即清理")
	}
	var logoutAudits int
	_ = svc.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action = 'auth.logout'`).Scan(&logoutAudits)
	if logoutAudits != 1 {
		t.Fatalf("Logout 未写入审计日志: count=%d", logoutAudits)
	}

	// 4b. RevokeOtherSessions(tok1) -> 吊销 tok2 并清理 t2Ticket，保留 tok1 及 t1Ticket，且写入 auth.sessions_revoked_others 审计。
	revokedCnt, err := svc.RevokeOtherSessions(ctx, tok1)
	if err != nil || revokedCnt != 1 {
		t.Fatalf("RevokeOtherSessions 结果异常: cnt=%d err=%v", revokedCnt, err)
	}
	if svc.ConsumeStreamTicket(ctx, t2Ticket, "racer_sse") {
		t.Fatal("RevokeOtherSessions 后其余会话的内存流票据必须失效")
	}
	if !svc.ConsumeStreamTicket(ctx, t1Ticket, "racer_sse") {
		t.Fatal("RevokeOtherSessions 不应误删当前存活会话的流票据")
	}
	var revokeAudits int
	_ = svc.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action = 'auth.sessions_revoked_others'`).Scan(&revokeAudits)
	if revokeAudits != 1 {
		t.Fatalf("RevokeOtherSessions 未写入审计日志: count=%d", revokeAudits)
	}
}
