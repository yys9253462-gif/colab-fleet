package colab

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

type cliShutdownKey struct{}

// cliVerifiedCancelError 表示已发出的 CLI 申请在被取消后，经连续三次清单与用量核对确认云端无新增实例。
// 供上层通过 VerifiedNoExtra() 鸭子类型识别，避免将核清取消误覆写为待核对。
type cliVerifiedCancelError struct{}

func (*cliVerifiedCancelError) Error() string         { return context.Canceled.Error() }
func (*cliVerifiedCancelError) Unwrap() error         { return context.Canceled }
func (*cliVerifiedCancelError) VerifiedNoExtra() bool { return true }

var _ VerifiedNoExtraError = (*cliVerifiedCancelError)(nil)
var errCLIVerifiedCancel error = &cliVerifiedCancelError{}

// peerPreflightSkippedError 表示同批首个出口预检失败，未实际拨号的同伴出口仅跳过本次探测。
// 既不包装 ErrAllocationPreflight（防触发账号级 30 秒冷却掐断热切），也不包装 ErrCLIProxyFailed（防连坐熔断）。
type peerPreflightSkippedError struct{}

func (*peerPreflightSkippedError) Error() string {
	return "同批首个出口未能完成申请前清单核对，当前出口未拨号跳过"
}
func (*peerPreflightSkippedError) PeerPreflightSkipped() bool { return true }

// ErrAllocationPeerPreflightSkipped 标识同批预检失败时未拨号同伴出口的跳过错误。
var _ PeerPreflightSkippedError = (*peerPreflightSkippedError)(nil)
var ErrAllocationPeerPreflightSkipped error = &peerPreflightSkippedError{}

// cliBatchStopRetryError 在同批设置 StopRetry 时向调用方明确区分「仅抑制换档（无真待核对）」与「同批确有待核对不确定路」，
// 避免上层把正常 503 无库存或 0 字节离线死代理误改写为 ErrRuntimeCleanupUnconfirmed。
type cliBatchStopRetryError struct {
	cause          error
	hasUnconfirmed bool
}

func (e *cliBatchStopRetryError) Error() string        { return e.cause.Error() }
func (e *cliBatchStopRetryError) Unwrap() error        { return e.cause }
func (e *cliBatchStopRetryError) StopRetryOnly() bool  { return !e.hasUnconfirmed }
func (e *cliBatchStopRetryError) HasUnconfirmed() bool { return e.hasUnconfirmed }

// UnconfirmedPeer 为兼容上层既有调用名保留的转发别名，统一收敛至 HasUnconfirmed()。
func (e *cliBatchStopRetryError) UnconfirmedPeer() bool { return e.HasUnconfirmed() }

var _ StopRetryOnlyError = (*cliBatchStopRetryError)(nil)
var _ HasUnconfirmedError = (*cliBatchStopRetryError)(nil)

func wrapBatchStopRetry(cause error, stopRetry, hasUnconfirmed bool) error {
	if cause == nil || !stopRetry {
		return cause
	}
	return &cliBatchStopRetryError{cause: cause, hasUnconfirmed: hasUnconfirmed}
}

// stripProxyFailedMarker 剥离待核对错误上的 ProxyFailed() 标记，供批组未拨号同伴继承账号隔离而不连坐熔断健康代理。
func stripProxyFailedMarker(err error) error {
	var pf ProxyFailedError
	if !errors.As(err, &pf) || !pf.ProxyFailed() {
		return err
	}
	detail := strings.TrimSpace(strings.TrimPrefix(err.Error(), ErrRuntimeCleanupUnconfirmed.Error()))
	detail = strings.TrimLeft(detail, "；：:")
	if detail == "" {
		return ErrRuntimeCleanupUnconfirmed
	}
	return fmt.Errorf("%w；%s", ErrRuntimeCleanupUnconfirmed, detail)
}

// WithCLIAllocationShutdown 保留服务停机信号。首胜只取消新申请，不应同时取消其余申请的核对。
func WithCLIAllocationShutdown(ctx, shutdown context.Context) context.Context {
	ctx = WithCLIAllocationTracking(ctx)
	if shutdown == nil {
		return ctx
	}
	return context.WithValue(ctx, cliShutdownKey{}, shutdown)
}

// 文件锁等待与远端清单分开计时。一次复核最多七次只读命令、两次间隔及两次换路。
const (
	cliReadWindow    = 15 * time.Second
	cliRecheckBudget = 9*cliReadWindow + 8*time.Second
)

// 批组预检中每段只读命令（初始清单、计费基线）各自的时限。迟到卡回收另有独立预算。
var cliPreflightWindow = 20 * time.Second

func cliLifetime(ctx context.Context) context.Context {
	if shutdown, ok := ctx.Value(cliShutdownKey{}).(context.Context); ok {
		return shutdown
	}
	return context.WithoutCancel(ctx)
}

// cliSharedContext 构造脱离单路取消、但保留任务追踪键与停机信号的共享上下文，供批组共享预检使用。
func cliSharedContext(ctx context.Context) context.Context {
	base := cliLifetime(ctx)
	if tasks := ctx.Value(cliTrackingKey{}); tasks != nil {
		base = context.WithValue(base, cliTrackingKey{}, tasks)
	}
	if shutdown := ctx.Value(cliShutdownKey{}); shutdown != nil {
		base = context.WithValue(base, cliShutdownKey{}, shutdown)
	}
	return base
}

