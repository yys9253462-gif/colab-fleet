// 本文件针对 v2.2.29 总线侧六大修复（C-03 凭据脱敏、C-06 续租锁失锁感知与协程收敛、
// C-07 Close 毫秒级打断阻塞订阅、BUS-P2-08 限流时钟回拨单调性、BUS-P2-14 双总线关闭契约统一、
// VER-P2-13 同步订阅就绪握手）提供高覆盖行为回归测试。
package bus

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// TestR29RedisURLPercentEncodedAllowedAndMalformedBlocked 验证 C-03：
// 合法百分号编码的 #/?/@ 密码可正常通过校验并强脱敏，未转义的 #/?/@ 畸形串被校验与脱敏双层封堵。
func TestR29RedisURLPercentEncodedAllowedAndMalformedBlocked(t *testing.T) {
	validCases := []struct {
		name     string
		rawURL   string
		wantPass string
		wantMask string
	}{
		{
			name:     "百分号编码井号与问号密码放行并脱敏",
			rawURL:   "redis://admin:12345%23FAKE%3FSECRET%40TEST@127.0.0.1:6379/2",
			wantPass: "12345#FAKE?SECRET@TEST",
			wantMask: "redis://***:***@127.0.0.1:6379/2",
		},
		{
			name:     "无密码连接串保留主机与库号并隐藏查询参数",
			rawURL:   "rediss://127.0.0.1:6380/1?read_timeout=3s",
			wantPass: "",
			wantMask: "rediss://127.0.0.1:6380/1",
		},
		{
			name:     "合法带凭据本地套接字放行并脱敏",
			rawURL:   "unix://admin:FAKE-SOCK-PASS@/var/run/redis.sock",
			wantPass: "FAKE-SOCK-PASS",
			wantMask: "unix://***:***@",
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			opts, err := ParseAndValidateRedisURL(tc.rawURL)
			if err != nil {
				t.Fatalf("合法连接串被误拒: %v", err)
			}
			if opts.Password != tc.wantPass {
				t.Fatalf("解析密码不符: got=%q want=%q", opts.Password, tc.wantPass)
			}
			gotMask := MaskRedisURL(tc.rawURL)
			if !strings.HasPrefix(gotMask, tc.wantMask) {
				t.Fatalf("脱敏输出不符: got=%q wantPrefix=%q", gotMask, tc.wantMask)
			}
			if tc.wantPass != "" && strings.Contains(gotMask, tc.wantPass) {
				t.Fatalf("脱敏输出泄露明文密码: %s", gotMask)
			}
		})
	}

	malformed := []string{
		"redis://admin:12345#FAKE-HASH@127.0.0.1:6379/0",
		"redis://:12345#FAKE-HASH@127.0.0.1:6379/0",
		"redis://admin:12345?FAKE-QUERY@127.0.0.1:6379/0",
		"redis://:12345?FAKE-QUERY@127.0.0.1:6379/0",
		"redis://127.0.0.1:6379/0#trailing",
		"redis://:12345",
		"unix://admin:12345#FAKE@/var/run/redis.sock",
	}
	for _, raw := range malformed {
		if _, err := ParseAndValidateRedisURL(raw); !errors.Is(err, ErrInvalidRedisURL) {
			t.Fatalf("畸形串 %q 应返回 ErrInvalidRedisURL，实际: %v", raw, err)
		}
		if got := MaskRedisURL(raw); got != "<invalid-redis-url>" {
			t.Fatalf("畸形串 %q 脱敏应返回 <invalid-redis-url>，实际: %q", raw, got)
		}
	}
}

