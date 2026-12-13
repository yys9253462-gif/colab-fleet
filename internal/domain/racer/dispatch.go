// 本文件封装多区域防本机直连挤占调度算法、区域出口解析、胜出显卡择优排序与可中断休眠工具。
package racer

import (
	"context"
	"math"
	"strings"
	"time"
)

// DispatchTarget 表示本轮单路并发探测的（账号 × 区域槽位 × 候选节点）执行计划项。
type DispatchTarget struct {
	Account   candidateAccount
	Slot      *RegionExitSlot
	Candidate *RegionCandidate
}

const (
	// proxyTripBaseCooldown 代理节点首次熔断后的基础冷却时长。
	proxyTripBaseCooldown = 30 * time.Second
	// proxyTripMaxCooldown 代理节点连续熔断后的指数退避冷却上限。
	proxyTripMaxCooldown = 180 * time.Second
)

type proxyTripEntry struct {
	strikes int
	until   time.Time
}

// proxyCircuitBreaker 维护单次任务内各代理节点的真实冷却时间窗口与槽位轮换指针，
// 防止全挂地区槽位每轮重置熔断并无限死磕首节点。
type proxyCircuitBreaker struct {
	entries     map[string]proxyTripEntry
	slotCursors map[string]int
}

func newProxyCircuitBreaker() *proxyCircuitBreaker {
	return &proxyCircuitBreaker{
		entries:     make(map[string]proxyTripEntry),
		slotCursors: make(map[string]int),
	}
}

// trip 记录代理节点故障、按指数退避设置冷却时间（30s → 60s → 120s → 180s），
// 并在提供所属槽位时推进该槽位的候选轮换指针，避免正常未熔断场景错误轮换掉健康主代理。
func (b *proxyCircuitBreaker) trip(nodeID string, slot *RegionExitSlot, now time.Time) time.Duration {
	if b == nil || strings.TrimSpace(nodeID) == "" {
		return 0
	}
	entry := b.entries[nodeID]
	entry.strikes++
	cooldown := proxyTripBaseCooldown
	for i := 1; i < entry.strikes && cooldown < proxyTripMaxCooldown; i++ {
		cooldown *= 2
	}
	if cooldown > proxyTripMaxCooldown {
		cooldown = proxyTripMaxCooldown
	}
	entry.until = now.Add(cooldown)
	b.entries[nodeID] = entry
	if slot != nil && !slot.IsDirect && len(slot.Candidates) > 1 {
		for idx, c := range slot.Candidates {
			if c.NodeID == nodeID {
				b.slotCursors[slot.RegionCode] = (idx + 1) % len(slot.Candidates)
				break
			}
		}
	}
	return cooldown
}

// isTripped 判断指定代理节点在 now 时刻是否仍处于熔断冷却期内。
func (b *proxyCircuitBreaker) isTripped(nodeID string, now time.Time) bool {
	if b == nil {
		return false
	}
	entry, ok := b.entries[nodeID]
	return ok && now.Before(entry.until)
}

// recordHealthy 在代理节点恢复正常通信后重置其连续故障次数。
func (b *proxyCircuitBreaker) recordHealthy(nodeID string) {
	if b == nil || strings.TrimSpace(nodeID) == "" {
		return
	}
	delete(b.entries, nodeID)
}

// pickCandidate 从槽位轮换指针起挑选首个未处于冷却期且本轮未使用的候选节点；
// 正常未熔断时始终优先沿用当前健康主节点，仅在熔断触发 trip 时推进指针；
// 若槽位内全部节点均处于冷却或已用尽则返回 nil，绝不重置熔断死磕首节点。
func (b *proxyCircuitBreaker) pickCandidate(slot RegionExitSlot, used map[string]struct{}, now time.Time) *RegionCandidate {
	n := len(slot.Candidates)
	if n == 0 {
		return nil
	}
	start := 0
	if b != nil && !slot.IsDirect {
		start = b.slotCursors[slot.RegionCode] % n
	}
	for offset := 0; offset < n; offset++ {
		idx := (start + offset) % n
		c := slot.Candidates[idx]
		if !slot.IsDirect && b.isTripped(c.NodeID, now) {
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
				cand := breaker.pickCandidate(slotCopy, nil, now)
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
			cand := breaker.pickCandidate(slotCopy, nil, now)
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

func (s *Service) resolveRegionSlots(ctx context.Context, enabled bool, regionCodes []string, includeDirect bool) []RegionExitSlot {
	if !enabled {
		return nil
	}
	if multi, ok := s.regionProvider.(MultiSlotRegionProvider); ok {
		if slots, err := multi.ResolveRegionSlots(ctx, regionCodes, includeDirect); err == nil && len(slots) > 0 {
			return slots
		}
	}
	slots := make([]RegionExitSlot, 0, len(regionCodes)+1)
	if s.regionProvider != nil {
		for _, code := range regionCodes {
			if strings.EqualFold(code, "DIRECT") {
				includeDirect = true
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