// 显式直连出口不继承账号默认代理，也不更改其他协程正在复用的 profile；须完整保留配额项目配置。
func (p *CLIProfile) directRunner() *CLIProfile {
	r := &CLIProfile{bin: p.bin, home: p.home, directOnly: true}
	r.initialIdentity.Store(p.initialIdentity.Load())
	p.copyQuotaConfigTo(r)
	return r
}

// 同一账号内重叠的 new 共享一次预检和账号锁。官方 0.8.1 的 StateStore.add
// 已在文件写锁下合并各自的别名；sessions 则会剪除暂未出现在云端的别名，
// 因而普通巡检、停止及清单复核必须等正在写入的 new 完成。
type cliAllocationGroup struct {
	ready                      chan struct{}
	unlock                     func()
	err                        error
	profile                    *CLIProfile
	priorNames, priorEndpoints map[string]bool // 批组启动时见过的全部别名与端点，仅用于防旧实例冒充新卡
	// 预检清理后仍在云端或仍保留在本地的先验别名与端点。已到期并被官方清单剪除的旧别名不再计入，
	// 供基线读取与代理中断、同伴取消核对判断“申请前是否已有实例”。
	livePriorNames, livePriorEndpoints map[string]bool
	before                             *cliBillingBaseline
	reviewedSnapshot                   bool
	snapshotLocal                      map[string]CLIListedSession

	active        int
	sealed        bool
	leader        context.Context
	stopPreflight context.CancelFunc
	reserved      map[string]bool
	claimed       map[string]string // 端点对应本批已确认的会话别名
	preclaimed    map[string]string // reconcile 提前核验并预占的端点->别名，待原协程在 accept 中一次性认领

	drained             chan struct{}
	released            chan struct{}
	unattributed        bool
	pending             []string
	outstanding         map[string]bool // 仅记录实际进入 new 且未获确切成功或拒绝回执的申请
	retryBlocked        bool
	preflightSharedFail bool // 首路共享预检出现账号/基线级失败（非单代理故障），拦截晚到兄弟路重开新批
	hasUnconfirmed      bool // 本批确实存在尚未确认归属或释放的待核对不确定路
	proxyLostPending    int  // 发出 new 后代理中断的出口数，每路只归入代理中断或取消之一
	proxyLostNames      map[string]bool
	healthy             []cliReadRoute
	pendingRoutes       []cliReadRoute
	cancelledPending    int
	cancelledNames      map[string]bool
	timeoutPending      map[string]string
	timeoutSent         map[string]time.Time // 超时申请的发出时间
	verifiedNoExtra     bool
	verifiedTimeout     bool // 仅当真正完成 60 秒 checkTimeout 核对并确认无新增时置真
	once                sync.Once
	recovered           map[string]CLIListedSession
	checkErr            error
}

var cliAllocations = struct {
	sync.Mutex
	byHome map[string]*cliAllocationGroup
}{byHome: make(map[string]*cliAllocationGroup)}

func (p *CLIProfile) joinAllocations(ctx context.Context, name string, dial DialContextFunc) (*cliAllocationGroup, func(), error) {
	return p.joinWithReceipt(ctx, name, dial, nil)
}

