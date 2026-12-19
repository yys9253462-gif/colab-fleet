// 本文件封装单次任务的共享拨号器池（代际防回写、并发建连合并、引用计数延迟关闭）、已确认分配的运行时补释和提供方报错转换。
package racer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// defaultEvictCloseTimeout 被驱逐的共享拨号器若仍有在途请求未返回，超过此兜底宽限后强制关闭底层连接，
// 宽限须高于异步分配等待周期（常见 35~75 秒、异步等待上限 95~120 秒），避免同节点他路故障误断健康异步开机请求。
const defaultEvictCloseTimeout = 150 * time.Second

type pooledDialer struct {
	nodeID     string
	gen        uint64
	dial       DialFunc
	closeFn    func() error
	refs       int
	retired    bool
	closed     bool
	evictTimer *time.Timer
	closeOnce  sync.Once
}

func (d *pooledDialer) closeUnderlying() {
	if d == nil {
		return
	}
	d.closeOnce.Do(func() {
		if d.evictTimer != nil {
			d.evictTimer.Stop()
		}
		if d.closeFn != nil {
			_ = d.closeFn()
		}
	})
}

// dialerLease 表示单路探测协程对某代共享代理拨号器的借用租约，协程退出时必须调用 release 归还引用计数。
type dialerLease struct {
	pool    *dialerPool
	entry   *pooledDialer
	dial    DialFunc
	gen     uint64
	relOnce sync.Once
}

func (l *dialerLease) release() {
	if l == nil || l.pool == nil || l.entry == nil {
		return
	}
	l.relOnce.Do(func() {
		l.pool.releaseEntry(l.entry)
	})
}

type inflightDial struct {
	nodeID   string
	gen      uint64
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	canceled bool
	entry    *pooledDialer
	err      error
}

// dialerPool 管理单次抢卡任务期间按需创建与静态回退的全部代理拨号器：
// 1. 按 nodeID 使用 singleflight 合并同轮并发建连，杜绝多账号重复建连浪费套接字；
// 2. 按 nodeID 维护递增代际编号 gen，建连期间若触发驱逐绝不将旧代坏拨号器回写活跃表；
// 3. evict 时仅移出活跃表并标记弃用，通过引用计数等待同轮健康在途使用者全部释放（或兜底超时）后再关闭，杜绝暴力切断雪崩；
// 4. 任务结束 closeAll 时 100% 关闭全部活跃、弃用及未领用拨号器实现零泄漏。
type dialerPool struct {
	mu            sync.Mutex
	closed        bool
	evictTimeout  time.Duration
	gens          map[string]uint64
	active        map[string]*pooledDialer
	inflight      map[string]*inflightDial
	retired       map[*pooledDialer]struct{}
	evictedStatic map[string]bool
	unusedClosers map[string]func() error
	closers       []func() error
	seenCl        map[string]struct{}
}

func newDialerPool() *dialerPool {
	return &dialerPool{
		evictTimeout:  defaultEvictCloseTimeout,
		gens:          make(map[string]uint64),
		active:        make(map[string]*pooledDialer),
		inflight:      make(map[string]*inflightDial),
		retired:       make(map[*pooledDialer]struct{}),
		evictedStatic: make(map[string]bool),
		unusedClosers: make(map[string]func() error),
		seenCl:        make(map[string]struct{}),
	}
}

func (p *dialerPool) registerSlotClosers(slots []RegionExitSlot) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, sl := range slots {
		for _, cand := range sl.Candidates {
			if cand.Close == nil {
				continue
			}
			cleanID := strings.TrimSpace(cand.NodeID)
			if cleanID != "" && cand.Dial != nil && cand.OpenDialer == nil {
				// 静态拨号器在被首次领用前暂存关闭钩子，领用后转交 pooledDialer 按引用计数统一管理，避免重复关闭。
				if _, exists := p.unusedClosers[cleanID]; !exists {
					p.unusedClosers[cleanID] = cand.Close
				}
				continue
			}
			key := "slot:" + cleanID
			if _, ok := p.seenCl[key]; !ok {
				p.seenCl[key] = struct{}{}
				p.closers = append(p.closers, cand.Close)
			}
		}
	}
}

func (p *dialerPool) currentGenLocked(nodeID string) uint64 {
	if p.gens[nodeID] == 0 {
		p.gens[nodeID] = 1
	}
	return p.gens[nodeID]
}

