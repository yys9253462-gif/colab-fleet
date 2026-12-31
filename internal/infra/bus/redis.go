// 包 bus 提供基于 go-redis/v9 的 Redis 分布式事件发布订阅总线与原子防误删分布式互斥锁。
package bus

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	defaultRedisPrefix         = "colab_nexus"
	defaultRedisReconnectBase  = 200 * time.Millisecond
	defaultRedisReconnectMax   = 5 * time.Second
	defaultRedisUnlockTimeout  = 3 * time.Second
	defaultRedisChannelBufSize = 128
)

// Bus 组合事件发布订阅总线、分布式互斥锁与健康验活能力，单机默认 MemoryBus，集群自动切换 RedisBus。
type Bus interface {
	EventBus
	DistLock
	Ping(ctx context.Context) error
}

// 编译期断言两种实现均满足完整 Bus 及扩展能力接口契约。
var (
	_ Bus = (*MemoryBus)(nil)
	_ Bus = (*RedisBus)(nil)

	_ RenewingLocker    = (*MemoryBus)(nil)
	_ RenewingLocker    = (*RedisBus)(nil)
	_ LeaseLocker       = (*MemoryBus)(nil)
	_ LeaseLocker       = (*RedisBus)(nil)
	_ ReadySubscriber          = (*MemoryBus)(nil)
	_ ReadySubscriber          = (*RedisBus)(nil)
	_ SharedRateCounter        = (*RedisBus)(nil)
	_ SharedSlidingRateLimiter = (*RedisBus)(nil)
	_ DiscardedCounter         = (*MemoryBus)(nil)
	_ DiscardedCounter  = (*RedisBus)(nil)
	_ ReconnectNotifier = (*RedisBus)(nil)
)

// ErrInvalidRedisURL 表示传入的 Redis 连接地址格式或协议非法。
var ErrInvalidRedisURL = errors.New("Redis 连接地址无效，仅支持 redis://、rediss:// 或 unix:// 协议")

// releaseLockScript 通过 Lua 原子比对持有者令牌后再删除锁，彻底杜绝过期锁误删其他实例持有的新锁。
var releaseLockScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0
`)

// extendLockScript 仅在仍由本持有者令牌持有时续期，防止为他人锁续租。
var extendLockScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return 0
`)

// incrWindowScript 使用服务端时钟按单调窗口分桶计数，首行开启命令级复制兼容 Redis 5/6，
// 以单键哈希隔离相邻窗口防止临界串计数；仅在窗口号单调前进时重置计数，时钟回拨或主从切换滞后绝不清零已消耗配额。
var incrWindowScript = redis.NewScript(`
if redis.replicate_commands then
	redis.replicate_commands()
end
local now = redis.call("TIME")
local ms = tonumber(now[1]) * 1000 + math.floor(tonumber(now[2]) / 1000)
local window = tonumber(ARGV[1])
local bucketNum = math.floor(ms / window)
local bucket = string.format("%.0f", bucketNum)
local rem = window - (ms % window)
local curBucket = redis.call("HGET", KEYS[1], "bucket")
local curBucketNum = tonumber(curBucket)
local count
local fallbackTTL = rem
if not curBucketNum or bucketNum > curBucketNum then
	redis.call("HSET", KEYS[1], "bucket", bucket, "count", 1)
	redis.call("PEXPIRE", KEYS[1], rem)
	count = 1
else
	count = redis.call("HINCRBY", KEYS[1], "count", 1)
	if count == 1 then
		redis.call("HSET", KEYS[1], "bucket", curBucket)
	end
	if bucketNum < curBucketNum then
		fallbackTTL = window
	end
end
local pttl = redis.call("PTTL", KEYS[1])
if pttl <= 0 or pttl > window then
	redis.call("PEXPIRE", KEYS[1], fallbackTTL)
	pttl = redis.call("PTTL", KEYS[1])
	if pttl <= 0 or pttl > window then
		pttl = fallbackTTL
	end
end
return {count, pttl}
`)