func (p *CLIProfile) joinWithReceipt(ctx context.Context, name string, dial DialContextFunc, receipt *AllocationReceipt) (*cliAllocationGroup, func(), error) {
	var g *cliAllocationGroup
	for {
		cliAllocations.Lock()
		g = cliAllocations.byHome[p.home]
		if g == nil || !g.sealed {
			break
		}
		cliAllocations.Unlock()
		// 封批后的新出口先等结论，不能在前批出具待核对或冷却结论时抢先再次开卡。
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-cliLifetime(ctx).Done():
			return nil, nil, context.Canceled
		case <-g.released:
			stopRetry, hasUnconfirmed := g.retryStatus()
			if hasUnconfirmed && errors.Is(g.err, ErrRuntimeCleanupUnconfirmed) {
				return nil, nil, stripProxyFailedMarker(g.err)
			}
			if g.sharedPreflightFailed() {
				return nil, nil, ErrAllocationPeerPreflightSkipped
			}
			if stopRetry {
				return nil, nil, context.Canceled
			}
		}
	}
	first := g == nil
	var preflightCtx context.Context
	if first {
		g = &cliAllocationGroup{
			ready: make(chan struct{}), drained: make(chan struct{}), released: make(chan struct{}),
			profile: p, reserved: map[string]bool{}, outstanding: map[string]bool{}, claimed: map[string]string{},
		}
		g.leader = ctx
		preflightCtx, g.stopPreflight = context.WithCancel(cliSharedContext(ctx))
		cliAllocations.byHome[p.home] = g
	}
	if g.reserved[name] {
		cliAllocations.Unlock()
		return nil, nil, fmt.Errorf("%w；会话 %s 正在申请或已经使用", ErrRuntimeCleanupUnconfirmed, name)
	}
	g.active++
	g.reserved[name] = true
	cliAllocations.Unlock()

	leave := sync.OnceFunc(func() {
		cliAllocations.Lock()
		defer cliAllocations.Unlock()
		g.sealed = true
		g.active--
		if g.active == 1 && g.leader.Err() != nil {
			g.stopPreflight()
		}
		if g.active == 0 {
			close(g.drained)
			if len(g.pending) == 0 {
				if len(g.outstanding) > 0 {
					g.retryBlocked = true
					g.hasUnconfirmed = true
				} else if len(g.claimed) > 0 {
					g.retryBlocked = true
				}
				g.releaseLocked(p.home)
			}
		}
	})
	if first {
		// 快照由整批共用，不能把首个出口的取消传给同组其他出口。
		defer g.stopPreflight()
		detach := context.AfterFunc(ctx, func() {
			cliAllocations.Lock()
			defer cliAllocations.Unlock()
			if g.active == 1 {
				g.sealed = true
				g.stopPreflight()
			}
		})
		defer detach()
		wait, stopWaiting := context.WithTimeout(preflightCtx, time.Duration(cliRequestTimeoutSeconds()+30)*time.Second+cliRecheckBudget)
		g.unlock, g.err = p.lock(wait)
		stopWaiting()
		if errors.Is(g.err, context.DeadlineExceeded) {
			g.err = errors.New("等待上一批 CLI 账号操作结束超时，尚未发起申请")
		}
		if g.err == nil {
			runner := p
			if dial == nil {
				runner = p.directRunner()
			}
			g.err = g.snapshot(preflightCtx, runner, dial, receipt)
		}
		if isSharedPreflightFail(g.err) {
			cliAllocations.Lock()
			g.preflightSharedFail = true
			cliAllocations.Unlock()
		}
		close(g.ready)
	} else {
		select {
		case <-g.ready:
		case <-ctx.Done():
			leave()
			return nil, nil, ctx.Err()
		}
	}
	if errors.Is(g.err, ErrRuntimeCleanupUnconfirmed) {
		cliAllocations.Lock()
		g.retryBlocked = true
		g.hasUnconfirmed = true
		cliAllocations.Unlock()
		leave()
		if !first {
			return nil, nil, stripProxyFailedMarker(g.err)
		}
		return nil, nil, g.err
	}
	// 实际完成预检通信的首路若已获得非取消的真实预检故障（如 429 限流、401 鉴权、账单受限或代理故障），
	// 即使自身 ctx 已先取消也须优先返回 g.err，防止非首路一律返跳过而导致整批真实预检故障被吞。
	if first && g.err != nil && !errors.Is(g.err, context.Canceled) {
		leave()
		return nil, nil, g.err
	}
	if err := ctx.Err(); err != nil {
		leave()
		return nil, nil, err
	}
	if g.err != nil {
		leave()
		// 预检只经首路自身出口执行。除待核对（已在上方拦截）外，所有预检失败（代理故障、超时、限流、鉴权等）
		// 仅由实际完成通信的首路承担，未拨号的同批同伴统一返回专用跳过错误，
		// 避免连坐熔断、误洗白未拨号代理、放大限流计数/写库或触发额外账号 30 秒冷却。
		if !first {
			return nil, nil, ErrAllocationPeerPreflightSkipped
		}
		return nil, nil, g.err
	}
	// 非首路若启用了持久复核，必须确认本批已完成完整复核预检且自身基线快照匹配，严禁跳过校验。
	if !first && receipt.canReview() {
		if !g.reviewedSnapshot {
			leave()
			return nil, nil, ErrAllocationPreflight
		}
		if err := receipt.checkDispatchBaseline(g.before, g.snapshotLocal); err != nil {
			leave()
			return nil, nil, err
		}
	}
	if g.priorNames[name] {
		cliAllocations.Lock()
		g.retryBlocked = true
		g.hasUnconfirmed = true
		cliAllocations.Unlock()
		leave()
		return nil, nil, fmt.Errorf("%w；会话 %s 已存在", ErrRuntimeCleanupUnconfirmed, name)
	}
	return g, leave, nil
}

func (g *cliAllocationGroup) releaseLocked(home string) {
	if g.unlock != nil {
		g.unlock()
	}
	delete(cliAllocations.byHome, home)
	close(g.released)
}

func isSharedPreflightFail(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrCLIProxyFailed) {
		return false
	}
	return errors.Is(err, ErrAllocationPreflight) ||
		errors.Is(err, ErrAuth) ||
		errors.Is(err, ErrBillingRestricted) ||
		errors.Is(err, ErrRateLimit) ||
		errors.Is(err, ErrTooManyAssignments) ||
		errors.Is(err, ErrCLIUsageRead) ||
		errors.Is(err, ErrUnlocatedCount) ||
		errors.Is(err, ErrUnlocatedRate) ||
		errors.Is(err, ErrRuntimeCleanupUnconfirmed)
}

func (g *cliAllocationGroup) retryStatus() (stopRetry, hasUnconfirmed bool) {
	cliAllocations.Lock()
	defer cliAllocations.Unlock()
	return g.retryBlocked, g.hasUnconfirmed
}

func (g *cliAllocationGroup) sharedPreflightFailed() bool {
	cliAllocations.Lock()
	defer cliAllocations.Unlock()
	return g.preflightSharedFail
}

func (g *cliAllocationGroup) hasUnconfirmedPendingLocked() bool {
	if g.unattributed {
		return true
	}
	for name := range g.outstanding {
		if !slices.Contains(g.pending, name) {
			return true
		}
	}
	seen := make(map[string]bool, len(g.pending))
	for _, name := range g.pending {
		if s, ok := g.recovered[name]; ok {
			if s.Name == name && cliEndpointValue.MatchString(s.Endpoint) && !g.priorEndpoints[s.Endpoint] && g.claimed[s.Endpoint] == "" && !seen[s.Endpoint] {
				seen[s.Endpoint] = true
				continue
			}
			return true
		}
		if _, isTimeout := g.timeoutPending[name]; isTimeout {
			if !g.verifiedTimeout {
				return true
			}
			continue
		}
		if !g.verifiedNoExtra {
			return true
		}
	}
	return false
}

