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

// 本轮地区选择和顺序不变。同一个原生 CLI 账号的出口共用会话文件，后续出口须等上一份明确回执。
func initialRegionTargets(targets []DispatchTarget, live bool) ([]DispatchTarget, map[string][]DispatchTarget) {
	if !live {
		return targets, nil
	}
	initial := make([]DispatchTarget, 0, len(targets))
	queued := make(map[string][]DispatchTarget)
	for _, target := range targets {
		if target.Account.nativeCLI {
			id := target.Account.id
			if rest, started := queued[id]; started {
				queued[id] = append(rest, target)
				continue
			}
			queued[id] = nil
		}
		initial = append(initial, target)
	}
	return initial, queued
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
	if !slot.IsDirect && len(slot.Candidates) > 0 && len(used) == 0 {
		for _, c := range slot.Candidates {
			delete(tripped, c.NodeID)
		}
		cp := slot.Candidates[0]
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
