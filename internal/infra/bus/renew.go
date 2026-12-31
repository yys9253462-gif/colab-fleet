package bus

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// LockLease 表示一枚支持失锁感知的分布式互斥锁租约句柄。
// 当锁因续租失败/易主、超过最长持有上限、总线关闭、关联上下文取消或主动释放而失效时，
// Lost() 返回的通道会立即关闭，供调用方即时停止受锁保护的临界工作并杜绝双主脑裂。
type LockLease interface {
	// Release 幂等停止后台续租、关闭失锁通知通道并释放底层互斥锁。
	Release()
	// Lost 返回只读失锁通知通道；租约仍有效时保持打开，失锁或释放后立即关闭。
	Lost() <-chan struct{}
}

// LeaseLocker 由支持失锁感知的自动续租锁实现提供。
type LeaseLocker interface {
	TryLockLease(ctx context.Context, key string, ttl, maxHold time.Duration) (lease LockLease, acquired bool, err error)
}

// RenewingLocker 由支持自动续租的锁实现提供：持有期间按 ttl/3 周期续期，直到释放或达到 maxHold 上限。
// 用于单轮耗时可能超过租期的后台任务（保活扫描、启动态巡检），防止锁过期后另一实例或下一轮重复执行。
type RenewingLocker interface {
	TryLockRenewing(ctx context.Context, key string, ttl, maxHold time.Duration) (release func(), acquired bool, err error)
}

// TryLockLease 在实现支持时获取带失锁通知的自动续租锁句柄；
// 若底层仅实现旧版 RenewingLocker 或基础 DistLock，则平滑包装为支持上下文取消与超时失锁通知的租约句柄。
func TryLockLease(ctx context.Context, l DistLock, key string, ttl, maxHold time.Duration) (LockLease, bool, error) {
	if l == nil {
		return nil, false, errors.New("互斥锁实现未初始化")
	}
	if ll, ok := l.(LeaseLocker); ok {
		return ll.TryLockLease(ctx, key, ttl, maxHold)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if rl, ok := l.(RenewingLocker); ok {
		rel, acquired, err := rl.TryLockRenewing(ctx, key, ttl, maxHold)
		if err != nil || !acquired {
			return nil, acquired, err
		}
		return newFallbackLease(ctx, rel, maxHold), true, nil
	}
	rel, acquired, err := l.TryLock(ctx, key, ttl)
	if err != nil || !acquired {
		return nil, acquired, err
	}
	effectiveTTL := ttl
	if maxHold > 0 && maxHold < effectiveTTL {
		effectiveTTL = maxHold
	}
	return newFallbackLease(ctx, rel, effectiveTTL), true, nil
}

// TryLockRenewing 在实现支持时获取自动续租锁，否则退化为普通 TryLock。
// 保留既有返回签名以完全兼容现有调用方；需要监听失锁信号的新调用方应使用 TryLockLease。
func TryLockRenewing(ctx context.Context, l DistLock, key string, ttl, maxHold time.Duration) (func(), bool, error) {
	if l == nil {
		return func() {}, false, errors.New("互斥锁实现未初始化")
	}
	if rl, ok := l.(RenewingLocker); ok {
		return rl.TryLockRenewing(ctx, key, ttl, maxHold)
	}
	if ll, ok := l.(LeaseLocker); ok {
		lease, acquired, err := ll.TryLockLease(ctx, key, ttl, maxHold)
		if err != nil || !acquired || lease == nil {
			return func() {}, acquired, err
		}
		return lease.Release, true, nil
	}
	return l.TryLock(ctx, key, ttl)
}

type renewOutcome int

const (
	renewOK        renewOutcome = iota // 续租成功，锁仍归当前持有者所有
	renewRetryable                     // 暂态通信异常，未超过已知租期截止点前允许重试
	renewLost                          // 锁已易主、过期、总线关闭或客户端永久关闭，立即判定失锁
)

type renewingLease struct {
	releaseOnce sync.Once
	releaseFn   func()
	lostCh      chan struct{}
	lostOnce    sync.Once
}

func (l *renewingLease) Release() {
	if l == nil {
		return
	}
	l.releaseOnce.Do(func() {
		l.markLost()
		if l.releaseFn != nil {
			l.releaseFn()
		}
	})
}

func (l *renewingLease) Lost() <-chan struct{} {
	if l == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return l.lostCh
}

func (l *renewingLease) markLost() {
	if l == nil {
		return
	}
	l.lostOnce.Do(func() {
		close(l.lostCh)
	})
}

// newFallbackLease 为仅实现基础 DistLock/旧版 RenewingLocker 的外部桩构造零常驻协程的失锁通知包装器。
func newFallbackLease(ctx context.Context, releaseFn func(), expireAfter time.Duration) LockLease {
	lease := &renewingLease{
		lostCh: make(chan struct{}),
	}
	var (
		stopAfter func() bool
		timer     *time.Timer
	)
	if ctx != nil && ctx.Done() != nil {
		stopAfter = context.AfterFunc(ctx, lease.markLost)
	}
	if expireAfter > 0 {
		timer = time.AfterFunc(expireAfter, lease.markLost)
	}
	lease.releaseFn = func() {
		if stopAfter != nil {
			stopAfter()
		}
		if timer != nil {
			timer.Stop()
		}
		if releaseFn != nil {
			releaseFn()
		}
	}
	return lease
}

// deriveBusContext 派生同时响应父上下文取消与总线 closeCh 关闭的子上下文。
// cancel 为非阻塞取消函数；cleanup 会触发取消并等待轻量桥接协程完全退出，确保零协程残留。
func deriveBusContext(parent context.Context, closeCh <-chan struct{}) (context.Context, context.CancelFunc, func()) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	if closeCh == nil {
		return ctx, cancel, cancel
	}
	select {
	case <-closeCh:
		cancel()
		return ctx, cancel, cancel
	default:
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-closeCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			cancel()
			<-done
		})
	}
	return ctx, cancel, cleanup
}

