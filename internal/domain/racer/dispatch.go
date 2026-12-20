// 本文件封装多区域防本机直连挤占调度算法、区域出口解析、胜出显卡择优排序与可中断休眠工具。
package racer

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

// DispatchTarget 表示本轮单路并发探测的（账号 × 区域槽位 × 候选节点）执行计划项。
type DispatchTarget struct {
	Account   candidateAccount
	Slot      *RegionExitSlot
	Candidate *RegionCandidate
}

const (
	// proxyTripBaseCooldown 代理节点首次熔断后的基础冷却时长（必须大于单轮 G4 31 秒等待，防未跨轮即过期）。
	proxyTripBaseCooldown = 90 * time.Second
	// proxyTripMaxCooldown 代理节点连续熔断后的指数退避冷却上限。
	proxyTripMaxCooldown = 900 * time.Second
	// proxyHealthyDecayStreak 代理节点连续健康轮数达到该门槛才递减一次惩罚计数，防单次 503 洗白高频断流节点。
	proxyHealthyDecayStreak = 3
)

// proxyHealthyMinInterval 错峰多波并发模式下相邻健康观测的最小时间间隔，防多账号在短时间相邻子波内快速洗白抖动代理。
var proxyHealthyMinInterval = 30 * time.Second

func proxyTripMinSkipRounds(strikes int) int {
	switch {
	case strikes <= 1:
		return 2
	case strikes == 2:
		return 4
	case strikes == 3:
		return 8
	default:
		return 12
	}
}

type proxyTripEntry struct {
	strikes          int
	until            time.Time
	trippedRound     int
	resumeRound      int
	skipRounds       int
	trippedGen       uint64
	healthyStreak    int
	lastHealthyRound int
	lastHealthyAt    time.Time
}

type slotCursorState struct {
	index int
	round int
}

// proxyCircuitBreaker 维护单次任务内各代理节点的真实冷却时间窗口与槽位轮换指针，
// 防止全挂地区槽位每轮重置熔断并无限死磕首节点，同时对同轮/同代共享代理连带故障去重并阻止游标倒退。
type proxyCircuitBreaker struct {
	hardware    map[string]hardwareFailure
	entries     map[string]proxyTripEntry
	slotCursors map[string]slotCursorState
	waveScale   int
}

func newProxyCircuitBreaker() *proxyCircuitBreaker {
	return &proxyCircuitBreaker{
		hardware:    make(map[string]hardwareFailure),
		entries:     make(map[string]proxyTripEntry),
		slotCursors: make(map[string]slotCursorState),
		waveScale:   1,
	}
}

func (b *proxyCircuitBreaker) setWaveScale(waves int) {
	if b == nil {
		return
	}
	if waves < 1 {
		waves = 1
	}
	b.waveScale = waves
}

func (b *proxyCircuitBreaker) effectiveWaveScale() int {
	if b == nil || b.waveScale < 1 {
		return 1
	}
	return b.waveScale
}

// trip 记录代理节点故障、按指数退避设置时间与轮次双门槛冷却（90s → 180s → 300s → 600s），返回本次冷却时长及是否为新触发的熔断。
// 1. 同轮、同代共享拨号器或在冷却窗口内的连带报错直接去重，避免多账号共享节点时单次故障瞬间叠加至最高冷却；
// 2. slotCursors 仅允许当前或更新轮次且当前游标正指向该故障节点时前移，禁止晚到旧错倒退游标。
func (b *proxyCircuitBreaker) trip(nodeID string, slot *RegionExitSlot, round int, dialerGen uint64, now time.Time) (time.Duration, bool) {
	if b == nil || strings.TrimSpace(nodeID) == "" {
		return 0, false
	}
	entry, exists := b.entries[nodeID]
	if exists {
		stillCooling := now.Before(entry.until)
		sameRound := round > 0 && entry.trippedRound == round
		sameGen := dialerGen > 0 && entry.trippedGen == dialerGen
		if stillCooling || sameRound || sameGen {
			remain := time.Duration(0)
			if stillCooling {
				remain = entry.until.Sub(now)
			}
			return remain, false
		}
	}
	entry.strikes++
	entry.healthyStreak = 0
	cooldown := proxyTripBaseCooldown
	for i := 1; i < entry.strikes && cooldown < proxyTripMaxCooldown; i++ {
		cooldown *= 2
	}
	if cooldown > proxyTripMaxCooldown {
		cooldown = proxyTripMaxCooldown
	}
	entry.until = now.Add(cooldown)
	entry.trippedRound = round
	skip := proxyTripMinSkipRounds(entry.strikes) * b.effectiveWaveScale()
	entry.skipRounds = skip
	if round > 0 {
		// 跳过完整 skip 个后续波/轮次（非错峰第 1 轮跳 2 轮 -> 第 4 轮恢复；错峰按完整波周期换算）。
		entry.resumeRound = round + skip + 1
	}
	entry.trippedGen = dialerGen
	b.entries[nodeID] = entry

	b.advanceCandidate(nodeID, slot, round)
	return cooldown, true
}