// allowSlidingWindowScript 使用 Redis 服务端时钟与有序集合（ZSET）实现跨实例原子滑动窗口限流：
// 1）首行调用 redis.replicate_commands() 兼容 Redis 5/6 非确定性 TIME 后写操作；
// 2）若服务端时钟短时回拨落后于集合内最新样本时间戳，取 max(nowMs, maxMs) 保护已消耗配额不被清零或提前释放；
// 3）按严格开区间 (-inf, effNow - window) 淘汰过期记录，与网关进程内环形滑动窗口 evictBefore(< cutoff) 语义完全一致；
// 4）超限时按 rank = count - limit 定位需过期的最旧有效样本计算精确 Retry-After（支持配额动态下调），且拒绝请求不入集合；
// 5）允许时写入唯一成员并刷新键过期时间，保证空闲键自动回收。
var allowSlidingWindowScript = redis.NewScript(`
if redis.replicate_commands then
	redis.replicate_commands()
end
local now = redis.call("TIME")
local nowMs = tonumber(now[1]) * 1000 + math.floor(tonumber(now[2]) / 1000)
local window = tonumber(ARGV[1])
local limit = tonumber(ARGV[2])
local nonce = ARGV[3]
local effNow = nowMs
local latest = redis.call("ZREVRANGE", KEYS[1], 0, 0, "WITHSCORES")
if latest and latest[2] then
	local maxMs = tonumber(latest[2])
	if maxMs and maxMs > effNow then
		effNow = maxMs
	end
end
local cutoff = effNow - window
local cutoffBound = "(" .. string.format("%.0f", cutoff)
redis.call("ZREMRANGEBYSCORE", KEYS[1], "-inf", cutoffBound)
local count = tonumber(redis.call("ZCARD", KEYS[1]))
if count >= limit then
	local rank = count - limit
	local oldest = redis.call("ZRANGE", KEYS[1], rank, rank, "WITHSCORES")
	local waitMs = window
	if oldest and oldest[2] then
		local oldestMs = tonumber(oldest[2])
		if oldestMs then
			waitMs = (oldestMs + window) - effNow
		end
	end
	if waitMs < 1 then
		waitMs = 1
	end
	if waitMs > window then
		waitMs = window
	end
	redis.call("PEXPIRE", KEYS[1], window)
	return {0, waitMs}
end
local member = string.format("%.0f", effNow) .. ":" .. nonce
redis.call("ZADD", KEYS[1], effNow, member)
redis.call("PEXPIRE", KEYS[1], window)
return {1, 0}
`)

// RedisBus 基于 go-redis/v9 实现跨实例实时事件广播与原子分布式互斥锁。
type RedisBus struct {
	client        redis.UniversalClient
	prefix        string
	ownsClient    bool
	reconnectBase time.Duration
	reconnectMax  time.Duration

	slideNonceOnce sync.Once
	slideNonceTag  string
	slideSeq       atomic.Uint64

	discarded             atomic.Uint64
	reconnects            atomic.Uint64
	lastDiscardWarnUnix   atomic.Int64
	lastReconnectWarnUnix atomic.Int64

	reconnectMu    sync.RWMutex
	reconnectHooks map[uint64]func(topic string)
	nextHookID     uint64

	lifecycleMu sync.RWMutex
	closed      bool
	closeOnce   sync.Once
	closeCh     chan struct{}
	wg          sync.WaitGroup
}

// NewBusFromURL 根据连接串自动创建事件总线与互斥锁：
// 连接串为空时返回零依赖单机 MemoryBus；非空时校验并连通 Redis 返回 RedisBus。
func NewBusFromURL(ctx context.Context, redisURL string) (Bus, error) {
	cleaned := strings.TrimSpace(redisURL)
	if cleaned == "" {
		return NewMemoryBus(), nil
	}
	opts, err := ParseAndValidateRedisURL(cleaned)
	if err != nil {
		return nil, err
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = 5 * time.Second
	}
	if opts.ReadTimeout <= 0 {
		opts.ReadTimeout = 5 * time.Second
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = 5 * time.Second
	}
	if opts.PoolSize <= 0 {
		opts.PoolSize = 32
	}

	client := redis.NewClient(opts)
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("连接 Redis 分布式总线失败（%s）：%w", MaskRedisURL(cleaned), err)
	}
	rb := NewRedisBusWithClient(client, defaultRedisPrefix)
	rb.ownsClient = true
	return rb, nil
}

// NewRedisBusWithClient 使用已有 go-redis 客户端构造 RedisBus（便于自定义集群客户端或单测注入）。
func NewRedisBusWithClient(client redis.UniversalClient, prefix string) *RedisBus {
	cleanPrefix := strings.Trim(strings.TrimSpace(prefix), ":")
	if cleanPrefix == "" {
		cleanPrefix = defaultRedisPrefix
	}
	return &RedisBus{
		client:        client,
		prefix:        cleanPrefix,
		ownsClient:    false,
		reconnectBase: defaultRedisReconnectBase,
		reconnectMax:  defaultRedisReconnectMax,
		closeCh:       make(chan struct{}),
	}
}

