package bus

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// miniRedisServer 是零外部依赖的内存 RESP2 测试服务端，用于驱动真实 go-redis/v9 网络收发、重连与 Lua 原子脚本测试。
type miniRedisServer struct {
	ln     net.Listener
	mu     sync.Mutex
	kv     map[string]miniKVEntry
	hashes map[string]miniHashEntry
	zsets  map[string]miniZSetEntry
	subs   map[string]map[*miniConn]struct{}
	conns  map[*miniConn]struct{}
	closed bool

	nowFn                   func() time.Time
	expireLag               time.Duration
	strictRedis6Replication bool
	hideReplicateCommands   bool
}

type miniKVEntry struct {
	val    string
	expire time.Time
}

type miniConn struct {
	conn net.Conn
	wmu  sync.Mutex
}

func (c *miniConn) writeRaw(s string) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := io.WriteString(c.conn, s)
	return err
}

func startMiniRedis(t *testing.T) *miniRedisServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动内存 RESP 测试服务端失败: %v", err)
	}
	s := &miniRedisServer{
		ln:     ln,
		kv:     map[string]miniKVEntry{},
		hashes: map[string]miniHashEntry{},
		zsets:  map[string]miniZSetEntry{},
		subs:   map[string]map[*miniConn]struct{}{},
		conns:  map[*miniConn]struct{}{},
	}
	go func() {
		for {
			raw, err := s.ln.Accept()
			if err != nil {
				return
			}
			mc := &miniConn{conn: raw}
			s.mu.Lock()
			s.conns[mc] = struct{}{}
			s.mu.Unlock()
			go s.serveConn(mc)
		}
	}()
	t.Cleanup(s.Close)
	return s
}

func (s *miniRedisServer) Addr() string { return s.ln.Addr().String() }

func (s *miniRedisServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	var conns []*miniConn
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	_ = s.ln.Close()
	for _, c := range conns {
		_ = c.conn.Close()
	}
}

func (s *miniRedisServer) DropSubscribers() {
	s.mu.Lock()
	var targets []*miniConn
	for _, set := range s.subs {
		for c := range set {
			targets = append(targets, c)
		}
	}
	s.mu.Unlock()
	for _, c := range targets {
		_ = c.conn.Close()
	}
}