// skipRoundsFor 返回指定代理节点当前对应的最少跳过轮/波数，用于清晰输出熔断日志。
func (b *proxyCircuitBreaker) skipRoundsFor(nodeID string) int {
	if b == nil {
		return 0
	}
	entry, ok := b.entries[nodeID]
	if !ok {
		return 0
	}
	if entry.skipRounds > 0 {
		return entry.skipRounds
	}
	return proxyTripMinSkipRounds(entry.strikes) * b.effectiveWaveScale()
}

// 慢分配只轮换同国候选，不等同网络故障，不熔断唯一可用的出口。
func (b *proxyCircuitBreaker) advanceCandidate(nodeID string, slot *RegionExitSlot, round int) {
	if slot != nil && !slot.IsDirect && len(slot.Candidates) > 1 {
		n := len(slot.Candidates)
		for idx, c := range slot.Candidates {
			if c.NodeID != nodeID {
				continue
			}
			cur := b.slotCursors[slot.RegionCode]
			// 仅当轮次不早于游标记录轮次，且游标正指向当前故障节点时，才单调前移至下一候选。
			if (round == 0 || round >= cur.round) && cur.index%n == idx {
				nextRound := cur.round
				if round > nextRound {
					nextRound = round
				}
				b.slotCursors[slot.RegionCode] = slotCursorState{
					index: (idx + 1) % n,
					round: nextRound,
				}
			}
			break
		}
	}
}

// isTripped 判断指定代理节点在 now 时刻是否仍处于熔断冷却期内。
func (b *proxyCircuitBreaker) isTripped(nodeID string, now time.Time) bool {
	return b.isTrippedForRound(nodeID, 0, now)
}

// isTrippedForRound 联合校验时间冷却与最少跳过轮数门槛，避免单轮长耗时或账号隔离熬过纯时间冷却。
func (b *proxyCircuitBreaker) isTrippedForRound(nodeID string, round int, now time.Time) bool {
	if b == nil {
		return false
	}
	entry, ok := b.entries[nodeID]
	if ok {
		if now.Before(entry.until) {
			return true
		}
		if round > 0 && entry.resumeRound > 0 && round < entry.resumeRound {
			return true
		}
	}
	return now.Before(b.hardware[nodeID].until)
}

func (b *proxyCircuitBreaker) penalizeHardware(id string, slot *RegionExitSlot, round int, now time.Time) {
	if id == "" {
		return
	}
	if b.hardware == nil {
		b.hardware = make(map[string]hardwareFailure)
	}
	e := b.hardware[id]
	if e.stale(now) {
		e = hardwareFailure{}
	}
	if e.trippedRound == round && round > 0 && now.Before(e.until) {
		return
	}
	e.trippedRound = round
	e.Last = now
	e.Strikes = min(7, e.Strikes+1)
	e.until = now.Add(hardwareBackoff(e.Strikes))
	b.hardware[id] = e
	b.advanceCandidate(id, slot, round)
}