// acquireDial 兼容仅需拨号函数的轻量调用点（如单测直接验证建连取消分类）。
func (p *dialerPool) acquireDial(ctx context.Context, cand *RegionCandidate) (DialFunc, error) {
	lease, err := p.acquireLease(ctx, cand)
	if err != nil {
		return nil, err
	}
	if lease == nil {
		return nil, nil
	}
	dial := lease.dial
	lease.release()
	return dial, nil
}

// acquireLease 借用指定代理节点的当前活跃拨号器租约（带 singleflight 并发合并、代际校验与引用计数）。
func (p *dialerPool) acquireLease(ctx context.Context, cand *RegionCandidate) (*dialerLease, error) {
	lease, _, err := p.acquireLeaseWithGen(ctx, cand)
	return lease, err
}

// acquireLeaseWithGen 与 acquireLease 相同，但建连失败时同步返回本次尝试对应的拨号器代际编号，
// 供上层在熔断驱逐时精确传入 expectedGen，避免传入 0 绕过代际保护误杀新一代健康拨号器。
func (p *dialerPool) acquireLeaseWithGen(ctx context.Context, cand *RegionCandidate) (*dialerLease, uint64, error) {
	if cand == nil || cand.IsDirect {
		return nil, 0, nil
	}
	nodeID := strings.TrimSpace(cand.NodeID)
	if nodeID == "" {
		if cand.Dial != nil {
			return &dialerLease{dial: cand.Dial}, 0, nil
		}
		if cand.OpenDialer == nil {
			return nil, 0, nil
		}
		nodeID = "anon-proxy"
	}

	// 静态拨号器路径（无 OpenDialer）：同样纳入活跃表、引用计数与驱逐管理，避免被驱逐后继续复用坏连接。
	if cand.OpenDialer == nil {
		if cand.Dial == nil {
			return nil, 0, nil
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, 0, context.Canceled
		}
		gen := p.currentGenLocked(nodeID)
		if entry, ok := p.active[nodeID]; ok && !entry.retired {
			entry.refs++
			p.mu.Unlock()
			return &dialerLease{pool: p, entry: entry, dial: entry.dial, gen: entry.gen}, entry.gen, nil
		}
		if p.evictedStatic[nodeID] && cand.Close != nil {
			p.mu.Unlock()
			return nil, gen, &ProxyRouteError{Message: "代理拨号器已驱逐关闭"}
		}
		closeFn := cand.Close
		if unused, ok := p.unusedClosers[nodeID]; ok {
			closeFn = unused
			delete(p.unusedClosers, nodeID)
		}
		entry := &pooledDialer{
			nodeID:  nodeID,
			gen:     gen,
			dial:    cand.Dial,
			closeFn: closeFn,
			refs:    1,
		}
		p.active[nodeID] = entry
		p.mu.Unlock()
		return &dialerLease{pool: p, entry: entry, dial: entry.dial, gen: entry.gen}, entry.gen, nil
	}

	// 动态懒建连路径（带 singleflight 与代际防回写）：最多尝试两代以应对建连瞬间恰好被驱逐的竞态。
	var lastGen uint64
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, lastGen, err
		}

		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, lastGen, context.Canceled
		}
		if entry, ok := p.active[nodeID]; ok && !entry.retired {
			entry.refs++
			p.mu.Unlock()
			return &dialerLease{pool: p, entry: entry, dial: entry.dial, gen: entry.gen}, entry.gen, nil
		}

		curGen := p.currentGenLocked(nodeID)
		lastGen = curGen
		call := p.inflight[nodeID]
		if call == nil || call.gen != curGen || call.canceled {
			callCtx, callCancel := context.WithCancel(context.Background())
			call = &inflightDial{
				nodeID:  nodeID,
				gen:     curGen,
				done:    make(chan struct{}),
				cancel:  callCancel,
				waiters: 1,
			}
			p.inflight[nodeID] = call
			go p.runSingleflightDial(nodeID, cand, callCtx, call)
		} else {
			call.waiters++
		}
		callGen := call.gen
		lastGen = callGen
		p.mu.Unlock()

		select {
		case <-ctx.Done():
			p.detachWaiter(call)
			return nil, callGen, ctx.Err()
		case <-call.done:
			p.detachWaiter(call)
		}

		if err := ctx.Err(); err != nil {
			return nil, callGen, err
		}
		if call.err != nil {
			if errors.Is(call.err, errDialerStaleGeneration) && attempt == 0 {
				continue
			}
			return nil, callGen, call.err
		}
		if call.entry == nil {
			return nil, callGen, &ProxyRouteError{Message: "代理拨号器初始化返回空句柄"}
		}

		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, callGen, context.Canceled
		}
		if !call.entry.retired && p.active[nodeID] == call.entry {
			call.entry.refs++
			p.mu.Unlock()
			return &dialerLease{pool: p, entry: call.entry, dial: call.entry.dial, gen: call.entry.gen}, call.entry.gen, nil
		}
		p.mu.Unlock()
		// 共享租约已被同轮其他请求熔断，不在本轮绕过冷却重连。
		return nil, callGen, &ProxyRouteError{Message: "当前共享代理已熔断，请换用备用出口"}
	}
	return nil, lastGen, &ProxyRouteError{Message: "代理节点拨号器处于频繁驱逐重建中"}
}

