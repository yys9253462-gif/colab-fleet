package auth

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func openTestAuthService(t *testing.T) *Service {
	t.Helper()
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "test_auth.db"), "")
	if err != nil {
		t.Fatalf("初始化测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return NewService(store, 24)
}

func TestPasswordsKeepWhitespaceEnteredAtSetupAndChange(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	first, next := "  initial passphrase  ", "  replacement passphrase  "
	token, _, err := svc.SetupAdmin(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = svc.Login(ctx, first, "setup"); err != nil {
		t.Fatalf("login with the original setup input: %v", err)
	}
	if err = svc.ChangePassword(ctx, first, next, token); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = svc.Login(ctx, next, "changed"); err != nil {
		t.Fatalf("login with the original changed input: %v", err)
	}
	if _, _, _, err = svc.Login(ctx, "replacement passphrase", "changed"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("altered password must be rejected, got %v", err)
	}
}

func TestAuthLifecycleRateLimitAndStreamTickets(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)

	// 初始状态未初始化
	st, err := svc.Status(ctx, "")
	if err != nil || st.Initialized || st.Authenticated {
		t.Fatalf("冷启动状态异常: %+v err=%v", st, err)
	}

	// 首次设置强口令成功，重复设置必须报错
	tok1, _, err := svc.SetupAdmin(ctx, "StrongPass-Fake-001")
	if err != nil || tok1 == "" {
		t.Fatalf("首次初始化管理员失败: %v", err)
	}
	if _, _, err := svc.SetupAdmin(ctx, "StrongPass-Fake-002"); !errors.Is(err, ErrAlreadyInitialized) {
		t.Fatalf("重复初始化未返回 ErrAlreadyInitialized: %v", err)
	}

	// 令牌校验与登录第二设备
	if ok, _ := svc.VerifySession(ctx, tok1); !ok {
		t.Fatal("刚签发会话校验失败")
	}
	tok2, _, _, err := svc.Login(ctx, "StrongPass-Fake-001", "203.0.113.10")
	if err != nil || tok2 == "" {
		t.Fatalf("正确口令二次登录失败: %v", err)
	}

	// 一次性流票据只能消费一次，且不可跨用途
	ticket, _, _, err := svc.IssueStreamTicket("racer_sse", tok2)
	if err != nil {
		t.Fatalf("签发流票据失败: %v", err)
	}
	if svc.ConsumeStreamTicket(ctx, ticket, "workbench_ws") {
		t.Fatal("跨用途流票据不应放行")
	}
	// 上次校验已原子销毁（防探测重放），再签一张验正常单次消费
	ticket2, _, _, _ := svc.IssueStreamTicket("racer_sse", tok2)
	if !svc.ConsumeStreamTicket(ctx, ticket2, "racer_sse") {
		t.Fatal("合法流票据首次消费失败")
	}
	if svc.ConsumeStreamTicket(ctx, ticket2, "racer_sse") {
		t.Fatal("已消费流票据被重放通过")
	}

	// 改密后保留当前会话 tok2，旧会话 tok1 必须失效
	if err := svc.ChangePassword(ctx, "StrongPass-Fake-001", "NewStrongPass-Fake-002", tok2); err != nil {
		t.Fatalf("修改口令失败: %v", err)
	}
	if ok, _ := svc.VerifySession(ctx, tok1); ok {
		t.Fatal("改密后旧会话未被吊销")
	}
	if ok, _ := svc.VerifySession(ctx, tok2); !ok {
		t.Fatal("改密后当前会话被误吊销")
	}

	// 防爆破滑动窗口测试：10 次错误口令必须触发锁定
	attacker := "198.51.100.77"
	for i := 0; i < 9; i++ {
		_, _, _, lErr := svc.Login(ctx, "Wrong-Pass", attacker)
		if !errors.Is(lErr, ErrInvalidCredentials) {
			t.Fatalf("第 %d 次错误登录预期 ErrInvalidCredentials，实际 %v", i+1, lErr)
		}
	}
	_, _, retrySec, lockErr := svc.Login(ctx, "Wrong-Pass", attacker)
	if !errors.Is(lockErr, ErrRateLimited) || retrySec <= 0 {
		t.Fatalf("第 10 次错误登录未触发防爆破锁定: err=%v retry=%d", lockErr, retrySec)
	}

	// 脱敏校验：绝不暴露完整末尾地址
	snap := svc.LockoutsSnapshot()
	if len(snap) != 1 || snap[0].MaskedSource != "198.51.100.*" || !snap[0].IsLocked {
		t.Fatalf("防爆破脱敏快照异常: %+v", snap)
	}
}
