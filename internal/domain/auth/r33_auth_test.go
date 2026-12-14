package auth

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestR33LoginReservationAndRevocation(t *testing.T) {
	svc := openTestAuthService(t)
	ctx := t.Context()
	_, _, err := svc.SetupAdmin(ctx, "fixture passphrase for setup")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.store.SQL.Exec("CREATE TRIGGER fail_session BEFORE INSERT ON admin_sessions BEGIN SELECT RAISE(FAIL,'write'); END"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := svc.Login(ctx, "fixture passphrase for setup", "source"); err == nil {
		t.Fatal("应写入失败")
	}
	if len(svc.LockoutsSnapshot()) != 0 {
		t.Error("正确密码返库障未归还名额")
	}
	if _, err := svc.store.SQL.Exec("DROP TRIGGER fail_session"); err != nil {
		t.Fatal(err)
	}
	prefix := addRevocationFixture(t, svc, "old", time.Now().Add(time.Hour))
	if _, err := svc.store.SQL.Exec("UPDATE admin_sessions SET created_at='2000-01-01T00:00:00Z' WHERE token_hash LIKE ?", prefix+"%"); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.RevokeSessionByPrefix(ctx, prefix); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := svc.CleanupStaleSessions(ctx); n != 0 || err != nil {
		t.Errorf("刚吊销就删除 %d %v", n, err)
	}
	svc.limitMu.Lock()
	svc.lockedUntil["limited"] = time.Now().Add(-time.Second)
	for range loginMaxFailures {
		svc.failures["limited"] = append(svc.failures["limited"], time.Now().Add(-time.Second))
	}
	svc.limitMu.Unlock()
	if len(svc.LockoutsSnapshot()) != 0 {
		t.Error("旧快照复活已释放桶")
	}
}

func TestR33RevisionAndServerClock(t *testing.T) {
	svc := openTestAuthService(t)
	token, _, err := svc.SetupAdmin(t.Context(), "original fixture passphrase")
	if err != nil {
		t.Fatal(err)
	}
	svc.RecordLoginFailure("other")
	if err := svc.ChangePassword(t.Context(), "original fixture passphrase", "updated fixture passphrase", token); err != nil {
		t.Fatal(err)
	}
	if len(svc.LockoutsSnapshot()) != 1 {
		t.Error("同实例改密不应释放其他来源限流")
	}
	router := chi.NewRouter()
	RegisterRoutes(humachi.New(router, huma.DefaultConfig("会话时钟", "1")), svc, ReadinessProvider{})
	req := httptest.NewRequest(http.MethodGet, "/api/auth/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	before := time.Now().UTC().Truncate(time.Second)
	router.ServeHTTP(rec, req)
	var body struct {
		Time  time.Time `json:"server_time"`
		Total int       `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != 200 || body.Total != 1 || body.Time.Before(before) || body.Time.After(time.Now()) {
		t.Errorf("服务端会话时钟或会话数错误 %d %v %v", rec.Code, body, err)
	}
}

type panicConnector struct{}

func (panicConnector) Connect(context.Context) (driver.Conn, error) { panic("注入写连接故障") }
func (panicConnector) Driver() driver.Driver                        { return nil }
func TestR35ChangePasswordPanic(t *testing.T) {
	svc := openTestAuthService(t)
	token, _, err := svc.SetupAdmin(t.Context(), "original fixture passphrase")
	if err != nil {
		t.Fatal(err)
	}
	original := svc.store.SQL
	svc.store.SQL = sql.OpenDB(panicConnector{})
	func() {
		defer func() {
			if recover() == nil {
				t.Error("未触发异常")
			}
		}()
		_ = svc.ChangePassword(t.Context(), "original fixture passphrase", "updated fixture passphrase", token)
	}()
	broken := svc.store.SQL
	svc.store.SQL = original
	broken.Close()
	if !svc.revisionMu.TryLock() {
		t.Fatal("异常后修订锁仍被占用")
	}
	svc.revisionMu.Unlock()
}
func TestR35ExactLoginBoundary(t *testing.T) {
	now := time.Now()
	got := pruneFailureSlice([]time.Time{now.Add(-loginWindowDuration), now.Add(-loginWindowDuration + time.Nanosecond)}, now)
	if len(got) != 1 {
		t.Fatalf("精确到期后失败桶残留 %d 条", len(got))
	}
}