// 初始清单与计费基线各有一段只读时限。迟到卡回收按自身预算可能耗时更久，不能耗尽基线读取的时限。
func (g *cliAllocationGroup) snapshot(base context.Context, p *CLIProfile, dial DialContextFunc, receipt *AllocationReceipt) error {
	ctx, cancel := context.WithTimeout(base, cliPreflightWindow)
	defer cancel()
	g.priorNames, g.priorEndpoints = map[string]bool{}, map[string]bool{}
	local, err := p.localSessionIndex()
	if err != nil {
		return err
	}
	for name, s := range local {
		g.priorNames[name], g.priorEndpoints[s.Endpoint] = true, true
	}
	// 同轮准备阶段（continuous.prepare）刚在 10 秒内持锁核清云端清单与用量，且本地 sessions.json 逐条未变动、
	// 无待回收超时迟到卡时，直接复用新鲜基线，消除每轮经随机远程代理再跑一遍 sessions + usage 的重复冷启。
	if pre := receipt.usablePreflight(local, p.lateGuard(base).hasPending()); pre != nil {
		g.livePriorNames, g.livePriorEndpoints = map[string]bool{}, map[string]bool{}
		for name, s := range local {
			g.livePriorNames[name], g.livePriorEndpoints[s.Endpoint] = true, true
		}
		known := make(map[string]string, len(pre.Rows))
		for _, s := range pre.Rows {
			g.priorNames[s.Name], g.priorEndpoints[s.Endpoint] = true, true
			g.livePriorNames[s.Name], g.livePriorEndpoints[s.Endpoint] = true, true
			known[s.Endpoint] = s.Name
		}
		g.before = &cliBillingBaseline{known: known, rate: pre.Info.ConsumptionRateHourly}
		g.reviewedSnapshot = true
		g.snapshotLocal = maps.Clone(local)
		return receipt.checkDispatchBaseline(g.before, local)
	}
	rows, err := p.sessionsVia(ctx, dial)
	if err != nil {
		return err
	}
	rows, err = p.checkLateBeforeBaseline(ctx, dial, rows, local, receipt)
	if err != nil {
		return err
	}
	if receipt != nil && len(receipt.LateReleases) > 0 {
		for _, s := range receipt.LateReleases {
			delete(g.priorNames, s.Name)
			delete(g.priorEndpoints, s.Endpoint)
		}
	}
	for _, s := range rows {
		g.priorNames[s.Name], g.priorEndpoints[s.Endpoint] = true, true
	}
	pruned, err := p.localSessionIndex()
	if err != nil {
		return err
	}
	inRows := make(map[string]bool, len(rows))
	for _, s := range rows {
		inRows[s.Endpoint] = true
	}
	hasStaleLocal := false
	for _, s := range pruned {
		if !inRows[s.Endpoint] {
			hasStaleLocal = true
			break
		}
	}
	// 为本地别名核验与历史创建时间读取建立基于 base 的独立预算，避免前序 sessionsVia / checkLateBeforeBaseline / readBaseline 耗尽旧 ctx。
	aliasCtx, aliasCancel := context.WithTimeout(base, cliPreflightWindow)
	defer aliasCancel()
	// 复核模式：先读取用量基线核实云端清单一致性，再原子剪除超 10 分钟死别名，杜绝清单瞬时漏项误删在跑活卡。
	// 有限轮原生模式：存在不在云端的本地残留别名时，同样先读用量并安全剪除已超 10 分钟的历史死别名，
	// 避免原生只读清单不剪枝导致过期死别名永久滞留 g.livePriorEndpoints 瘫痪超时复核与三次核清。
	if receipt.canReview() {
		var usageInfo *CCUInfo
		var usageErr error
		if p.initialIdentity.Load() != nil {
			reader := cliRecheckReader{profile: p, routes: []cliReadRoute{{dial: dial}}}
			baselineCtx, done := context.WithTimeout(base, cliPreflightWindow)
			g.before, usageErr = reader.readBaseline(baselineCtx, rows, true)
			done()
			if usageErr != nil {
				return usageErr
			}
			if g.before != nil {
				usageInfo = g.before.info
			}
		} else {
			usageErr = errCLIUsageUnavailable
		}
		if len(pruned) > 0 {
			prunedAny, aliasErr := p.checkLocalAliasesWithUsage(aliasCtx, pruned, rows, usageInfo, usageErr)
			if aliasErr != nil && !errors.Is(aliasErr, ErrAllocationPreflight) {
				return aliasErr
			}
			if prunedAny {
				if refreshed, rErr := p.localSessionIndex(); rErr == nil {
					pruned = refreshed
				}
			}
		}
	} else if p.nativeTransportEnabled() && hasStaleLocal && p.initialIdentity.Load() != nil {
		reader := cliRecheckReader{profile: p, routes: []cliReadRoute{{dial: dial}}}
		baselineCtx, done := context.WithTimeout(base, cliPreflightWindow)
		baseline, usageErr := reader.readBaseline(baselineCtx, rows, false)
		done()
		if usageErr != nil && isCLIUsagePassthroughErr(usageErr) {
			return usageErr
		}
		if baseline != nil {
			g.before = baseline
			prunedAny, aliasErr := p.checkLocalAliasesWithUsage(aliasCtx, pruned, rows, baseline.info, nil)
			if aliasErr != nil && !errors.Is(aliasErr, ErrAllocationPreflight) {
				return aliasErr
			}
			if prunedAny {
				if refreshed, rErr := p.localSessionIndex(); rErr == nil {
					pruned = refreshed
				}
			}
		}
	}
	g.livePriorNames, g.livePriorEndpoints = map[string]bool{}, map[string]bool{}
	for name, s := range local {
		if kept, ok := pruned[name]; ok && kept.Endpoint == s.Endpoint {
			if receipt.canReview() || inRows[s.Endpoint] || !p.nativeTransportEnabled() {
				g.livePriorNames[name], g.livePriorEndpoints[s.Endpoint] = true, true
				continue
			}
			// 有限轮原生模式下若仍有未剪除的离线本地别名（如无身份信息跳过用量校验），按 10 分钟创建窗口判定是否计入活跃先验。
			created, ok := p.SessionCreatedAt(aliasCtx, name, s.Endpoint)
			if !ok || time.Since(created) <= 10*time.Minute {
				g.livePriorNames[name], g.livePriorEndpoints[s.Endpoint] = true, true
			}
			continue
		}
		if !receipt.canReview() && !inRows[s.Endpoint] {
			created, ok := p.SessionCreatedAt(aliasCtx, name, s.Endpoint)
			if !ok || time.Since(created) <= 10*time.Minute {
				g.livePriorNames[name], g.livePriorEndpoints[s.Endpoint] = true, true
			}
		}
	}
	for _, s := range rows {
		g.livePriorNames[s.Name], g.livePriorEndpoints[s.Endpoint] = true, true
	}
	// 有限轮模式：仅在所有活跃先验均在位且已核验身份（且上方尚未读取过基线）时读取用量基线。
	if !receipt.canReview() && g.before == nil && p.initialIdentity.Load() != nil && len(g.livePriorEndpoints) == len(rows) {
		reader := cliRecheckReader{profile: p, routes: []cliReadRoute{{dial: dial}}}
		baselineCtx, done := context.WithTimeout(base, cliPreflightWindow)
		g.before, err = reader.readBaseline(baselineCtx, rows, false)
		done()
		if err != nil && isCLIUsagePassthroughErr(err) {
			return err
		}
	}
	g.reviewedSnapshot = receipt.canReview()
	g.snapshotLocal = maps.Clone(pruned)
	return receipt.checkDispatchBaseline(g.before, pruned)
}