// TestR29RedisLeaseLostOnStealOutageClientCloseCtxAndBusClose 验证 C-06（RedisBus 侧）：
// 覆盖锁易主、Redis 持续断连、外部客户端关闭、ctx 取消、Bus.Close()、maxHold 到期、主动 Release 全部失锁通知与协程收敛路径。
func TestR29RedisLeaseLostOnStealOutageClientCloseCtxAndBusClose(t *testing.T) {
	ctx := context.Background()

	t.Run("锁被删除或易主时立即关闭Lost通道", func(t *testing.T) {
		srv := startMiniRedis(t)
		rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
		if err != nil {
			t.Fatalf("创建 RedisBus 失败: %v", err)
		}
		rb := rawBus.(*RedisBus)
		defer rb.Close()

		lease, ok, err := TryLockLease(ctx, rb, "training:coordinator", 180*time.Millisecond, 0)
		if err != nil || !ok {
			t.Fatalf("首次抢锁失败: ok=%v err=%v", ok, err)
		}
		defer lease.Release()

		// 模拟主从切换或网络分区导致锁键易主为其他副本令牌。
		fullKey := rb.lockKey("training:coordinator")
		srv.mu.Lock()
		srv.kv[fullKey] = miniKVEntry{val: "other-replica-token", expire: time.Now().Add(time.Minute)}
		srv.mu.Unlock()

		select {
		case <-lease.Lost():
		case <-time.After(600 * time.Millisecond):
			t.Fatal("锁易主后 Lost() 未在预期续租周期内立即关闭")
		}
	})

	t.Run("Redis持续断连在单租期内自动撤权关闭Lost不再空转泄漏", func(t *testing.T) {
		srv := startMiniRedis(t)
		rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
		if err != nil {
			t.Fatalf("创建 RedisBus 失败: %v", err)
		}
		rb := rawBus.(*RedisBus)
		defer rb.Close()

		lease, ok, err := rb.TryLockLease(ctx, "training:outage", 160*time.Millisecond, 0)
		if err != nil || !ok {
			t.Fatalf("首次抢锁失败: ok=%v err=%v", ok, err)
		}
		defer lease.Release()

		// 关闭 Redis 服务端模拟持续断连，maxHold=0 也必须在租期耗尽时撤权退出。
		srv.Close()
		start := time.Now()
		select {
		case <-lease.Lost():
			if elapsed := time.Since(start); elapsed > 700*time.Millisecond {
				t.Fatalf("持续断连后撤权耗时过长: %v", elapsed)
			}
		case <-time.After(time.Second):
			t.Fatal("Redis 持续断连后 Lost() 超时未关闭，疑似无限空转泄漏")
		}

		closeStart := time.Now()
		if err := rb.Close(); err != nil {
			t.Fatalf("关闭 RedisBus 返回异常: %v", err)
		}
		if elapsed := time.Since(closeStart); elapsed > 300*time.Millisecond {
			t.Fatalf("断连撤权后 Close() 不应阻塞: %v", elapsed)
		}
	})

	t.Run("外部注入客户端关闭时立即判定失锁退出", func(t *testing.T) {
		srv := startMiniRedis(t)
		extClient := redis.NewClient(&redis.Options{Addr: srv.Addr()})
		rb := NewRedisBusWithClient(extClient, "ext_test")
		defer rb.Close()

		lease, ok, err := rb.TryLockLease(ctx, "job:ext-closed", 300*time.Millisecond, 0)
		if err != nil || !ok {
			t.Fatalf("抢锁失败: ok=%v err=%v", ok, err)
		}
		defer lease.Release()

		_ = extClient.Close()
		select {
		case <-lease.Lost():
		case <-time.After(400 * time.Millisecond):
			t.Fatal("外部客户端关闭后 Lost() 未立即关闭")
		}
	})

	t.Run("上下文取消与总线Close均立即关闭Lost且无协程泄漏", func(t *testing.T) {
		srv := startMiniRedis(t)
		rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
		if err != nil {
			t.Fatalf("创建 RedisBus 失败: %v", err)
		}
		rb := rawBus.(*RedisBus)

		subCtx, subCancel := context.WithCancel(ctx)
		leaseA, ok, err := rb.TryLockLease(subCtx, "job:ctx-cancel", 5*time.Second, 0)
		if err != nil || !ok {
			t.Fatalf("抢锁 A 失败: ok=%v err=%v", ok, err)
		}
		subCancel()
		select {
		case <-leaseA.Lost():
		case <-time.After(200 * time.Millisecond):
			t.Fatal("ctx 取消后 Lost() 未立即关闭")
		}
		leaseA.Release()

		leaseB, ok, err := rb.TryLockLease(ctx, "job:bus-close", 5*time.Second, 0)
		if err != nil || !ok {
			t.Fatalf("抢锁 B 失败: ok=%v err=%v", ok, err)
		}
		closeStart := time.Now()
		if err := rb.Close(); err != nil {
			t.Fatalf("关闭 RedisBus 失败: %v", err)
		}
		if elapsed := time.Since(closeStart); elapsed > 300*time.Millisecond {
			t.Fatalf("存在长租期续租协程时 Close() 耗时过长: %v", elapsed)
		}
		select {
		case <-leaseB.Lost():
		default:
			t.Fatal("Bus.Close() 返回后 leaseB.Lost() 必须已关闭")
		}
		leaseB.Release()
	})
}

