// 本文件验证第 3 轮双事件总线并发防崩与零协程泄漏，以及 RedisBus.waitReconnect 全部路径覆盖。
package bus

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestR3MemoryBusSubscribeCancelZeroGoroutineLeak(t *testing.T) {
	b := NewMemoryBus()
	t.Cleanup(func() { _ = b.Close() })

	// 预热调度器并记录基线协程数。
	runtime.GC()
	time.Sleep(15 * time.Millisecond)
	baseG := runtime.NumGoroutine()

	const rounds = 160
	// 使用永不取消的 Background 上下文与可取消上下文双线订阅并主动 cancel。
	parentCtx, parentCancel := context.WithCancel(context.Background())
	defer parentCancel()

	for i := 0; i < rounds; i++ {
		var subCtx context.Context
		if i%2 == 0 {
			subCtx = context.Background()
		} else {
			subCtx = parentCtx
		}
		ch, cancel := b.Subscribe(subCtx, "racer.events")
		cancel()
		if _, ok := <-ch; ok {
			t.Fatalf("第 %d 轮主动 cancel 后订阅通道未关闭", i)
		}
	}

	runtime.GC()
	time.Sleep(25 * time.Millisecond)
	afterG := runtime.NumGoroutine()
	leaked := afterG - baseG
	// 若退化回匿名 goroutine 阻塞在 <-ctx.Done()，此处会稳定泄漏约 160 个协程。
	if leaked > 20 {
		t.Fatalf("MemoryBus.Subscribe 主动取消存在严重协程泄漏: base=%d after=%d leaked=%d", baseG, afterG, leaked)
	}

	// 验证 ctx 取消时同样能自动解绑关闭通道。
	c2, cancelC2 := context.WithCancel(context.Background())
	ch2, _ := b.Subscribe(c2, "racer.auto")
	cancelC2()
	select {
	case _, ok := <-ch2:
		if ok {
			t.Fatal("ctx 取消后订阅通道应当自动关闭")
		}
	case <-time.After(time.Second):
		t.Fatal("ctx 取消后订阅通道超时未关闭")
	}
}

func TestR3RedisBusConcurrentSubscribeCloseNoPanicAndWaitReconnect(t *testing.T) {
	// 1. 覆盖 waitReconnect 全部三条分支：timer 到期、ctx 取消、closeCh 关闭。
	rb1 := &RedisBus{closeCh: make(chan struct{})}
	if !rb1.waitReconnect(context.Background(), 10*time.Millisecond) {
		t.Fatal("waitReconnect 正常超时应返回 true")
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if rb1.waitReconnect(cancelCtx, time.Second) {
		t.Fatal("waitReconnect 遇 ctx 取消应立即返回 false")
	}

	close(rb1.closeCh)
	if rb1.waitReconnect(context.Background(), time.Second) {
		t.Fatal("waitReconnect 遇总线 closeCh 关闭应立即返回 false")
	}

	// 2. 高并发模拟停机瞬间大量并发 Subscribe 与 Close 竞争，严格验证零 WaitGroup 复用 panic。
	for round := 0; round < 30; round++ {
		rb := &RedisBus{
			prefix:        "test_r3",
			closeCh:       make(chan struct{}),
			reconnectBase: 5 * time.Millisecond,
			reconnectMax:  20 * time.Millisecond,
		}
		var subWG sync.WaitGroup
		start := make(chan struct{})
		for g := 0; g < 16; g++ {
			subWG.Add(1)
			go func() {
				defer subWG.Done()
				<-start
				ctx, c := context.WithCancel(context.Background())
				defer c()
				// 传入已取消 ctx 让 runSubscribeLoop 在进入首轮即安全返回（不依赖真实 Redis 连接）。
				c()
				ch, subCancel := rb.Subscribe(ctx, "racer.race")
				subCancel()
				for range ch {
				}
			}()
		}
		subWG.Add(1)
		go func() {
			defer subWG.Done()
			<-start
			_ = rb.Close()
		}()
		close(start)
		subWG.Wait()
	}
}
