// 包 bus 提供可插拔的事件发布订阅总线与互斥锁抽象（单机默认零依赖内存实现，集群可切键值中间件）。
package bus

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrBusClosed 表示事件总线已关闭，后续探测、发布、加锁与同步订阅均应显式失败。
var ErrBusClosed = errors.New("事件总线已关闭")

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

// ReadySubscriber 由支持同步等待底层订阅握手就绪的事件总线实现提供。
// 与异步重连的 EventBus.Subscribe 不同，SubscribeReady 在底层订阅真正生效后才返回，
// 可消除「先订阅再读取历史回放」窗口内的毫秒级漏事件竞态。
type ReadySubscriber interface {
	SubscribeReady(ctx context.Context, topic string) (<-chan Event, func(), error)
}

// SubscribeReady 在总线支持 ReadySubscriber 时同步等待底层订阅建立后再返回；
// 若传入自定义轻量 EventBus 未实现该接口，则校验入参后平滑回退至 Subscribe。
func SubscribeReady(ctx context.Context, eb EventBus, topic string) (<-chan Event, func(), error) {
	if eb == nil {
		ch := make(chan Event)
		close(ch)
		return ch, func() {}, errors.New("事件总线未初始化")
	}
	if rs, ok := eb.(ReadySubscriber); ok {
		return rs.SubscribeReady(ctx, topic)
	}
	cleanTopic := strings.TrimSpace(topic)
	if cleanTopic == "" {
		ch := make(chan Event)
		close(ch)
		return ch, func() {}, errors.New("订阅事件的主题名称不能为空")
	}
	if ctx != nil && ctx.Err() != nil {
		ch := make(chan Event)
		close(ch)
		return ch, func() {}, ctx.Err()
	}
	ch, cancel := eb.Subscribe(ctx, cleanTopic)
	return ch, cancel, nil
}

// DistLock 定义防多实例重复保活与重复对账的互斥锁接口。
type DistLock interface {
	TryLock(ctx context.Context, key string, ttl time.Duration) (release func(), acquired bool, err error)
}

type memorySubEntry struct {
	pipe *priorityPipe
	stop func() bool
}

type memoryLockEntry struct {
	token     string
	expiresAt time.Time
}

// MemoryBus 是单机零依赖模式下的内存事件总线与进程内互斥锁实现。
// 锁获取顺序约定：始终先持 mu（读锁或写锁），必要时再持 lockMu，严禁反向加锁。
type MemoryBus struct {
	mu          sync.RWMutex
	subscribers map[string]map[*priorityPipe]*memorySubEntry
	lockMu      sync.Mutex
	locks       map[string]memoryLockEntry
	closed      bool

	discarded            atomic.Uint64
	lastProtectedWarnSec atomic.Int64
	closeOnce            sync.Once
	closeCh              chan struct{}
	wg                   sync.WaitGroup
}

// NewMemoryBus 创建内存版事件总线与互斥锁实例。
func NewMemoryBus() *MemoryBus {
	return &MemoryBus{
		subscribers: make(map[string]map[*priorityPipe]*memorySubEntry),
		locks:       make(map[string]memoryLockEntry),
		closeCh:     make(chan struct{}),
	}
}

func (b *MemoryBus) isClosed() bool {
	if b == nil {
		return true
	}
	b.mu.RLock()
	closed := b.closed
	b.mu.RUnlock()
	return closed
}

// Ping 探测单机内存总线健康状态；总线关闭后返回包含 ErrBusClosed 的明确错误，与 RedisBus 保持一致契约。
func (b *MemoryBus) Ping(_ context.Context) error {
	if b == nil || b.isClosed() {
		return fmt.Errorf("内存%w", ErrBusClosed)
	}
	return nil
}

