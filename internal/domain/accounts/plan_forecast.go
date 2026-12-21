package accounts

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// PlanEvidence 保存有明确观察窗口的一次净增。既不写回账本也不参与余额和抢卡资格计算。
type PlanEvidence struct {
	ObservedAt     string  `json:"observed_at" doc:"观察到余额增加的时间，不是官方发放时间"`
	NetCU          float64 `json:"net_cu" doc:"相邻两次官方余额的净增加量"`
	UsageCU        float64 `json:"usage_cu" doc:"该区间内单独记录的实扣，或按稳定费率估算的消耗"`
	ExpiredCU      float64 `json:"expired_cu" doc:"可独立核实的官方过期额，当前接口未提供时填 0"`
	EstimatedCU    float64 `json:"estimated_cu" doc:"按证据还原的可能到账额度"`
	UsageEstimated bool    `json:"usage_estimated" doc:"是否使用费率估算"`
}

const (
	maxGrantWindow  = 72 * time.Hour
	maxUsageWindow  = 90 * time.Minute
	maxGrantHistory = 6
)

type grantInterval struct {
	paid      float64
	uncertain bool
}

func grantPlan(n float64) string {
	for id, units := range planQuota {
		if units > 0 && n == float64(units) {
			return id
		}
	}
	return ""
}

func (c *entitlementCache) observeBalance(info *colab.CCUInfo, now time.Time) {
	now = now.UTC()
	nowSec := now.Truncate(time.Second)
	nowSecISO := formatISOUTC(nowSec)
	prev, ok := parseISOUTC(c.LastBalanceAt)
	amount := info.CurrentBalance
	if amount < 0 || math.IsNaN(amount) || math.IsInf(amount, 0) || ok && now.Before(prev) {
		return
	}
	cost := c.pending
	c.pending = grantInterval{}
	last, rate, count := c.LastReportedBalance, c.LastRate, c.LastCount
	c.LastReportedBalance, c.LastBalanceAt = &amount, formatSampleUTC(now)
	c.LastRate, c.LastCount = info.ConsumptionRateHourly, info.AssignmentsCount
	sameSecond := ok && nowSec.Equal(prev.UTC().Truncate(time.Second))
	if sameSecond && ((last != nil && amount != *last) || last == nil && sameSecondStamp(c.ConflictAt, nowSec)) {
		c.LastReportedBalance = nil
		c.ConflictAt = nowSecISO
		if len(c.RecentGrants) > 0 && sameSecondStamp(c.RecentGrants[0].ObservedAt, nowSec) {
			c.RecentGrants = c.RecentGrants[1:]
		}
		return
	}
	if !ok || last == nil {
		return
	}
	net := round4(amount - *last)
	// 忽略 <= 0.01 CU 的官方浮点舍入微增，避免误触发 35 天 grant_conflict_at 锁死月度到账预测。
	if net <= 0.01 {
		return
	}
	elapsed := now.Sub(prev)
	if sameSecond || elapsed <= 0 || elapsed > maxGrantWindow || cost.uncertain {
		c.ConflictAt = nowSecISO
		return
	}
	e := PlanEvidence{ObservedAt: nowSecISO, NetCU: net, UsageCU: round4(cost.paid)}
	e.EstimatedCU = round4(net + e.UsageCU)
	// 官方余额显示到分。只有命中固定面额才记录。没有独立实扣时，短窗内用前后
	// 相同的非零实例数和官方总费率估算，绝不叠加账本和费率两种口径。
	if grantPlan(e.EstimatedCU) == "" && cost.paid == 0 && elapsed <= maxUsageWindow &&
		count > 0 && count == info.AssignmentsCount && rate > 0 && math.Abs(rate-info.ConsumptionRateHourly) < 0.005 {
		e.UsageCU = round4(rate * elapsed.Hours())
		reconstructed := round4(net + e.UsageCU)
		if math.Abs(reconstructed-math.Round(reconstructed)) <= 0.02 {
			e.EstimatedCU = math.Round(reconstructed)
			e.UsageEstimated = true
		}
	}
	if grantPlan(e.EstimatedCU) == "" {
		c.ConflictAt = nowSecISO
		return
	}
	c.recordGrant(e)
}

func (c *entitlementCache) recordGrant(e PlanEvidence) {
	if len(c.RecentGrants) > 0 {
		prior, _ := parseISOUTC(c.RecentGrants[0].ObservedAt)
		now, _ := parseISOUTC(e.ObservedAt)
		if now.Sub(prior) < 26*24*time.Hour {
			c.ConflictAt = e.ObservedAt
		}
	}
	c.RecentGrants = append([]PlanEvidence{e}, c.RecentGrants...)
	if len(c.RecentGrants) > maxGrantHistory {
		c.RecentGrants = c.RecentGrants[:maxGrantHistory]
	}
}

func nextGrantMonth(latest time.Time, anchor int) time.Time {
	next := time.Date(latest.Year(), latest.Month()+1, 1, latest.Hour(), latest.Minute(), latest.Second(), 0, time.UTC)
	last := next.AddDate(0, 1, -1).Day()
	return next.AddDate(0, 0, min(anchor, last)-1)
}

