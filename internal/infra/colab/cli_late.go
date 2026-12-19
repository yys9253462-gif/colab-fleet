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

type cliTrackingKey struct{}

// 无限轮询也不能无限积累超时别名。达到保护容量时停止追加申请，要求核对。
const maxLateCLINames = 512

// 无名迟到卡只在申请发出后的这段时间内按同型名额认领，与不限轮数复核的十分钟判断一致。
// 超出窗口的无名实例可能是用户在别处手动开启的，只告警不停卡。
const cliLateUnnamedWindow = 10 * time.Minute

// WithCLIAllocationTracking 只在本次任务内跨轮、跨档共享迟到回执的线索。CLIProfile 会因核验缓存过期而重建。
func WithCLIAllocationTracking(ctx context.Context) context.Context {
	if ctx.Value(cliTrackingKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, cliTrackingKey{}, &sync.Map{})
}

// 每个账号的字段由互斥锁保护，确保在 Go 内存模型与并发检测下具备明确同步边界。账号目录复用时必须再次核对身份。
type cliLateGuard struct {
	mu             sync.Mutex
	owner          string
	prior          map[string]string
	pending        map[string]string      // 已经连续复核无新增的申请名称及所请求的加速器
	sentAt         map[string]time.Time   // 各申请名称的发出时间，用于限定无名实例的认领窗口
	remaining      map[string]int         // 无名回执仅消耗同档名额，不猜测它对应哪一路
	unnamedClaimed map[string][]time.Time // 按卡型记录已确认回收无名卡的认领时间，随 remaining 归零清空
	overflow       bool
	poolMutated    bool // 登记超时后本任务是否已合法接受新卡入池
	nowFn          func() time.Time
}