// Publish 向指定主题广播事件（慢消费者采用非阻塞丢弃最旧策略，绝不反压主协程）。
// 空主题或总线关闭后返回明确错误，与 RedisBus 保持一致契约。
func (b *MemoryBus) Publish(_ context.Context, topic string, payload []byte) error {
	if b == nil {
		return fmt.Errorf("内存%w", ErrBusClosed)
	}
	cleanTopic := strings.TrimSpace(topic)
	if cleanTopic == "" {
		return errors.New("广播事件的主题名称不能为空")
	}
	ev := Event{
		Topic:     cleanTopic,
		Payload:   append([]byte(nil), payload...),
		Timestamp: time.Now().UTC(),
	}
	prio := classifyEventPriority(ev.Topic, ev.Payload)
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return fmt.Errorf("事件发布失败：%w", ErrBusClosed)
	}
	subs := b.subscribers[cleanTopic]
	for _, sub := range subs {
		// 单向优先队列保底投递：严格保证并发消费者 FIFO 顺序，绝不让普通高频日志顶掉受保护/高危/控制事件。
		sub.pipe.enqueueWithPriority(ev, prio, func(dropped Event, protected bool) {
			b.discarded.Add(1)
			if protected && shouldLogThrottled(&b.lastProtectedWarnSec, 10) {
				slog.Warn("内存事件总线慢消费者积压严重，被迫淘汰受保护事件", "topic", dropped.Topic, "discarded_total", b.discarded.Load())
			}
		})
	}
	return nil
}

// DiscardedEvents 返回慢订阅累计淘汰的旧事件数。
func (b *MemoryBus) DiscardedEvents() uint64 { return b.discarded.Load() }

// Subscribe 订阅指定主题并返回一个只读事件通道与取消订阅清理函数。
// 采用 Go 1.21+ context.AfterFunc 注册取消回调并在主动 cancel 或总线关闭时解绑，彻底杜绝匿名常驻协程泄漏。
func (b *MemoryBus) Subscribe(ctx context.Context, topic string) (<-chan Event, func()) {
	ch, cleanup, _ := b.subscribeInternal(ctx, topic, false)
	return ch, cleanup
}

// SubscribeReady 同步完成内存主题订阅注册并返回只读事件通道；总线关闭、主题为空或上下文已取消时返回错误。
func (b *MemoryBus) SubscribeReady(ctx context.Context, topic string) (<-chan Event, func(), error) {
	return b.subscribeInternal(ctx, topic, true)
}

func (b *MemoryBus) subscribeInternal(ctx context.Context, topic string, failOnCancelledCtx bool) (<-chan Event, func(), error) {
	cleanTopic := strings.TrimSpace(topic)
	closedCh := func() chan Event {
		c := make(chan Event)
		close(c)
		return c
	}
	if b == nil {
		return closedCh(), func() {}, fmt.Errorf("内存%w", ErrBusClosed)
	}
	if cleanTopic == "" {
		return closedCh(), func() {}, errors.New("订阅事件的主题名称不能为空")
	}
	if ctx != nil && ctx.Err() != nil {
		if failOnCancelledCtx {
			return closedCh(), func() {}, ctx.Err()
		}
		return closedCh(), func() {}, nil
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return closedCh(), func() {}, fmt.Errorf("内存%w", ErrBusClosed)
	}
	pipe := newPriorityPipe(channelBufSizeForTopic(cleanTopic))
	entry := &memorySubEntry{pipe: pipe}
	if b.subscribers == nil {
		b.subscribers = make(map[string]map[*priorityPipe]*memorySubEntry)
	}
	if b.subscribers[cleanTopic] == nil {
		b.subscribers[cleanTopic] = make(map[*priorityPipe]*memorySubEntry)
	}
	b.subscribers[cleanTopic][pipe] = entry
	b.mu.Unlock()

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			b.mu.Lock()
			var stopFn func() bool
			var toClose *priorityPipe
			if subs := b.subscribers[cleanTopic]; subs != nil {
				if e, ok := subs[pipe]; ok {
					stopFn = e.stop
					toClose = e.pipe
					delete(subs, pipe)
				}
				if len(subs) == 0 {
					delete(b.subscribers, cleanTopic)
				}
			}
			b.mu.Unlock()
			if stopFn != nil {
				stopFn()
			}
			if toClose != nil {
				toClose.close()
			}
		})
	}

	if ctx != nil && ctx.Done() != nil {
		stopAfter := context.AfterFunc(ctx, cleanup)
		b.mu.Lock()
		if subs := b.subscribers[cleanTopic]; subs != nil && subs[pipe] == entry {
			entry.stop = stopAfter
			b.mu.Unlock()
		} else {
			b.mu.Unlock()
			stopAfter()
		}
	}

	return pipe.channel(), cleanup, nil
}