// hasSuspiciousRedisURLFragmentOrAt 检测连接串是否包含 URL 片段标识 #，
// 或在路径、查询串、片段中残留未转义的 @（典型诱因：数字前缀密码含未转义 #/?// 导致主机构造错位与明文泄露）。
func hasSuspiciousRedisURLFragmentOrAt(cleaned string, parsed *url.URL) bool {
	if strings.Contains(cleaned, "#") || parsed.Fragment != "" || parsed.RawFragment != "" {
		return true
	}
	return strings.Contains(parsed.Path, "@") ||
		strings.Contains(parsed.RawPath, "@") ||
		strings.Contains(parsed.RawQuery, "@") ||
		strings.Contains(parsed.Fragment, "@") ||
		strings.Contains(parsed.RawFragment, "@")
}

// ParseAndValidateRedisURL 校验 Redis 连接地址协议与格式（拦截控制字符、不支持的协议、未转义 #/?/@ 凭据错位，并对解析报错严格脱敏）。
func ParseAndValidateRedisURL(rawURL string) (*redis.Options, error) {
	cleaned := strings.TrimSpace(rawURL)
	if cleaned == "" {
		return nil, ErrInvalidRedisURL
	}
	if strings.ContainsAny(cleaned, "\r\n\t\x00 ") {
		return nil, fmt.Errorf("%w：地址包含非法空白或控制字符", ErrInvalidRedisURL)
	}
	parsed, err := url.Parse(cleaned)
	if err != nil {
		return nil, fmt.Errorf("%w：%s", ErrInvalidRedisURL, sanitizeRedisURLParseError(err))
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "redis" && scheme != "rediss" && scheme != "unix" {
		return nil, fmt.Errorf("%w：不支持的协议类型", ErrInvalidRedisURL)
	}
	if hasSuspiciousRedisURLFragmentOrAt(cleaned, parsed) {
		return nil, fmt.Errorf("%w：连接串包含未转义的特殊字符（若密码含 @、#、?、/ 等字符，请先执行网址百分号编码）", ErrInvalidRedisURL)
	}
	if scheme == "unix" {
		if parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") {
			return nil, fmt.Errorf("%w：连接串套接字路径格式无效", ErrInvalidRedisURL)
		}
	} else if strings.TrimSpace(parsed.Hostname()) == "" {
		return nil, fmt.Errorf("%w：缺少有效主机地址", ErrInvalidRedisURL)
	}
	opts, err := redis.ParseURL(cleaned)
	if err != nil {
		return nil, fmt.Errorf("%w：%s", ErrInvalidRedisURL, sanitizeRedisURLParseError(err))
	}
	return opts, nil
}

// sanitizeRedisURLParseError 将底层连接串解析报错映射为脱敏中文提示，严禁透出原始 *url.Error 或明文密码片段。
func sanitizeRedisURLParseError(err error) string {
	var escErr url.EscapeError
	if errors.As(err, &escErr) {
		return "连接串包含未正确百分号转义的特殊字符（若密码含 %、/、@、#、? 等字符，请先执行网址百分号编码）"
	}
	var hostErr url.InvalidHostError
	if errors.As(err, &hostErr) {
		return "连接串主机名包含非法字符（若密码含特殊字符，请先执行网址百分号编码）"
	}
	inner := err
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		inner = urlErr.Err
	}
	msg := strings.ToLower(inner.Error())
	switch {
	case strings.Contains(msg, "invalid port"):
		return "连接串端口格式无效（若密码含 / 或 : 等字符，请先执行网址百分号编码）"
	case strings.Contains(msg, "invalid userinfo"):
		return "连接串账号密码段格式无效（请对密码中的特殊字符执行网址百分号编码）"
	case strings.Contains(msg, "control character"):
		return "连接串包含非法控制字符"
	case strings.Contains(msg, "invalid database number"):
		return "连接串数据库编号无效（须为非负整数；若密码含 / 请先执行网址百分号编码）"
	case strings.Contains(msg, "unexpected option"), strings.Contains(msg, "invalid ") && strings.Contains(msg, "timeout"):
		return "连接串查询参数格式无效"
	case strings.Contains(msg, "invalid url scheme"):
		return "不支持的协议类型"
	case strings.Contains(msg, "unix"):
		return "连接串套接字路径格式无效"
	default:
		return "连接串格式或参数解析失败（请检查地址、库号与查询参数，并对密码中的特殊字符执行网址百分号编码）"
	}
}

