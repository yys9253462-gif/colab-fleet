package accounts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// Colab 档位、Google AI 订阅及硬件资格来自不同证据。只有硬件快照参与调度。
type AccountEntitlements struct {
	PlanConfidence        string         `json:"plan_confidence,omitempty" doc:"当前判断可信度，unknown、initial、high、manual"`
	PlanStatus            string         `json:"plan_status,omitempty" doc:"识别状态或疑似套餐变化"`
	PlanReason            string         `json:"plan_reason,omitempty" doc:"识别依据以及无法确认的原因"`
	MatchedMonths         int            `json:"matched_months,omitempty" doc:"最近连续匹配同一面额的月数，最多六个月"`
	NextGrantAt           string         `json:"next_grant_at,omitempty" doc:"预计下次到账日期的参考时刻，UTC，仅供参考"`
	NextGrantCU           int            `json:"next_grant_cu,omitempty" doc:"预计下次到账额度，未计入余额"`
	PlanEvidence          []PlanEvidence `json:"plan_evidence,omitempty" doc:"最近三条可能的月度到账记录，按观察时间倒序"`
	EligibleGPUs          []string       `json:"eligible_gpus" doc:"官方已列明可用的 GPU 系列，未列明的系列按未知处理"`
	IneligibleGPUs        []string       `json:"ineligible_gpus" doc:"官方明确排除的 GPU 系列"`
	EligibleTPUs          []string       `json:"eligible_tpus" doc:"官方允许的 TPU 系列"`
	IneligibleTPUs        []string       `json:"ineligible_tpus" doc:"官方明确排除的 TPU 系列"`
	HardwareStatus        string         `json:"hardware_status" doc:"最近一次硬件查询状态"`
	HardwareFresh         bool           `json:"hardware_fresh" doc:"本次是否有可用于派发的有效硬件信息"`
	HardwareCheckedAt     string         `json:"hardware_checked_at,omitempty" doc:"上次成功读取硬件清单的时间"`
	SubscriptionTier      string         `json:"subscription_tier,omitempty" doc:"最近一次官方确认的 Colab 档位"`
	SubscriptionStatus    string         `json:"subscription_status" doc:"官方订阅查询状态，查询失败不代表免费"`
	SubscriptionCheckedAt string         `json:"subscription_checked_at,omitempty" doc:"上次成功确认 Colab 档位的时间"`
	GoogleAIPlan          string         `json:"google_ai_plan,omitempty" doc:"独立的 Google AI 套餐标记，未确认时省略"`
	GoogleAISource        string         `json:"google_ai_source" doc:"Google AI 套餐来源，manual 或 unknown"`
	MonthlyCU             int            `json:"monthly_cu,omitempty" doc:"符合条件的套餐每月参考额度，不计入余额"`
	SuggestedPlan         string         `json:"suggested_plan,omitempty" doc:"推测的套餐，仅供核对"`
	SuggestionReason      string         `json:"suggestion_reason,omitempty" doc:"套餐推测的依据与限制"`
	AsyncQuotaProject     string         `json:"async_quota_project,omitempty" doc:"异步抢卡使用的谷歌云配额项目编号"`
	AsyncQuotaSource      string         `json:"async_quota_source,omitempty" doc:"配额项目来源，auto、manual 或 global"`
	AsyncAPIStatus        string         `json:"async_api_status,omitempty" doc:"异步抢卡通道状态：ready、tos_required、unavailable、disabled"`
	AsyncAPIMessage       string         `json:"async_api_message,omitempty" doc:"异步抢卡通道最近一次检测或引导说明"`
	AsyncCheckedAt        string         `json:"async_checked_at,omitempty" doc:"上次检查异步抢卡通道的时间，UTC"`
}

