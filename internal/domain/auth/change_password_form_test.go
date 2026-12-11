package auth

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
)

func TestChangePasswordFormKeepsValidSessionOnInputError(t *testing.T) {
	svc := openTestAuthService(t)
	router := chi.NewRouter()
	RegisterRoutes(humachi.New(router, huma.DefaultConfig("本地改口令测试", "1")), svc, ReadinessProvider{})
	post := func(path, session string, body map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/auth/"+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if session != "" {
			req.Header.Set("Authorization", "Bearer "+session)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	sessionFrom := func(path, password string) string {
		t.Helper()
		rec := post(path, "", map[string]string{"password": password})
		var out struct {
			Token string `json:"access_token"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Token == "" {
			t.Fatalf("测试管理员 %s 返回 HTTP %d", path, rec.Code)
		}
		return out.Token
	}
	const original = "local-admin-form-first"
	const replacement = "local-admin-form-second"
	peer := sessionFrom("setup", original)
	current := sessionFrom("login", original)
	change := func(session, entered string) *httptest.ResponseRecorder {
		return post("change-password", session, map[string]string{"current_password": entered, "new_password": replacement})
	}
	invalid := change(current, original+"-typo")
	if invalid.Code != http.StatusBadRequest || !strings.Contains(invalid.Body.String(), "当前管理员口令不正确") {
		t.Errorf("有效会话中的填写错误应返回 400 并指明当前口令，实际 HTTP %d", invalid.Code)
	}
	for _, session := range []string{peer, current} {
		if ok, err := svc.VerifySession(t.Context(), session); err != nil || !ok {
			t.Fatal("填写错误改变了已有登录会话")
		}
	}
	if corrected := change(current, original); corrected.Code != http.StatusOK {
		t.Fatalf("修正填写后应成功，实际 HTTP %d", corrected.Code)
	}
	if ok, err := svc.VerifySession(t.Context(), current); err != nil || !ok {
		t.Fatal("保存新口令后当前会话应继续有效")
	}
	if expired := change(peer, replacement); expired.Code != http.StatusUnauthorized {
		t.Fatalf("已失效的其余会话应返回 401，实际 HTTP %d", expired.Code)
	}
	sessionFrom("login", replacement)
}