// MaskRedisURL 对 Redis 连接串中的账号密码执行强脱敏，供日志与异常文本安全输出。
// 同步拦截未转义 #、Path/RawQuery/Fragment 含 @ 以及缺失有效主机名的畸形串，杜绝数字前缀密码明文外泄。
func MaskRedisURL(rawURL string) string {
	cleaned := strings.TrimSpace(rawURL)
	if cleaned == "" || strings.ContainsAny(cleaned, "\r\n\t\x00 ") {
		return "<invalid-redis-url>"
	}
	parsed, err := url.Parse(cleaned)
	if err != nil {
		return "<invalid-redis-url>"
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "redis" && scheme != "rediss" && scheme != "unix" {
		return "<invalid-redis-url>"
	}
	if hasSuspiciousRedisURLFragmentOrAt(cleaned, parsed) {
		return "<invalid-redis-url>"
	}
	if scheme == "unix" {
		if parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") {
			return "<invalid-redis-url>"
		}
		if parsed.User != nil {
			return "unix://***:***@" + parsed.Path
		}
		return "unix://" + parsed.Path
	}
	if parsed.Host == "" || strings.TrimSpace(parsed.Hostname()) == "" {
		return "<invalid-redis-url>"
	}
	if parsed.User != nil {
		return fmt.Sprintf("%s://***:***@%s%s", scheme, parsed.Host, parsed.Path)
	}
	return fmt.Sprintf("%s://%s%s", scheme, parsed.Host, parsed.Path)
}

func (b *RedisBus) isClosed() bool {
	if b == nil {
		return true
	}
	if b.closeCh == nil {
		b.lifecycleMu.RLock()
		closed := b.closed
		b.lifecycleMu.RUnlock()
		return closed
	}
	select {
	case <-b.closeCh:
		return true
	default:
		return false
	}
}

func (b *RedisBus) eventChannel(topic string) string {
	return b.prefix + ":ev:" + strings.TrimSpace(topic)
}

func (b *RedisBus) lockKey(key string) string {
	return b.prefix + ":lock:" + strings.TrimSpace(key)
}

// Ping 实时探测 Redis 分布式总线连接健康状态，供 /api/ready 生产就绪探针验活。
func (b *RedisBus) Ping(ctx context.Context) error {
	if b == nil || b.client == nil || b.isClosed() {
		return fmt.Errorf("Redis 分布式总线未初始化或%w", ErrBusClosed)
	}
	pingCtx := ctx
	if pingCtx == nil {
		pingCtx = context.Background()
	}
	var cancel context.CancelFunc
	if _, hasDeadline := pingCtx.Deadline(); !hasDeadline {
		pingCtx, cancel = context.WithTimeout(pingCtx, 2*time.Second)
		defer cancel()
	}
	if err := b.client.Ping(pingCtx).Err(); err != nil {
		return fmt.Errorf("Redis 分布式总线健康探测失败: %w", err)
	}
	return nil
}

// Publish 通过 Redis Pub/Sub 向指定主题跨实例广播实时事件；总线关闭后返回包含 ErrBusClosed 的明确错误。
func (b *RedisBus) Publish(ctx context.Context, topic string, payload []byte) error {
	cleanTopic := strings.TrimSpace(topic)
	if cleanTopic == "" {
		return errors.New("广播事件的主题名称不能为空")
	}
	if b == nil || b.client == nil || b.isClosed() {
		return fmt.Errorf("事件发布失败：%w", ErrBusClosed)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := b.client.Publish(ctx, b.eventChannel(cleanTopic), payload).Err(); err != nil {
		return fmt.Errorf("通过 Redis 发布事件至主题 %s 失败: %w", cleanTopic, err)
	}
	return nil
}

// Subscribe 订阅指定主题，返回带缓冲的只读事件通道与幂等取消函数；底层连接中断时自动指数退避重连。
// 派生上下文同时联动调用方 ctx 与总线 closeCh，确保 Close() 在毫秒级打断任何握手或接收阻塞。
func (b *RedisBus) Subscribe(ctx context.Context, topic string) (<-chan Event, func()) {
	ch, cancel, _ := b.subscribeInternal(ctx, topic, false)
	return ch, cancel
}

// SubscribeReady 订阅指定主题，并同步等待首次 Redis SUBSCRIBE 握手确认及本地消费通道启动完毕后再返回。
// 适用于抢卡实时事件流等需要零漏消息窗口的场景；若首轮握手期间遇总线关闭、上下文取消或建连失败则立即返回错误。
func (b *RedisBus) SubscribeReady(ctx context.Context, topic string) (<-chan Event, func(), error) {
	return b.subscribeInternal(ctx, topic, true)
}

// DiscardedEvents 返回 Redis 订阅慢消费者累计淘汰的事件总数。
func (b *RedisBus) DiscardedEvents() uint64 {
	if b == nil {
		return 0
	}
	return b.discarded.Load()
}

// ReconnectCount 返回 Redis 订阅经历断线后成功重建的累计次数。
func (b *RedisBus) ReconnectCount() uint64 {
	if b == nil {
		return 0
	}
	return b.reconnects.Load()
}

// OnReconnect 注册 Redis 订阅断线重连成功后的补偿回调钩子（返回幂等注销函数）。
func (b *RedisBus) OnReconnect(fn func(topic string)) func() {
	if b == nil || fn == nil {
		return func() {}
	}
	b.reconnectMu.Lock()
	if b.reconnectHooks == nil {
		b.reconnectHooks = make(map[uint64]func(topic string))
	}
	b.nextHookID++
	id := b.nextHookID
	b.reconnectHooks[id] = fn
	b.reconnectMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.reconnectMu.Lock()
			delete(b.reconnectHooks, id)
			b.reconnectMu.Unlock()
		})
	}
}