func (g *cliAllocationGroup) accept(name string, s CLIListedSession, cause error) (*CLIListedSession, error) {
	cliAllocations.Lock()
	preclaimedBySelf := g.preclaimed[s.Endpoint] == name
	preclaimedByOther := g.preclaimed[s.Endpoint] != "" && !preclaimedBySelf
	claimedByOther := g.claimed[s.Endpoint] != "" && g.claimed[s.Endpoint] != name
	if s.Name != name || !cliEndpointValue.MatchString(s.Endpoint) || g.priorEndpoints[s.Endpoint] || claimedByOther || preclaimedByOther {
		g.retryBlocked = true
		g.hasUnconfirmed = true
		cliAllocations.Unlock()
		return nil, unconfirmedCLIAllocation(name, cause, "实例归属冲突，不能将已有实例视为本次新卡")
	}
	if preclaimedBySelf {
		delete(g.preclaimed, s.Endpoint)
	}
	g.claimed[s.Endpoint] = name
	delete(g.outstanding, name)
	profile, leader := g.profile, g.leader
	cliAllocations.Unlock()
	if profile != nil && leader != nil {
		profile.lateGuard(leader).recordAccepted(profile, s)
	}
	return &s, nil
}

// AllocateConcurrentWithReceipt 供同一原生账号的并发或单路区域申请共用。每路仅运行一次 new。
// 取消使未发出的申请停止；已发出的命令保留原截止时间和 CLI 自身的执行上限。
func (p *CLIProfile) AllocateConcurrentWithReceipt(ctx context.Context, name, accelerator string, highMem bool, dialFn DialContextFunc, receipt *AllocationReceipt) (*CLIListedSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.UsesWebADC() {
		return nil, errCLIWebCommand
	}
	if !cliName.MatchString(name) || !slices.Contains([]string{"T4", "L4", "G4", "A100", "H100"}, accelerator) {
		return nil, errors.New("Colab CLI 会话名或 GPU 型号无效")
	}
	g, leave, err := p.joinWithReceipt(ctx, name, dialFn, receipt)
	if err != nil {
		return nil, err
	}
	defer leave()
	var bridge *cliProxyBridge
	runner := p
	if dialFn == nil {
		runner = p.directRunner()
	}
	nativeMode := runner.nativeTransportEnabled()
	if dialFn != nil && !nativeMode {
		bridge, err = startCLIProxyBridge(dialFn)
		if err != nil {
			return nil, g.confirmNoAllocation(name, fmt.Errorf("%w：%s", ErrCLIProxyFailed, err.Error()), nil, leave, receipt)
		}
	}
	if err := ctx.Err(); err != nil {
		if bridge != nil {
			_ = bridge.Close()
		}
		return nil, err
	}
	if err := receipt.record("", ""); err != nil {
		if bridge != nil {
			_ = bridge.Close()
		}
		cliAllocations.Lock()
		g.retryBlocked = true
		if errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
			g.hasUnconfirmed = true
		}
		cliAllocations.Unlock()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		if bridge != nil {
			_ = bridge.Close()
		}
		return nil, err
	}
	// 启动前仍响应本轮取消。原生引擎内部自行对 POST 阶段做回执上下文保护并让异步轮询响应取消与 95 秒预算；
	// 子进程模式保持原有外层回执超时，避免首胜强杀正在落盘的官方 CLI 进程。
	cliAllocations.Lock()
	g.outstanding[name] = true
	cliAllocations.Unlock()
	sentAt := time.Now()
	var (
		nativeSession  *CLIListedSession
		nativeSentPost bool
		cause          error
	)
	if nativeMode {
		// 并发批组反查动态读取最新 g.priorEndpoints / g.claimed / g.preclaimed；
		// 只要同批曾有或仍有兄弟路并发（len(reserved)>1 / active>1 / outstanding>1 / pending>0），
		// 严禁启用「唯一新增」弱启发式，避免异步路抢认同步兄弟尚未回传到 g.accept 的在途新卡；
		// 写盘前 beforePersist 必须在锁内原子写入 g.preclaimed 占位，杜绝两路同端点双写 sessions.json。
		allowUniqueNew := func() bool {
			cliAllocations.Lock()
			defer cliAllocations.Unlock()
			return g.active <= 1 && len(g.outstanding) <= 1 && len(g.pending) == 0 && len(g.reserved) <= 1
		}
		isKnown := func(ep string) bool {
			cliAllocations.Lock()
			defer cliAllocations.Unlock()
			return g.priorEndpoints[ep] || g.claimed[ep] != "" || g.preclaimed[ep] != ""
		}
		beforePersist := func(ep string) error {
			cleanEP := strings.TrimSpace(ep)
			cliAllocations.Lock()
			conflict := !cliEndpointValue.MatchString(cleanEP) ||
				g.priorEndpoints[cleanEP] ||
				(g.claimed[cleanEP] != "" && g.claimed[cleanEP] != name) ||
				(g.preclaimed[cleanEP] != "" && g.preclaimed[cleanEP] != name)
			if !conflict {
				if g.preclaimed == nil {
					g.preclaimed = make(map[string]string)
				}
				g.preclaimed[cleanEP] = name
			}
			cliAllocations.Unlock()
			if conflict {
				return unconfirmedCLIAllocation(name, nil, "实例归属冲突，不能将已有实例视为本次新卡")
			}
			return nil
		}
		nativeSession, nativeSentPost, cause = runner.nativeAssignSessionWithBatch(ctx, name, accelerator, highMem, dialFn, receipt, allowUniqueNew, isKnown, beforePersist)
	} else {
		runCtx, stop := allocationReceiptContext(ctx, time.Duration(cliRequestTimeoutSeconds()+30)*time.Second)
		cause = runner.runCLINew(runCtx, name, accelerator, highMem, bridge)
		stop()
	}
	if !nativeMode {
		receipt.observeCLI(cause)
	}
	if bridge != nil {
		_ = bridge.Close()
	}
	if nativeMode && cause == nil && nativeSession != nil {
		session, err := g.accept(name, *nativeSession, nil)
		if err == nil && (accelerator == "A100" || session.Assignment().PublicHardwareSpec().Accelerator == "A100") {
			leave()
			select {
			case <-g.released:
			case <-ctx.Done():
			}
		}
		return session, err
	}
	if nativeMode && errors.Is(cause, ErrRuntimeCleanupUnconfirmed) {
		// 异步公开接口底层防双扣清理未能确认 404：立即标记本批待核对并保留原始 runtimes/{id} 线索，
		// 严禁落入传统同步清单复核被瞬时空读洗白。
		cliAllocations.Lock()
		delete(g.outstanding, name)
		g.retryBlocked = true
		g.hasUnconfirmed = true
		cliAllocations.Unlock()
		if receipt != nil {
			receipt.StopRetry = true
		}
		return nil, cause
	}
	if nativeMode && isVerifiedNoExtraError(cause) {
		// 异步公开接口中断或超时后已通过操作明确失败或 DELETE+GET 404 确认云端无残留，直接安全收口。
		return nil, g.confirmNoAllocation(name, cause, nil, leave, receipt)
	}
	if errors.Is(cause, errCLINotStarted) || cliAllocationRejected(cause) {
		return nil, g.confirmNoAllocation(name, cause, dialFn, leave, receipt)
	}
	if nativeMode && !nativeSentPost && cause != nil {
		// 原生引擎在令牌、代理拨号或 GET 预检阶段即返回失败，确凿 0 字节发往 POST 上游，
		// 复位 Started 标记并零核对放行上层毫秒级切换备胎。
		if receipt != nil {
			receipt.Started = false
		}
		return nil, g.confirmNoAllocation(name, cause, nil, leave, receipt)
	}

	// 本地同名回执已落盘时直接返回，不等待其他线路。恰逢官方 CLI 重写文件，
	// 可能读到短暂的空文件，等其他 new 退出后再读一次，最后才允许清单剪枝。
	if local, _ := p.localSessionIndex(); local[name].Endpoint != "" {
		session, err := g.accept(name, local[name], cause)
		if err == nil && (accelerator == "A100" || session.Assignment().PublicHardwareSpec().Accelerator == "A100") {
			// 首张 A100 还需借同一账号锁开隧道。先退出批组，等清单复核放锁后再启动显存探测计时。
			leave()
			select {
			case <-g.released:
			case <-ctx.Done(): // 已有其他胜者时仍返回回执供回收
			}
		}
		return session, err
	}
	if bridge != nil && cause != nil && !errors.Is(cause, context.DeadlineExceeded) && !errors.Is(cause, ErrCLIAllocationTimeout) {
		var gateway *APIError
		if !errors.As(cause, &gateway) {
			if dialErr := bridge.LastDialError(); dialErr != nil {
				cause = fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(dialErr.Error()))
			}
			if errors.Is(cause, ErrCLIProxyFailed) && !bridge.forwardedUpstream.Load() {
				// 代理桥确凿 0 字节发往上游，还原回执 Started 标记以便上层安全闭合未发出线索并快速熔断坏代理。
				if receipt != nil {
					receipt.Started = false
				}
				return nil, g.confirmNoAllocation(name, cause, nil, leave, receipt)
			}
		}
	}
	cliAllocations.Lock()
	g.pending = append(g.pending, name)
	routeLat := 0
	if receipt != nil {
		routeLat = receipt.RouteLatencyMs
	}
	g.pendingRoutes = append(g.pendingRoutes, cliReadRoute{name: name, dial: dialFn, latencyMs: routeLat})
	// 他号首胜取消本轮不影响核对；只有服务停机才跳过三次核对。
	proxyLost := errors.Is(cause, ErrCLIProxyFailed) && dialFn != nil && cliLifetime(ctx).Err() == nil
	if proxyLost {
		if g.proxyLostNames == nil {
			g.proxyLostNames = make(map[string]bool)
		}
		g.proxyLostNames[name] = true
		g.proxyLostPending++
	}
	// 持久化复核由引擎按账号执行，不得在库内再次进入迟到自动退卡路径。
	if !receipt.canReview() && cliNewTimedOut(cause) {
		if g.timeoutPending == nil {
			g.timeoutPending = make(map[string]string)
		}
		g.timeoutPending[name] = accelerator
		if g.timeoutSent == nil {
			g.timeoutSent = make(map[string]time.Time)
		}
		g.timeoutSent[name] = sentAt
	}
	// 首胜不会再强杀已发出的 new。远端分配超时与 502/504 等网关异常不得计入 cancelledPeers，
	// 避免绕过 60 秒核对或吞掉网关待核对告警。
	var gateway *APIError
	if !proxyLost && errors.Is(ctx.Err(), context.Canceled) &&
		!errors.Is(cause, context.DeadlineExceeded) &&
		!errors.Is(cause, ErrCLIAllocationTimeout) &&
		!errors.As(cause, &gateway) {
		if g.cancelledNames == nil {
			g.cancelledNames = make(map[string]bool)
		}
		g.cancelledNames[name] = true
		g.cancelledPending++
	}
	cliAllocations.Unlock()
	leave()
	<-g.drained
	g.once.Do(func() { g.reconcile(ctx, p) })
	stopRetry, hasUnconfirmed := g.retryStatus()
	if receipt != nil {
		receipt.StopRetry = stopRetry
	}
	if s, ok := g.recovered[name]; ok {
		owned, err := g.accept(name, s, cause)
		if err == nil && g.unattributed {
			const warning = "云端新增无法归属的实例，请核对账号"
			if receipt == nil {
				return owned, unconfirmedCLIAllocation(name, cause, warning)
			}
			receipt.CleanupWarning = warning
		}
		return owned, err
	}
	if g.verifiedTimeout && cliNewTimedOut(cause) {
		return nil, wrapBatchStopRetry(ErrCLITimeoutNoAllocation, stopRetry, hasUnconfirmed)
	}
	if g.verifiedNoExtra && !cliNewTimedOut(cause) {
		// 按本路自身结果返回：只要本路为代理中断，无论是否同时取消或同批已有胜卡均保留 ErrCLIProxyIdle；
		// 非代理中断的取消经三次核清后返回携带 VerifiedNoExtra() 标记的取消错误，供上层闭合线索。
		if proxyLost {
			if ctx.Err() != nil {
				return nil, wrapBatchStopRetry(errors.Join(context.Canceled, ErrCLIProxyIdle), stopRetry, hasUnconfirmed)
			}
			return nil, wrapBatchStopRetry(ErrCLIProxyIdle, stopRetry, hasUnconfirmed)
		}
		return nil, wrapBatchStopRetry(errCLIVerifiedCancel, stopRetry, hasUnconfirmed)
	}
	if g.unattributed {
		return nil, unconfirmedCLIAllocation(name, cause, "云端新增无法归属的实例")
	}
	return nil, unconfirmedCLIAllocation(name, cause, cliInventoryOutcome(g.checkErr))
}

