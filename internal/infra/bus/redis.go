// 包 bus 提供基于 go-redis/v9 的 Redis 分布式事件发布订阅总线与原子防误删分布式互斥锁。
package bus

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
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

// 编译期断言两种实现均满足完整 Bus 接口契约。
var (
	_ Bus = (*MemoryBus)(nil)
	_ Bus = (*RedisBus)(nil)

	_ RenewingLocker    = (*MemoryBus)(nil)
	_ RenewingLocker    = (*RedisBus)(nil)
	_ SharedRateCounter = (*RedisBus)(nil)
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

// incrWindowScript 使用服务端时钟按窗口分桶计数，首行开启命令级复制兼容 Redis 5/6，
// 以单键哈希隔离相邻窗口防止临界串计数，并依据键的真实剩余生命周期返回退避毫秒数。
var incrWindowScript = redis.NewScript(`
if redis.replicate_commands then
	redis.replicate_commands()
end
local now = redis.call("TIME")
local ms = tonumber(now[1]) * 1000 + math.floor(tonumber(now[2]) / 1000)
local window = tonumber(ARGV[1])
local bucket = string.format("%.0f", math.floor(ms / window))
local rem = window - (ms % window)
local curBucket = redis.call("HGET", KEYS[1], "bucket")
local count
if curBucket ~= bucket then
	redis.call("HSET", KEYS[1], "bucket", bucket, "count", 1)
	redis.call("PEXPIRE", KEYS[1], rem)
	count = 1
else
	count = redis.call("HINCRBY", KEYS[1], "count", 1)
	if count == 1 then
		redis.call("HSET", KEYS[1], "bucket", bucket)
	end
end
local pttl = redis.call("PTTL", KEYS[1])
if pttl <= 0 or pttl > window then
	redis.call("PEXPIRE", KEYS[1], rem)
	pttl = redis.call("PTTL", KEYS[1])
	if pttl <= 0 or pttl > window then
		pttl = rem
	end
end
return {count, pttl}
`)

// RedisBus 基于 go-redis/v9 实现跨实例实时事件广播与原子分布式互斥锁。
type RedisBus struct {
	client        redis.UniversalClient
	prefix        string
	ownsClient    bool
	reconnectBase time.Duration
	reconnectMax  time.Duration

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
		return nil, fmt.Errorf("连接 Redis 分布式总线失败（%s）：%v", MaskRedisURL(cleaned), err)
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

// ParseAndValidateRedisURL 校验 Redis 连接地址协议与格式（拦截控制字符、不支持的协议，并对解析报错严格脱敏）。
func ParseAndValidateRedisURL(rawURL string) (*redis.Options, error) {
	cleaned := strings.TrimSpace(rawURL)
	if cleaned == "" {
		return nil, ErrInvalidRedisURL
	}
	if strings.ContainsAny(cleaned, "\r\n\x00 ") {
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
	if scheme != "unix" && strings.TrimSpace(parsed.Hostname()) == "" {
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
func MaskRedisURL(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err == nil && parsed.Scheme == "unix" && strings.HasPrefix(parsed.Path, "/") {
		return "unix://" + parsed.Path
	}
	if err != nil || parsed.Host == "" {
		return "<invalid-redis-url>"
	}
	if parsed.User == nil && strings.Contains(parsed.Path, "@") {
		return "<invalid-redis-url>"
	}
	if parsed.User != nil {
		return fmt.Sprintf("%s://***:***@%s%s", parsed.Scheme, parsed.Host, parsed.Path)
	}
	return fmt.Sprintf("%s://%s%s", parsed.Scheme, parsed.Host, parsed.Path)
}

func (b *RedisBus) isClosed() bool {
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
		return errors.New("Redis 分布式总线未初始化或已关闭")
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

// Publish 通过 Redis Pub/Sub 向指定主题跨实例广播实时事件。
func (b *RedisBus) Publish(ctx context.Context, topic string, payload []byte) error {
	cleanTopic := strings.TrimSpace(topic)
	if cleanTopic == "" {
		return errors.New("广播事件的主题名称不能为空")
	}
	if b.isClosed() {
		return nil
	}
	if err := b.client.Publish(ctx, b.eventChannel(cleanTopic), payload).Err(); err != nil {
		return fmt.Errorf("通过 Redis 发布事件至主题 %s 失败: %w", cleanTopic, err)
	}
	return nil
}

// Subscribe 订阅指定主题，返回带缓冲的只读事件通道与幂等取消函数；底层连接中断时自动指数退避重连。
// 通过 lifecycleMu 读锁严格与 Close 互斥，杜绝停机瞬间并发订阅触发 WaitGroup 复用 panic。
func (b *RedisBus) Subscribe(ctx context.Context, topic string) (<-chan Event, func()) {
	ch := make(chan Event, defaultRedisChannelBufSize)
	cleanTopic := strings.TrimSpace(topic)
	if cleanTopic == "" {
		close(ch)
		return ch, func() {}
	}

	b.lifecycleMu.RLock()
	if b.closed || b.isClosed() {
		b.lifecycleMu.RUnlock()
		close(ch)
		return ch, func() {}
	}
	b.wg.Add(1)
	b.lifecycleMu.RUnlock()

	subCtx, subCancel := context.WithCancel(ctx)
	var cancelOnce sync.Once
	cancel := func() {
		cancelOnce.Do(subCancel)
	}

	go func() {
		defer cancel()
		b.runSubscribeLoop(subCtx, cleanTopic, ch)
	}()
	return ch, cancel
}

func (b *RedisBus) runSubscribeLoop(ctx context.Context, topic string, out chan Event) {
	defer b.wg.Done()
	defer close(out)

	channelName := b.eventChannel(topic)
	backoff := b.reconnectBase
	if backoff <= 0 {
		backoff = defaultRedisReconnectBase
	}
	maxBackoff := b.reconnectMax
	if maxBackoff < backoff {
		maxBackoff = defaultRedisReconnectMax
	}

	for {
		if ctx.Err() != nil || b.isClosed() {
			return
		}
		pubsub := b.client.Subscribe(ctx, channelName)
		_, subErr := pubsub.ReceiveTimeout(ctx, 3*time.Second)
		if subErr != nil {
			_ = pubsub.Close()
			if !b.waitReconnect(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}

		// 订阅握手成功后重置退避计时。
		backoff = b.reconnectBase
		if backoff <= 0 {
			backoff = defaultRedisReconnectBase
		}

		msgCh := pubsub.Channel(redis.WithChannelSize(64))
		disconnected := false
		for !disconnected {
			select {
			case <-ctx.Done():
				_ = pubsub.Close()
				return
			case <-b.closeCh:
				_ = pubsub.Close()
				return
			case msg, ok := <-msgCh:
				if !ok {
					disconnected = true
					break
				}
				if msg == nil {
					continue
				}
				deliverNonBlocking(out, Event{
					Topic:     topic,
					Payload:   []byte(msg.Payload),
					Timestamp: time.Now().UTC(),
				})
			}
		}
		_ = pubsub.Close()
		if !b.waitReconnect(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, maxBackoff)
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

func deliverNonBlocking(out chan Event, ev Event) {
	select {
	case out <- ev:
	default:
		// 慢消费者场景丢弃最旧一帧再投递，严防反向阻塞订阅重连协程。
		select {
		case <-out:
		default:
		}
		select {
		case out <- ev:
		default:
		}
	}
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
	if b.isClosed() {
		return func() {}, false, errors.New("分布式总线已关闭，无法获取互斥锁")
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
			unlockCtx, cancel := context.WithTimeout(context.Background(), defaultRedisUnlockTimeout)
			defer cancel()
			_, _ = b.releaseLockByToken(unlockCtx, fullKey, token)
		})
	}
	return release, true, nil
}

// TryLockRenewing 获取跨实例分布式锁并在持有期间按 ttl/3 周期以令牌校验续期。
func (b *RedisBus) TryLockRenewing(ctx context.Context, key string, ttl, maxHold time.Duration) (func(), bool, error) {
	cleanKey := strings.TrimSpace(key)
	if cleanKey == "" {
		return func() {}, false, errors.New("分布式互斥锁键名不能为空")
	}
	if ttl < time.Millisecond {
		return func() {}, false, errors.New("分布式互斥锁租期不能小于 1 毫秒")
	}
	if b.isClosed() {
		return func() {}, false, errors.New("分布式总线已关闭，无法获取互斥锁")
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
	stop := startRenewal(ttl, maxHold, func() bool {
		if b.isClosed() {
			return false
		}
		rctx, cancel := context.WithTimeout(context.Background(), defaultRedisUnlockTimeout)
		defer cancel()
		res, rErr := extendLockScript.Run(rctx, b.client, []string{fullKey}, token, ttl.Milliseconds()).Int64()
		// 网络抖动时继续尝试下一次续期；明确返回 0 表示锁已易主。
		return rErr != nil || res > 0
	})
	var once sync.Once
	release := func() {
		once.Do(func() {
			stop()
			unlockCtx, cancel := context.WithTimeout(context.Background(), defaultRedisUnlockTimeout)
			defer cancel()
			_, _ = b.releaseLockByToken(unlockCtx, fullKey, token)
		})
	}
	return release, true, nil
}

// IncrWindow 实现跨实例共享的固定窗口计数，返回当前窗口计数与键的真实剩余生命周期。
func (b *RedisBus) IncrWindow(ctx context.Context, key string, window time.Duration) (int64, time.Duration, error) {
	if b == nil || b.client == nil || b.isClosed() {
		return 0, 0, errors.New("分布式总线已关闭")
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

// releaseLockByToken 执行 Lua 令牌比对原子解锁，返回本次是否真正删除了锁键。
func (b *RedisBus) releaseLockByToken(ctx context.Context, fullKey, token string) (bool, error) {
	res, err := releaseLockScript.Run(ctx, b.client, []string{fullKey}, token).Int64()
	if err != nil {
		return false, err
	}
	return res > 0, nil
}

// Close 优雅终止全部活跃订阅协程并释放由自身创建的 Redis 连接池。
// 先持 lifecycleMu 写锁置位 closed 并关闭 closeCh，再解锁等待 WaitGroup 归零，确保与 Subscribe 绝对互斥零竞态。
func (b *RedisBus) Close() error {
	var closeErr error
	b.closeOnce.Do(func() {
		b.lifecycleMu.Lock()
		b.closed = true
		close(b.closeCh)
		b.lifecycleMu.Unlock()

		b.wg.Wait()
		if b.ownsClient && b.client != nil {
			closeErr = b.client.Close()
		}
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
