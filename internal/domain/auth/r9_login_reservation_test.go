// 本文件验证登录防爆破在并发下仍严格限额，以及 IPv6 来源按 /64 归并计数。
package auth

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

func TestR9ConcurrentWrongPasswordsCannotBypassLimit(t *testing.T) {
	ctx := context.Background()
	svc := openTestAuthService(t)
	if _, _, err := svc.SetupAdmin(ctx, "FAKE-R9-ADMIN-PASS-TEST-ONLY"); err != nil {
		t.Fatal(err)
	}
	var verified atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 60; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _, err := svc.Login(ctx, "wrong-password-r9", "203.0.113.9")
			if errors.Is(err, ErrInvalidCredentials) {
				verified.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := verified.Load(); got > int64(loginMaxFailures) {
		t.Fatalf("并发请求穿透限流：进入口令校验 %d 次，上限 %d", got, loginMaxFailures)
	}
	if retry := svc.CheckRateLimit("203.0.113.9"); retry <= 0 {
		t.Fatal("达到失败上限后来源应处于锁定状态")
	}
}

func TestR9IPv6SourcesShareSlash64Bucket(t *testing.T) {
	a := normalizeLimitKey("2001:db8:1:2::1")
	b := normalizeLimitKey("2001:db8:1:2:ffff:ffff:ffff:fffe")
	c := normalizeLimitKey("2001:db8:1:3::1")
	if a != b || a == c {
		t.Fatalf("IPv6 /64 归并异常: a=%s b=%s c=%s", a, b, c)
	}
	if got := normalizeLimitKey("198.51.100.7"); got != "198.51.100.7" {
		t.Fatalf("IPv4 不应改写: %s", got)
	}
	if got := normalizeLimitKey("::ffff:198.51.100.7"); got != "198.51.100.7" {
		t.Fatalf("IPv4 映射地址应还原: %s", got)
	}
	if MaskClientSource(a) == "未知来源" {
		t.Fatal("归并后的来源仍应可脱敏展示")
	}
}

func TestR9NotInitializedDoesNotConsumeAttempts(t *testing.T) {
	svc := openTestAuthService(t)
	for i := 0; i < loginMaxFailures+2; i++ {
		if _, _, _, err := svc.Login(context.Background(), "x", "198.51.100.8"); !errors.Is(err, ErrNotInitialized) {
			t.Fatalf("未初始化时应返回 ErrNotInitialized，实际 %v", err)
		}
	}
	if retry := svc.CheckRateLimit("198.51.100.8"); retry != 0 {
		t.Fatal("未进入口令校验的请求不应计入失败次数")
	}
}