// 借用出口的期限不能长于它的申请调用。即便已返回 503，也要等同批复核结束再让上层
// 归还拨号器租约、改换卡型；限流、配额和鉴权失败本身仍须立即交给调度器处理。
func (g *cliAllocationGroup) confirmNoAllocation(name string, cause error, dial DialContextFunc, leave func(), receipt *AllocationReceipt) error {
	cliAllocations.Lock()
	delete(g.outstanding, name)
	stop := errors.Is(cause, ErrRateLimit) || errors.Is(cause, ErrTooManyAssignments) || errors.Is(cause, ErrAuth) || errors.Is(cause, ErrBillingRestricted)
	if stop {
		g.retryBlocked = true
	}
	if dial != nil && (errors.Is(cause, ErrNoCapacity) || errors.Is(cause, ErrAcceleratorRejected)) {
		routeLat := 0
		if receipt != nil {
			routeLat = receipt.RouteLatencyMs
		}
		g.healthy = append(g.healthy, cliReadRoute{name: name, dial: dial, latencyMs: routeLat})
	}
	cliAllocations.Unlock()
	leave()
	if stop {
		return cause
	}
	<-g.released
	stopRetry, hasUnconfirmed := g.retryStatus()
	if receipt != nil {
		receipt.StopRetry = stopRetry
	}
	return wrapBatchStopRetry(cause, stopRetry, hasUnconfirmed)
}