// recordHealthy 在代理节点恢复正常通信后渐进衰减其连续故障次数：
// 1. 时间冷却未满、或回执来自同轮/旧代际时绝不解封（若单区域禁直连靠时间兜底放行了新代际真实探测，允许正常计入健康）；
// 2. 同一轮内多账号共享成功只计 1 次连续健康；
// 3. 连续健康达到 proxyHealthyDecayStreak（3 轮）才递减 1 次惩罚计数，归零后清除记录，防止单次 503 洗白高频坏节点。
func (b *proxyCircuitBreaker) recordHealthy(nodeID string, round int, dialerGen uint64, now time.Time) {
	if b == nil || strings.TrimSpace(nodeID) == "" {
		return
	}
	entry, ok := b.entries[nodeID]
	if !ok {
		return
	}
	if now.Before(entry.until) {
		return
	}
	if round <= entry.trippedRound {
		return
	}
	if dialerGen != 0 && dialerGen <= entry.trippedGen {
		return
	}
	if round > 0 && round <= entry.lastHealthyRound {
		return
	}
	if scale := b.effectiveWaveScale(); scale > 1 {
		if entry.lastHealthyRound > 0 && round > 0 && round-entry.lastHealthyRound < scale {
			return
		}
		if !entry.lastHealthyAt.IsZero() && now.Sub(entry.lastHealthyAt) < proxyHealthyMinInterval {
			return
		}
	}
	entry.lastHealthyRound = round
	entry.lastHealthyAt = now
	entry.healthyStreak++
	if entry.healthyStreak >= proxyHealthyDecayStreak {
		entry.healthyStreak = 0
		entry.strikes--
		if entry.strikes <= 0 {
			delete(b.entries, nodeID)
			return
		}
	}
	b.entries[nodeID] = entry
}

// pickCandidate 从槽位轮换指针起挑选首个未处于冷却期且本轮未使用的候选节点；
// 正常未熔断时始终优先沿用当前健康主节点，仅在熔断触发 trip 时推进指针；
// 若槽位内全部节点均处于冷却或已用尽则返回 nil，绝不重置熔断死磕首节点。
func (b *proxyCircuitBreaker) pickCandidate(slot RegionExitSlot, used map[string]struct{}, now time.Time) *RegionCandidate {
	return b.pickCandidateForRound(slot, used, 0, now)
}

func (b *proxyCircuitBreaker) pickCandidateForRound(slot RegionExitSlot, used map[string]struct{}, round int, now time.Time) *RegionCandidate {
	n := len(slot.Candidates)
	if n == 0 {
		return nil
	}
	start := 0
	if b != nil && !slot.IsDirect {
		start = b.slotCursors[slot.RegionCode].index % n
	}
	for offset := 0; offset < n; offset++ {
		idx := (start + offset) % n
		c := slot.Candidates[idx]
		if !slot.IsDirect && b.isTrippedForRound(c.NodeID, round, now) {
			continue
		}
		if used != nil {
			if _, isUsed := used[c.NodeID]; isUsed {
				continue
			}
		}
		cp := c
		return &cp
	}
	return nil
}

// filterSelfLoopSlots 当开启本机直连时剔除与服务器本机公网出口完全一致的自环代理候选，避免同一公网 IP 重复并发打谷歌。
// 返回过滤后的槽位、被整槽去重的地区展示标签，以及需要立即释放的自环候选清理函数。
func filterSelfLoopSlots(slots []RegionExitSlot, includeDirect bool) ([]RegionExitSlot, []string, []func() error) {
	_ = includeDirect
	if len(slots) == 0 {
		return slots, nil, nil
	}
	hasDirect := false
	for _, sl := range slots {
		if sl.IsDirect || strings.EqualFold(sl.RegionCode, "DIRECT") {
			hasDirect = true
			break
		}
	}
	if !hasDirect {
		return slots, nil, nil
	}
	filtered := make([]RegionExitSlot, 0, len(slots))
	var skippedLabels []string
	var closers []func() error
	for _, sl := range slots {
		if sl.IsDirect || strings.EqualFold(sl.RegionCode, "DIRECT") {
			filtered = append(filtered, sl)
			continue
		}
		kept := make([]RegionCandidate, 0, len(sl.Candidates))
		removedAny := false
		for _, c := range sl.Candidates {
			if c.SelfLoop {
				removedAny = true
				if c.Close != nil {
					closers = append(closers, c.Close)
				}
				continue
			}
			kept = append(kept, c)
		}
		if len(kept) == 0 {
			if removedAny {
				skippedLabels = append(skippedLabels, sl.DisplayLabel())
			}
			continue
		}
		sl.Candidates = kept
		filtered = append(filtered, sl)
	}
	return filtered, skippedLabels, closers
}

