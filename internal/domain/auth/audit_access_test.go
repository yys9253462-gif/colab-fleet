package auth

import (
	"errors"
	"strings"
	"testing"
)

func TestAuditAuthenticationEvents(t *testing.T) {
	s := openTestAuthService(t)
	ctx := WithClientSource(t.Context(), "192.0.2.5")
	old, next := "passphrase-test-one", "passphrase-test-two"
	_, _, err := s.SetupAdmin(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.store.SQL.Exec("UPDATE admin_auth SET using_default_password=1"); err != nil {
		t.Fatal(err)
	}
	st, err := s.Status(ctx, "")
	if err != nil || st.UsingDefaultPassword {
		t.Error("匿名状态不应透露口令类型")
	}
	token, _, _, err := s.Login(ctx, old, "192.0.2.5")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ChangePassword(ctx, old, next, token); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = s.store.Reader().QueryRow("SELECT COUNT(DISTINCT action) FROM audit_logs WHERE action IN ('auth.setup','auth.login','auth.password_changed')").Scan(&count); err != nil || count != 3 {
		t.Errorf("成功审计条目 %d，预期 3", count)
	}
	for range loginMaxFailures {
		s.RecordLoginFailure("192.0.2.5")
	}
	if err = s.ChangePassword(ctx, next, old, token); !errors.Is(err, ErrRateLimited) {
		t.Error("已限制的来源不应继续尝试改密")
	}
	if err = s.ChangePassword(t.Context(), strings.Repeat("a", 129), next, token); !errors.Is(err, ErrPasswordTooLong) {
		t.Errorf("未以超长口令错误拒绝过长输入，实际 %v", err)
	}
}