var errDialerStaleGeneration = errors.New("代理拨号器建连期间代际已变更")

func (p *dialerPool) detachWaiter(call *inflightDial) {
	if call == nil {
		return
	}
	p.mu.Lock()
	call.waiters--
	shouldCancel := call.waiters <= 0 && !call.canceled
	if shouldCancel {
		call.canceled = true
		if p.inflight[call.nodeID] == call {
			delete(p.inflight, call.nodeID)
		}
	}
	p.mu.Unlock()
	if shouldCancel && call.cancel != nil {
		call.cancel()
	}
}

func (p *dialerPool) runSingleflightDial(nodeID string, cand *RegionCandidate, callCtx context.Context, call *inflightDial) {
	defer call.cancel()
	dial, closeFn, err := cand.OpenDialer(callCtx)
	if err != nil {
		classified := err
		if callCtx.Err() != nil {
			classified = callCtx.Err()
		} else if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			classified = &ProxyRouteError{Message: err.Error()}
		}
		p.mu.Lock()
		if p.inflight[nodeID] == call {
			delete(p.inflight, nodeID)
		}
		call.err = classified
		close(call.done)
		p.mu.Unlock()
		return
	}

	var closeObsolete func() error
	p.mu.Lock()
	if p.inflight[nodeID] == call {
		delete(p.inflight, nodeID)
	}
	switch {
	case p.closed || call.canceled:
		call.err = context.Canceled
		closeObsolete = closeFn
	case p.gens[nodeID] != call.gen:
		// 建连期间该节点已发生驱逐（代际递增），绝不将旧代拨号器回写活跃缓存，立即丢弃并关闭。
		call.err = errDialerStaleGeneration
		closeObsolete = closeFn
	case p.active[nodeID] != nil && !p.active[nodeID].retired:
		call.entry = p.active[nodeID]
		closeObsolete = closeFn
	default:
		entry := &pooledDialer{
			nodeID:  nodeID,
			gen:     call.gen,
			dial:    dial,
			closeFn: closeFn,
		}
		p.active[nodeID] = entry
		call.entry = entry
	}
	close(call.done)
	p.mu.Unlock()

	if closeObsolete != nil {
		_ = closeObsolete()
	}
}

func (p *dialerPool) releaseEntry(entry *pooledDialer) {
	if entry == nil {
		return
	}
	var shouldClose bool
	p.mu.Lock()
	if entry.refs > 0 {
		entry.refs--
	}
	if entry.refs == 0 && entry.retired && !entry.closed {
		entry.closed = true
		delete(p.retired, entry)
		shouldClose = true
	}
	p.mu.Unlock()
	if shouldClose {
		entry.closeUnderlying()
	}
}

func (p *dialerPool) forceCloseRetired(entry *pooledDialer) {
	if entry == nil {
		return
	}
	var shouldClose bool
	p.mu.Lock()
	if entry.retired && !entry.closed {
		entry.closed = true
		delete(p.retired, entry)
		shouldClose = true
	}
	p.mu.Unlock()
	if shouldClose {
		entry.closeUnderlying()
	}
}

// evict 在代理节点熔断时推进代际并将对应拨号器标记弃用、移出活跃表（阻止后续新请求复用）。
// 若仍有同轮其他健康账号在使用该拨号器（refs > 0），绝不暴力同步关闭，待最后一个在途使用者释放或兜底超时后再关闭；
// 若传入 expectedGen > 0 且当前活跃拨号器已是更新一代，则忽略晚到旧错，防止误逐新一代健康拨号器。
func (p *dialerPool) evict(nodeID string, expectedGen uint64) {
	p.evictInternal(nodeID, expectedGen, true)
}