func (b *RedisBus) notifyReconnectHooks(topic string) {
	if b == nil {
		return
	}
	b.reconnectMu.RLock()
	hooks := make([]func(string), 0, len(b.reconnectHooks))
	for _, fn := range b.reconnectHooks {
		hooks = append(hooks, fn)
	}
	b.reconnectMu.RUnlock()
	for _, fn := range hooks {
		fn(topic)
	}
}

func (b *RedisBus) subscribeInternal(ctx context.Context, topic string, waitReady bool) (<-chan Event, func(), error) {
	cleanTopic := strings.TrimSpace(topic)
	closedCh := func() chan Event {
		c := make(chan Event)
		close(c)
		return c
	}
	if cleanTopic == "" {
		return closedCh(), func() {}, errors.New("订阅事件的主题名称不能为空")
	}
	if b == nil {
		return closedCh(), func() {}, fmt.Errorf("Redis 分布式总线未初始化或%w", ErrBusClosed)
	}
	if waitReady && ctx != nil && ctx.Err() != nil {
		return closedCh(), func() {}, ctx.Err()
	}

	b.lifecycleMu.RLock()
	if b.closed || b.isClosed() {
		b.lifecycleMu.RUnlock()
		return closedCh(), func() {}, fmt.Errorf("订阅失败：%w", ErrBusClosed)
	}
	if waitReady && b.client == nil {
		b.lifecycleMu.RUnlock()
		return closedCh(), func() {}, errors.New("Redis 客户端未初始化，无法建立订阅")
	}
	closeCh := b.closeCh
	b.wg.Add(1)
	b.lifecycleMu.RUnlock()

	pipe := newPriorityPipe(channelBufSizeForTopic(cleanTopic))
	subCtx, subCancel, cleanupBusCtx := deriveBusContext(ctx, closeCh)
	var cancelOnce sync.Once
	cancel := func() {
		cancelOnce.Do(subCancel)
	}

	var firstResult chan error
	if waitReady {
		firstResult = make(chan error, 1)
	}

	go func() {
		defer func() {
			cancel()
			cleanupBusCtx()
			pipe.close()
			b.wg.Done()
		}()
		b.runSubscribeLoop(subCtx, cleanTopic, pipe, firstResult)
	}()

	if !waitReady {
		return pipe.channel(), cancel, nil
	}

	select {
	case err := <-firstResult:
		if err != nil {
			cancel()
			return pipe.channel(), func() {}, err
		}
		return pipe.channel(), cancel, nil
	case <-subCtx.Done():
		cancel()
		if b.isClosed() {
			return pipe.channel(), func() {}, fmt.Errorf("订阅失败：%w", ErrBusClosed)
		}
		if ctx != nil && ctx.Err() != nil {
			return pipe.channel(), func() {}, ctx.Err()
		}
		return pipe.channel(), func() {}, subCtx.Err()
	}
}