type renewalConfig struct {
	ctx           context.Context
	busCloseCh    <-chan struct{}
	ttl           time.Duration
	maxHold       time.Duration
	leaseDeadline time.Time
	onDone        func()
	extend        func(callCtx context.Context) renewOutcome
}

func stopAndDrainTimer(t *time.Timer) {
	if t == nil {
		return
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

// startRenewal 启动受管续租协程并返回关联失锁通知通道与非阻塞停止函数。
// 在锁易主、持续断连耗尽租期、达到 maxHold 上限、总线关闭、ctx 取消或主动停止时，
// 均立即关闭 Lost() 通道并退出协程（通过 onDone 归还 WaitGroup）。
func startRenewal(cfg renewalConfig) (*renewingLease, func()) {
	// 将最小续租下限设为 10ms，兼顾 30ms~150ms 短租期可按 ttl/3 正常续租，同时保持极短已过期锁（如 1ms）自然过期不复活。
	interval := cfg.ttl / 3
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	renewCtx, renewCancel, cleanupBusCtx := deriveBusContext(cfg.ctx, cfg.busCloseCh)
	lease := &renewingLease{
		lostCh: make(chan struct{}),
	}
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			close(stopCh)
			renewCancel()
		})
	}

	leaseDeadline := cfg.leaseDeadline
	if leaseDeadline.IsZero() {
		leaseDeadline = time.Now().Add(cfg.ttl)
	}

	go func() {
		defer func() {
			lease.markLost()
			cleanupBusCtx()
			if cfg.onDone != nil {
				cfg.onDone()
			}
		}()

		initialRemaining := time.Until(leaseDeadline)
		if initialRemaining <= 0 || renewCtx.Err() != nil {
			return
		}

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		expiryTimer := time.NewTimer(initialRemaining)
		defer stopAndDrainTimer(expiryTimer)

		var (
			maxHoldTimer *time.Timer
			maxHoldCh    <-chan time.Time
		)
		if cfg.maxHold > 0 {
			maxHoldTimer = time.NewTimer(cfg.maxHold)
			defer stopAndDrainTimer(maxHoldTimer)
			maxHoldCh = maxHoldTimer.C
		}

		for {
			select {
			case <-stopCh:
				return
			case <-renewCtx.Done():
				return
			case <-maxHoldCh:
				// 超过最长持有上限停止续租并立即触发失锁通知，防止卡死持有者永久占锁。
				return
			case <-expiryTimer.C:
				// 连续续租未能成功并耗尽当前已知租期，远端锁已可能易主，立即判定失锁退出。
				return
			case <-ticker.C:
				remaining := time.Until(leaseDeadline)
				if remaining <= 0 || renewCtx.Err() != nil {
					return
				}
				callTimeout := defaultRedisUnlockTimeout
				if remaining < callTimeout {
					callTimeout = remaining
				}
				callCtx, callCancel := context.WithTimeout(renewCtx, callTimeout)
				attemptStart := time.Now()
				outcome := cfg.extend(callCtx)
				callCancel()

				switch outcome {
				case renewOK:
					leaseDeadline = attemptStart.Add(cfg.ttl)
					nextRemaining := time.Until(leaseDeadline)
					if nextRemaining <= 0 {
						return
					}
					stopAndDrainTimer(expiryTimer)
					expiryTimer.Reset(nextRemaining)
				case renewLost:
					return
				case renewRetryable:
					if renewCtx.Err() != nil || !time.Now().Before(leaseDeadline) {
						return
					}
				}
			}
		}
	}()

	return lease, stop
}

