package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
)

func TestLogoutReportsWriteFailureAndCanBeRetried(t *testing.T) {
	svc := openTestAuthService(t)
	ctx := t.Context()
	token, _, err := svc.SetupAdmin(ctx, "本地退出回归测试用口令")
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	RegisterRoutes(humachi.New(router, huma.DefaultConfig("退出测试", "1")), svc, ReadinessProvider{})
	logout := func() int {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp.Code
	}

	if _, err := svc.store.SQL.ExecContext(ctx, `CREATE TRIGGER reject_logout BEFORE UPDATE OF revoked ON admin_sessions
		BEGIN SELECT RAISE(ABORT, '模拟写入失败'); END`); err != nil {
		t.Fatal(err)
	}
	if status := logout(); status != http.StatusInternalServerError {
		t.Fatalf("注销写入失败时应返回 500，实际返回 %d", status)
	}
	if _, err := svc.store.SQL.ExecContext(ctx, `DROP TRIGGER reject_logout`); err != nil {
		t.Fatal(err)
	}
	if status := logout(); status != http.StatusOK {
		t.Fatalf("恢复后重试注销应返回 200，实际返回 %d", status)
	}
	if valid, err := svc.VerifySession(ctx, token); err != nil || valid {
		t.Fatalf("重试成功后会话应失效，valid=%v err=%v", valid, err)
	}
}