// TryLock 尝试以指定租期获取进程内互斥锁，内置随机持有者令牌防过期误删新锁并惰性回收已过期锁键。
func (b *MemoryBus) TryLock(ctx context.Context, key string, ttl time.Duration) (func(), bool, error) {
	if ctx != nil && ctx.Err() != nil {
		return func() {}, false, ctx.Err()
	}
	release, _, _, ok, err := b.acquire(key, ttl, false)
	return release, ok, err
}

// acquire 在取得锁时直接返回本次凭据与获取时刻，避免解锁后回读到其他持有者的凭据。
// 当 trackWorker 为 true 时，在持 b.mu.RLock() 期间同步登记 b.wg.Add(1)，保证与 Close 的绝对互斥零竞态。
func (b *MemoryBus) acquire(key string, ttl time.Duration, trackWorker bool) (func(), string, time.Time, bool, error) {
	if b == nil {
		return func() {}, "", time.Time{}, false, fmt.Errorf("无法获取进程内互斥锁：%w", ErrBusClosed)
	}
	cleanKey := strings.TrimSpace(key)
	if cleanKey == "" {
		return func() {}, "", time.Time{}, false, errors.New("进程内互斥锁键名不能为空")
	}
	if ttl <= 0 {
		return func() {}, "", time.Time{}, false, errors.New("进程内互斥锁租期必须大于 0")
	}
	token, err := generateLockToken()
	if err != nil {
		return func() {}, "", time.Time{}, false, err
	}

	b.mu.RLock()
	if b.closed {
		b.mu.RUnlock()
		return func() {}, "", time.Time{}, false, fmt.Errorf("无法获取进程内互斥锁：%w", ErrBusClosed)
	}

	b.lockMu.Lock()
	if b.locks == nil {
		b.locks = make(map[string]memoryLockEntry)
	}
	now := time.Now()
	for k, entry := range b.locks {
		if !entry.expiresAt.After(now) {
			delete(b.locks, k)
		}
	}
	if entry, exists := b.locks[cleanKey]; exists && entry.expiresAt.After(now) {
		b.lockMu.Unlock()
		b.mu.RUnlock()
		return func() {}, "", time.Time{}, false, nil
	}
	b.locks[cleanKey] = memoryLockEntry{
		token:     token,
		expiresAt: now.Add(ttl),
	}
	b.lockMu.Unlock()

	if trackWorker {
		b.wg.Add(1)
	}
	b.mu.RUnlock()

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
	return release, token, now, true, nil
}

// ActiveLockCountForTest 返回当前锁表内尚存键总数（仅供单测校验过期锁键惰性回收无泄漏）。
func (b *MemoryBus) ActiveLockCountForTest() int {
	b.lockMu.Lock()
	defer b.lockMu.Unlock()
	return len(b.locks)
}

// Close 优雅关闭所有活跃订阅通道、解绑上下文监听回调，并通知且等待全部进程内续租协程安全退出。
func (b *MemoryBus) Close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	if b.closeCh != nil {
		b.closeOnce.Do(func() {
			close(b.closeCh)
		})
	}
	var stops []func() bool
	var pipes []*priorityPipe
	for topic, subs := range b.subscribers {
		for pipe, e := range subs {
			if e != nil && e.stop != nil {
				stops = append(stops, e.stop)
			}
			pipes = append(pipes, pipe)
		}
		delete(b.subscribers, topic)
	}
	b.mu.Unlock()
	for _, stopFn := range stops {
		stopFn()
	}
	for _, pipe := range pipes {
		pipe.close()
	}
	b.wg.Wait()
	return nil
}
