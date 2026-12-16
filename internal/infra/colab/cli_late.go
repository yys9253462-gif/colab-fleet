package colab

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"
)

type cliTrackingKey struct{}

// 无限轮询也不能无限积累超时别名。达到保护容量时停止追加申请，要求核对。
const maxLateCLINames = 512

// WithCLIAllocationTracking 只在本次任务内跨轮、跨档共享迟到回执的线索。CLIProfile 会因核验缓存过期而重建。
func WithCLIAllocationTracking(ctx context.Context) context.Context {
	if ctx.Value(cliTrackingKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, cliTrackingKey{}, &sync.Map{})
}

// 每个账号的字段由互斥锁保护，确保在 Go 内存模型与并发检测下具备明确同步边界。账号目录复用时必须再次核对身份。
type cliLateGuard struct {
	mu          sync.Mutex
	owner       string
	prior       map[string]string
	pending     map[string]string // 已经连续复核无新增的申请名称及所请求的加速器
	remaining   map[string]int    // 无名回执仅消耗同档名额，不猜测它对应哪一路
	overflow    bool
	poolMutated bool // 登记超时后本任务是否已合法接受新卡入池
}

func (g *cliLateGuard) hasPending() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.pending) > 0 || g.overflow
}

// recordAccepted 在确认本次合法新卡归属后同步登记进 prior 基线，避免跨轮被冻结旧基线误判冲突，
// 同时标记卡池已发生合法变更，禁止后续仅凭卡型名额盲停无名 [?] 实例。
func (g *cliLateGuard) recordAccepted(p *CLIProfile, s CLIListedSession) {
	if g == nil || p == nil || s.Endpoint == "" || s.Name == "" {
		return
	}
	owner := p.initialIdentity.Load()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.pending) == 0 {
		return
	}
	if owner == nil || !strings.EqualFold(*owner, g.owner) {
		return
	}
	if g.prior == nil {
		g.prior = map[string]string{}
	}
	g.prior[s.Endpoint] = s.Name
	g.poolMutated = true
}

func (p *CLIProfile) lateGuard(ctx context.Context) *cliLateGuard {
	tasks, _ := ctx.Value(cliTrackingKey{}).(*sync.Map)
	if tasks == nil {
		return nil
	}
	v, _ := tasks.LoadOrStore(p.home, &cliLateGuard{})
	return v.(*cliLateGuard)
}

func (g *cliLateGuard) remember(p *CLIProfile, b *cliBillingBaseline, names map[string]string) {
	if g == nil || b == nil || len(names) == 0 {
		return
	}
	owner := p.initialIdentity.Load()
	if owner == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.pending) == 0 {
		g.owner = *owner
		g.prior = maps.Clone(b.known)
		if g.prior == nil {
			g.prior = map[string]string{}
		}
		g.pending = map[string]string{}
		g.remaining = map[string]int{}
		g.poolMutated = false
	}
	for name, accel := range names {
		if _, seen := g.pending[name]; seen {
			continue
		}
		if len(g.pending) >= maxLateCLINames {
			g.overflow = true
			return
		}
		g.pending[name] = accel
		g.remaining[accel]++
	}
}

// 同一任务中，明确别名必须来自本次超时申请。无名实例按同一账号和卡型的剩余名额判断。
// 整份清单须先一致，任何一台归属冲突、卡型超额或旧端点消失时均不执行停卡。
func (g *cliLateGuard) candidates(rows []CLIListedSession) ([]CLIListedSession, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.candidatesLocked(rows)
}

func (g *cliLateGuard) candidatesLocked(rows []CLIListedSession) ([]CLIListedSession, error) {
	remaining := maps.Clone(g.remaining)
	var matched []CLIListedSession
	for _, s := range rows {
		if name, ok := g.prior[s.Endpoint]; ok {
			if name != s.Name {
				return nil, errCLIWrongSession
			}
			continue
		}
		// 跨轮已发生合法卡池变更时，禁止仅凭卡型名额盲停无名 [?] 实例，交由人工或持久复核处理。
		if s.Name == "" && g.poolMutated {
			return nil, errCLIWrongSession
		}
		accel := strings.ToUpper(s.Accelerator)
		if !cliEndpointValue.MatchString(s.Endpoint) || remaining[accel] <= 0 || (s.Name != "" && g.pending[s.Name] != accel) {
			return nil, errCLIWrongSession
		}
		remaining[accel]--
		matched = append(matched, s)
	}
	if len(matched) > 0 && len(rows) != len(g.prior)+len(matched) {
		return nil, errCLIWrongSession
	}
	return matched, nil
}