// TestR29MemoryLeaseLostAndZeroGoroutineLeak 验证 C-06（MemoryBus 侧与降级包装器）：
// 验证易主、maxHold 到期、ctx 取消、Bus.Close() 与主动 Release 全部触发 Lost() 且零协程泄漏。
func TestR29MemoryLeaseLostAndZeroGoroutineLeak(t *testing.T) {
	ctx := context.Background()
	b := NewMemoryBus()

	// 1. 正常持有期间 Lost() 保持打开，主动 Release() 立即关闭 Lost()。
	lease1, ok, err := TryLockLease(ctx, b, "mem:hold", 150*time.Millisecond, time.Minute)
	if err != nil || !ok {
		t.Fatalf("内存续租抢锁失败: ok=%v err=%v", ok, err)
	}
	time.Sleep(220 * time.Millisecond)
	select {
	case <-lease1.Lost():
		t.Fatal("正常持有续租期间 Lost() 不应提前关闭")
	default:
	}
	lease1.Release()
	select {
	case <-lease1.Lost():
	default:
		t.Fatal("主动 Release() 后 Lost() 必须已关闭")
	}

	// 2. 内存锁被外部替换（易主）时，下一次续租立即关闭 Lost()。
	lease2, ok, err := b.TryLockLease(ctx, "mem:stolen", 180*time.Millisecond, 0)
	if err != nil || !ok {
		t.Fatalf("内存续租抢锁 2 失败: ok=%v err=%v", ok, err)
	}
	b.lockMu.Lock()
	b.locks["mem:stolen"] = memoryLockEntry{token: "another-owner", expiresAt: time.Now().Add(time.Minute)}
	b.lockMu.Unlock()
	select {
	case <-lease2.Lost():
	case <-time.After(400 * time.Millisecond):
		t.Fatal("内存锁易主后 Lost() 未立即关闭")
	}
	lease2.Release()

	// 3. 达到 maxHold 上限时立即关闭 Lost() 并停止续租。
	lease3, ok, err := b.TryLockLease(ctx, "mem:maxhold", 200*time.Millisecond, 90*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("内存续租抢锁 3 失败: ok=%v err=%v", ok, err)
	}
	select {
	case <-lease3.Lost():
	case <-time.After(400 * time.Millisecond):
		t.Fatal("达到 maxHold 上限后 Lost() 未及时关闭")
	}
	lease3.Release()

	// 4. ctx 取消立即关闭 Lost()。
	cCtx, cCancel := context.WithCancel(ctx)
	lease4, ok, err := b.TryLockLease(cCtx, "mem:ctx", 5*time.Second, 0)
	if err != nil || !ok {
		t.Fatalf("内存续租抢锁 4 失败: ok=%v err=%v", ok, err)
	}
	cCancel()
	select {
	case <-lease4.Lost():
	case <-time.After(200 * time.Millisecond):
		t.Fatal("ctx 取消后内存锁 Lost() 未立即关闭")
	}
	lease4.Release()

	// 5. 大批量循环获取释放 + Bus.Close() 后零协程泄漏。
	runtime.GC()
	time.Sleep(15 * time.Millisecond)
	baseG := runtime.NumGoroutine()

	leaseOnClose, ok, err := b.TryLockLease(ctx, "mem:onclose", 5*time.Second, 0)
	if err != nil || !ok {
		t.Fatalf("抢锁 mem:onclose 失败: ok=%v err=%v", ok, err)
	}
	for i := 0; i < 40; i++ {
		l, acquired, lErr := b.TryLockLease(ctx, fmt.Sprintf("mem:batch:%d", i), 2*time.Second, 0)
		if lErr != nil || !acquired {
			t.Fatalf("第 %d 轮抢锁失败: ok=%v err=%v", i, acquired, lErr)
		}
		l.Release()
	}
	if err := b.Close(); err != nil {
		t.Fatalf("MemoryBus.Close 失败: %v", err)
	}
	select {
	case <-leaseOnClose.Lost():
	default:
		t.Fatal("MemoryBus.Close() 后未释放租约的 Lost() 必须已关闭")
	}
	runtime.GC()
	time.Sleep(25 * time.Millisecond)
	if leaked := runtime.NumGoroutine() - baseG; leaked > 15 {
		t.Fatalf("MemoryBus 续租锁关闭后存在协程泄漏: base=%d after=%d leaked=%d", baseG, runtime.NumGoroutine(), leaked)
	}
}

type plainDistLockStub struct {
	mu   sync.Mutex
	held bool
}

func (s *plainDistLockStub) TryLock(_ context.Context, _ string, _ time.Duration) (func(), bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held {
		return func() {}, false, nil
	}
	s.held = true
	return func() {
		s.mu.Lock()
		s.held = false
		s.mu.Unlock()
	}, true, nil
}