func (c entitlementCache) projectPlan(v *AccountEntitlements, now time.Time) {
	manual := v.GoogleAISource == "manual"
	if manual {
		v.PlanStatus, v.PlanConfidence = "manual", "manual"
		v.PlanReason = "套餐由你手动标注。没有匹配的月度记录时，暂不预测到账。"
	} else {
		v.PlanConfidence, v.PlanStatus = "unknown", "insufficient"
		v.PlanReason = "还没有观察到可识别的到账。首次余额、累计获得量和手动批次不代表月度权益。"
	}
	if c.VerifyOwner {
		if manual {
			v.PlanReason = "套餐由你手动标注。授权身份待核对，暂不结合旧账号记录预测下次到账。"
		} else {
			v.PlanReason = "授权身份待核对，未沿用旧账号记录。"
		}
		return
	}
	events := c.RecentGrants
	v.PlanEvidence = slices.Clone(events[:min(len(events), 3)])
	conflict, _ := parseISOUTC(c.ConflictAt)
	var at time.Time
	var plan string
	if len(events) > 0 {
		at, _ = parseISOUTC(events[0].ObservedAt)
		plan = grantPlan(events[0].EstimatedCU)
	}
	if !conflict.IsZero() && !conflict.Before(at) && recentObservation(c.ConflictAt, now, 35*24*time.Hour) {
		if !manual {
			v.PlanStatus = "ambiguous"
		}
		v.PlanReason = "余额增加的金额或间隔不符合单一月度发放规律，可能有充值、回补或叠加订阅，暂不预测。"
		return
	}
	if plan == "" || at.IsZero() || at.After(now) {
		return
	}
	if manual && plan != v.GoogleAIPlan {
		v.PlanReason = "近期到账与手动标注不一致，已保留你的设置，暂不预测。"
		return
	}

	// 跨过异常增额不连算。保留最初的月内日期，避免 1 月 31 日经 2 月后永久前移。
	anchor := at.Day()
	previous := at
	months := 1
	estimated := events[0].UsageEstimated
	change := ""
	for _, e := range events[1:] {
		then, ok := parseISOUTC(e.ObservedAt)
		if !ok || !then.After(conflict) || previous.Sub(then) < 26*24*time.Hour || previous.Sub(then) > 35*24*time.Hour {
			break
		}
		if e.EstimatedCU != events[0].EstimatedCU {
			if months == 1 {
				if events[0].EstimatedCU > e.EstimatedCU {
					change = "upgraded"
				} else {
					change = "downgraded"
				}
			}
			break
		}
		months++
		estimated = estimated || e.UsageEstimated
		previous = then
		// 仅在短月确实截断时保留原日期。月初才采到的发放不能直接跳到下月末。
		if at.Day() == time.Date(at.Year(), at.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day() {
			anchor = max(anchor, then.Day())
		}
	}
	v.MatchedMonths = months
	next := nextGrantMonth(at, anchor)
	last, _ := parseISOUTC(c.LastBalanceAt)
	if !now.Before(next.Add(72*time.Hour)) || now.Sub(at) > 35*24*time.Hour {
		if !manual {
			v.PlanStatus = "stale"
		}
		v.PlanReason = "历史匹配已过期，缺少近期的有效到账证据，暂不预测。"
		if months >= 2 && !last.Before(next.Add(72*time.Hour)) && !last.After(now) {
			if !manual {
				v.PlanStatus = "overdue"
			}
			v.PlanReason = "预计到账日已过 3 天，最近同步仍未观察到匹配的增额。可能停订、延迟到账或已被消耗抵消。"
		}
		return
	}
	if !manual {
		v.SuggestedPlan, v.PlanConfidence, v.PlanStatus = plan, "initial", "observing"
	}
	n := planQuota[plan]
	reason := fmt.Sprintf("观察到一次约 %d CU 的到账，仍可能是充值，需等下一个月核对。", n)
	if change != "" {
		if !manual {
			v.PlanStatus = change
		}
		label := "升级"
		if change == "downgraded" {
			label = "降级"
		}
		reason = fmt.Sprintf("相邻两期从 %.0f CU 变为 %d CU，疑似%s，等待下一期核对。", events[1].EstimatedCU, n, label)
	} else if months >= 2 {
		if !manual {
			v.PlanStatus = "recurring"
			if !estimated {
				v.PlanConfidence = "high"
			}
		}
		reason = fmt.Sprintf("连续 %d 期匹配 %d CU，按最近观察日推算下次到账。充值或叠加订阅也可能出现相同金额。", months, n)
		if next.After(now) {
			v.NextGrantAt, v.NextGrantCU = formatISOUTC(next), n
		} else {
			reason = "已到预计发放日，等待新的余额读数确认到账。"
		}
	}
	if estimated {
		reason += " 部分消耗按稳定费率估算，可信度受限。"
	}
	if manual {
		v.PlanReason = "已保留手动标注。" + reason
	} else {
		v.PlanReason, v.SuggestionReason = reason, reason
	}
}