type entitlementCache struct {
	PlanHistory         int               `json:"plan_history_version,omitempty"`
	LastRate            float64           `json:"last_cu_rate,omitempty"`
	LastCount           int               `json:"last_assignment_count,omitempty"`
	RecentGrants        []PlanEvidence    `json:"recent_grants,omitempty"`
	ConflictAt          string            `json:"grant_conflict_at,omitempty"`
	DeferredBalance     []deferredBalance `json:"deferred_balance,omitempty"`
	pending             grantInterval
	VerifyOwner         bool     `json:"verify_owner,omitempty"`
	LastReportedBalance *float64 `json:"last_reported_balance,omitempty"`
	LastBalanceAt       string   `json:"last_balance_at,omitempty"`
	IncreaseAt          string   `json:"increase_at,omitempty"`
	IncreaseCU          float64  `json:"increase_cu,omitempty"`
	IntervalDays        int      `json:"interval_days,omitempty"`
	hardwareSnapshot
	HardwareUnsupported      bool   `json:"hardware_unsupported,omitempty"`
	HardwareProbeFailedAt    string `json:"hardware_probe_failed_at,omitempty"`
	AttemptedAt              string `json:"attempted_at,omitempty"`
	SubscriptionTier         string `json:"subscription_tier,omitempty"`
	SubscriptionStatus       string `json:"subscription_status,omitempty"`
	SubscriptionCheckedAt    string `json:"subscription_checked_at,omitempty"`
	SubscriptionAttemptedAt  string `json:"subscription_attempted_at,omitempty"`
	SubscriptionQuotaProject string `json:"subscription_quota_project,omitempty"`
	AsyncQuotaProject        string `json:"async_quota_project,omitempty"`
	AsyncQuotaSource         string `json:"async_quota_source,omitempty"`
	AsyncAPIStatus           string `json:"async_api_status,omitempty"`
	AsyncAPIMessage          string `json:"async_api_message,omitempty"`
	AsyncCheckedAt           string `json:"async_checked_at,omitempty"`
	AsyncAttemptedAt         string `json:"async_attempted_at,omitempty"`
	AsyncBackoffUntil        string `json:"async_backoff_until,omitempty"`
	ManualQuotaProject       string `json:"manual_quota_project,omitempty"`
	PendingAutoQuotaProject  string `json:"pending_auto_quota_project,omitempty"`
}

var planQuota = map[string]int{"none": 0, "plus": 50, "pro": 200, "ultra_5x": 1000, "ultra_20x": 2000}

func normalizePlan(raw string) (string, error) {
	plan := strings.ToLower(strings.TrimSpace(raw))
	if plan == "auto" {
		return "", nil
	}
	if _, ok := planQuota[plan]; !ok {
		return "", fmt.Errorf("%w：请选择有效的 Google AI 套餐，或恢复自动识别", ErrInvalidInput)
	}
	return plan, nil
}

func decodeEntitlements(raw string) entitlementCache {
	var v entitlementCache
	if json.Unmarshal([]byte(raw), &v) != nil {
		return entitlementCache{}
	}
	return v
}

func (c entitlementCache) subscriptionDue(now time.Time) bool {
	return c.subscriptionDueForProject(now, "")
}

// subscriptionDueForProject 在常规 24h/1h 冷却之外，核对当前生效配额项目（含全局兜底变更）
// 是否已不同于上次非 ok 订阅探测所用项目；若已变化，立即打破 24 小时冷却重新探测。
func (c entitlementCache) subscriptionDueForProject(now time.Time, activeQuotaProject string) bool {
	ttl := 24 * time.Hour
	if c.SubscriptionStatus == "unavailable" || c.SubscriptionStatus == "unknown" {
		ttl = time.Hour
	}
	if !recentObservation(c.SubscriptionAttemptedAt, now, ttl) {
		return true
	}
	if strings.TrimSpace(c.SubscriptionStatus) != "ok" {
		active := strings.TrimSpace(activeQuotaProject)
		if active != "" {
			prevProj := strings.TrimSpace(c.SubscriptionQuotaProject)
			if prevProj == "" {
				// 兼容尚未落盘 subscription_quota_project 的旧缓存：仅当账号自身项目在本次订阅尝试之前即已就绪时，才视作上次已用该自身项目。
				if ownProj, _, ownSt := resolveAsyncQuotaEffective(c, ""); ownProj != "" && ownSt == AsyncQuotaStatusReady {
					subAt, okSub := parseISOUTC(c.SubscriptionAttemptedAt)
					asyncAt, okAsync := parseISOUTC(c.AsyncCheckedAt)
					if !okSub || !okAsync || !asyncAt.After(subAt) {
						prevProj = ownProj
					}
				}
			}
			if active != prevProj {
				return true
			}
		}
	}
	return false
}

func (c entitlementCache) refreshDue(now time.Time) bool {
	return c.refreshDueForProject(now, "")
}