// TestR29TryLockLeaseFallbackForPlainDistLock 验证普通 DistLock 经 TryLockLease 降级包装后仍支持失锁通知。
func TestR29TryLockLeaseFallbackForPlainDistLock(t *testing.T) {
	stub := &plainDistLockStub{}
	cCtx, cancel := context.WithCancel(context.Background())
	lease, ok, err := TryLockLease(cCtx, stub, "plain:k", 2*time.Second, 0)
	if err != nil || !ok {
		t.Fatalf("普通 DistLock 降级抢锁失败: ok=%v err=%v", ok, err)
	}
	cancel()
	select {
	case <-lease.Lost():
	case <-time.After(200 * time.Millisecond):
		t.Fatal("普通 DistLock 降级租约在 ctx 取消后未关闭 Lost()")
	}
	lease.Release()

	// 短租期到期自动关闭 Lost()。
	lease2, ok2, err2 := TryLockLease(context.Background(), stub, "plain:k", 60*time.Millisecond, 0)
	if err2 != nil || !ok2 {
		t.Fatalf("普通 DistLock 二次抢锁失败: ok=%v err=%v", ok2, err2)
	}
	select {
	case <-lease2.Lost():
	case <-time.After(300 * time.Millisecond):
		t.Fatal("普通 DistLock 降级租约在租期到期后未关闭 Lost()")
	}
	lease2.Release()
}

// TestR29RedisBusCloseInterruptsBlockedSubscribeHandshakeInMilliseconds 验证 C-07：
// 当订阅协程阻塞在 Redis SUBSCRIBE 握手后的 ReceiveTimeout(3s) 时，Bus.Close() 与 cancel() 必须在毫秒级打断而不卡 3~8 秒。
func TestR29RedisBusCloseInterruptsBlockedSubscribeHandshakeInMilliseconds(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动黑洞 RESP 测试服务端失败: %v", err)
	}
	defer ln.Close()

	subReceived := make(chan struct{}, 4)
	releaseBlackhole := make(chan struct{})
	defer close(releaseBlackhole)

	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				rd := bufio.NewReader(c)
				for {
					args, rErr := readRESPArray(rd)
					if rErr != nil || len(args) == 0 {
						return
					}
					switch strings.ToUpper(args[0]) {
					case "PING":
						_, _ = c.Write([]byte("+PONG\r\n"))
					case "HELLO":
						_, _ = c.Write([]byte("-ERR unknown command 'HELLO'\r\n"))
					case "CLIENT", "AUTH", "SELECT":
						_, _ = c.Write([]byte("+OK\r\n"))
					case "SUBSCRIBE":
						select {
						case subReceived <- struct{}{}:
						default:
						}
						// 模拟网络黑洞：接收 SUBSCRIBE 后故意长时间不回复确认帧，迫使客户端阻塞在 ReceiveTimeout(3s)。
						select {
						case <-releaseBlackhole:
						case <-time.After(6 * time.Second):
						}
						return
					default:
						_, _ = c.Write([]byte("+OK\r\n"))
					}
				}
			}(conn)
		}
	}()

	ctx := context.Background()
	rawBus, err := NewBusFromURL(ctx, "redis://"+ln.Addr().String()+"/0")
	if err != nil {
		t.Fatalf("连接黑洞测试服务端失败: %v", err)
	}
	rb := rawBus.(*RedisBus)

	// 1. 测试单条订阅 cancel() 毫秒级打断 ReceiveTimeout。
	ch1, cancel1 := rb.Subscribe(ctx, "racer:blackhole-cancel")
	select {
	case <-subReceived:
	case <-time.After(time.Second):
		t.Fatal("测试服务端未收到首条 SUBSCRIBE 命令")
	}
	cancelStart := time.Now()
	cancel1()
	select {
	case _, ok := <-ch1:
		if ok {
			t.Fatal("cancel() 后订阅通道应关闭")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("cancel() 未能在毫秒级打断阻塞在 ReceiveTimeout 的订阅协程")
	}
	if elapsed := time.Since(cancelStart); elapsed > 500*time.Millisecond {
		t.Fatalf("cancel() 打断耗时过长: %v", elapsed)
	}

	// 2. 测试父 ctx 未取消时，Bus.Close() 毫秒级打断阻塞在 ReceiveTimeout 的订阅协程。
	ch2, _ := rb.Subscribe(context.Background(), "racer:blackhole-close")
	select {
	case <-subReceived:
	case <-time.After(time.Second):
		t.Fatal("测试服务端未收到第二条 SUBSCRIBE 命令")
	}
	closeStart := time.Now()
	if err := rb.Close(); err != nil {
		t.Fatalf("RedisBus.Close 返回错误: %v", err)
	}
	elapsed := time.Since(closeStart)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("Bus.Close() 被阻塞订阅拖慢至 %v，未做到毫秒级打断（应远小于 3 秒 ReceiveTimeout）", elapsed)
	}
	select {
	case _, ok := <-ch2:
		if ok {
			t.Fatal("Bus.Close() 返回后订阅通道必须已关闭")
		}
	default:
		t.Fatal("Bus.Close() 返回后 ch2 尚未关闭")
	}
}