// planRegionDispatchWithBreaker 结合真实冷却熔断器与槽位轮换指针规划本轮多区域并发目标；
// 全挂地区在冷却期内会让出并发槽位，全部所选地区均无可用代理且禁用直连时返回空切片以触发止损。
func planRegionDispatchWithBreaker(
	accounts []candidateAccount,
	slots []RegionExitSlot,
	perAccConcurrency int,
	regionCursor int,
	breaker *proxyCircuitBreaker,
	now time.Time,
) ([]DispatchTarget, int) {
	return planRegionDispatchWithBreakerForRound(accounts, slots, perAccConcurrency, regionCursor, breaker, 0, now)
}

func planRegionDispatchWithBreakerForRound(
	accounts []candidateAccount,
	slots []RegionExitSlot,
	perAccConcurrency int,
	regionCursor int,
	breaker *proxyCircuitBreaker,
	round int,
	now time.Time,
) ([]DispatchTarget, int) {
	targets, nextCursor := planRegionDispatchInner(accounts, slots, perAccConcurrency, regionCursor, breaker, round, now)
	// 若全部代理仅因轮次门槛被跳过但时间冷却已满且无其他出口（避免单区域禁直连配置轮次不递增死锁），退回纯时间冷却放行。
	if len(targets) == 0 && round > 0 {
		return planRegionDispatchInner(accounts, slots, perAccConcurrency, regionCursor, breaker, 0, now)
	}
	return targets, nextCursor
}

func planRegionDispatchInner(
	accounts []candidateAccount,
	slots []RegionExitSlot,
	perAccConcurrency int,
	regionCursor int,
	breaker *proxyCircuitBreaker,
	round int,
	now time.Time,
) ([]DispatchTarget, int) {
	if len(accounts) == 0 || len(slots) == 0 {
		return nil, regionCursor
	}
	if perAccConcurrency < 1 {
		perAccConcurrency = 1
	}
	if perAccConcurrency > 6 {
		perAccConcurrency = 6
	}

	proxySlots := make([]RegionExitSlot, 0, len(slots))
	directSlots := make([]RegionExitSlot, 0, 1)
	for _, sl := range slots {
		if sl.IsDirect || strings.EqualFold(sl.RegionCode, "DIRECT") {
			if breaker.isTripped(hardwareDirect, now) {
				continue
			}
			directSlots = append(directSlots, sl)
		} else if len(sl.Candidates) > 0 {
			proxySlots = append(proxySlots, sl)
		}
	}

	targets := make([]DispatchTarget, 0, len(accounts)*perAccConcurrency)
	proxyStride := 0

	for accIdx, acc := range accounts {
		chosen := 0
		if len(proxySlots) > 0 {
			for offset := 0; offset < len(proxySlots) && chosen < perAccConcurrency; offset++ {
				slotCopy := proxySlots[(regionCursor+accIdx+offset)%len(proxySlots)]
				cand := breaker.pickCandidateForRound(slotCopy, nil, round, now)
				if cand == nil {
					continue
				}
				targets = append(targets, DispatchTarget{
					Account:   acc,
					Slot:      &slotCopy,
					Candidate: cand,
				})
				chosen++
			}
		}

		// 游标按单个账号已用的地区数前进。累加所有账号会在整除地区数时永远停在原位。
		proxyStride = max(proxyStride, chosen)

		for _, dSlot := range directSlots {
			if chosen >= perAccConcurrency {
				break
			}
			slotCopy := dSlot
			cand := breaker.pickCandidateForRound(slotCopy, nil, round, now)
			if cand == nil {
				cand = &RegionCandidate{
					NodeID:      "direct",
					NodeName:    "本机直连",
					RegionCode:  "DIRECT",
					RegionLabel: "本机直连",
					RegionFlag:  "🏠",
					IsDirect:    true,
				}
			}
			targets = append(targets, DispatchTarget{
				Account:   acc,
				Slot:      &slotCopy,
				Candidate: cand,
			})
			chosen++
		}
	}

	nextCursor := regionCursor
	if len(proxySlots) > 0 && proxyStride > 0 {
		nextCursor = (regionCursor + proxyStride) % len(proxySlots)
	}
	return targets, nextCursor
}

