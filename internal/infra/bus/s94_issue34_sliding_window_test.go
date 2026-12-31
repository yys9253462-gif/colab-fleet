// 本文件为议题 #34 的 Redis 共享滑动窗口限流回归测试：
// 验证 AllowSlidingWindow 在严格 Redis 5/6 复制模式、服务端时钟推进、时钟回拨保护、
// 配额动态下调 Retry-After 精确计算、并发原子性与无效输入校验下的行为一致性。
package bus

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestS94Issue34RedisSlidingWindowContractAndClockSafety(t *testing.T) {
	ctx := context.Background()

	t.Run("严格滑动60秒语义与精确RetryAfter（支持配额下调）", func(t *testing.T) {
		srv := startMiniRedis(t)
		srv.strictRedis6Replication = true

		var mu sync.Mutex
		const baseMs int64 = 1_700_000_000_000
		serverNow := time.UnixMilli(baseMs)
		setMs := func(ms int64) {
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

		// t=+10s、t=+50s 各放行 1 次（limit=2）
		setMs(baseMs + 10_000)
		ok, wait, err := rb.AllowSlidingWindow(ctx, "gwkey:slide-1", 2, time.Minute)
		if err != nil || !ok || wait != 0 {
			t.Fatalf("第 1 次应放行: ok=%v wait=%v err=%v", ok, wait, err)
		}
		setMs(baseMs + 50_000)
		ok, wait, err = rb.AllowSlidingWindow(ctx, "gwkey:slide-1", 2, time.Minute)
		if err != nil || !ok || wait != 0 {
			t.Fatalf("第 2 次应放行: ok=%v wait=%v err=%v", ok, wait, err)
		}

		// t=+61s（跨过固定分钟边界，但 t=+10s 与 t=+50s 仍在最近 60s 内）：
		// 严格滑动窗口必须拒绝，且 Retry-After 应精确对应最早过期样本 (base+10s+60s)-(base+61s) = 9s。
		setMs(baseMs + 61_000)
		ok, wait, err = rb.AllowSlidingWindow(ctx, "gwkey:slide-1", 2, time.Minute)
		if err != nil || ok {
			t.Fatalf("跨固定桶但仍在 60s 滚动窗内必须拒绝: ok=%v wait=%v err=%v", ok, wait, err)
		}
		if wait != 9*time.Second {
			t.Fatalf("精确 Retry-After 期望 9s，实际 %v", wait)
		}

		// 被拒绝请求不得消耗窗口配额：推进至 t=+70s+1ms（最早样本刚好滑出），必须立即放行 1 次。
		setMs(baseMs + 70_001)
		ok, wait, err = rb.AllowSlidingWindow(ctx, "gwkey:slide-1", 2, time.Minute)
		if err != nil || !ok || wait != 0 {
			t.Fatalf("最早样本滑出后必须放行: ok=%v wait=%v err=%v", ok, wait, err)
		}

		// 此时窗口内有效样本为 t=+50s 与 t=+70.001s；若配额动态下调为 1，于 t=+75s 请求应被拒，
		// 需等待较新样本 (base+70.001s+60s) - (base+75s) = 55.001s，确保仅剩 0 个样本才放行。
		setMs(baseMs + 75_000)
		ok, wait, err = rb.AllowSlidingWindow(ctx, "gwkey:slide-1", 1, time.Minute)
		if err != nil || ok {
			t.Fatalf("配额动态下调为 1 后必须拒绝: ok=%v wait=%v err=%v", ok, wait, err)
		}
		if want := 55_001 * time.Millisecond; wait != want {
			t.Fatalf("配额下调后等待时长期望 %v，实际 %v", want, wait)
		}
	})

	t.Run("服务端时钟回拨不释放已消耗配额且并发原子准入不超发", func(t *testing.T) {
		srv := startMiniRedis(t)
		srv.strictRedis6Replication = true

		var mu sync.Mutex
		const baseMs int64 = 1_700_001_000_000
		serverNow := time.UnixMilli(baseMs + 30_000)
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

		const limit = 5
		const workers = 20
		var allowedCount atomic.Int32
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				ok, _, callErr := rb.AllowSlidingWindow(ctx, "gwkey:concurrent", limit, time.Minute)
				if callErr != nil {
					t.Errorf("并发滑动限流返回错误: %v", callErr)
					return
				}
				if ok {
					allowedCount.Add(1)
				}
			}()
		}
		wg.Wait()
		if allowedCount.Load() != limit {
			t.Fatalf("并发 20 路竞争 limit=%d 时精确放行数应为 %d，实际 %d", limit, limit, allowedCount.Load())
		}

		// 模拟服务端时钟回拨 10 秒：已消耗的 5 次配额绝不得清空或额外放行。
		mu.Lock()
		serverNow = time.UnixMilli(baseMs + 20_000)
		mu.Unlock()
		ok, wait, err := rb.AllowSlidingWindow(ctx, "gwkey:concurrent", limit, time.Minute)
		if err != nil || ok || wait <= 0 {
			t.Fatalf("时钟回拨期间严禁额外放行: ok=%v wait=%v err=%v", ok, wait, err)
		}

		// 非法参数必须被拒绝且不落脏键。
		if _, _, err := rb.AllowSlidingWindow(ctx, "", 5, time.Minute); err == nil {
			t.Fatal("空键名必须拒绝")
		}
		if _, _, err := rb.AllowSlidingWindow(ctx, "k", 0, time.Minute); err == nil {
			t.Fatal("非正限额必须拒绝")
		}
		if _, _, err := rb.AllowSlidingWindow(ctx, "k", 5, 500*time.Microsecond); err == nil {
			t.Fatal("亚毫秒窗口必须拒绝")
		}
	})
}
