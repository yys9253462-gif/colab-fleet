package racer

import (
	"slices"
	"time"
)

const (
	hardwareDirect = "direct"
	hardwareWindow = 6 * time.Hour
)

// 冷却截止及轮号只在本次执行有效。重启按最近失败时间和次数重算。
type hardwareFailure struct {
	Last         time.Time
	Strikes      int
	until        time.Time
	trippedRound int
}

func (f hardwareFailure) stale(now time.Time) bool {
	return f.Last.IsZero() || now.Sub(f.Last) >= hardwareWindow
}

// 仅在多条不同出口都出错时累加账号级退避。旧版没有时间的计数不再延长惩罚。
func (r *reviewRecord) expireHardware(now time.Time) {
	for k, f := range r.Hardware {
		if f.stale(now) {
			delete(r.Hardware, k)
		}
	}
	if len(r.Hardware) < 2 {
		r.Unknown = 0
	}
}

func (b *proxyCircuitBreaker) restoreHardware(c *continuousRun, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.records {
		r.expireHardware(now)
		for id, f := range r.Hardware {
			if f.Last.After(b.hardware[id].Last) {
				f.until = f.Last.Add(hardwareBackoff(f.Strikes))
				b.hardware[id] = f
			}
		}
	}
}

func otherHardwareRoute(slots []RegionExitSlot, includeDirect bool, route string) bool {
	if includeDirect && route != hardwareDirect {
		return true
	}
	for _, slot := range slots {
		if slot.IsDirect {
			continue
		}
		for _, n := range slot.Candidates {
			if n.NodeID != "" && n.NodeID != route {
				return true
			}
		}
	}
	return false
}

type hardwarePenaltyResult struct {
	count   int
	delay   time.Duration
	account bool
}

// 同一端点的标记、失败次数和检查点原子更新。重复复核不能把一次故障算成多次。
// 无会话名官方命令行卡不可入池，也不算硬件探测故障，绝不惩罚出口或账号。
func (c *continuousRun) coolUnknown(card *AllocateResult, target *DispatchTarget, b *proxyCircuitBreaker, slots []RegionExitSlot, direct bool, round int) hardwarePenaltyResult {
	if card == nil || anonymousCLICard(card) {
		return hardwarePenaltyResult{}
	}
	c.mu.Lock()
	r := c.record(card.AccountID)
	ep := card.ColabEndpoint
	if r.Measuring[ep] {
		c.mu.Unlock()
		return hardwarePenaltyResult{}
	}
	if r.Measuring == nil {
		r.Measuring = make(map[string]bool)
	}
	r.Measuring[ep] = true
	route := hardwareDirect
	var slot *RegionExitSlot
	if target != nil {
		slot = target.Slot
		if n := target.Candidate; n != nil && !n.IsDirect && n.NodeID != "" {
			route = n.NodeID
		}
	} else {
		for _, claim := range r.Claims {
			if claim.Endpoint == ep && claim.ExitID != "" {
				route = claim.ExitID
				break
			}
		}
	}
	now := c.svc.nowUTC()
	r.expireHardware(now)
	b.penalizeHardware(route, slot, round, now)
	if r.Hardware == nil {
		r.Hardware = make(map[string]hardwareFailure)
	}
	failure := b.hardware[route]
	r.Hardware[route] = failure
	result := hardwarePenaltyResult{delay: failure.until.Sub(now)}
	if len(r.Hardware) > 1 {
		r.Unknown = min(7, r.Unknown+1)
		result.count = r.Unknown
		result.delay = hardwareBackoff(r.Unknown)
		result.account = true
	} else if !otherHardwareRoute(slots, direct, route) {
		// 唯一出口的冷却即为下次可派发时间，不累计到账号故障数。
		result.count = failure.Strikes
	}
	if result.count > 0 && r.Until.Before(now.Add(result.delay)) {
		r.Until = now.Add(result.delay)
	}
	c.rev++
	targetRev := c.rev
	c.mu.Unlock()
	if c.flushCheckpoint(c.ctx, targetRev) != nil {
		c.mu.Lock()
		c.record(card.AccountID).Isolated = true
		c.mu.Unlock()
	}
	return result
}

// 以账号和端点为单位保留等待历史。一次清单漏列或面板重启不能重置计时。
type measurementWait struct {
	FirstSeen time.Time
	Deferrals int
}

// 超时前未轮到的端点排在下轮前面。保留原等待次序，新延迟的放队尾。
func (c *continuousRun) queueMeasurements(id string, cards []*AllocateResult) map[string]bool {
	c.mu.Lock()
	r := c.record(id)
	now := c.svc.nowUTC()
	pending := make(map[string]bool)
	expired := make(map[string]bool)
	changed := false
	for _, card := range cards {
		if card == nil || card.AccountID != id || card.ColabEndpoint == "" {
			continue
		}
		if anonymousCLICard(card) {
			// 无会话名官方命令行卡不可建隧道也不得入池，绝不延期实测或触发满限惩罚，顺手清退旧检查点残留记录。
			if _, ok := r.A100Wait[card.ColabEndpoint]; ok {
				delete(r.A100Wait, card.ColabEndpoint)
				changed = true
			}
			continue
		}
		if !card.MeasurementDeferred && card.GPUType != "A100" {
			continue
		}
		ep := card.ColabEndpoint
		if pending[ep] || expired[ep] {
			continue
		}
		wait := r.A100Wait[ep]
		if wait.FirstSeen.IsZero() {
			wait.FirstSeen = now
		}
		if card.MeasurementDeferred && wait.Deferrals < 5 {
			wait.Deferrals++
		}
		if now.Sub(wait.FirstSeen) >= 10*time.Minute || wait.Deferrals >= 5 {
			expired[ep] = true
		} else if card.MeasurementDeferred {
			pending[ep] = true
		}
		if r.A100Wait == nil {
			r.A100Wait = make(map[string]measurementWait)
		}
		if r.A100Wait[ep] != wait {
			r.A100Wait[ep] = wait
			changed = true
		}
	}
	next := make([]string, 0, len(pending))
	for _, ep := range r.Deferred {
		if pending[ep] {
			next = append(next, ep)
			delete(pending, ep)
		}
	}
	for _, card := range cards {
		if card != nil && pending[card.ColabEndpoint] {
			next = append(next, card.ColabEndpoint)
			delete(pending, card.ColabEndpoint)
		}
	}
	if !slices.Equal(next, r.Deferred) {
		r.Deferred = next
		changed = true
	}
	var targetRev uint64
	if changed {
		c.rev++
		targetRev = c.rev
	}
	c.mu.Unlock()
	if changed && c.flushCheckpoint(c.ctx, targetRev) != nil {
		c.mu.Lock()
		c.record(id).Isolated = true
		c.mu.Unlock()
	}
	return expired
}