func (b *RedisBus) runSubscribeLoop(ctx context.Context, topic string, pipe *priorityPipe, firstResult chan<- error) {
	reportFirst := func(err error) {
		if firstResult == nil {
			return
		}
		select {
		case firstResult <- err:
		default:
		}
		firstResult = nil
	}

	channelName := b.eventChannel(topic)
	backoff := b.reconnectBase
	if backoff <= 0 {
		backoff = defaultRedisReconnectBase
	}
	maxBackoff := b.reconnectMax
	if maxBackoff < backoff {
		maxBackoff = defaultRedisReconnectMax
	}

	hadConnected := false
	for {
		if ctx.Err() != nil || b.isClosed() {
			if b.isClosed() {
				reportFirst(fmt.Errorf("订阅失败：%w", ErrBusClosed))
			} else {
				reportFirst(ctx.Err())
			}
			return
		}
		if b.client == nil {
			reportFirst(errors.New("Redis 客户端未初始化"))
			return
		}

		// 先获取零网络开销的 PubSub 句柄并绑定 ctx 取消即关闭底层连接，
		// 确保 Bus.Close() 或取消订阅可在毫秒级打断 Subscribe 握手与 ReceiveTimeout 阻塞读。
		pubsub := b.client.Subscribe(ctx)
		stopClose := context.AfterFunc(ctx, func() {
			_ = pubsub.Close()
		})
		subErr := pubsub.Subscribe(ctx, channelName)
		if subErr == nil {
			_, subErr = pubsub.ReceiveTimeout(ctx, 3*time.Second)
		}
		if subErr != nil {
			stopClose()
			_ = pubsub.Close()
			if firstResult != nil {
				if b.isClosed() {
					reportFirst(fmt.Errorf("订阅失败：%w", ErrBusClosed))
				} else if ctx.Err() != nil {
					reportFirst(ctx.Err())
				} else {
					reportFirst(fmt.Errorf("建立 Redis 主题 %s 订阅握手失败: %w", topic, subErr))
				}
				return
			}
			if !b.isClosed() && ctx.Err() == nil && shouldLogThrottled(&b.lastReconnectWarnUnix, 10) {
				slog.Warn("Redis 订阅握手失败，正在退避重连", "topic", topic, "backoff", backoff.String(), "error", subErr)
			}
			if !b.waitReconnect(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}

		// 订阅握手成功后重置退避计时，先启动含重订通知的消息消费通道再发出就绪信号，确保零漏消息窗口，
		// 并能捕获 go-redis 内部自动重连后服务端发回的 *redis.Subscription（kind=subscribe）事件。
		backoff = b.reconnectBase
		if backoff <= 0 {
			backoff = defaultRedisReconnectBase
		}
		allCh := pubsub.ChannelWithSubscriptions(redis.WithChannelSize(redisPubSubBufSizeForTopic(topic)))
		reportFirst(nil)

		if hadConnected {
			b.handleSubscriptionReconnected(topic, pipe)
		}
		hadConnected = true

		disconnected := false
		for !disconnected {
			select {
			case <-ctx.Done():
				stopClose()
				_ = pubsub.Close()
				return
			case <-b.closeCh:
				stopClose()
				_ = pubsub.Close()
				return
			case rawMsg, ok := <-allCh:
				if !ok {
					disconnected = true
					break
				}
				switch msg := rawMsg.(type) {
				case *redis.Message:
					if msg == nil {
						continue
					}
					b.deliverToSubscriber(pipe, Event{
						Topic:     topic,
						Payload:   []byte(msg.Payload),
						Timestamp: time.Now().UTC(),
					})
				case *redis.Subscription:
					if msg != nil && strings.EqualFold(msg.Kind, "subscribe") {
						b.handleSubscriptionReconnected(topic, pipe)
					}
				}
			}
		}
		stopClose()
		_ = pubsub.Close()
		if !b.isClosed() && ctx.Err() == nil && shouldLogThrottled(&b.lastReconnectWarnUnix, 10) {
			slog.Warn("Redis 订阅连接已断开，准备退避重连", "topic", topic, "backoff", backoff.String())
		}
		if !b.waitReconnect(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (b *RedisBus) handleSubscriptionReconnected(topic string, pipe *priorityPipe) {
	cnt := b.reconnects.Add(1)
	if shouldLogThrottled(&b.lastReconnectWarnUnix, 5) {
		slog.Warn("Redis 事件总线断线后已重新建立订阅，期间可能漏收事件，已触发重连补偿信号", "topic", topic, "reconnects", cnt)
	}
	b.notifyReconnectHooks(topic)
	if topic == TopicClusterControl {
		if raw, mErr := marshalClusterControl("", ControlClusterReconnected, topic); mErr == nil {
			b.deliverToSubscriber(pipe, Event{
				Topic:     topic,
				Payload:   raw,
				Timestamp: time.Now().UTC(),
			})
		}
	}
}

func (b *RedisBus) waitReconnect(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-b.closeCh:
		return false
	case <-timer.C:
		return true
	}
}

func (b *RedisBus) deliverToSubscriber(pipe *priorityPipe, ev Event) {
	pipe.enqueue(ev, func(dropped Event, protected bool) {
		total := b.discarded.Add(1)
		if shouldLogThrottled(&b.lastDiscardWarnUnix, 10) {
			slog.Warn("Redis 事件总线慢消费者积压，已淘汰事件", "topic", dropped.Topic, "protected", protected, "discarded_total", total)
		}
	})
}

// TryLock 使用原子 SET NX PX 获取跨实例分布式互斥锁，返回的释放函数采用 Lua 脚本校验令牌防误删他人锁。
func (b *RedisBus) TryLock(ctx context.Context, key string, ttl time.Duration) (func(), bool, error) {
	cleanKey := strings.TrimSpace(key)
	if cleanKey == "" {
		return func() {}, false, errors.New("分布式互斥锁键名不能为空")
	}
	if ttl < time.Millisecond {
		return func() {}, false, errors.New("分布式互斥锁租期不能小于 1 毫秒")
	}
	if b == nil || b.client == nil || b.isClosed() {
		return func() {}, false, fmt.Errorf("无法获取分布式互斥锁：%w", ErrBusClosed)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return func() {}, false, err
	}

	token, err := generateLockToken()
	if err != nil {
		return func() {}, false, fmt.Errorf("生成分布式锁随机令牌失败: %w", err)
	}
	fullKey := b.lockKey(cleanKey)
	acquired, err := b.client.SetNX(ctx, fullKey, token, ttl).Result()
	if err != nil {
		return func() {}, false, fmt.Errorf("申请 Redis 分布式互斥锁失败: %w", err)
	}
	if !acquired {
		return func() {}, false, nil
	}

	var once sync.Once
	release := func() {
		once.Do(func() {
			if b.isClosed() || b.client == nil {
				return
			}
			unlockCtx, cancel := context.WithTimeout(context.Background(), defaultRedisUnlockTimeout)
			defer cancel()
			_, _ = b.releaseLockByToken(unlockCtx, fullKey, token)
		})
	}
	return release, true, nil
}

// TryLockLease 获取跨实例分布式锁并返回支持失锁通知的自动续租租约句柄。
// 续租协程纳入 RedisBus.wg 统一管理，响应 ctx.Done() 与总线 Close()；
// 遇锁易主、客户端关闭、超过 maxHold 或持续断连耗尽租期时立即关闭 Lost() 并退出续租协程。
func (b *RedisBus) TryLockLease(ctx context.Context, key string, ttl, maxHold time.Duration) (LockLease, bool, error) {
	cleanKey := strings.TrimSpace(key)
	if cleanKey == "" {
		return nil, false, errors.New("分布式互斥锁键名不能为空")
	}
	if ttl < time.Millisecond {
		return nil, false, errors.New("分布式互斥锁租期不能小于 1 毫秒")
	}
	if b == nil || b.client == nil || b.isClosed() {
		return nil, false, fmt.Errorf("无法获取分布式互斥锁：%w", ErrBusClosed)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	token, err := generateLockToken()
	if err != nil {
		return nil, false, fmt.Errorf("生成分布式锁随机令牌失败: %w", err)
	}
	fullKey := b.lockKey(cleanKey)
	acquiredAt := time.Now()
	acquired, err := b.client.SetNX(ctx, fullKey, token, ttl).Result()
	if err != nil {
		return nil, false, fmt.Errorf("申请 Redis 分布式互斥锁失败: %w", err)
	}
	if !acquired {
		return nil, false, nil
	}

	b.lifecycleMu.RLock()
	if b.closed || b.isClosed() {
		b.lifecycleMu.RUnlock()
		unlockCtx, cancel := context.WithTimeout(context.Background(), defaultRedisUnlockTimeout)
		_, _ = b.releaseLockByToken(unlockCtx, fullKey, token)
		cancel()
		return nil, false, fmt.Errorf("无法获取分布式互斥锁：%w", ErrBusClosed)
	}
	closeCh := b.closeCh
	b.wg.Add(1)
	b.lifecycleMu.RUnlock()

	lease, stop := startRenewal(renewalConfig{
		ctx:           ctx,
		busCloseCh:    closeCh,
		ttl:           ttl,
		maxHold:       maxHold,
		leaseDeadline: acquiredAt.Add(ttl),
		onDone:        b.wg.Done,
		extend: func(callCtx context.Context) renewOutcome {
			if b.isClosed() || b.client == nil {
				return renewLost
			}
			res, rErr := extendLockScript.Run(callCtx, b.client, []string{fullKey}, token, ttl.Milliseconds()).Int64()
			if rErr == nil {
				if res > 0 {
					return renewOK
				}
				// 脚本明确返回 0 表示锁已过期或已易主。
				return renewLost
			}
			if errors.Is(rErr, redis.ErrClosed) || b.isClosed() || strings.Contains(rErr.Error(), "WRONGTYPE") {
				return renewLost
			}
			// 暂态网络抖动允许在当前租期剩余窗口内继续重试；若耗尽租期则由外层 expiryTimer 强制撤权失锁。
			return renewRetryable
		},
	})
	lease.releaseFn = func() {
		stop()
		if b.isClosed() || b.client == nil {
			return
		}
		unlockCtx, cancel := context.WithTimeout(context.Background(), defaultRedisUnlockTimeout)
		defer cancel()
		_, _ = b.releaseLockByToken(unlockCtx, fullKey, token)
	}
	return lease, true, nil
}

// TryLockRenewing 获取跨实例分布式锁并在持有期间按 ttl/3 周期以令牌校验续期（保留既有签名，底层复用 TryLockLease）。
func (b *RedisBus) TryLockRenewing(ctx context.Context, key string, ttl, maxHold time.Duration) (func(), bool, error) {
	lease, ok, err := b.TryLockLease(ctx, key, ttl, maxHold)
	if err != nil || !ok || lease == nil {
		return func() {}, ok, err
	}
	return lease.Release, true, nil
}

// IncrWindow 实现跨实例共享的固定窗口计数，返回当前窗口计数与键的真实剩余生命周期。
func (b *RedisBus) IncrWindow(ctx context.Context, key string, window time.Duration) (int64, time.Duration, error) {
	if b == nil || b.client == nil || b.isClosed() {
		return 0, 0, fmt.Errorf("无法执行限速计数：%w", ErrBusClosed)
	}
	cleanKey := strings.TrimSpace(key)
	if cleanKey == "" {
		return 0, 0, errors.New("限速计数键名不能为空")
	}
	win := window.Milliseconds()
	if win <= 0 {
		return 0, 0, errors.New("计数窗口必须大于 0")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	fullKey := fmt.Sprintf("%s:rate:v3:%s:%d", b.prefix, cleanKey, win)
	vals, err := incrWindowScript.Run(ctx, b.client, []string{fullKey}, win).Int64Slice()
	if err != nil {
		return 0, 0, err
	}
	if len(vals) != 2 {
		return 0, 0, errors.New("限速计数返回格式异常")
	}
	remMs := vals[1]
	if remMs < 1 {
		remMs = 1
	}
	return vals[0], time.Duration(remMs) * time.Millisecond, nil
}

// AllowSlidingWindow 实现跨实例原子精确滑动窗口限流，与网关本地环形滑动窗口保持一致的准入与 Retry-After 语义。
func (b *RedisBus) AllowSlidingWindow(ctx context.Context, key string, limit int, window time.Duration) (bool, time.Duration, error) {
	if b == nil || b.client == nil || b.isClosed() {
		return false, 0, fmt.Errorf("无法执行滑动窗口限流：%w", ErrBusClosed)
	}
	cleanKey := strings.TrimSpace(key)
	if cleanKey == "" {
		return false, 0, errors.New("滑动窗口限流键名不能为空")
	}
	if limit <= 0 {
		return false, 0, errors.New("滑动窗口限流配额必须大于 0")
	}
	win := window.Milliseconds()
	if win <= 0 {
		return false, 0, errors.New("滑动窗口时长必须大于等于 1 毫秒")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	b.slideNonceOnce.Do(func() {
		tok, err := generateLockToken()
		if err != nil || len(tok) < 12 {
			b.slideNonceTag = fmt.Sprintf("n%d", time.Now().UnixNano())
			return
		}
		b.slideNonceTag = tok[:12]
	})
	nonce := fmt.Sprintf("%s-%d", b.slideNonceTag, b.slideSeq.Add(1))
	fullKey := fmt.Sprintf("%s:rate:slide:v1:%s:%d", b.prefix, cleanKey, win)
	vals, err := allowSlidingWindowScript.Run(ctx, b.client, []string{fullKey}, win, limit, nonce).Int64Slice()
	if err != nil {
		return false, 0, err
	}
	if len(vals) != 2 {
		return false, 0, errors.New("滑动窗口限流返回格式异常")
	}
	if vals[0] == 1 {
		return true, 0, nil
	}
	waitMs := vals[1]
	if waitMs < 1 {
		waitMs = 1
	}
	if waitMs > win {
		waitMs = win
	}
	return false, time.Duration(waitMs) * time.Millisecond, nil
}

// releaseLockByToken 执行 Lua 令牌比对原子解锁，返回本次是否真正删除了锁键。
func (b *RedisBus) releaseLockByToken(ctx context.Context, fullKey, token string) (bool, error) {
	res, err := releaseLockScript.Run(ctx, b.client, []string{fullKey}, token).Int64()
	if err != nil {
		return false, err
	}
	return res > 0, nil
}

// Close 优雅终止全部活跃订阅与续租协程并释放由自身创建的 Redis 连接池。
// 先持 lifecycleMu 写锁置位 closed 并关闭 closeCh，再关闭自有连接池以打断在飞请求，最后等待 WaitGroup 归零。
func (b *RedisBus) Close() error {
	if b == nil {
		return nil
	}
	var closeErr error
	b.closeOnce.Do(func() {
		b.lifecycleMu.Lock()
		b.closed = true
		if b.closeCh != nil {
			close(b.closeCh)
		}
		b.lifecycleMu.Unlock()

		if b.ownsClient && b.client != nil {
			closeErr = b.client.Close()
		}
		b.wg.Wait()
	})
	return closeErr
}

func generateLockToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