// evictForRefresh 用于槽位周期刷新时按需驱逐已移除或配置变更的节点拨号器，不永久拉黑后续重新上线的静态节点。
func (p *dialerPool) evictForRefresh(nodeID string) {
	p.evictInternal(nodeID, 0, false)
}

func (p *dialerPool) evictInternal(nodeID string, expectedGen uint64, markStaticEvicted bool) {
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" {
		return
	}
	var closeNow *pooledDialer
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	entry := p.active[cleanID]
	if entry != nil {
		if expectedGen > 0 && entry.gen != expectedGen {
			p.mu.Unlock()
			return
		}
		p.gens[cleanID] = max(p.gens[cleanID], entry.gen) + 1
		entry.retired = true
		delete(p.active, cleanID)
		if markStaticEvicted {
			p.evictedStatic[cleanID] = true
		} else {
			delete(p.evictedStatic, cleanID)
		}
		if entry.refs == 0 {
			entry.closed = true
			closeNow = entry
		} else {
			p.retired[entry] = struct{}{}
			timeout := p.evictTimeout
			if timeout <= 0 {
				timeout = defaultEvictCloseTimeout
			}
			entry.evictTimer = time.AfterFunc(timeout, func() {
				p.forceCloseRetired(entry)
			})
		}
	} else {
		// 即使尚未进入活跃表（例如建连阶段失败或正有旧代并发建连在飞），也推进代际阻断旧代回写。
		cur := p.currentGenLocked(cleanID)
		if expectedGen == 0 || cur == expectedGen {
			p.gens[cleanID] = cur + 1
		}
		if markStaticEvicted {
			p.evictedStatic[cleanID] = true
		} else {
			delete(p.evictedStatic, cleanID)
		}
	}
	p.mu.Unlock()

	if closeNow != nil {
		closeNow.closeUnderlying()
	}
}

func (p *dialerPool) closeAll() {
	p.mu.Lock()
	p.closed = true
	var toCloseEntries []*pooledDialer
	for _, entry := range p.active {
		if entry != nil && !entry.closed {
			entry.retired = true
			entry.closed = true
			toCloseEntries = append(toCloseEntries, entry)
		}
	}
	for entry := range p.retired {
		if entry != nil && !entry.closed {
			entry.closed = true
			toCloseEntries = append(toCloseEntries, entry)
		}
	}
	var toCancel []context.CancelFunc
	for _, call := range p.inflight {
		if call != nil && call.cancel != nil {
			toCancel = append(toCancel, call.cancel)
		}
	}
	list := make([]func() error, 0, len(p.closers)+len(p.unusedClosers))
	list = append(list, p.closers...)
	for _, fn := range p.unusedClosers {
		if fn != nil {
			list = append(list, fn)
		}
	}
	p.closers = nil
	clear(p.active)
	clear(p.retired)
	clear(p.inflight)
	clear(p.unusedClosers)
	clear(p.seenCl)
	p.mu.Unlock()

	for _, cancel := range toCancel {
		cancel()
	}
	for _, entry := range toCloseEntries {
		entry.closeUnderlying()
	}
	for _, fn := range list {
		if fn != nil {
			_ = fn()
		}
	}
}

// 释放需要独立于抢卡取消。原生 CLI 还要等待同账号的创建回执落盘，再执行停机和两轮清单核实。
func (s *Service) releaseWithGuard(parentCtx context.Context, req ReleaseRequest) (bool, error) {
	base := context.Background()
	if parentCtx != nil {
		base = context.WithoutCancel(parentCtx)
	}
	timeout := 15 * time.Second
	if (req.CLISessionName != "" || req.ManagedCLI) && req.Mode == "live" {
		timeout = 3 * time.Minute
	}
	if s.IsShuttingDown() {
		log.Printf("[星穹二代] 停机期间仍在执行云端运行时释放（账号=%s，端点=%s，超时=%v）", req.AccountID, req.ColabEndpoint, timeout)
	}
	relCtx, cancel := context.WithTimeout(base, timeout)
	defer cancel()
	return s.allocator.Release(relCtx, req)
}