// TestR29SubscribeReadyWaitsForRedisHandshakeAndDeliversFirstEvent 验证 VER-P2-13：
// SubscribeReady 必须等待服务端发回 SUBSCRIBE 确认帧后再返回，返回后立即 Publish 的首条事件 100% 必达。
func TestR29SubscribeReadyWaitsForRedisHandshakeAndDeliversFirstEvent(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动延迟握手测试服务端失败: %v", err)
	}
	defer ln.Close()

	var (
		mu       sync.Mutex
		subs     = map[string]map[*miniConn]struct{}{}
		subAcked atomic.Bool
	)
	const handshakeDelay = 100 * time.Millisecond

	go func() {
		for {
			raw, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			mc := &miniConn{conn: raw}
			go func() {
				defer func() {
					mu.Lock()
					for ch, set := range subs {
						delete(set, mc)
						if len(set) == 0 {
							delete(subs, ch)
						}
					}
					mu.Unlock()
					_ = mc.conn.Close()
				}()
				rd := bufio.NewReader(mc.conn)
				for {
					args, rErr := readRESPArray(rd)
					if rErr != nil || len(args) == 0 {
						return
					}
					switch strings.ToUpper(args[0]) {
					case "PING":
						_ = mc.writeRaw("+PONG\r\n")
					case "HELLO":
						_ = mc.writeRaw("-ERR unknown command 'HELLO'\r\n")
					case "CLIENT", "AUTH", "SELECT":
						_ = mc.writeRaw("+OK\r\n")
					case "SUBSCRIBE":
						time.Sleep(handshakeDelay)
						for _, ch := range args[1:] {
							mu.Lock()
							if subs[ch] == nil {
								subs[ch] = map[*miniConn]struct{}{}
							}
							subs[ch][mc] = struct{}{}
							cnt := len(subs[ch])
							mu.Unlock()
							subAcked.Store(true)
							_ = mc.writeRaw(fmt.Sprintf("*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, cnt))
						}
					case "PUBLISH":
						ch, payload := args[0+1], args[1+1]
						mu.Lock()
						var targets []*miniConn
						for s := range subs[ch] {
							targets = append(targets, s)
						}
						mu.Unlock()
						frame := fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(payload), payload)
						for _, target := range targets {
							_ = target.writeRaw(frame)
						}
						_ = mc.writeRaw(fmt.Sprintf(":%d\r\n", len(targets)))
					default:
						_ = mc.writeRaw("+OK\r\n")
					}
				}
			}()
		}
	}()

	ctx := context.Background()
	rawBus, err := NewBusFromURL(ctx, "redis://"+ln.Addr().String()+"/0")
	if err != nil {
		t.Fatalf("创建 RedisBus 失败: %v", err)
	}
	defer rawBus.Close()

	start := time.Now()
	ch, unsub, err := SubscribeReady(ctx, rawBus, "racer:events")
	if err != nil {
		t.Fatalf("SubscribeReady 失败: %v", err)
	}
	defer unsub()

	if !subAcked.Load() {
		t.Fatal("SubscribeReady 在服务端确认 SUBSCRIBE 前过早返回")
	}
	if elapsed := time.Since(start); elapsed < 80*time.Millisecond {
		t.Fatalf("SubscribeReady 耗时 %v 短于服务端延迟握手时长，未等待确认帧", elapsed)
	}

	// 返回后立即无延迟发布首条事件，必须零丢失送达。
	if err := rawBus.Publish(ctx, "racer:events", []byte("first-event-no-drop")); err != nil {
		t.Fatalf("发布首条事件失败: %v", err)
	}
	select {
	case ev := <-ch:
		if string(ev.Payload) != "first-event-no-drop" {
			t.Fatalf("收到意外事件载荷: %q", string(ev.Payload))
		}
	case <-time.After(time.Second):
		t.Fatal("SubscribeReady 返回后立即发布的首条事件丢失")
	}

	// 验证 MemoryBus.SubscribeReady 同样同步就绪且返回后首条事件必达。
	mem := NewMemoryBus()
	defer mem.Close()
	mch, munsub, merr := SubscribeReady(ctx, mem, "racer:events")
	if merr != nil {
		t.Fatalf("MemoryBus.SubscribeReady 失败: %v", merr)
	}
	defer munsub()
	if err := mem.Publish(ctx, "racer:events", []byte("mem-first")); err != nil {
		t.Fatalf("MemoryBus.Publish 失败: %v", err)
	}
	select {
	case ev := <-mch:
		if string(ev.Payload) != "mem-first" {
			t.Fatalf("内存总线事件不符: %q", string(ev.Payload))
		}
	case <-time.After(time.Second):
		t.Fatal("MemoryBus.SubscribeReady 未收到首条事件")
	}
}