func (s *miniRedisServer) serveConn(mc *miniConn) {
	defer func() {
		s.mu.Lock()
		delete(s.conns, mc)
		for ch, set := range s.subs {
			delete(set, mc)
			if len(set) == 0 {
				delete(s.subs, ch)
			}
		}
		s.mu.Unlock()
		_ = mc.conn.Close()
	}()

	reader := bufio.NewReader(mc.conn)
	for {
		args, err := readRESPArray(reader)
		if err != nil || len(args) == 0 {
			return
		}
		switch strings.ToUpper(args[0]) {
		case "PING":
			_ = mc.writeRaw("+PONG\r\n")
		case "HELLO":
			_ = mc.writeRaw("-ERR unknown command 'HELLO'\r\n")
		case "CLIENT", "AUTH", "SELECT":
			_ = mc.writeRaw("+OK\r\n")
		case "SET":
			s.handleSet(mc, args[1:])
		case "EVAL":
			s.handleEval(mc, args[1:])
		case "EVALSHA":
			_ = mc.writeRaw("-NOSCRIPT No matching script\r\n")
		case "SUBSCRIBE":
			for _, ch := range args[1:] {
				s.mu.Lock()
				if s.subs[ch] == nil {
					s.subs[ch] = map[*miniConn]struct{}{}
				}
				s.subs[ch][mc] = struct{}{}
				cnt := len(s.subs[ch])
				s.mu.Unlock()
				_ = mc.writeRaw(fmt.Sprintf("*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, cnt))
			}
		case "UNSUBSCRIBE":
			for _, ch := range args[1:] {
				s.mu.Lock()
				delete(s.subs[ch], mc)
				s.mu.Unlock()
				_ = mc.writeRaw(fmt.Sprintf("*3\r\n$11\r\nunsubscribe\r\n$%d\r\n%s\r\n:0\r\n", len(ch), ch))
			}
		case "PUBLISH":
			s.handlePublish(mc, args[1:])
		default:
			_ = mc.writeRaw("+OK\r\n")
		}
	}
}

func (s *miniRedisServer) handlePublish(mc *miniConn, args []string) {
	if len(args) < 2 {
		_ = mc.writeRaw("-ERR wrong args\r\n")
		return
	}
	ch, payload := args[0], args[1]
	s.mu.Lock()
	receivers := make([]*miniConn, 0, len(s.subs[ch]))
	for sub := range s.subs[ch] {
		receivers = append(receivers, sub)
	}
	s.mu.Unlock()
	frame := fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(ch), ch, len(payload), payload)
	for _, sub := range receivers {
		_ = sub.writeRaw(frame)
	}
	_ = mc.writeRaw(fmt.Sprintf(":%d\r\n", len(receivers)))
}

func (s *miniRedisServer) handleSet(mc *miniConn, args []string) {
	if len(args) < 2 {
		_ = mc.writeRaw("-ERR wrong args\r\n")
		return
	}
	key, val, nx := args[0], args[1], false
	var ttl time.Duration
	for i := 2; i < len(args); i++ {
		switch strings.ToUpper(args[i]) {
		case "NX":
			nx = true
		case "PX", "EX":
			if i+1 < len(args) {
				v, _ := strconv.Atoi(args[i+1])
				unit := time.Millisecond
				if strings.EqualFold(args[i], "EX") {
					unit = time.Second
				}
				ttl = time.Duration(v) * unit
				i++
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowLocked()
	s.purgeIfExpiredLocked(key, now)
	if nx {
		if _, ok := s.kv[key]; ok {
			_ = mc.writeRaw("$-1\r\n")
			return
		}
		if _, ok := s.hashes[key]; ok {
			_ = mc.writeRaw("$-1\r\n")
			return
		}
	}
	delete(s.hashes, key)
	var exp time.Time
	if ttl > 0 {
		exp = now.Add(ttl)
	}
	s.kv[key] = miniKVEntry{val: val, expire: exp}
	_ = mc.writeRaw("+OK\r\n")
}

func (s *miniRedisServer) handleEval(mc *miniConn, args []string) {
	if len(args) < 2 {
		_ = mc.writeRaw("-ERR invalid eval\r\n")
		return
	}
	script := args[0]
	numKeys, err := strconv.Atoi(args[1])
	if err != nil || numKeys < 0 || len(args) < 2+numKeys {
		_ = mc.writeRaw("-ERR invalid eval numkeys\r\n")
		return
	}
	keys := args[2 : 2+numKeys]
	argv := args[2+numKeys:]
	res, err := s.evalLuaScript(script, keys, argv)
	if err != nil {
		_ = mc.writeRaw("-ERR " + strings.ReplaceAll(err.Error(), "\r\n", " ") + "\r\n")
		return
	}
	_ = mc.writeRaw(encodeMiniLuaRESP(res))
}

func readRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n <= 0 {
		return nil, io.EOF
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		sz, err := strconv.Atoi(strings.TrimPrefix(strings.TrimRight(hdr, "\r\n"), "$"))
		if err != nil || sz < 0 {
			return nil, io.EOF
		}
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		out = append(out, string(buf[:sz]))
	}
	return out, nil
}

func TestNewBusFromURLFactoryAndMasking(t *testing.T) {
	ctx := context.Background()
	mem, err := NewBusFromURL(ctx, "   ")
	if err != nil {
		t.Fatalf("空串创建单机总线失败: %v", err)
	}
	if _, ok := mem.(*MemoryBus); !ok {
		t.Fatalf("空连接串应返回 *MemoryBus，实际 %T", mem)
	}
	_ = mem.Close()

	if _, err := NewBusFromURL(ctx, "http://127.0.0.1:6379"); !errors.Is(err, ErrInvalidRedisURL) {
		t.Fatalf("非法协议应返回 ErrInvalidRedisURL，实际 %v", err)
	}
	_, badConnErr := NewBusFromURL(ctx, "redis://admin:FAKE-REDIS-SECRET-TEST-ONLY@127.0.0.1:1/0")
	if badConnErr == nil || strings.Contains(badConnErr.Error(), "FAKE-REDIS-SECRET-TEST-ONLY") {
		t.Fatalf("不可达连接应报错且严禁泄露明文密码：%v", badConnErr)
	}

	srv := startMiniRedis(t)
	rb, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
	if err != nil {
		t.Fatalf("NewBusFromURL 连通测试 Redis 失败: %v", err)
	}
	if _, ok := rb.(*RedisBus); !ok {
		t.Fatalf("非空连接串应返回 *RedisBus，实际 %T", rb)
	}
	_ = rb.Close()
}

func TestMemoryBusPubSubAndConcurrentLock(t *testing.T) {
	ctx := context.Background()
	b := NewMemoryBus()
	defer b.Close()

	ch, cancel := b.Subscribe(ctx, "racer:logs")
	defer cancel()
	_ = b.Publish(ctx, "racer:logs", []byte("step-1"))
	select {
	case ev := <-ch:
		if string(ev.Payload) != "step-1" || ev.Topic != "racer:logs" {
			t.Fatalf("单机总线事件异常: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("单机总线超时未收到事件")
	}

	var winners int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok, err := b.TryLock(ctx, "mem:job", 80*time.Millisecond); err == nil && ok {
				atomic.AddInt32(&winners, 1)
			}
		}()
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("MemoryBus 并发抢锁必须恰好 1 个胜出，实际 %d", winners)
	}
	time.Sleep(110 * time.Millisecond)
	release, ok, err := b.TryLock(ctx, "mem:job", time.Second)
	if err != nil || !ok {
		t.Fatalf("租期过期后应可重新加锁: ok=%v err=%v", ok, err)
	}
	release()
}

func TestRedisBusPubSubAndAutoReconnect(t *testing.T) {
	srv := startMiniRedis(t)
	ctx := context.Background()
	rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
	if err != nil {
		t.Fatalf("创建 RedisBus 失败: %v", err)
	}
	rb := rawBus.(*RedisBus)
	rb.reconnectBase = 25 * time.Millisecond
	rb.reconnectMax = 100 * time.Millisecond
	defer rb.Close()

	ch, cancel := rb.Subscribe(ctx, "racer:live")
	defer cancel()

	waitDelivered := func(want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			_ = rb.Publish(ctx, "racer:live", []byte(want))
			select {
			case ev := <-ch:
				if string(ev.Payload) == want && ev.Topic == "racer:live" {
					return
				}
			case <-time.After(40 * time.Millisecond):
			}
		}
		t.Fatalf("未收到预期 Redis Pub/Sub 事件 %q", want)
	}
	waitDelivered("before-disconnect")
	srv.DropSubscribers()
	waitDelivered("after-reconnect")
}

func TestRedisBusTryLockContentionAndSafeLuaUnlock(t *testing.T) {
	srv := startMiniRedis(t)
	ctx := context.Background()
	rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
	if err != nil {
		t.Fatalf("创建 RedisBus 失败: %v", err)
	}
	rb := rawBus.(*RedisBus)
	defer rb.Close()

	if _, _, err := rb.TryLock(ctx, "", time.Second); err == nil {
		t.Fatal("空锁键必须返回错误")
	}
	if _, _, err := rb.TryLock(ctx, "k", 0); err == nil {
		t.Fatal("非正 TTL 必须返回错误")
	}

	var winners int32
	var releaseWinner func()
	var winMu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if rel, ok, lockErr := rb.TryLock(ctx, "billing:reconcile", 2*time.Second); lockErr != nil {
				t.Errorf("TryLock 意外错误: %v", lockErr)
			} else if ok {
				atomic.AddInt32(&winners, 1)
				winMu.Lock()
				releaseWinner = rel
				winMu.Unlock()
			}
		}()
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("RedisBus 16 路并发抢锁必须恰好 1 个胜出，实际 %d", winners)
	}
	releaseWinner()

	// 核心安全断言：锁过期后被实例 B 抢占，实例 A 迟到释放经 Lua 令牌比对绝不可误删 B 的锁。
	releaseA, okA, err := rb.TryLock(ctx, "keepalive:node-1", 80*time.Millisecond)
	if err != nil || !okA {
		t.Fatalf("实例 A 加锁失败: ok=%v err=%v", okA, err)
	}
	time.Sleep(120 * time.Millisecond)

	releaseB, okB, err := rb.TryLock(ctx, "keepalive:node-1", 5*time.Second)
	if err != nil || !okB {
		t.Fatalf("锁过期后实例 B 应成功抢占: ok=%v err=%v", okB, err)
	}
	releaseA()

	if _, okC, err := rb.TryLock(ctx, "keepalive:node-1", 5*time.Second); err != nil || okC {
		t.Fatalf("安全断言失败：实例 A 误删了实例 B 的锁！(okC=%v err=%v)", okC, err)
	}
	releaseB()
	if releaseC, okC2, err := rb.TryLock(ctx, "keepalive:node-1", time.Second); err != nil || !okC2 {
		t.Fatalf("实例 B 释放后实例 C 应可正常加锁: ok=%v err=%v", okC2, err)
	} else {
		releaseC()
	}
}