// releaseWithBudget 用于后台补查收尾路径释放迟到实例：在单次释放上限与上层总预算/停机取消之间取较早者，
// 防止 90 秒后台补查预算被剥离取消后阻塞达 3 分钟以上导致占锁超时或停机卡死。
func (s *Service) releaseWithBudget(budgetCtx context.Context, req ReleaseRequest) (bool, error) {
	base := budgetCtx
	if base == nil {
		base = context.Background()
	}
	timeout := 15 * time.Second
	if (req.CLISessionName != "" || req.ManagedCLI) && req.Mode == "live" {
		timeout = 3 * time.Minute
	}
	if s.IsShuttingDown() {
		log.Printf("[星穹二代] 停机期间后台补查正在释放云端运行时（账号=%s，端点=%s，预算感知超时=%v）", req.AccountID, req.ColabEndpoint, timeout)
	}
	relCtx, cancel := context.WithTimeout(base, timeout)
	defer cancel()
	return s.allocator.Release(relCtx, req)
}

// parseGoogleRPCOperationError 从已脱敏错误文本中识别谷歌后台异步创建操作错误（如「Colab 创建失败 (Google RPC 9): ...」），
// 返回 RPC 状态码与冒号后原始说明，避免原文夹带 context deadline exceeded 时被误判为本地或出口代理超时。
func parseGoogleRPCOperationError(text string) (int, string, bool) {
	lower := strings.ToLower(text)
	const marker = "colab 创建失败 (google rpc "
	idx := strings.Index(lower, marker)
	if idx < 0 {
		return 0, "", false
	}
	rest := text[idx+len(marker):]
	closeParen := strings.IndexByte(rest, ')')
	if closeParen <= 0 {
		return 0, "", false
	}
	code, err := strconv.Atoi(strings.TrimSpace(rest[:closeParen]))
	if err != nil {
		return 0, "", false
	}
	msg := strings.TrimSpace(rest[closeParen+1:])
	msg = strings.TrimPrefix(msg, ":")
	msg = strings.TrimPrefix(msg, "：")
	return code, strings.TrimSpace(msg), true
}

// formatGoogleRPCOperationErrorCN 将谷歌云端异步创建操作返回的 RPC 状态码与说明转换为清晰简体中文语义，
// 绝不因云端内部重试文案包含 context deadline exceeded 而误翻为本地或出口代理超时。
func formatGoogleRPCOperationErrorCN(code int, msg string, isNoCapacity, isTooManyHint bool) string {
	lower := strings.ToLower(strings.TrimSpace(msg))
	isTooMany := isTooManyHint ||
		strings.Contains(lower, "too many") ||
		strings.Contains(lower, "maximum number of") ||
		strings.Contains(lower, "maximum runtime") ||
		strings.Contains(lower, "maximum assignment") ||
		strings.Contains(lower, "active runtime") ||
		strings.Contains(lower, "active assignment") ||
		strings.Contains(lower, "assignment limit") ||
		strings.Contains(lower, "runtime limit") ||
		strings.Contains(lower, "concurrent runtime") ||
		strings.Contains(lower, "max runtime") ||
		strings.Contains(lower, "max assignment")
	isNoCap := isNoCapacity || code == 8 || code == 14 ||
		(!isTooMany && (strings.Contains(lower, "resource_exhausted") ||
			strings.Contains(lower, "no_runtimes") ||
			strings.Contains(lower, "no runtimes") ||
			strings.Contains(lower, "no available") ||
			strings.Contains(lower, "no capacity") ||
			strings.Contains(lower, "out of capacity")))
	switch {
	case isNoCap:
		if code > 0 {
			return fmt.Sprintf("谷歌云端返回无库存（Google RPC %d）", code)
		}
		return "谷歌云端返回无库存"
	case isTooMany:
		if code > 0 {
			return fmt.Sprintf("谷歌云端报告账号活跃实例数量已达上限（Google RPC %d）", code)
		}
		return "谷歌云端报告账号活跃实例数量已达上限"
	case strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timed out"):
		if code > 0 {
			return fmt.Sprintf("谷歌云端创建操作超时未完成（Google RPC %d，代理通道正常）", code)
		}
		return "谷歌云端创建操作超时未完成（代理通道正常）"
	default:
		if code > 0 {
			return fmt.Sprintf("谷歌云端创建操作失败（Google RPC %d）", code)
		}
		return "谷歌云端创建操作失败"
	}
}