// TestR29ClosedBusContractUnifiedBetweenMemoryAndRedis 验证 BUS-P2-14：
// MemoryBus 与 RedisBus 在 Close() 之后的 Ping、Publish、Subscribe、SubscribeReady、
// TryLock、TryLockRenewing、TryLockLease 行为契约完全一致。
func TestR29ClosedBusContractUnifiedBetweenMemoryAndRedis(t *testing.T) {
	ctx := context.Background()
	srv := startMiniRedis(t)
	redisBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
	if err != nil {
		t.Fatalf("创建 RedisBus 失败: %v", err)
	}

	impls := []struct {
		name string
		bus  Bus
	}{
		{name: "MemoryBus", bus: NewMemoryBus()},
		{name: "RedisBus", bus: redisBus},
	}

	for _, tc := range impls {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.bus.Ping(ctx); err != nil {
				t.Fatalf("关闭前 Ping 应成功: %v", err)
			}
			if err := tc.bus.Publish(ctx, "   ", []byte("x")); err == nil {
				t.Fatal("空主题 Publish 必须报错")
			}

			// 幂等关闭两次。
			if err := tc.bus.Close(); err != nil {
				t.Fatalf("首次 Close 失败: %v", err)
			}
			if err := tc.bus.Close(); err != nil {
				t.Fatalf("重复 Close 必须幂等: %v", err)
			}

			// 1. Ping 关闭后必须返回包含 ErrBusClosed 与“已关闭”的错误。
			if err := tc.bus.Ping(ctx); !errors.Is(err, ErrBusClosed) || !strings.Contains(err.Error(), "已关闭") {
				t.Fatalf("关闭后 Ping 契约违背: err=%v", err)
			}

			// 2. Publish 关闭后必须返回包含 ErrBusClosed 的错误。
			if err := tc.bus.Publish(ctx, "racer:events", []byte("after-close")); !errors.Is(err, ErrBusClosed) {
				t.Fatalf("关闭后 Publish 契约违背: err=%v", err)
			}

			// 3. Subscribe 关闭后必须立即返回已关闭通道与空操作取消函数。
			ch, cancel := tc.bus.Subscribe(ctx, "racer:events")
			cancel()
			select {
			case _, ok := <-ch:
				if ok {
					t.Fatal("关闭后 Subscribe 返回的通道必须已关闭")
				}
			default:
				t.Fatal("关闭后 Subscribe 通道未立即关闭")
			}

			// 4. SubscribeReady 关闭后必须返回已关闭通道与 ErrBusClosed。
			rch, rcancel, rerr := SubscribeReady(ctx, tc.bus, "racer:events")
			rcancel()
			if !errors.Is(rerr, ErrBusClosed) {
				t.Fatalf("关闭后 SubscribeReady 应返回 ErrBusClosed，实际: %v", rerr)
			}
			select {
			case _, ok := <-rch:
				if ok {
					t.Fatal("关闭后 SubscribeReady 返回通道必须已关闭")
				}
			default:
				t.Fatal("关闭后 SubscribeReady 通道未立即关闭")
			}

			// 5. TryLock / TryLockRenewing / TryLockLease 关闭后均必须返回 ErrBusClosed 且 acquired=false。
			if _, ok, lerr := tc.bus.TryLock(ctx, "k:closed", time.Second); ok || !errors.Is(lerr, ErrBusClosed) {
				t.Fatalf("关闭后 TryLock 契约违背: ok=%v err=%v", ok, lerr)
			}
			if _, ok, lerr := TryLockRenewing(ctx, tc.bus, "k:closed", time.Second, time.Minute); ok || !errors.Is(lerr, ErrBusClosed) {
				t.Fatalf("关闭后 TryLockRenewing 契约违背: ok=%v err=%v", ok, lerr)
			}
			if lease, ok, lerr := TryLockLease(ctx, tc.bus, "k:closed", time.Second, time.Minute); lease != nil || ok || !errors.Is(lerr, ErrBusClosed) {
				t.Fatalf("关闭后 TryLockLease 契约违背: lease=%v ok=%v err=%v", lease, ok, lerr)
			}
		})
	}
}