// 所有 new 均已退出，沿用本批的账号锁核对。不得在放锁后重新取锁，
// 否则先完成的线路可能先执行 stop 或 sessions，剪掉暂未出现在云端的同批别名。
func (g *cliAllocationGroup) reconcile(ctx context.Context, p *CLIProfile) {
	defer func() {
		cliAllocations.Lock()
		defer cliAllocations.Unlock()
		// 只有完整、相符的连续空闲读数才能恢复同轮热切；区分真待核对与仅因胜卡/取消/受限/持久复核代理中断抑制换档。
		if g.hasUnconfirmedPendingLocked() {
			g.hasUnconfirmed = true
			g.retryBlocked = true
		} else if !g.verifiedNoExtra || g.cancelledPending > 0 || len(g.claimed) > 0 || (g.reviewedSnapshot && g.proxyLostPending > 0) {
			g.retryBlocked = true
		}
		g.releaseLocked(p.home)
	}()
	g.recovered, g.checkErr = p.localSessionIndex()
	if g.checkErr != nil {
		return
	}
	// 先将本地已落盘且端点合法无冲突的本批恢复项预认领进 g.claimed 并移出未决集合，
	// 避免胜出路瞬时空读后导致同批取消兄弟路因 accounted/claimed 失配跳过三次核清而误报待核对。
	var unresolved []string
	cliAllocations.Lock()
	for _, name := range g.pending {
		if s, ok := g.recovered[name]; ok {
			ep := strings.TrimSpace(s.Endpoint)
			if s.Name == name && cliEndpointValue.MatchString(ep) && !g.priorEndpoints[ep] && g.claimed[ep] == "" && (g.preclaimed[ep] == "" || g.preclaimed[ep] == name) {
				s.Endpoint = ep
				g.recovered[name] = s
				g.claimed[ep] = name
				if g.preclaimed == nil {
					g.preclaimed = map[string]string{}
				}
				g.preclaimed[ep] = name
				delete(g.outstanding, name)
				if g.proxyLostNames[name] {
					delete(g.proxyLostNames, name)
					g.proxyLostPending--
				}
				if g.cancelledNames[name] {
					delete(g.cancelledNames, name)
					g.cancelledPending--
				}
				delete(g.timeoutPending, name)
				delete(g.timeoutSent, name)
				continue
			}
			if ep == "" {
				delete(g.recovered, name)
			}
		}
		unresolved = append(unresolved, name)
	}
	g.pending = unresolved
	cliAllocations.Unlock()
	if len(g.pending) == 0 {
		return
	}
	budget := cliRecheckBudget
	onlyTimeouts := len(g.timeoutPending) > 0 && len(g.timeoutPending) == len(g.pending)
	if onlyTimeouts {
		budget = cliTimeoutRecheckBudget
	}
	check, done := context.WithTimeout(cliLifetime(ctx), budget)
	defer done()
	reader := g.recheckReader(p)
	rows, err := reader.sessions(check)
	g.checkErr = err
	if err != nil {
		return
	}
	// 没有历史实例时，只允许两类情况解除告警。失败线路需有明确的无库存回执，
	// 胜出后的取消则必须逐一匹配本批已知端点和会话名。
	// 每条未决线路都必须是代理中断或首胜后的取消。允许多路代理同时中断，也允许他号首胜取消本轮。
	accounted := g.proxyLostPending+g.cancelledPending == len(g.pending)
	proxyLost := g.proxyLostPending > 0 && accounted && len(g.claimed) == 0 && cliLifetime(ctx).Err() == nil
	cancelledPeers := accounted && len(g.claimed) >= 1
	allAccounted := len(g.outstanding) == len(g.pending)
	// 清单命令可能删除未出现在云端的别名，必须同时核对查询之前的本地快照。
	if onlyTimeouts && allAccounted && g.before != nil && len(g.claimed) == 0 && onlyKnownLocal(g.recovered, g.before.known) {
		rows, g.verifiedTimeout, g.checkErr = reader.checkTimeout(check, rows, g.before, cliTimeoutSampleInterval)
		if g.verifiedTimeout {
			g.verifiedNoExtra = true
			p.lateGuard(g.leader).rememberSent(p, g.before, g.timeoutPending, g.timeoutSent)
		}
	} else if (proxyLost || cancelledPeers) && allAccounted &&
		len(g.livePriorEndpoints) == 0 && len(g.livePriorNames) == 0 &&
		onlyKnownLocal(g.recovered, g.claimed) && matchesKnownSessions(rows, g.claimed) {
		rows, g.verifiedNoExtra, g.checkErr = reader.checkNoExtraSessions(check, rows, g.claimed)
	}
	if g.recovered == nil {
		g.recovered = make(map[string]CLIListedSession)
	}
	for _, row := range rows {
		if !slices.Contains(g.pending, row.Name) && !g.priorEndpoints[row.Endpoint] && g.claimed[row.Endpoint] == "" {
			g.unattributed = true
		}
		if _, hasLocal := g.recovered[row.Name]; !hasLocal && row.Name != "" {
			g.recovered[row.Name] = row
		}
	}
}