// formatProbeError 优先按结构化谷歌云端操作错误（*colab.RuntimeOperationError）生成准确中文提示，
// 入口前置排除待核对哨兵与代理断流错误避免组合错误被覆写语义，其余错误回落到基于文本的 FormatProbeErrorCN 清洗。
func formatProbeError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		return SanitizeErrorText(err.Error(), 220)
	}
	if isProxyFailedErr(err) {
		var proxyErr *ProxyRouteError
		if errors.As(err, &proxyErr) {
			return FormatProbeErrorCN("代理出口：" + proxyErr.Error())
		}
		return FormatProbeErrorCN("代理出口：" + colab.ErrCLIProxyFailed.Error())
	}
	var opErr *colab.RuntimeOperationError
	if errors.As(err, &opErr) {
		if errors.Is(err, colab.ErrNoCapacity) && opErr.HasReason("NO_RUNTIMES") {
			if opErr.Code > 0 {
				return fmt.Sprintf("谷歌云端返回无库存（Google RPC %d / NO_RUNTIMES）", opErr.Code)
			}
			return "谷歌云端返回无库存（NO_RUNTIMES）"
		}
		if errors.Is(err, colab.ErrTooManyAssignments) {
			if opErr.Code > 0 {
				return fmt.Sprintf("谷歌云端报告账号活跃实例数量已达上限（Google RPC %d）", opErr.Code)
			}
			return "谷歌云端报告账号活跃实例数量已达上限"
		}
		return formatGoogleRPCOperationErrorCN(opErr.Code, opErr.Message, errors.Is(err, colab.ErrNoCapacity), false)
	}
	return FormatProbeErrorCN(err.Error())
}

// FormatProbeErrorCN 将谷歌机房 503/400/403/429 等冗长英文报错清洗为简洁清晰的简体中文提示，同时执行敏感信息脱敏。
func FormatProbeErrorCN(raw string) string {
	sanitized := SanitizeErrorText(raw, 220)
	if strings.Contains(sanitized, "谷歌机房分配") && strings.Contains(sanitized, "等待超时") {
		return sanitized
	}
	if code, msg, ok := parseGoogleRPCOperationError(sanitized); ok {
		return formatGoogleRPCOperationErrorCN(code, msg, false, false)
	}
	lower := strings.ToLower(sanitized)
	switch {
	case (strings.Contains(lower, "代理") || strings.Contains(lower, "proxy")) &&
		(strings.Contains(lower, "503") || strings.Contains(lower, "service unavailable")):
		return "代理出口暂时不可用（503）"
	case strings.Contains(lower, "http 503") || strings.Contains(lower, "503 service unavailable"):
		return "目标机房当前无空闲显卡库存（503）"
	case strings.Contains(lower, "400") && (strings.Contains(lower, "accelerator") || strings.Contains(lower, "bad request") || strings.Contains(lower, "invalid") || strings.Contains(lower, "unsupported")):
		return "当前账号暂不支持所选显卡档位或机型参数（400），建议核对账号订阅档位或更换显卡优先级"
	case strings.Contains(lower, "not available in your country") || strings.Contains(lower, "geo") || strings.Contains(lower, "地区受限"):
		return "当前出口所在国家/地区受谷歌服务限制（403），已建议切换其他推荐地区"
	case strings.Contains(lower, "quota") || strings.Contains(lower, "usage limit") || strings.Contains(lower, "billing"):
		return "账号算力配额不足或计费状态受限，请核查计算单元余额与订阅状态"
	case strings.Contains(lower, "401") || strings.Contains(lower, "unauthenticated") || strings.Contains(lower, "invalid_grant"):
		return "账号授权令牌已失效，请前往账号管理重新完成开放授权"
	case strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "i/o timeout") || strings.Contains(lower, "timed out"):
		return "连接目标机房或出口代理超时"
	case strings.Contains(lower, "tls handshake") || strings.Contains(lower, "x509:") || strings.Contains(lower, "sslerror"):
		return "安全传输握手失败，建议排查代理节点连通性或切换其他国家线路"
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "connection reset") || strings.Contains(lower, "broken pipe") || strings.Contains(lower, "unexpected eof") || lower == "eof":
		return "远端连接被中断或拒绝"
	case strings.Contains(lower, "no such host") || strings.Contains(lower, "lookup "):
		return "域名解析失败，请检查服务器网络或代理节点配置"
	default:
		return sanitized
	}
}
