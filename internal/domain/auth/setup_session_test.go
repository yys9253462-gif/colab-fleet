package auth

import (
	"errors"
	"testing"
)

func TestSetupAdminRollsBackWhenFirstSessionCannotBeSaved(t *testing.T) {
	svc := openTestAuthService(t)
	ctx := t.Context()
	if _, err := svc.store.SQL.ExecContext(ctx, `CREATE TRIGGER fail_first_session BEFORE INSERT ON admin_sessions
		BEGIN SELECT RAISE(ABORT, '模拟首个会话写入失败'); END`); err != nil {
		t.Fatal(err)
	}
	token, expires, err := svc.SetupAdmin(ctx, t.Name())
	if err == nil || token != "" || expires != "" {
		t.Fatal("首个会话保存失败时应该返回错误且不发放会话")
	}
	var admins, sessions int
	if err := svc.store.Reader().QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM admin_auth), (SELECT COUNT(*) FROM admin_sessions)`).Scan(&admins, &sessions); err != nil {
		t.Fatal(err)
	}
	if admins != 0 || sessions != 0 {
		t.Fatalf("失败的首装留下了 %d 条管理员记录、%d 条会话记录", admins, sessions)
	}
	if _, err := svc.store.SQL.ExecContext(ctx, "DROP TRIGGER fail_first_session"); err != nil {
		t.Fatal(err)
	}
	token, _, err = svc.SetupAdmin(ctx, t.Name())
	if err != nil {
		t.Fatalf("故障排除后不能重新完成首装：%v", err)
	}
	status, err := svc.Status(ctx, token)
	if err != nil || !status.Initialized || !status.Authenticated || status.SessionCount != 1 {
		t.Fatalf("重试后应仅有已认证的首装会话：%+v，%v", status, err)
	}
	if _, _, _, err := svc.Login(ctx, t.Name(), "local"); err != nil {
		t.Fatalf("重试成功后不能正常登录：%v", err)
	}
}

func TestConcurrentSetupAdminIssuesOneSession(t *testing.T) {
	svc := openTestAuthService(t)
	ctx := t.Context()
	type result struct {
		token string
		err   error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for range 2 {
		go func() {
			<-start
			token, _, err := svc.SetupAdmin(ctx, t.Name())
			results <- result{token, err}
		}()
	}
	close(start)
	var winner string
	var rejected int
	for range 2 {
		r := <-results
		switch {
		case r.err == nil && r.token != "":
			winner = r.token
		case errors.Is(r.err, ErrAlreadyInitialized) && r.token == "":
			rejected++
		default:
			t.Fatalf("首装并发结果异常：%v", r.err)
		}
	}
	sessions, err := svc.ListSessions(ctx, winner)
	if rejected != 1 || err != nil || len(sessions) != 1 || !sessions[0].IsCurrent {
		t.Fatalf("应只有一个成功的首装会话，冲突数 %d、会话数 %d、错误 %v", rejected, len(sessions), err)
	}
}