// TryLockLease 获取进程内互斥锁并返回支持失锁通知的自动续租句柄；
// 续租协程纳入 MemoryBus.wg 统一管理，响应 ctx.Done() 与总线 Close()。
func (b *MemoryBus) TryLockLease(ctx context.Context, key string, ttl, maxHold time.Duration) (LockLease, bool, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	var closeCh <-chan struct{}
	if b != nil {
		b.mu.Lock()
		if !b.closed && b.closeCh == nil {
			b.closeCh = make(chan struct{})
		}
		closeCh = b.closeCh
		b.mu.Unlock()
	}
	cleanKey := strings.TrimSpace(key)
	release, token, acquiredAt, ok, err := b.acquire(cleanKey, ttl, true)
	if err != nil || !ok {
		return nil, ok, err
	}

	lease, stop := startRenewal(renewalConfig{
		ctx:           ctx,
		busCloseCh:    closeCh,
		ttl:           ttl,
		maxHold:       maxHold,
		leaseDeadline: acquiredAt.Add(ttl),
		onDone:        b.wg.Done,
		extend: func(_ context.Context) renewOutcome {
			if b.isClosed() {
				return renewLost
			}
			b.lockMu.Lock()
			defer b.lockMu.Unlock()
			cur, exists := b.locks[cleanKey]
			if !exists || cur.token != token || !cur.expiresAt.After(time.Now()) {
				return renewLost
			}
			cur.expiresAt = time.Now().Add(ttl)
			b.locks[cleanKey] = cur
			return renewOK
		},
	})
	lease.releaseFn = func() {
		stop()
		release()
	}
	return lease, true, nil
}

// TryLockRenewing 进程内锁的自动续租版本（保留既有签名，底层复用 TryLockLease 的失锁与停机收敛机制）。
func (b *MemoryBus) TryLockRenewing(ctx context.Context, key string, ttl, maxHold time.Duration) (func(), bool, error) {
	lease, ok, err := b.TryLockLease(ctx, key, ttl, maxHold)
	if err != nil || !ok || lease == nil {
		return func() {}, ok, err
	}
	return lease.Release, true, nil
}

// SharedRateCounter 提供跨实例共享的固定窗口计数（多副本网关共享每把密钥的每分钟限额）。
type SharedRateCounter interface {
	// IncrWindow 对 key 在当前 window 窗口内计数加一，返回加一后的计数与窗口剩余时长。
	IncrWindow(ctx context.Context, key string, window time.Duration) (count int64, remaining time.Duration, err error)
}

// SharedSlidingRateLimiter 提供跨实例原子的精确滑动窗口限流能力，与网关进程内环形滑动窗口保持一致的准入与 Retry-After 语义。
type SharedSlidingRateLimiter interface {
	// AllowSlidingWindow 判断 key 在最近 window 滑动窗口内是否允许本次请求（上限 limit）；
	// 允许时原子记录本次请求并返回 allowed=true, retryAfter=0；
	// 拒绝时不消耗配额，返回 allowed=false 与最早可重试等待时长 retryAfter。
	AllowSlidingWindow(ctx context.Context, key string, limit int, window time.Duration) (allowed bool, retryAfter time.Duration, err error)
}
