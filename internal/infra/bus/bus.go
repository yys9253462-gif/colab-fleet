// 包 bus 提供可插拔的事件发布订阅总线与互斥锁抽象（单机默认零依赖内存实现，集群可切键值中间件）。
package bus

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// Event 表示系统内部传递的一条结构化实时事件。
type Event struct {
	Topic     string
	Payload   []byte
	Timestamp time.Time
}

// EventBus 定义实时事件流广播与订阅接口（服务于抢卡实时终端、部署日志等）。
type EventBus interface {
	Publish(ctx context.Context, topic string, payload []byte) error
	Subscribe(ctx context.Context, topic string) (<-chan Event, func())
	Close() error
}

// DistLock 定义防多实例重复保活与重复对账的互斥锁接口。
type DistLock interface {
	TryLock(ctx context.Context, key string, ttl time.Duration) (release func(), acquired bool, err error)
}

type memorySubEntry struct {
	stop func() bool
}

type memoryLockEntry struct {
	token     string
	expiresAt time.Time
}

// MemoryBus 是单机零依赖模式下的内存事件总线与进程内互斥锁实现。
type MemoryBus struct {
	mu          sync.RWMutex
	subscribers map[string]map[chan Event]*memorySubEntry
	lockMu      sync.Mutex
	locks       map[string]memoryLockEntry
	closed      bool
}

// NewMemoryBus 创建内存版事件总线与互斥锁实例。
func NewMemoryBus() *MemoryBus {
	return &MemoryBus{
		subscribers: make(map[string]map[chan Event]*memorySubEntry),
		locks:       make(map[string]memoryLockEntry),
	}
}

// Ping 单机内存总线无外部连接依赖，健康检查恒返回 nil。
func (b *MemoryBus) Ping(_ context.Context) error {
	return nil
}

// Publish 向指定主题广播事件（慢消费者采用非阻塞丢弃最旧策略，绝不反压主协程）。
func (b *MemoryBus) Publish(_ context.Context, topic string, payload []byte) error {
	ev := Event{
		Topic:     topic,
		Payload:   append([]byte(nil), payload...),
		Timestamp: time.Now().UTC(),
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return nil
	}
	subs := b.subscribers[topic]
	for ch := range subs {
		select {
		case ch <- ev:
		default:
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
	return nil
}

// Subscribe 订阅指定主题并返回一个只读事件通道与取消订阅清理函数。
// 采用 Go 1.21+ context.AfterFunc 注册取消回调并在主动 cancel 或总线关闭时解绑，彻底杜绝匿名常驻协程泄漏。
func (b *MemoryBus) Subscribe(ctx context.Context, topic string) (<-chan Event, func()) {
	ch := make(chan Event, 128)
	entry := &memorySubEntry{}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		close(ch)
		return ch, func() {}
	}
	if b.subscribers[topic] == nil {
		b.subscribers[topic] = make(map[chan Event]*memorySubEntry)
	}
	b.subscribers[topic][ch] = entry
	b.mu.Unlock()

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			b.mu.Lock()
			var stopFn func() bool
			if subs := b.subscribers[topic]; subs != nil {
				if e, ok := subs[ch]; ok {
					stopFn = e.stop
					delete(subs, ch)
					close(ch)
				}
				if len(subs) == 0 {
					delete(b.subscribers, topic)
				}
			}
			b.mu.Unlock()
			if stopFn != nil {
				stopFn()
			}
		})
	}

	if ctx != nil && ctx.Done() != nil {
		stopAfter := context.AfterFunc(ctx, cleanup)
		b.mu.Lock()
		if subs := b.subscribers[topic]; subs != nil && subs[ch] == entry {
			entry.stop = stopAfter
			b.mu.Unlock()
		} else {
			b.mu.Unlock()
			stopAfter()
		}
	}

	return ch, cleanup
}

// TryLock 尝试以指定租期获取进程内互斥锁，内置随机持有者令牌防过期误删新锁并惰性回收已过期锁键。
func (b *MemoryBus) TryLock(_ context.Context, key string, ttl time.Duration) (func(), bool, error) {
	release, _, ok, err := b.acquire(key, ttl)
	return release, ok, err
}

// acquire 在取得锁时直接返回本次凭据，避免解锁后回读到其他持有者的凭据。
func (b *MemoryBus) acquire(key string, ttl time.Duration) (func(), string, bool, error) {
	cleanKey := strings.TrimSpace(key)
	if cleanKey == "" {
		return func() {}, "", false, errors.New("进程内互斥锁键名不能为空")
	}
	if ttl <= 0 {
		return func() {}, "", false, errors.New("进程内互斥锁租期必须大于 0")
	}
	token, err := generateLockToken()
	if err != nil {
		return func() {}, "", false, err
	}

	b.lockMu.Lock()
	now := time.Now()
	for k, entry := range b.locks {
		if !entry.expiresAt.After(now) {
			delete(b.locks, k)
		}
	}
	if entry, exists := b.locks[cleanKey]; exists && entry.expiresAt.After(now) {
		b.lockMu.Unlock()
		return func() {}, "", false, nil
	}
	b.locks[cleanKey] = memoryLockEntry{
		token:     token,
		expiresAt: now.Add(ttl),
	}
	b.lockMu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			b.lockMu.Lock()
			if cur, exists := b.locks[cleanKey]; exists && cur.token == token {
				delete(b.locks, cleanKey)
			}
			b.lockMu.Unlock()
		})
	}
	return release, token, true, nil
}

// ActiveLockCountForTest 返回当前锁表内尚存键总数（仅供单测校验过期锁键惰性回收无泄漏）。
func (b *MemoryBus) ActiveLockCountForTest() int {
	b.lockMu.Lock()
	defer b.lockMu.Unlock()
	return len(b.locks)
}

// Close 优雅关闭所有活跃订阅通道并解绑全部上下文监听回调。
func (b *MemoryBus) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	var stops []func() bool
	for topic, subs := range b.subscribers {
		for ch, e := range subs {
			if e != nil && e.stop != nil {
				stops = append(stops, e.stop)
			}
			close(ch)
		}
		delete(b.subscribers, topic)
	}
	b.mu.Unlock()
	for _, stopFn := range stops {
		stopFn()
	}
	return nil
}