// PlanRegionDispatch 严格执行「防本机直连挤占多区域」调度策略：
// 第一优先用全部非直连国家代理槽位（按游标轮换错峰覆盖）填满 perAccConcurrency；
// 第二优先仅在并发槽位仍有富余（或代理槽位耗尽）且存在直连槽位时，才补充派发本机直连。
func PlanRegionDispatch(
	accounts []candidateAccount,
	slots []RegionExitSlot,
	perAccConcurrency int,
	regionCursor int,
	trippedNodes map[string]struct{},
) ([]DispatchTarget, int) {
	if len(accounts) == 0 || len(slots) == 0 {
		return nil, regionCursor
	}
	if perAccConcurrency < 1 {
		perAccConcurrency = 1
	}
	if perAccConcurrency > 6 {
		perAccConcurrency = 6
	}

	proxySlots := make([]RegionExitSlot, 0, len(slots))
	directSlots := make([]RegionExitSlot, 0, 1)
	for _, sl := range slots {
		if sl.IsDirect || strings.EqualFold(sl.RegionCode, "DIRECT") {
			directSlots = append(directSlots, sl)
		} else if len(sl.Candidates) > 0 {
			proxySlots = append(proxySlots, sl)
		}
	}

	targets := make([]DispatchTarget, 0, len(accounts)*perAccConcurrency)
	proxyStride := 0

	for accIdx, acc := range accounts {
		chosen := 0
		if len(proxySlots) > 0 {
			for offset := 0; offset < len(proxySlots) && chosen < perAccConcurrency; offset++ {
				slotCopy := proxySlots[(regionCursor+accIdx+offset)%len(proxySlots)]
				cand := pickCandidateFromSlot(slotCopy, trippedNodes, nil)
				if cand == nil {
					continue
				}
				targets = append(targets, DispatchTarget{
					Account:   acc,
					Slot:      &slotCopy,
					Candidate: cand,
				})
				chosen++
			}
		}

		// 游标按单个账号已用的地区数前进。累加所有账号会在整除地区数时永远停在原位。
		proxyStride = max(proxyStride, chosen)

		for _, dSlot := range directSlots {
			if chosen >= perAccConcurrency {
				break
			}
			slotCopy := dSlot
			cand := pickCandidateFromSlot(slotCopy, trippedNodes, nil)
			if cand == nil {
				cand = &RegionCandidate{
					NodeID:      "direct",
					NodeName:    "本机直连",
					RegionCode:  "DIRECT",
					RegionLabel: "本机直连",
					RegionFlag:  "🏠",
					IsDirect:    true,
				}
			}
			targets = append(targets, DispatchTarget{
				Account:   acc,
				Slot:      &slotCopy,
				Candidate: cand,
			})
			chosen++
		}
	}

	nextCursor := regionCursor
	if len(proxySlots) > 0 && proxyStride > 0 {
		nextCursor = (regionCursor + proxyStride) % len(proxySlots)
	}
	return targets, nextCursor
}

func pickCandidateFromSlot(slot RegionExitSlot, tripped map[string]struct{}, used map[string]struct{}) *RegionCandidate {
	for i := range slot.Candidates {
		c := slot.Candidates[i]
		if _, isTripped := tripped[c.NodeID]; isTripped {
			continue
		}
		if used != nil {
			if _, isUsed := used[c.NodeID]; isUsed {
				continue
			}
		}
		cp := c
		return &cp
	}
	return nil
}

// resolveRegionSlotsChecked 解析多区域代理槽位；若底层 MultiSlotRegionProvider 查询报错，直接向上透传错误，
// 供运行期周期刷新保留原槽位与健康拨号器池，严禁因瞬时读库失败静默回退单节点或销毁活跃连接。
func (s *Service) resolveRegionSlotsChecked(ctx context.Context, enabled bool, regionCodes []string, includeDirect bool) ([]RegionExitSlot, error) {
	if !enabled {
		return nil, nil
	}
	if multi, ok := s.regionProvider.(MultiSlotRegionProvider); ok {
		return multi.ResolveRegionSlots(ctx, regionCodes, includeDirect)
	}
	return s.resolveRegionSlotsFallback(ctx, regionCodes, includeDirect), nil
}