func (g *cliLateGuard) confirmedLocked(s CLIListedSession) {
	accel := strings.ToUpper(s.Accelerator)
	if s.Name != "" {
		delete(g.pending, s.Name)
	}
	g.remaining[accel]--
	if g.remaining[accel] == 0 {
		delete(g.remaining, accel)
		maps.DeleteFunc(g.pending, func(_ string, card string) bool { return card == accel })
	}
}

func (g *cliLateGuard) clean(ctx context.Context, p *CLIProfile, dial DialContextFunc, rows []CLIListedSession, local map[string]CLIListedSession, receipt *AllocationReceipt) ([]CLIListedSession, error) {
	if g == nil {
		return rows, nil
	}
	owner := p.initialIdentity.Load()
	g.mu.Lock()
	if len(g.pending) == 0 && !g.overflow {
		g.mu.Unlock()
		return rows, nil
	}
	if g.overflow {
		g.mu.Unlock()
		return nil, errCLIWrongSession
	}
	if owner == nil || !strings.EqualFold(*owner, g.owner) {
		g.mu.Unlock()
		return nil, errCLIWrongSession
	}
	// CLI sessions 可能自动裁掉别名。只在本地落盘的迟到会话不能被当成已知基线。
	for name, item := range local {
		if prior, ok := g.prior[item.Endpoint]; ok && name == prior {
			continue
		}
		if ok, err := cliOwner(rows, name, item.Endpoint); err != nil || !ok {
			g.mu.Unlock()
			return nil, errCLIWrongSession
		}
	}
	matched, err := g.candidatesLocked(rows)
	g.mu.Unlock()
	if err != nil || len(matched) == 0 {
		return rows, err
	}
	// 复用账号锁及原出口。不能因本轮首胜中断正在核实的迟到实例。
	check, done := context.WithTimeout(cliLifetime(ctx), 90*time.Second)
	defer done()
	reader := cliRecheckReader{profile: p, routes: []cliReadRoute{{dial: dial}}}
	if err := reader.verifyIdentity(check); err != nil {
		return nil, err
	}
	info, err := reader.readUsage(check)
	if err != nil {
		return nil, err
	}
	if _, err := LegacyInventoryEndpoints(info, CLIAssignments(rows)); err != nil {
		return nil, err
	}
	for _, s := range matched {
		if err := p.stopOnRouteLocked(check, s.Name, s.Endpoint, dial); err != nil {
			return nil, err
		}
		g.mu.Lock()
		g.confirmedLocked(s)
		g.mu.Unlock()
		if local != nil && s.Name != "" && local[s.Name].Endpoint == s.Endpoint {
			delete(local, s.Name)
		}
		if receipt != nil {
			receipt.LateReleases = append(receipt.LateReleases, s)
		}
	}
	fresh, err := reader.sessions(check)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, s := range fresh {
		if name, known := g.prior[s.Endpoint]; !known || s.Name != name {
			return nil, errCLIWrongSession
		}
	}
	return fresh, nil
}

func (p *CLIProfile) checkLateBeforeBaseline(ctx context.Context, dial DialContextFunc, rows []CLIListedSession, local map[string]CLIListedSession, receipt *AllocationReceipt) ([]CLIListedSession, error) {
	if receipt.canReview() {
		if err := p.checkLocalAliases(ctx, local, rows); err != nil {
			return nil, err
		}
	}
	fresh, err := p.lateGuard(ctx).clean(ctx, p, dial, rows, local, receipt)
	if err != nil {
		return nil, fmt.Errorf("%w；超时后出现新会话，未能安全确认归属或释放，请先核对显卡池", ErrRuntimeCleanupUnconfirmed)
	}
	// 同一把账号锁内已双查释放的迟到卡，不再属于下一次快照。
	if receipt != nil {
		for _, s := range receipt.LateReleases {
			if local[s.Name].Endpoint == s.Endpoint {
				delete(local, s.Name)
			}
		}
	}
	return fresh, nil
}
