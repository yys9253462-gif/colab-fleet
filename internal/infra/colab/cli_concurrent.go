package colab

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// 同一账号内重叠的 new 共享一次预检和账号锁。官方 0.8.1 的 StateStore.add
// 已在文件写锁下合并各自的别名；sessions 则会剪除暂未出现在云端的别名，
// 因而普通巡检、停止及清单复核必须等正在写入的 new 完成。
type cliAllocationGroup struct {
	ready                      chan struct{}
	unlock                     func()
	err                        error
	priorNames, priorEndpoints map[string]bool

	active   int
	reserved map[string]bool
	claimed  map[string]string // 端点对应本批已确认的会话别名

	drained          chan struct{}
	released         chan struct{}
	unattributed     bool
	pending          []string
	rejected         int
	cancelledPending int
	verifiedNoExtra  bool
	once             sync.Once
	recovered        map[string]CLIListedSession
	checkErr         error
}

var cliAllocations = struct {
	sync.Mutex
	byHome map[string]*cliAllocationGroup
}{byHome: make(map[string]*cliAllocationGroup)}

func (p *CLIProfile) joinAllocations(ctx context.Context, name string, dial DialContextFunc) (*cliAllocationGroup, func(), error) {
	cliAllocations.Lock()
	g := cliAllocations.byHome[p.home]
	first := g == nil
	if first {
		g = &cliAllocationGroup{
			ready: make(chan struct{}), drained: make(chan struct{}), released: make(chan struct{}),
			reserved: map[string]bool{}, claimed: map[string]string{},
		}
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
		// 第一条请求结束后封闭本批，后续任务另取快照，避免持续加入导致永不放锁。
		if cliAllocations.byHome[p.home] == g {
			delete(cliAllocations.byHome, p.home)
		}
		g.active--
		if g.active == 0 {
			close(g.drained)
			if g.unlock != nil && len(g.pending) == 0 {
				g.unlock()
				close(g.released)
			}
		}
	})
	if first {
		// 快照由整批共用，不能把首个出口的取消传给同组其他出口。
		preflight, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		g.unlock, g.err = p.lock(preflight)
		if g.err == nil {
			g.err = g.snapshot(preflight, p, dial)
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
	if err := ctx.Err(); err != nil {
		leave()
		return nil, nil, err
	}
	if g.err != nil {
		leave()
		return nil, nil, g.err
	}
	if g.priorNames[name] {
		leave()
		return nil, nil, fmt.Errorf("%w；会话 %s 已存在", ErrRuntimeCleanupUnconfirmed, name)
	}
	return g, leave, nil
}

func (g *cliAllocationGroup) snapshot(ctx context.Context, p *CLIProfile, dial DialContextFunc) error {
	g.priorNames, g.priorEndpoints = map[string]bool{}, map[string]bool{}
	local, err := p.localSessionIndex()
	if err != nil {
		return err
	}
	for name, s := range local {
		g.priorNames[name], g.priorEndpoints[s.Endpoint] = true, true
	}
	rows, err := p.sessionsVia(ctx, dial)
	if err != nil {
		return err
	}
	for _, s := range rows {
		g.priorNames[s.Name], g.priorEndpoints[s.Endpoint] = true, true
	}
	return nil
}

func (g *cliAllocationGroup) accept(name string, s CLIListedSession, cause error) (*CLIListedSession, error) {
	cliAllocations.Lock()
	defer cliAllocations.Unlock()
	if s.Name != name || !cliEndpointValue.MatchString(s.Endpoint) || g.priorEndpoints[s.Endpoint] || g.claimed[s.Endpoint] != "" {
		return nil, unconfirmedCLIAllocation(name, cause, "实例归属冲突，不能将已有实例视为本次新卡")
	}
	g.claimed[s.Endpoint] = name
	return &s, nil
}

// AllocateConcurrentWithReceipt 只用于同一原生账号的多路申请。每路仅运行一次 new。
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
	g, leave, err := p.joinAllocations(ctx, name, dialFn)
	if err != nil {
		return nil, err
	}
	defer leave()
	var bridge *cliProxyBridge
	runner := p
	if dialFn != nil {
		bridge, err = startCLIProxyBridge(dialFn)
		if err != nil {
			return nil, fmt.Errorf("%w：%s", ErrCLIProxyFailed, err.Error())
		}
	} else {
		runner = &CLIProfile{bin: p.bin, home: p.home, directOnly: true}
	}
	attempt := context.WithoutCancel(ctx)
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		attempt, cancel = context.WithDeadline(attempt, deadline)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		if bridge != nil {
			_ = bridge.Close()
		}
		return nil, err
	}
	// 取消时为已经发出的申请留出回执窗口，逾期则沿用下方清单核对与待核对告警。
	runCtx, stop := context.WithCancel(attempt)
	detach := context.AfterFunc(ctx, func() {
		select {
		case <-runCtx.Done():
		case <-time.After(5 * time.Second):
			stop()
		}
	})
	cause := runner.runCLINew(runCtx, name, accelerator, highMem, bridge)
	detach()
	stop()
	receipt.observeCLI(cause)
	if bridge != nil {
		_ = bridge.Close()
	}
	if errors.Is(cause, ErrNoCapacity) {
		cliAllocations.Lock()
		g.rejected++
		cliAllocations.Unlock()
	}
	if errors.Is(cause, errCLINotStarted) || cliAllocationRejected(cause) {
		return nil, cause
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
	if bridge != nil && cause != nil {
		var gateway *APIError
		if dialErr := bridge.LastDialError(); dialErr != nil && !errors.As(cause, &gateway) {
			cause = fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(dialErr.Error()))
			if !bridge.forwardedUpstream.Load() {
				return nil, cause
			}
		}
	}
	cliAllocations.Lock()
	g.pending = append(g.pending, name)
	if errors.Is(cause, context.Canceled) && ctx.Err() != nil {
		g.cancelledPending++
	}
	cliAllocations.Unlock()
	leave()
	<-g.drained
	g.once.Do(func() { g.reconcile(ctx, p, dialFn, errors.Is(cause, ErrCLIProxyFailed)) })
	if s, ok := g.recovered[name]; ok {
		return g.accept(name, s, cause)
	}
	if g.verifiedNoExtra {
		if g.cancelledPending > 0 {
			return nil, context.Canceled
		}
		return nil, ErrCLIProxyIdle
	}
	if g.unattributed {
		return nil, unconfirmedCLIAllocation(name, cause, "云端新增无法归属的实例")
	}
	return nil, unconfirmedCLIAllocation(name, cause, cliInventoryOutcome(g.checkErr))
}