func (s *Service) resolveRegionSlots(ctx context.Context, enabled bool, regionCodes []string, includeDirect bool) []RegionExitSlot {
	if !enabled {
		return nil
	}
	if slots, err := s.resolveRegionSlotsChecked(ctx, enabled, regionCodes, includeDirect); err == nil {
		return slots
	}
	return s.resolveRegionSlotsFallback(ctx, regionCodes, includeDirect)
}

func (s *Service) resolveRegionSlotsFallback(ctx context.Context, regionCodes []string, includeDirect bool) []RegionExitSlot {
	slots := make([]RegionExitSlot, 0, len(regionCodes)+1)
	if s.regionProvider != nil {
		for _, code := range regionCodes {
			if strings.EqualFold(code, "DIRECT") {
				// 严禁因 regionCodes 中携带 DIRECT 绕过调用方显式声明的 includeDirect=false。
				continue
			}
			dial, cand, err := s.regionProvider.PickRegionDialer(ctx, code)
			if err != nil || (dial == nil && cand == nil) {
				continue
			}
			c := RegionCandidate{
				NodeID:      "region-" + code,
				NodeName:    code + " 代理出口",
				RegionCode:  code,
				RegionLabel: code,
				RegionFlag:  "🌐",
				Dial:        dial,
			}
			if cand != nil {
				c = *cand
				if c.Dial == nil {
					c.Dial = dial
				}
			}
			// 回退路径统一包装为按需 OpenDialer：首次领用预建句柄，熔断驱逐后冷却恢复时重新向 regionProvider 拉取全新拨号器。
			if !c.IsDirect && c.OpenDialer == nil && c.Dial != nil {
				regionCode := code
				provider := s.regionProvider
				var initMu sync.Mutex
				initDial := c.Dial
				initClose := c.Close
				c.Dial = nil
				c.OpenDialer = func(openCtx context.Context) (DialFunc, func() error, error) {
					initMu.Lock()
					if initDial != nil {
						d, cl := initDial, initClose
						initDial, initClose = nil, nil
						initMu.Unlock()
						return d, cl, nil
					}
					initMu.Unlock()
					freshDial, freshCand, freshErr := provider.PickRegionDialer(openCtx, regionCode)
					if freshErr != nil {
						return nil, nil, freshErr
					}
					if freshCand != nil {
						if freshDial == nil {
							freshDial = freshCand.Dial
						}
						if freshDial == nil && freshCand.OpenDialer != nil {
							return freshCand.OpenDialer(openCtx)
						}
						if freshDial != nil {
							return freshDial, freshCand.Close, nil
						}
					}
					if freshDial == nil {
						return nil, nil, errors.New("区域代理提供方未返回可用拨号器")
					}
					return freshDial, nil, nil
				}
				c.Close = func() error {
					initMu.Lock()
					cl := initClose
					initDial, initClose = nil, nil
					initMu.Unlock()
					if cl != nil {
						return cl()
					}
					return nil
				}
			}
			slots = append(slots, RegionExitSlot{
				RegionCode:  code,
				RegionLabel: c.RegionLabel,
				RegionFlag:  c.RegionFlag,
				IsDirect:    false,
				Candidates:  []RegionCandidate{c},
			})
		}
	}
	if includeDirect {
		slots = append(slots, RegionExitSlot{
			RegionCode:  "DIRECT",
			RegionLabel: "本机直连",
			RegionFlag:  "🏠",
			IsDirect:    true,
			Candidates: []RegionCandidate{{
				NodeID:      "direct",
				NodeName:    "本机直连",
				RegionCode:  "DIRECT",
				RegionLabel: "本机直连",
				RegionFlag:  "🏠",
				IsDirect:    true,
			}},
		})
	}
	return slots
}

