package racer

import (
	"fmt"
	"strings"
)

type emitAttemptLog func(event, message, accountID, nodeID, region string, attempt int)

func (t DispatchTarget) logRegion() string {
	if t.Slot != nil {
		if t.Candidate != nil && len(t.Slot.Candidates) > 1 && t.Candidate.NodeName != "" {
			return t.Slot.DisplayLabel() + " · " + SanitizeErrorText(t.Candidate.NodeName, 64)
		}
		return t.Slot.DisplayLabel()
	}
	return "本机直连"
}

// ReportSimulatedAllocation 只报告演练分配器实际选用的首档，且不写入官方 HTTP 状态。
func (r AllocateRequest) ReportSimulatedAllocation(requested, actual string) {
	if r.OnAttempt == nil {
		return
	}
	tiers := r.GPUPriority
	if len(tiers) == 0 {
		tiers = []string{requested}
	}
	step := AllocationAttempt{Accelerator: requested, Position: 1, Total: len(tiers), Outcome: "started", Detail: "开始演练申请"}
	r.OnAttempt(step)
	step.Outcome, step.Detail, step.Remaining = "allocated", "演练分配成功，型号 "+actual, tiers[1:]
	r.OnAttempt(step)
}

func logAllocationAttempt(emit emitAttemptLog, target DispatchTarget, round int, step AllocationAttempt) {
	if step.Outcome == "skipped" {
		reason := "本出口已取消后续申请"
		if step.Detail != "" {
			reason = SanitizeErrorText(step.Detail, 280)
		}
		logSkippedCards(emit, target, round, append([]string{step.Accelerator}, step.Remaining...), step.Position, step.Total, reason)
		return
	}
	kind := "gpu_error"
	description := step.Detail
	skipReason := "本出口已停止尝试后续卡型"
	switch step.Outcome {
	case "started":
		kind = "gpu_attempt"
		if description == "" {
			description = "开始申请"
		}
	case "allocated":
		kind = "gpu_receipt"
		if description == "" {
			description = "已获得分配结果"
		}
		skipReason = step.Accelerator + " 已获分配，本出口已停止尝试后续卡型"
	case "no_capacity":
		kind = "gpu_no_capacity"
		if description == "" {
			description = "无库存"
		}
	case "checked_idle":
		kind = "gpu_checked_idle"
		skipReason = "本出口回执中断，已核对账号，本轮不在此出口继续申请"
	case "unconfirmed":
		skipReason = "云端结果待核对，本出口已停止申请"
	case "cancelled":
		skipReason = "申请已取消，本出口已停止申请"
	}
	if description == "" {
		description = "未收到可核对的分配结果"
	} else {
		description = SanitizeErrorText(description, 280)
	}
	if step.HTTPStatus > 0 {
		description = fmt.Sprintf("HTTP %d · %s", step.HTTPStatus, description)
	}
	if step.NextAccelerator != "" {
		description += "，下一顺位为 " + step.NextAccelerator
	}
	msg := fmt.Sprintf("账号「%s」第 %d/%d 档 %s：%s", target.Account.alias, step.Position, step.Total, step.Accelerator, description)
	emit(kind, msg, target.Account.id, "", target.logRegion(), round)
	if len(step.Remaining) > 0 && step.NextAccelerator == "" {
		logSkippedCards(emit, target, round, step.Remaining, step.Position+1, step.Total, skipReason)
	}
}

func logSkippedCards(emit emitAttemptLog, target DispatchTarget, round int, cards []string, first, total int, reason string) {
	for i, card := range cards {
		message := fmt.Sprintf("账号「%s」第 %d/%d 档 %s 未执行：%s", target.Account.alias, first+i, total, card, reason)
		emit("gpu_skipped", message, target.Account.id, "", target.logRegion(), round)
	}
}

// 本轮没有获得调度名额的出口，同一账号中不能与已经实际发起过的出口重复。
func logUnscheduledWinnerExits(emit emitAttemptLog, round int, eligible []candidateAccount, slots []RegionExitSlot, targets []DispatchTarget, cards, requested []string) {
	type route struct{ account, code string }
	scheduled := make(map[route]bool, len(targets))
	for _, target := range targets {
		if target.Slot != nil {
			scheduled[route{target.Account.id, target.Slot.RegionCode}] = true
		}
	}
	available := make(map[string]bool, len(slots))
	for _, slot := range slots {
		available[slot.RegionCode] = true
	}
	for _, account := range eligible {
		accountCards := account.accelerators
		if len(accountCards) == 0 {
			accountCards = cards
		}
		for i := range slots {
			slot := &slots[i]
			if !scheduled[route{account.id, slot.RegionCode}] {
				logSkippedCards(emit, DispatchTarget{Account: account, Slot: slot}, round, accountCards, 1, len(accountCards), "本轮未调度此出口，已有符合条件的显卡")
			}
		}
		for _, code := range requested {
			if !available[code] && !strings.EqualFold(code, "DIRECT") {
				logSkippedCards(emit, DispatchTarget{Account: account, Slot: &RegionExitSlot{RegionCode: code}}, round, accountCards, 1, len(accountCards), "本轮调度时此出口没有可用线路")
			}
		}
	}
}
