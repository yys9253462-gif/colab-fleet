package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func addRevocationFixture(t *testing.T, svc *Service, device string, expires time.Time) string {
	t.Helper()
	hash := core.HashToken(device)
	_, err := svc.store.SQL.Exec(
		`INSERT INTO admin_sessions (token_hash, created_at, expires_at, revoked) VALUES (?, ?, ?, 0)`,
		hash, expires.Add(-24*time.Hour).UTC().Format(time.RFC3339), expires.UTC().Format(time.RFC3339),
	)
	if err != nil {
		t.Fatalf("写入测试设备会话失败: %v", err)
	}
	return hash[:12]
}

func TestRevokeSessionByPrefixSkipsExpired(t *testing.T) {
	svc := openTestAuthService(t)
	prefix := addRevocationFixture(t, svc, "过期设备", time.Now().Add(-time.Minute))
	count, err := svc.RevokeSessionByPrefix(context.Background(), prefix)
	if err != nil || count != 0 {
		t.Fatalf("已过期设备应匹配 0 条，实际 %d，错误 %v", count, err)
	}
}

func TestRevokeOtherSessionsCountsOnlyActive(t *testing.T) {
	svc := openTestAuthService(t)
	now := time.Now()
	addRevocationFixture(t, svc, "本机", now.Add(time.Hour))
	addRevocationFixture(t, svc, "另一台设备", now.Add(time.Hour))
	addRevocationFixture(t, svc, "过期设备", now.Add(-time.Minute))
	ctx := context.Background()
	count, err := svc.RevokeOtherSessions(ctx, "本机")
	if err != nil || count != 1 {
		t.Fatalf("应撤销 1 个其他活跃会话，实际 %d，错误 %v", count, err)
	}
	items, err := svc.ListSessions(ctx, "本机")
	if err != nil || len(items) != 1 || !items[0].IsCurrent {
		t.Fatalf("批量撤销后应仅剩当前会话，数量 %d，错误 %v", len(items), err)
	}
}

func TestRevokeSessionReportsStorageFailure(t *testing.T) {
	svc := openTestAuthService(t)
	expires := time.Now().Add(time.Hour)
	addRevocationFixture(t, svc, "本机", expires)
	prefix := addRevocationFixture(t, svc, "另一台设备", expires)
	_, err := svc.store.SQL.Exec(`CREATE TRIGGER fail_test_revocation BEFORE UPDATE OF revoked ON admin_sessions
		BEGIN SELECT RAISE(ABORT, 'fixture_storage_failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	RegisterRoutes(humachi.New(router, huma.DefaultConfig("会话撤销测试", "1")), svc, ReadinessProvider{})
	request := httptest.NewRequest(http.MethodDelete, "/api/auth/sessions/"+prefix, nil)
	request.Header.Set("Authorization", "Bearer 本机")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("撤销写库失败应返回 500，实际 %d", response.Code)
	}
	if strings.Contains(response.Body.String(), "fixture_storage_failure") {
		t.Fatal("撤销错误回执包含数据库内部详情")
	}
	valid, err := svc.VerifySession(context.Background(), "另一台设备")
	if err != nil || !valid {
		t.Fatalf("撤销失败后原设备应仍有效，错误 %v", err)
	}
}