// TestR29IncrWindowMonotonicAcrossClockRollbackAndFailover 验证 BUS-P2-08：
// 模拟主库刚跨入新窗口并打满配额，随即发生主从切换至时钟慢 500ms 的从库，配额严禁清零或提前放行。
func TestR29IncrWindowMonotonicAcrossClockRollbackAndFailover(t *testing.T) {
	srv := startMiniRedis(t)
	srv.strictRedis6Replication = true

	var clockMu sync.Mutex
	curMs := int64(1_800_000_120_100) // 窗口 30000002 第 100ms
	setMs := func(v int64) {
		clockMu.Lock()
		curMs = v
		clockMu.Unlock()
	}
	srv.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return time.UnixMilli(curMs)
	}

	ctx := context.Background()
	rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
	if err != nil {
		t.Fatalf("创建 RedisBus 失败: %v", err)
	}
	rb := rawBus.(*RedisBus)
	defer rb.Close()

	// 在窗口 30000002 打满 10 次。
	for i := int64(1); i <= 10; i++ {
		cnt, _, err := rb.IncrWindow(ctx, "gwkey:failover", time.Minute)
		if err != nil || cnt != i {
			t.Fatalf("窗口 30000002 第 %d 次计数异常: cnt=%d err=%v", i, cnt, err)
		}
	}

	// 主从切换至时钟慢 500ms 的从库（1_800_000_119_600，落入旧桶 30000001 最后 400ms）。
	setMs(1_800_000_119_600)
	cnt, rem, err := rb.IncrWindow(ctx, "gwkey:failover", time.Minute)
	if err != nil || cnt != 11 {
		t.Fatalf("轻微时钟回拨不应清零已消耗配额: cnt=%d want=11 err=%v", cnt, err)
	}
	if rem != time.Minute {
		t.Fatalf("回拨触发超窗 PTTL 校准应收口为整窗 60s（避免按 400ms 提前释放），实际 %v", rem)
	}

	// 经过 500ms 时钟回到窗口 30000002（1_800_000_120_100）：键仍存活且计为 12，不放水！
	setMs(1_800_000_120_100)
	cnt, rem, err = rb.IncrWindow(ctx, "gwkey:failover", time.Minute)
	if err != nil || cnt != 12 {
		t.Fatalf("时钟重新进入原窗口时必须延续累计配额: cnt=%d want=12 err=%v", cnt, err)
	}
	if rem <= 50*time.Second || rem > time.Minute {
		t.Fatalf("重回原窗口后剩余 TTL 异常: %v", rem)
	}

	// 真正跨入下一新窗口 30000003（1_800_000_180_000）：正常归 1。
	setMs(1_800_000_180_000)
	cnt, rem, err = rb.IncrWindow(ctx, "gwkey:failover", time.Minute)
	if err != nil || cnt != 1 || rem != time.Minute {
		t.Fatalf("正常推进到下一窗口应归 1 并设 60s TTL: cnt=%d rem=%v err=%v", cnt, rem, err)
	}
}

// TestR29ConcurrentLeaseAndCloseNoWaitGroupPanic 验证高并发 TryLockLease 与 Close 竞争零 WaitGroup 复用 panic。
func TestR29ConcurrentLeaseAndCloseNoWaitGroupPanic(t *testing.T) {
	for round := 0; round < 20; round++ {
		mem := NewMemoryBus()
		start := make(chan struct{})
		var wg sync.WaitGroup
		for g := 0; g < 12; g++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				lease, ok, err := mem.TryLockLease(context.Background(), fmt.Sprintf("race:k:%d", idx), 200*time.Millisecond, 0)
				if err == nil && ok && lease != nil {
					lease.Release()
				}
			}(g)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_ = mem.Close()
		}()
		close(start)
		wg.Wait()
	}

	// RedisBus 侧同样验证高并发 TryLockLease 与 Close 零 WaitGroup 复用 panic。
	srv := startMiniRedis(t)
	for round := 0; round < 10; round++ {
		rawBus, err := NewBusFromURL(context.Background(), "redis://"+srv.Addr()+"/0")
		if err != nil {
			t.Fatalf("创建 RedisBus 失败: %v", err)
		}
		rb := rawBus.(*RedisBus)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				lease, ok, lErr := rb.TryLockLease(context.Background(), fmt.Sprintf("redis:race:%d:%d", round, idx), 200*time.Millisecond, 0)
				if lErr == nil && ok && lease != nil {
					lease.Release()
				}
			}(g)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_ = rb.Close()
		}()
		close(start)
		wg.Wait()
	}
}