func (g *cliLateGuard) now() time.Time {
	if g.nowFn != nil {
		return g.nowFn()
	}
	return time.Now()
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

// recordReleased 在本任务对已释放实例完成双查停机确认后，从 prior 基线同步剔除该端点，
// 防止已释放的降级卡残留 prior 导致后续精确具名迟到卡被拒绝自动回收。
func (g *cliLateGuard) recordReleased(p *CLIProfile, endpoint string) {
	if g == nil || p == nil || endpoint == "" {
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
	delete(g.prior, endpoint)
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
	g.rememberSent(p, b, names, nil)
}

// rememberSent 登记超时申请；sent 缺少的名称按登记时间计，只会让窗口更晚结束，调用方应尽量传入发出时间。
func (g *cliLateGuard) rememberSent(p *CLIProfile, b *cliBillingBaseline, names map[string]string, sent map[string]time.Time) {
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
		g.sentAt = map[string]time.Time{}
		g.remaining = map[string]int{}
		g.unnamedClaimed = map[string][]time.Time{}
		g.poolMutated = false
	} else if !strings.EqualFold(*owner, g.owner) {
		// 账号目录复用于不同身份时严禁混写超时记录，立刻置溢出阻断后续盲发并强制人工核对。
		g.overflow = true
		return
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
		at, ok := sent[name]
		if !ok || at.IsZero() {
			at = g.now()
		}
		g.sentAt[name] = at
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
	seenNamed := map[string]bool{}
	// 第一遍：先核对全部旧基线与精确具名迟到卡，确定哪些窗口内申请已由具名回执自身消耗，
	// 防止无名实例（无论排在具名之前还是之后）借用已具名匹配项的新鲜名额。
	for _, s := range rows {
		if name, ok := g.prior[s.Endpoint]; ok {
			if name != s.Name {
				return nil, errCLIWrongSession
			}
			continue
		}
		// 跨轮已发生合法卡池变更时，禁止仅凭卡型名额盲停无名 [?] 实例，交由人工或持久复核处理。
		if s.Name == "" {
			if g.poolMutated {
				return nil, errCLIWrongSession
			}
			continue
		}
		accel := strings.ToUpper(s.Accelerator)
		if !cliEndpointValue.MatchString(s.Endpoint) || remaining[accel] <= 0 || g.pending[s.Name] != accel || seenNamed[s.Name] {
			return nil, errCLIWrongSession
		}
		seenNamed[s.Name] = true
		remaining[accel]--
	}

	// 仅统计未被本轮具名回执与历史无名回收消耗、且仍在 10 分钟窗口内的同型申请名额供无名实例认领。
	now := g.now()
	sentByAccel := map[string][]time.Time{}
	for name, accel := range g.pending {
		if seenNamed[name] {
			continue
		}
		if at, ok := g.sentAt[name]; ok {
			sentByAccel[accel] = append(sentByAccel[accel], at)
		}
	}
	fresh := map[string]int{}
	for accel, sentTimes := range sentByAccel {
		slices.SortFunc(sentTimes, time.Time.Compare)
		used := make([]bool, len(sentTimes))
		claimedTimes := slices.Clone(g.unnamedClaimed[accel])
		slices.SortFunc(claimedTimes, time.Time.Compare)
		for _, claimedAt := range claimedTimes {
			matchedIdx := -1
			for i, st := range sentTimes {
				if used[i] {
					continue
				}
				if !st.After(claimedAt) && claimedAt.Sub(st) <= cliLateUnnamedWindow {
					matchedIdx = i
					break
				}
			}
			if matchedIdx < 0 {
				// 时钟微小回拨兜底：保守扣减最早一条当前窗口内未消耗申请，杜绝超额放行。
				for i, st := range sentTimes {
					if !used[i] && now.Sub(st) <= cliLateUnnamedWindow {
						matchedIdx = i
						break
					}
				}
			}
			if matchedIdx >= 0 {
				used[matchedIdx] = true
			}
		}
		count := 0
		for i, st := range sentTimes {
			if !used[i] && now.Sub(st) <= cliLateUnnamedWindow {
				count++
			}
		}
		fresh[accel] = min(count, remaining[accel])
	}

	// 第二遍：按原清单顺序汇总待回收项并校核无名实例名额。
	var matched []CLIListedSession
	hasUnnamed := false
	for _, s := range rows {
		if _, ok := g.prior[s.Endpoint]; ok {
			continue
		}
		if s.Name == "" {
			accel := strings.ToUpper(s.Accelerator)
			if !cliEndpointValue.MatchString(s.Endpoint) || remaining[accel] <= 0 || fresh[accel] <= 0 {
				return nil, errCLIWrongSession
			}
			fresh[accel]--
			remaining[accel]--
			hasUnnamed = true
		}
		matched = append(matched, s)
	}
	// 仅当待回收集合含无名 [?] 实例时，强制要求全部旧基线端点均在位，防旧基线丢别名被误停；
	// 若待回收集合全为精确具名匹配且清单无未归属会话，允许旧基线卡已降级释放或自然下线后安全回收。
	if hasUnnamed && len(rows) != len(g.prior)+len(matched) {
		return nil, errCLIWrongSession
	}
	return matched, nil
}

func (g *cliLateGuard) confirmedLocked(s CLIListedSession) {
	accel := strings.ToUpper(s.Accelerator)
	if s.Name != "" {
		delete(g.pending, s.Name)
		delete(g.sentAt, s.Name)
	} else {
		if g.unnamedClaimed == nil {
			g.unnamedClaimed = map[string][]time.Time{}
		}
		g.unnamedClaimed[accel] = append(g.unnamedClaimed[accel], g.now())
	}
	g.remaining[accel]--
	if g.remaining[accel] == 0 {
		delete(g.remaining, accel)
		delete(g.unnamedClaimed, accel)
		maps.DeleteFunc(g.pending, func(name string, card string) bool {
			if card == accel {
				delete(g.sentAt, name)
				return true
			}
			return false
		})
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
		// 此阶段尚未核对用量实例数一致性，仅执行只读冲突与年轻别名检查；超 10 分钟死别名留待 readBaseline 后安全剪除。
		if err := p.checkLocalAliasesReadOnly(ctx, local, rows); err != nil {
			return nil, err
		}
	}
	fresh, err := p.lateGuard(ctx).clean(ctx, p, dial, rows, local, receipt)
	if err != nil {
		if dial != nil && errors.Is(err, ErrCLIProxyFailed) {
			return nil, &cliUnconfirmedProxyError{
				msg: fmt.Sprintf("%s；超时后出现新会话，经代理核对或释放时代理连接中断（%s），请先核对显卡池", ErrRuntimeCleanupUnconfirmed, RedactSecrets(err.Error())),
			}
		}
		return nil, fmt.Errorf("%w；超时后出现新会话，未能安全确认归属或释放，请先核对显卡池（%w）", ErrRuntimeCleanupUnconfirmed, err)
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