func (c entitlementCache) refreshDueForProject(now time.Time, activeQuotaProject string) bool {
	// 闲置账号的定期查询独立于排除名单的有效期，名单过期后按未知放行。
	// 仅最近一次硬件查询成功（无失败标记）或上游明确返回成功但不提供硬件清单（如公开 v1beta）且订阅态稳定时采用 12 小时周期；
	// 本次请求失败（info == nil，即使保留了 2 小时内有效排除名单）一律维持 1 小时快速退避重试。
	ttl := time.Hour
	stableSubscription := c.SubscriptionStatus == "ok" || c.SubscriptionStatus == "api_disabled" || c.SubscriptionStatus == "permission_denied"
	if strings.TrimSpace(c.HardwareProbeFailedAt) == "" &&
		(c.HardwareStatus == "ok" || (c.HardwareStatus == "unavailable" && c.HardwareUnsupported && stableSubscription)) {
		ttl = 12 * time.Hour
	}
	return c.subscriptionDueForProject(now, activeQuotaProject) || !recentObservation(c.AttemptedAt, now, ttl)
}

func (c entitlementCache) observe(info *colab.CCUInfo, now time.Time, probe bool) string {
	return c.observeWithQuotaProject(info, now, probe, "")
}

func (c entitlementCache) observeWithQuotaProject(info *colab.CCUInfo, now time.Time, probe bool, quotaProject string) string {
	stamp := formatISOUTC(now)
	c.AttemptedAt = stamp
	if info != nil {
		c.VerifyOwner = false
		c.HardwareProbeFailedAt = ""
	}
	if info != nil && !info.BalanceUnavailable {
		c.observeBalance(info, now)
	}
	if info != nil {
		c.HardwareStatus = "unavailable"
		c.HardwareUnsupported = false
		if h := info.Hardware; h != nil && (h.EligibleGPUs != nil || h.IneligibleGPUs != nil || h.EligibleTPUs != nil || h.IneligibleTPUs != nil) {
			c.hardwareSnapshot = hardwareSnapshot{
				EligibleGPUs: h.EligibleGPUs, IneligibleGPUs: h.IneligibleGPUs, EligibleTPUs: h.EligibleTPUs, IneligibleTPUs: h.IneligibleTPUs,
				HardwareStatus: "ok", HardwareCheckedAt: stamp,
			}
		} else {
			c.HardwareUnsupported = true
		}
	} else {
		// 单次同步网络或代理失败（未拿到上游回执）时，若既有硬件快照仍在 2 小时有效期内，
		// 保留 HardwareStatus="ok" 以防排除名单瞬间失活，仅通过 HardwareProbeFailedAt 维持 1 小时快速重试。
		c.HardwareProbeFailedAt = stamp
		if !c.fresh(now) {
			c.HardwareStatus = "unavailable"
			c.HardwareUnsupported = false
		}
	}
	if probe || info != nil && info.SubscriptionStatus != "" {
		c.SubscriptionAttemptedAt = stamp
		c.SubscriptionQuotaProject = strings.TrimSpace(quotaProject)
		c.SubscriptionStatus = "unavailable"
		if info != nil {
			switch info.SubscriptionStatus {
			case "ok":
				switch info.SubscriptionTier {
				case "free", "pro", "pro_plus":
					c.SubscriptionTier, c.SubscriptionCheckedAt, c.SubscriptionStatus = info.SubscriptionTier, stamp, "ok"
				default:
					c.SubscriptionStatus = "unknown"
				}
			case "api_disabled", "permission_denied", "unknown":
				c.SubscriptionStatus = info.SubscriptionStatus
			}
		}
	}
	raw, _ := json.Marshal(c)
	return string(raw)
}

func stripAsyncQuotaFields(c entitlementCache) entitlementCache {
	c.AsyncQuotaProject = ""
	c.AsyncQuotaSource = ""
	c.AsyncAPIStatus = ""
	c.AsyncAPIMessage = ""
	c.AsyncCheckedAt = ""
	c.AsyncAttemptedAt = ""
	c.AsyncBackoffUntil = ""
	c.ManualQuotaProject = ""
	c.PendingAutoQuotaProject = ""
	c.pending = grantInterval{}
	return c
}

