package auth

import (
	"os"
	"strings"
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
	for file, expect := range map[string]string{"service.go": "revisionMu.Lock()", "login_limits.go": "revisionMu.Lock()", "handler.go": "server_time"} {
		b, err := os.ReadFile(file)
		if err != nil || !strings.Contains(string(b), expect) {
			t.Errorf("%s 缺少 %s", file, expect)
		}
	}
}