func compareLaunchTargetSpeed(a, b DispatchTarget) int {
	aDirect := a.Candidate == nil || a.Candidate.IsDirect
	bDirect := b.Candidate == nil || b.Candidate.IsDirect
	if aDirect != bDirect {
		if aDirect {
			return -1
		}
		return 1
	}
	la, lb := 1<<30, 1<<30
	if a.Candidate != nil && a.Candidate.LatencyMs > 0 {
		la = a.Candidate.LatencyMs
	}
	if b.Candidate != nil && b.Candidate.LatencyMs > 0 {
		lb = b.Candidate.LatencyMs
	}
	if la != lb {
		if la < lb {
			return -1
		}
		return 1
	}
	return 0
}

// orderTargetsForLaunch 规划同波多区域目标的并发起飞顺序：
//  1. 每个账号首次遇到该出口组合时（第 1 轮），严格按「直连优先、低延迟升序」排列，保留最快健康路优先承担预检的特性；
//  2. 同一账号在后续轮次再次派发同一组多区域出口时，按轮次轻量左旋其出口列表，
//     让单号受异步每分钟配额约束时轮流由美国、日本、新加坡等不同区域抢占异步通道，避免固定死磕首区域；
//  3. 多账号同波时按槽位交错合并，保证每个账号当轮首选区域都在排头起飞。
func orderTargetsForLaunch(waveTargets []DispatchTarget, accountRotations map[string]int) []DispatchTarget {
	if len(waveTargets) <= 1 {
		return slices.Clone(waveTargets)
	}
	accOrder := make([]string, 0, len(waveTargets))
	byAcc := make(map[string][]DispatchTarget, len(waveTargets))
	maxPerAcc := 0
	for _, tg := range waveTargets {
		id := tg.Account.id
		if _, exists := byAcc[id]; !exists {
			accOrder = append(accOrder, id)
		}
		byAcc[id] = append(byAcc[id], tg)
		if len(byAcc[id]) > maxPerAcc {
			maxPerAcc = len(byAcc[id])
		}
	}
	if maxPerAcc <= 1 {
		ordered := slices.Clone(waveTargets)
		slices.SortStableFunc(ordered, compareLaunchTargetSpeed)
		return ordered
	}

	rotated := make([][]DispatchTarget, 0, len(accOrder))
	for _, id := range accOrder {
		list := slices.Clone(byAcc[id])
		slices.SortStableFunc(list, compareLaunchTargetSpeed)
		if len(list) > 1 && accountRotations != nil {
			var keyBuilder strings.Builder
			keyBuilder.WriteString(id)
			for _, tg := range list {
				keyBuilder.WriteByte('|')
				if tg.Slot != nil && strings.TrimSpace(tg.Slot.RegionCode) != "" {
					keyBuilder.WriteString(strings.ToUpper(strings.TrimSpace(tg.Slot.RegionCode)))
				} else {
					keyBuilder.WriteString("DIRECT")
				}
			}
			rotKey := keyBuilder.String()
			rot := accountRotations[rotKey]
			accountRotations[rotKey] = rot + 1
			if shift := rot % len(list); shift > 0 {
				shifted := make([]DispatchTarget, 0, len(list))
				shifted = append(shifted, list[shift:]...)
				shifted = append(shifted, list[:shift]...)
				list = shifted
			}
		}
		rotated = append(rotated, list)
	}
	if len(rotated) == 1 {
		return rotated[0]
	}
	launchOrder := make([]DispatchTarget, 0, len(waveTargets))
	for rank := 0; rank < maxPerAcc; rank++ {
		for _, list := range rotated {
			if rank < len(list) {
				launchOrder = append(launchOrder, list[rank])
			}
		}
	}
	return launchOrder
}

func rankAllocation(res *AllocateResult, priorities []string) int {
	gpuUpper := strings.ToUpper(res.GPUType)
	tierIdx := len(priorities) + 1
	for idx, p := range priorities {
		if strings.Contains(gpuUpper, strings.ToUpper(strings.Split(p, "-")[0])) {
			tierIdx = idx
			break
		}
	}
	vramScore := int(math.Max(0, 1024-res.VerifiedVRAMGB))
	return tierIdx*10000 + vramScore
}

func sleepWithCancel(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