// mergeObservedEntitlements 在同步/权益刷新写回 colab_entitlements 遇整列并发变更时执行字段级合并：
// 若并发改动仅发生在异步配额域（及由异步就绪触发的订阅冷却清空），则合并保留双方更新，避免丢弃硬件/订阅/月度证据；
// 若并发改动触及了硬件/订阅结果/套餐证据域，则放弃本次较旧写回以防倒灌更新的权限快照。
func mergeObservedEntitlements(previousRaw, currentRaw, nextRaw string, probedSubscription bool) (string, bool) {
	if currentRaw == previousRaw {
		return nextRaw, true
	}
	prev := decodeEntitlements(previousRaw)
	curr := decodeEntitlements(currentRaw)
	next := decodeEntitlements(nextRaw)

	prevBase := stripAsyncQuotaFields(prev)
	currBase := stripAsyncQuotaFields(curr)
	clearedSubCooldown := strings.TrimSpace(prev.SubscriptionAttemptedAt) != "" && strings.TrimSpace(curr.SubscriptionAttemptedAt) == ""
	if clearedSubCooldown {
		prevBase.SubscriptionAttemptedAt = ""
		prevBase.SubscriptionQuotaProject = ""
		currBase.SubscriptionQuotaProject = ""
	}
	prevBytes, err1 := json.Marshal(prevBase)
	currBytes, err2 := json.Marshal(currBase)
	if err1 != nil || err2 != nil || !bytes.Equal(prevBytes, currBytes) {
		return "", false
	}

	// 将并发更新的异步配额域原子合入本轮同步/刷新产出的最新权益结果。
	next.AsyncQuotaProject = curr.AsyncQuotaProject
	next.AsyncQuotaSource = curr.AsyncQuotaSource
	next.AsyncAPIStatus = curr.AsyncAPIStatus
	next.AsyncAPIMessage = curr.AsyncAPIMessage
	next.AsyncCheckedAt = curr.AsyncCheckedAt
	next.AsyncAttemptedAt = curr.AsyncAttemptedAt
	next.AsyncBackoffUntil = curr.AsyncBackoffUntil
	next.ManualQuotaProject = curr.ManualQuotaProject
	next.PendingAutoQuotaProject = curr.PendingAutoQuotaProject
	prevOwnProj, _, prevOwnSt := resolveAsyncQuotaEffective(prev, "")
	currOwnProj, _, currOwnSt := resolveAsyncQuotaEffective(curr, "")
	newlyReadyOwnProj := currOwnSt == AsyncQuotaStatusReady && currOwnProj != "" && (prevOwnSt != AsyncQuotaStatusReady || prevOwnProj != currOwnProj)
	if (!probedSubscription && clearedSubCooldown) ||
		(newlyReadyOwnProj && strings.TrimSpace(next.SubscriptionStatus) != "ok" && strings.TrimSpace(next.SubscriptionQuotaProject) != currOwnProj) {
		next.SubscriptionAttemptedAt = ""
		next.SubscriptionQuotaProject = ""
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

type reauthRetainedEntitlements struct {
	AsyncQuotaProject       string `json:"async_quota_project,omitempty"`
	AsyncQuotaSource        string `json:"async_quota_source,omitempty"`
	AsyncAPIStatus          string `json:"async_api_status,omitempty"`
	AsyncAPIMessage         string `json:"async_api_message,omitempty"`
	AsyncCheckedAt          string `json:"async_checked_at,omitempty"`
	AsyncAttemptedAt        string `json:"async_attempted_at,omitempty"`
	ManualQuotaProject      string `json:"manual_quota_project,omitempty"`
	PendingAutoQuotaProject string `json:"pending_auto_quota_project,omitempty"`
}

// preserveAsyncQuotaOnReauthorize 用于同邮箱原地定向重新授权：
// 清空旧硬件资格、订阅缓存、月度基线与退避时钟（确保重授权后立刻重探），
// 同时保留管理员显式 manual_quota_project、在途已建项目与已就绪（ready）的异步配额状态；
// 若均为空则返回 "{}"，保持向后兼容。
func preserveAsyncQuotaOnReauthorize(raw string) string {
	old := decodeEntitlements(raw)
	var kept reauthRetainedEntitlements
	if manualID, err := ValidateAsyncQuotaProjectID(old.ManualQuotaProject); err == nil {
		kept.ManualQuotaProject = manualID
	}
	if pendingID, err := ValidateAsyncQuotaProjectID(old.PendingAutoQuotaProject); err == nil {
		kept.PendingAutoQuotaProject = pendingID
	}
	if old.AsyncAPIStatus == AsyncQuotaStatusReady {
		if readyID, err := ValidateAsyncQuotaProjectID(old.AsyncQuotaProject); err == nil {
			kept.AsyncQuotaProject = readyID
			kept.AsyncQuotaSource = normalizeAsyncQuotaSource(old.AsyncQuotaSource, AsyncQuotaSourceAuto)
			kept.AsyncAPIStatus = AsyncQuotaStatusReady
			kept.AsyncAPIMessage = strings.TrimSpace(old.AsyncAPIMessage)
			kept.AsyncCheckedAt = strings.TrimSpace(old.AsyncCheckedAt)
			kept.AsyncAttemptedAt = strings.TrimSpace(old.AsyncAttemptedAt)
		}
	}
	encoded, err := json.Marshal(kept)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

func (a *AccountOut) applyEntitlements(mode, raw, plan string, now time.Time) {
	v := &AccountEntitlements{GoogleAISource: "unknown", HardwareStatus: "unknown", SubscriptionStatus: "unknown"}
	a.Entitlements = v
	if n, ok := planQuota[plan]; ok {
		v.GoogleAIPlan, v.GoogleAISource, v.MonthlyCU = plan, "manual", n
		v.PlanConfidence, v.PlanStatus = "manual", "manual"
		v.PlanReason = "套餐由你手动标注。没有匹配的月度记录时，暂不预测到账。"
	}
	if a.CLIManaged && !strings.EqualFold(a.Role, "storage") {
		a.RecommendedGPU = RecommendGPUByBalance(a.CUBalance, a.Role)
	}
	if mode != string(core.ModeLive) || a.Role == "storage" {
		return
	}
	c := decodeEntitlements(raw)
	if c.HardwareStatus != "" {
		v.HardwareStatus = c.HardwareStatus
	}
	v.HardwareCheckedAt, v.HardwareFresh = c.HardwareCheckedAt, c.fresh(now)
	v.EligibleGPUs, v.IneligibleGPUs = c.EligibleGPUs, c.IneligibleGPUs
	v.EligibleTPUs, v.IneligibleTPUs = c.EligibleTPUs, c.IneligibleTPUs
	v.SubscriptionTier, v.SubscriptionCheckedAt = c.SubscriptionTier, c.SubscriptionCheckedAt
	if c.SubscriptionStatus != "" {
		v.SubscriptionStatus = c.SubscriptionStatus
	}
	if v.SubscriptionStatus == "ok" && !recentObservation(c.SubscriptionCheckedAt, now, 24*time.Hour) {
		v.SubscriptionStatus = "unavailable"
	}
	v.AsyncQuotaProject = strings.TrimSpace(c.AsyncQuotaProject)
	v.AsyncQuotaSource = strings.TrimSpace(c.AsyncQuotaSource)
	v.AsyncAPIStatus = strings.TrimSpace(c.AsyncAPIStatus)
	v.AsyncAPIMessage = strings.TrimSpace(c.AsyncAPIMessage)
	v.AsyncCheckedAt = strings.TrimSpace(c.AsyncCheckedAt)
	if pid, src, st := resolveAsyncQuotaEffective(c, ""); pid != "" {
		v.AsyncQuotaProject = pid
		v.AsyncQuotaSource = src
		v.AsyncAPIStatus = st
	} else if v.AsyncQuotaProject == "" {
		v.AsyncQuotaSource = ""
	}
	c.projectPlan(v, now)
	if !v.HardwareFresh || v.EligibleGPUs == nil && v.IneligibleGPUs == nil {
		return
	}
	// 建议不改变真实的硬件资格。优先考虑官方清单和按余额可维持的型号；
	// 零余额账号在候选中仅保留可试的 T4-16GB，避免在部分可用清单下误推付费高阶卡。
	var candidates []string
	if a.CUBalance <= 0 {
		candidates = []string{"T4-16GB"}
	} else {
		if a.CUBalance >= 200 {
			candidates = append(candidates, "G4-Blackwell-96GB")
		}
		if a.CUBalance >= 120 {
			candidates = append(candidates, "H100-80GB")
		}
		if a.CUBalance >= 60 {
			candidates = append(candidates, "A100-40GB")
		}
		if a.CUBalance >= 15 {
			candidates = append(candidates, "L4-24GB")
		}
		candidates = append(candidates, "T4-16GB", "L4-24GB", "A100-40GB", "G4-Blackwell-96GB", "H100-80GB")
		if a.RecommendedGPU != nil && !a.CLIManaged {
			candidates = slices.Insert(candidates, 0, *a.RecommendedGPU)
		}
	}
	a.RecommendedGPU = nil
	for _, tier := range candidates {
		family := colab.ToAccelerator(tier)
		// 只推荐可用表中的机型，缺失项保留手动尝试机会。
		if c.permits(family) && (v.EligibleGPUs == nil || slices.Contains(v.EligibleGPUs, family)) {
			a.RecommendedGPU = &tier
			break
		}
	}
}
