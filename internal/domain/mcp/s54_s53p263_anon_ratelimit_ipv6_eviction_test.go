package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54S53P263MCPAnonRateLimitIPv6SubnetAndBanProtection 验证 S53-P2-63：
// 1. POST /mcp 前置匿名防爆破限流与未认证审计限流对 IPv6 统一按 /64 子网归并，阻断同 /64 轮换接口后缀绕过；
// 2. 1024 桶满表淘汰时绝不驱逐活跃封禁中的攻击源，全表均处于封禁期时对新匿名源返回短时 429 保护退避。
func TestS54S53P263MCPAnonRateLimitIPv6SubnetAndBanProtection(t *testing.T) {
	t.Run("同IPv6_/64轮换后缀命中同一桶且不同/64互不干扰", func(t *testing.T) {
		var verifyCalls atomic.Int32
		svc := NewService(
			nil,
			WithOriginSettings(core.Settings{
				TrustProxyHeaders: true,
				TrustedProxies:    []string{"127.0.0.1", "::1"},
			}),
			WithAnonAuthRateLimit(2),
			WithScopedKeyVerifier(func(context.Context, string) (string, bool, int, error) {
				verifyCalls.Add(1)
				return "", false, http.StatusUnauthorized, errors.New("无效密钥")
			}),
		)
		r := chi.NewRouter()
		MountMCP(r, svc)

		sendFrom := func(xff string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			req.RemoteAddr = "127.0.0.1:45678"
			req.Header.Set("X-Forwarded-For", xff)
			req.Header.Set("Authorization", "Bearer sk-nexus-FAKE-INVALID-0001")
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			return rec
		}

		// 同一 /64 下轮换 4 个不同后缀：前 2 次返 401，第 3、4 次必须在查库前返 429。
		for i, ip := range []string{
			"2001:db8:abcd:1::1",
			"2001:db8:abcd:1::2",
			"2001:db8:abcd:1::dead",
			"2001:db8:abcd:1::beef",
		} {
			rec := sendFrom(ip)
			want := http.StatusUnauthorized
			if i >= 2 {
				want = http.StatusTooManyRequests
			}
			if rec.Code != want {
				t.Fatalf("同 /64 第 %d 次请求（%s）期望 HTTP %d，实际 %d body=%s", i+1, ip, want, rec.Code, rec.Body.String())
			}
			if want == http.StatusTooManyRequests && rec.Header().Get("Retry-After") == "" {
				t.Fatalf("429 响应缺少 Retry-After 头（%s）", ip)
			}
		}
		if got := verifyCalls.Load(); got != 2 {
			t.Fatalf("同 /64 轮换后缀应在第 2 次失败后被前置拦截，verifier 仅应调用 2 次，实际 %d 次", got)
		}

		// 另一独立 /64 子网不受前一个 /64 封禁影响，应正常进入鉴权。
		if recOther := sendFrom("2001:db8:abcd:2::1"); recOther.Code != http.StatusUnauthorized {
			t.Fatalf("不同 /64 子网应独立计数，期望 401，实际 %d", recOther.Code)
		}

		// IPv4 与 IPv4-mapped IPv6 归并到同一桶。
		if recV4 := sendFrom("203.0.113.10"); recV4.Code != http.StatusUnauthorized {
			t.Fatalf("IPv4 首次期望 401，实际 %d", recV4.Code)
		}
		if recMapped := sendFrom("::ffff:203.0.113.10"); recMapped.Code != http.StatusUnauthorized {
			t.Fatalf("IPv4-mapped 第 2 次期望 401，实际 %d", recMapped.Code)
		}
		if recV4Third := sendFrom("203.0.113.10"); recV4Third.Code != http.StatusTooManyRequests {
			t.Fatalf("IPv4 与 IPv4-mapped 合并满额后第 3 次应返 429，实际 %d", recV4Third.Code)
		}
	})

	t.Run("满表淘汰绝不驱逐最早封禁的攻击源且全封禁表返短时429", func(t *testing.T) {
		now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		lim := newAnonAuthRateLimiter(2)
		lim.nowFn = func() time.Time { return now }

		// 1. 先让最早的攻击源 198.51.100.1 触发封禁（windowStart 最早）。
		attacker := "198.51.100.1"
		for range 2 {
			ok, _, rel := lim.acquire(attacker)
			if !ok {
				t.Fatal("攻击源前 2 次应放行")
			}
			rel(true)
		}
		if ok, _ := lim.allow(attacker); ok {
			t.Fatal("攻击源达到上限后必须处于封禁状态")
		}

		// 2. 时间微进 1 秒后，用 1023 个仅失败 1 次的未封禁 IP 填满 1024 桶。
		now = now.Add(time.Second)
		for i := 1; i < maxUnauthAuditTrackedIPs; i++ {
			ip := fmt.Sprintf("10.0.%d.%d", i/250, (i%250)+1)
			ok, _, rel := lim.acquire(ip)
			if !ok {
				t.Fatalf("填充第 %d 个未封禁桶意外被拒", i)
			}
			rel(true)
		}
		if len(lim.perIP) != maxUnauthAuditTrackedIPs {
			t.Fatalf("期望限流表恰好满 1024 桶，实际 %d", len(lim.perIP))
		}

		// 3. 新来第 1025 个匿名源：应淘汰未封禁桶，绝不能淘汰 windowStart 最早但仍在封禁期的 attacker！
		now = now.Add(time.Second)
		okNew, _, relNew := lim.acquire("198.51.100.250")
		if !okNew {
			t.Fatal("表内仍有未封禁空闲桶时应淘汰未封禁桶放行新源")
		}
		relNew(true)
		if okAttacker, _ := lim.allow(attacker); okAttacker {
			t.Fatalf("满表淘汰把仍在封禁期内的最早攻击源 %s 错误驱逐解封了！", attacker)
		}
		if okAcq, _, _ := lim.acquire(attacker); okAcq {
			t.Fatalf("满表淘汰后攻击源 %s 仍应被 acquire 拦截返 429", attacker)
		}

		// 4. 全表 1024 个桶全部打满进入活跃封禁期后，新来第 1025 个匿名源必须收到短时 429 保护退避且不驱逐任何已封禁桶。
		fullLim := newAnonAuthRateLimiter(2)
		t0 := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
		cur := t0
		fullLim.nowFn = func() time.Time { return cur }
		for i := 0; i < maxUnauthAuditTrackedIPs; i++ {
			ip := fmt.Sprintf("172.16.%d.%d", i/250, (i%250)+1)
			for range 2 {
				ok, _, rel := fullLim.acquire(ip)
				if !ok {
					t.Fatalf("构建全封禁表第 %d 桶失败", i)
				}
				rel(true)
			}
		}
		cur = t0.Add(10 * time.Second)
		okOverflow, retrySec, _ := fullLim.acquire("203.0.113.99")
		if okOverflow || retrySec < 1 {
			t.Fatalf("全表 1024 桶均为活跃封禁源时应对新源返回短时 429 退避，实际 ok=%v retrySec=%d", okOverflow, retrySec)
		}
		if okFirst, _ := fullLim.allow("172.16.0.1"); okFirst {
			t.Fatal("全封禁表满时首个已封禁攻击源被意外驱逐解封")
		}

		// 窗口过期后自动回收并恢复。
		cur = t0.Add(unauthAuditWindow + time.Second)
		okAfterExp, _, relAfter := fullLim.acquire("203.0.113.99")
		if !okAfterExp {
			t.Fatal("封禁窗口过期后限流表应自动清理过期桶并放行新请求")
		}
		relAfter(false)
	})

	t.Run("未认证审计限流同样归并IPv6_/64网段", func(t *testing.T) {
		auditLim := newUnauthAuditLimiter()
		allowedCount := 0
		for i := 1; i <= 10; i++ {
			if auditLim.allow(fmt.Sprintf("2001:db8:9999:1::%x", i)) {
				allowedCount++
			}
		}
		if allowedCount != maxUnauthAuditPerIPPerWindow {
			t.Fatalf("同 IPv6 /64 轮换 10 个后缀触发未认证审计，应受单来源上限 %d 约束，实际放行 %d 次",
				maxUnauthAuditPerIPPerWindow, allowedCount)
		}
	})
}
