package accounts

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

func TestHTTPRoutesCRUDAuthPKCEAndBatches(t *testing.T) {
	svc, store, _, _ := newTestEnv(t, core.ModeSimulation)
	authSvc := auth.NewService(store, 24)
	ctx := context.Background()

	adminToken, _, err := authSvc.SetupAdmin(ctx, "FAKE-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化测试管理员口令失败: %v", err)
	}

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("账号路由测试契约", "2.0.0-test"))
	RegisterRoutes(api, svc, authSvc)

	doReq := func(method, path string, body any, token string) *httptest.ResponseRecorder {
		var reader *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			reader = bytes.NewReader(b)
		} else {
			reader = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, reader)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	for _, token := range []string{"", "invalid-fixture-token"} {
		if rec := doReq(http.MethodGet, "/api/accounts/oauth/status", nil, token); rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthorized OAuth preflight: %d", rec.Code)
		}
	}
	oauthStatus := doReq(http.MethodGet, "/api/accounts/oauth/status", nil, adminToken)
	var preflight OAuthConfigStatus
	if err := json.Unmarshal(oauthStatus.Body.Bytes(), &preflight); err != nil || oauthStatus.Code != http.StatusOK || preflight.Mode != core.ModeSimulation || !preflight.Ready || preflight.Issues == nil || len(preflight.Issues) != 0 {
		t.Fatalf("unexpected simulation preflight, HTTP %d", oauthStatus.Code)
	}
	if rec := doReq(http.MethodPost, "/api/accounts/cli/verify", nil, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated CLI verification: %d", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/api/accounts/cli/verify", nil, adminToken); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"simulation"`) {
		t.Fatalf("unexpected CLI verify response: %d %s", rec.Code, rec.Body.String())
	}

	// 1. 反向断言：未认证请求与错误令牌必须统一返回 401。
	if rec := doReq(http.MethodGet, "/api/accounts", nil, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("未携带认证头应返回 401，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodGet, "/api/accounts", nil, "nxs_FAKE-BAD-TOKEN-TEST-ONLY"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("无效令牌应返回 401，实际 %d", rec.Code)
	}

	// 2. 创建账号（携带代理账密与加密凭据）并验证严格脱敏绝不泄漏敏感信息。
	proxyRaw := "socks5h://user1:FAKE-PROXY-SECRET-TEST-ONLY@127.0.0.1:10808"
	createRec := doReq(http.MethodPost, "/api/accounts", map[string]any{
		"alias":      "A1-测试",
		"email":      "alpha@example.invalid",
		"tier":       "pro",
		"role":       "compute",
		"proxy_url":  proxyRaw,
		"cu_balance": 120.5,
		"credentials_json": map[string]any{
			"access_token": "FAKE-CRED-SECRET-TEST-ONLY",
		},
	}, adminToken)
	if createRec.Code != http.StatusOK {
		t.Fatalf("POST /api/accounts 失败 (%d): %s", createRec.Code, createRec.Body.String())
	}
	if strings.Contains(createRec.Body.String(), "FAKE-PROXY-SECRET-TEST-ONLY") || strings.Contains(createRec.Body.String(), "FAKE-CRED-SECRET-TEST-ONLY") {
		t.Fatalf("安全断言失败：创建账号响应中泄漏了明文代理密码或凭据：%s", createRec.Body.String())
	}
	var created AccountOut
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析创建账号响应失败: %v", err)
	}
	if !created.HasCredentials || created.ProxyURLMasked == nil || !strings.Contains(*created.ProxyURLMasked, "***:***@127.0.0.1:10808") {
		t.Fatalf("账号脱敏属性异常: %+v", created)
	}

	// 反向断言：非法代理协议必须返回 400。
	if rec := doReq(http.MethodPost, "/api/accounts", map[string]any{
		"alias":     "bad-proxy",
		"email":     "bad@example.invalid",
		"proxy_url": "ftp://127.0.0.1:21",
	}, adminToken); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法代理协议应返回 400，实际 %d", rec.Code)
	}

	// 3. PATCH 局部更新 + 存算自环反向拦截。
	if rec := doReq(http.MethodPatch, "/api/accounts/"+created.ID, map[string]any{
		"storage_account_id": created.ID,
	}, adminToken); rec.Code != http.StatusBadRequest {
		t.Fatalf("存算分离绑定自身应返回 400，实际 %d", rec.Code)
	}
	patchRec := doReq(http.MethodPatch, "/api/accounts/"+created.ID, map[string]any{
		"alias": "A1-改名",
		"note":  "用于压测",
	}, adminToken)
	if patchRec.Code != http.StatusOK || !strings.Contains(patchRec.Body.String(), "A1-改名") {
		t.Fatalf("PATCH /api/accounts/{id} 失败 (%d): %s", patchRec.Code, patchRec.Body.String())
	}

	// 4. 90 天批次新增与过期归零查询。
	addBatchRec := doReq(http.MethodPost, "/api/accounts/"+created.ID+"/batches", map[string]any{
		"granted_cu": 50.0,
		"valid_days": 10,
		"note":       "十天短期包",
	}, adminToken)
	if addBatchRec.Code != http.StatusOK {
		t.Fatalf("POST /api/accounts/{id}/batches 失败 (%d): %s", addBatchRec.Code, addBatchRec.Body.String())
	}
	// 手动插入一条已过期批次，验证 GET /batches 自动归零并不计入可用余额。
	past := time.Now().UTC().AddDate(0, 0, -2).Format("2006-01-02T15:04:05Z")
	_, _ = store.SQL.ExecContext(ctx,
		`INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES ('batch-expired-1', ?, 88.0, 88.0, ?, ?, '已过期包', 1)`,
		created.ID, past, past,
	)
	batchesRec := doReq(http.MethodGet, "/api/accounts/"+created.ID+"/batches", nil, adminToken)
	if batchesRec.Code != http.StatusOK {
		t.Fatalf("GET /api/accounts/{id}/batches 失败 (%d): %s", batchesRec.Code, batchesRec.Body.String())
	}
	var batchSummary AccountBatchesSummary
	_ = json.Unmarshal(batchesRec.Body.Bytes(), &batchSummary)
	if batchSummary.ActiveBalance != 170.5 || batchSummary.ExpiringSoonCU != 50.0 || batchSummary.Total != 3 {
		t.Fatalf("批次余额与 14 天预警计算异常: %+v", batchSummary)
	}

	// 5. 三步 OAuth PKCE 路由（演练模式）。
	startRec := doReq(http.MethodPost, "/api/accounts/oauth/start", map[string]any{
		"alias": "OAuth-演练号",
		"tier":  "pro",
	}, adminToken)
	if startRec.Code != http.StatusOK {
		t.Fatalf("POST /api/accounts/oauth/start 失败 (%d): %s", startRec.Code, startRec.Body.String())
	}
	var startOut PKCEStartOutputBody
	_ = json.Unmarshal(startRec.Body.Bytes(), &startOut)

	exRec := doReq(http.MethodPost, "/api/accounts/oauth/exchange", map[string]any{
		"session_id": startOut.SessionID,
		"state":      startOut.State,
		"code":       "FAKE-SIM-CODE-TEST-ONLY",
	}, adminToken)
	if exRec.Code != http.StatusOK {
		t.Fatalf("POST /api/accounts/oauth/exchange 失败 (%d): %s", exRec.Code, exRec.Body.String())
	}

	// 6. 单账号同步、批量同步与列表汇总。
	if rec := doReq(http.MethodPost, "/api/accounts/"+created.ID+"/sync", nil, adminToken); rec.Code != http.StatusOK {
		t.Fatalf("POST /api/accounts/{id}/sync 失败 (%d): %s", rec.Code, rec.Body.String())
	}
	syncAllRec := doReq(http.MethodPost, "/api/accounts/sync-all", map[string]any{}, adminToken)
	if syncAllRec.Code != http.StatusOK {
		t.Fatalf("POST /api/accounts/sync-all 失败 (%d): %s", syncAllRec.Code, syncAllRec.Body.String())
	}
	listRec := doReq(http.MethodGet, "/api/accounts", nil, adminToken)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/accounts 失败 (%d): %s", listRec.Code, listRec.Body.String())
	}
	var listOut AccountListSummary
	_ = json.Unmarshal(listRec.Body.Bytes(), &listOut)
	if listOut.Total != 2 {
		t.Fatalf("期望 2 个账号，实际 %d", listOut.Total)
	}

	// 7. 删除账号并反向断言再同步返回 404。
	if rec := doReq(http.MethodDelete, "/api/accounts/"+created.ID, nil, adminToken); rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/accounts/{id} 失败 (%d): %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodPost, "/api/accounts/"+created.ID+"/sync", nil, adminToken); rec.Code != http.StatusNotFound {
		t.Fatalf("已删除账号同步应返回 404，实际 %d", rec.Code)
	}
}
