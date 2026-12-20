// 本文件验证 RedisBus 限流窗口严格遵循服务端时钟而非副本本地时钟，且全部锁与限流接口拒绝亚毫秒租期与窗口。
package bus

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestAuditRedisTime(t *testing.T) {
	ctx := context.Background()

	t.Run("限流窗口严格跟随 Redis 服务端时钟而非本机时钟", func(t *testing.T) {
		srv := startMiniRedis(t)
		srv.strictRedis6Replication = true

		// 故意将服务端时钟设定在远偏离本机 time.Now() 的历史窗口（2001-09-09T01:47:20Z，1_000_000_020_000 为整分起点），验证完全不依赖副本本地时间。
		var mu sync.Mutex
		const windowStartMs int64 = 1_000_000_020_000       // 恰好整除 60_000
		serverNow := time.UnixMilli(windowStartMs + 20_000) // 距离下一个 60 秒窗口还剩 40 秒
		setServerMs := func(ms int64) {
			mu.Lock()
			serverNow = time.UnixMilli(ms)
			mu.Unlock()
		}
		srv.nowFn = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return serverNow
		}

		rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
		if err != nil {
			t.Fatalf("创建 RedisBus 失败: %v", err)
		}
		rb := rawBus.(*RedisBus)
		defer rb.Close()

		cnt1, rem1, err := rb.IncrWindow(ctx, "clock:server-time", time.Minute)
		if err != nil {
			t.Fatalf("首次限流计数失败: %v", err)
		}
		if cnt1 != 1 || rem1 != 40*time.Second {
			t.Fatalf("未跟随服务端时钟分桶：cnt=%d rem=%v want=(1, 40s)", cnt1, rem1)
		}

		// 服务端推进 25 秒（仍处于同一 60 秒窗口，剩余 15 秒）：计数应累加为 2 且剩余时间反映服务端时钟。
		setServerMs(windowStartMs + 45_000)
		cnt2, rem2, err := rb.IncrWindow(ctx, "clock:server-time", time.Minute)
		if err != nil {
			t.Fatalf("同窗口二次计数失败: %v", err)
		}
		if cnt2 != 2 || rem2 != 15*time.Second {
			t.Fatalf("同窗口推进后应返回服务端剩余时长 15s：cnt=%d rem=%v", cnt2, rem2)
		}

		// 服务端跨入下一个 60 秒窗口起点：即使本机时钟未变，计数也必须立即切桶归 1。
		setServerMs(windowStartMs + 60_000)
		cnt3, rem3, err := rb.IncrWindow(ctx, "clock:server-time", time.Minute)
		if err != nil {
			t.Fatalf("跨窗口计数失败: %v", err)
		}
		if cnt3 != 1 || rem3 != time.Minute {
			t.Fatalf("服务端时钟跨窗后必须切桶归 1：cnt=%d rem=%v want=(1, 60s)", cnt3, rem3)
		}
	})

	t.Run("全部锁与限流接口拒绝亚毫秒租期与窗口且绝不写入后端键", func(t *testing.T) {
		srv := startMiniRedis(t)
		rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
		if err != nil {
			t.Fatalf("创建 RedisBus 失败: %v", err)
		}
		rb := rawBus.(*RedisBus)
		defer rb.Close()

		badDurations := []time.Duration{
			500 * time.Microsecond,
			1 * time.Nanosecond,
			0,
			-10 * time.Millisecond,
		}
		for _, d := range badDurations {
			if rel, ok, err := rb.TryLock(ctx, "subms:lock", d); err == nil || ok {
				rel()
				t.Fatalf("TryLock 传入非法/亚毫秒租期 %v 必须报错拒绝，实际 ok=%v err=%v", d, ok, err)
			}
			if lease, ok, err := rb.TryLockLease(ctx, "subms:lease", d, time.Second); err == nil || ok || lease != nil {
				if lease != nil {
					lease.Release()
				}
				t.Fatalf("TryLockLease 传入非法/亚毫秒租期 %v 必须报错拒绝，实际 ok=%v err=%v", d, ok, err)
			}
			if rel, ok, err := rb.TryLockRenewing(ctx, "subms:renew", d, time.Second); err == nil || ok {
				rel()
				t.Fatalf("TryLockRenewing 传入非法/亚毫秒租期 %v 必须报错拒绝，实际 ok=%v err=%v", d, ok, err)
			}
			if cnt, rem, err := rb.IncrWindow(ctx, "subms:rate", d); err == nil {
				t.Fatalf("IncrWindow 传入非法/亚毫秒窗口 %v 必须报错拒绝，实际 cnt=%d rem=%v", d, cnt, rem)
			}
		}

		// 验证被拒请求绝未向 Redis 写入任何截断为 0 永不过期的锁键或计数哈希键。
		srv.mu.Lock()
		kvCount := len(srv.kv)
		hashCount := len(srv.hashes)
		srv.mu.Unlock()
		if kvCount != 0 || hashCount != 0 {
			t.Fatalf("亚毫秒被拒请求不应在 Redis 留下任何键：kv=%d hashes=%d", kvCount, hashCount)
		}
	})
}