// 所有 new 均已退出，沿用本批的账号锁核对。不得在放锁后重新取锁，
// 否则先完成的线路可能先执行 stop 或 sessions，剪掉暂未出现在云端的同批别名。
func (g *cliAllocationGroup) reconcile(ctx context.Context, p *CLIProfile, dial DialContextFunc, proxyInterrupted bool) {
	defer close(g.released)
	defer g.unlock()
	g.recovered, g.checkErr = p.localSessionIndex()
	if g.checkErr != nil {
		return
	}
	for _, name := range g.pending {
		if _, ok := g.recovered[name]; ok {
			continue
		}
		check, done := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer done()
		rows, err := p.sessionsVia(check, dial)
		g.checkErr = err
		if err != nil {
			return
		}
		// 没有历史实例时，只允许两类情况解除告警。失败线路需有明确的无库存回执，
		// 胜出后的取消则必须逐一匹配本批唯一的已知端点和会话名。
		proxyLost := proxyInterrupted && dial != nil && ctx.Err() == nil && len(g.pending) == 1 && len(g.claimed) == 0
		cancelledPeers := g.cancelledPending == len(g.pending) && len(g.claimed) == 1
		allAccounted := g.rejected+len(g.pending)+len(g.claimed) == len(g.reserved)
		// 清单命令可能删除未出现在云端的别名，必须同时核对查询之前的本地快照。
		if (proxyLost || cancelledPeers) && allAccounted &&
			len(g.priorEndpoints) == 0 && len(g.priorNames) == 0 &&
			onlyKnownLocal(g.recovered, g.claimed) && matchesKnownSessions(rows, g.claimed) {
			rows, g.verifiedNoExtra, g.checkErr = p.checkNoExtraSessions(check, dial, rows, g.claimed)
		}
		if g.recovered == nil {
			g.recovered = make(map[string]CLIListedSession)
		}
		for _, row := range rows {
			if !g.reserved[row.Name] && !g.priorEndpoints[row.Endpoint] && g.claimed[row.Endpoint] == "" {
				g.unattributed = true
			}
			if _, hasLocal := g.recovered[row.Name]; !hasLocal && row.Name != "" {
				g.recovered[row.Name] = row
			}
		}
		return
	}
}