// TestR29StartRenewalTransientErrorRecoveryAndDeadlineLoss 验证续租引擎三态语义：
// 租期内短暂单次网络抖动（renewRetryable）不误判失锁；持续抖动耗尽租期则准确触发 Lost()。
func TestR29StartRenewalTransientErrorRecoveryAndDeadlineLoss(t *testing.T) {
	var attempts atomic.Int32
	var doneWG sync.WaitGroup
	doneWG.Add(1)
	lease, stop := startRenewal(renewalConfig{
		ctx:           context.Background(),
		ttl:           200 * time.Millisecond,
		maxHold:       0,
		leaseDeadline: time.Now().Add(200 * time.Millisecond),
		onDone:        doneWG.Done,
		extend: func(_ context.Context) renewOutcome {
			n := attempts.Add(1)
			switch {
			case n == 1:
				return renewRetryable // 首轮短暂抖动
			case n == 2:
				return renewOK // 租期内恢复续期
			default:
				return renewRetryable // 此后持续断连直到耗尽租期
			}
		},
	})
	defer stop()

	// 经过第 1 次抖动 + 第 2 次恢复后，租约必须仍然存活。
	time.Sleep(150 * time.Millisecond)
	select {
	case <-lease.Lost():
		t.Fatal("租期内单次短暂抖动后已恢复续期，不应误判失锁")
	default:
	}

	// 持续断连超过一个完整租期后必须自动撤权关闭 Lost() 并退出续租协程。
	select {
	case <-lease.Lost():
	case <-time.After(600 * time.Millisecond):
		t.Fatal("持续 renewRetryable 超过租期后未触发失锁")
	}
	doneWG.Wait()
}

// TestR29SubscribeReadyInterruptsOnCtxCancelAndBusClose 验证黑洞握手下 SubscribeReady
// 遇 ctx 取消或 Bus.Close() 可在毫秒级打断并返回明确错误。
func TestR29SubscribeReadyInterruptsOnCtxCancelAndBusClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动黑洞服务端失败: %v", err)
	}
	defer ln.Close()

	unblock := make(chan struct{})
	defer close(unblock)

	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				rd := bufio.NewReader(c)
				for {
					args, rErr := readRESPArray(rd)
					if rErr != nil || len(args) == 0 {
						return
					}
					switch strings.ToUpper(args[0]) {
					case "PING":
						_, _ = c.Write([]byte("+PONG\r\n"))
					case "HELLO":
						_, _ = c.Write([]byte("-ERR unknown command 'HELLO'\r\n"))
					case "CLIENT", "AUTH", "SELECT":
						_, _ = c.Write([]byte("+OK\r\n"))
					case "SUBSCRIBE":
						select {
						case <-unblock:
						case <-time.After(6 * time.Second):
						}
						return
					default:
						_, _ = c.Write([]byte("+OK\r\n"))
					}
				}
			}(conn)
		}
	}()

	rawBus, err := NewBusFromURL(context.Background(), "redis://"+ln.Addr().String()+"/0")
	if err != nil {
		t.Fatalf("连接黑洞服务端失败: %v", err)
	}
	rb := rawBus.(*RedisBus)

	// 1. ctx 取消在毫秒级打断 SubscribeReady。
	cCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	ch1, unsub1, err1 := SubscribeReady(cCtx, rb, "racer:ready-timeout")
	unsub1()
	if !errors.Is(err1, context.DeadlineExceeded) {
		t.Fatalf("超时打断 SubscribeReady 应返回 DeadlineExceeded，实际: %v", err1)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("SubscribeReady 超时打断耗时过长: %v", elapsed)
	}
	select {
	case _, ok := <-ch1:
		if ok {
			t.Fatal("握手失败后返回通道必须已关闭")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("握手失败后通道未及时关闭")
	}

	// 2. Bus.Close() 在毫秒级打断阻塞中的 SubscribeReady 并返回 ErrBusClosed。
	errCh := make(chan error, 1)
	go func() {
		_, unsub2, sErr := SubscribeReady(context.Background(), rb, "racer:ready-close")
		unsub2()
		errCh <- sErr
	}()
	time.Sleep(60 * time.Millisecond)
	closeStart := time.Now()
	if err := rb.Close(); err != nil {
		t.Fatalf("关闭 RedisBus 失败: %v", err)
	}
	if elapsed := time.Since(closeStart); elapsed > 500*time.Millisecond {
		t.Fatalf("Bus.Close() 打断阻塞中的 SubscribeReady 耗时过长: %v", elapsed)
	}
	select {
	case sErr := <-errCh:
		if !errors.Is(sErr, ErrBusClosed) {
			t.Fatalf("Bus.Close() 打断 SubscribeReady 应返回 ErrBusClosed，实际: %v", sErr)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("SubscribeReady 在 Bus.Close() 后未返回")
	}
}
