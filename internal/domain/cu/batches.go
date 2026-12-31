// Package cu 提供账号、显卡停机和官方对账共用的计算单元批次规则。
package cu

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

const (
	ExpiringSoonDays = 14
	// 官方实扣与停机去重通过流水前缀相互识别。最小记账额只用于流水，不用于余额对齐。
	LiveBalanceSyncLedgerNotePrefix = "谷歌官方账单余额同步实扣"
	LiveBalanceSyncLedgerMinDelta   = 0.005
	// balanceSyncTolerance 为账号余额校准容差，严格小于四位小数半步长 0.00005，
	// 确保 IEEE 754 边界值（如 2.00005）在 NeedsWrite 与 Settle 之间判据完全一致，杜绝无效写事务循环。
	balanceSyncTolerance = 0.00001
)

func Round(amount float64) float64 {
	if math.IsNaN(amount) || math.IsInf(amount, 0) {
		return 0
	}
	scaled := amount * 10000
	if math.IsInf(scaled, 0) {
		return 0
	}
	rounded := math.Round(scaled) / 10000
	if rounded == 0 {
		return 0
	}
	return rounded
}

func sanitizeNonNegative(amount float64) float64 {
	if math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 {
		return 0
	}
	return amount
}

// RunwayHours 按账本四位精度判零，保留不足六分钟的小额续航。
func RunwayHours(balance, rate float64) *float64 {
	rate = Round(rate)
	if rate <= 0 {
		return nil
	}
	hours := Round(sanitizeNonNegative(balance)) / rate
	if math.IsNaN(hours) || math.IsInf(hours, 0) {
		return nil
	}
	if hours >= 0.1 {
		hours = math.Round(hours*10) / 10
	} else if hours > 0 {
		hours = max(0.0001, Round(hours))
	}
	return &hours
}

// EstimateInflightCU 根据上次官方同步观测时间与当前燃速，估算「上次官方同步至今」的在途未出账消耗。
// 为防止休眠、停机或历史测试夹具的陈旧观测时间将有效余额倒扣归零，单次在途窗口上限封顶为 2 小时。
func EstimateInflightCU(lastObservedAt string, burnRate float64, now time.Time) float64 {
	rate := Round(burnRate)
	if rate <= 0 {
		return 0
	}
	obsAt, ok := core.ParseUTCTimestamp(lastObservedAt)
	if !ok {
		return 0
	}
	elapsed := now.UTC().Sub(obsAt)
	if elapsed <= 0 {
		return 0
	}
	if elapsed > 2*time.Hour {
		elapsed = 2 * time.Hour
	}
	return Round(elapsed.Hours() * rate)
}

// InflightNode 表示账号下单张正在计费（或尚未确认停机）的云端卡，用于逐卡核算上次官方观测至今的在途消耗。
type InflightNode struct {
	ID               string
	CUPerHour        float64
	RuntimeStartedAt string
	CreatedAt        string
}

// ResolveNodeBillingStart 解析单张云端卡的计费起算时间，并标记该起点是否为可靠已知的开卡时刻：
// 1）优先采用云端官方回执确认的 runtime_started_at（允许 1 分钟时钟容差，且不晚于本地建档时间 + 1 分钟）；
// 2）其次对本站精确建档节点（node-race-* / node-adopt-*）采用本地 created_at；
// 3）其余外部同步/游离发现节点仅返回本地建档时间且 exact=false。
func ResolveNodeBillingStart(n InflightNode, now time.Time) (start time.Time, exact bool) {
	nowUTC := now.UTC()
	createdAt, hasCreated := core.ParseUTCTimestamp(n.CreatedAt)
	if rtAt, ok := core.ParseUTCTimestamp(n.RuntimeStartedAt); ok {
		if !rtAt.After(nowUTC.Add(time.Minute)) && (!hasCreated || !rtAt.After(createdAt.Add(time.Minute))) {
			if rtAt.After(nowUTC) {
				rtAt = nowUTC
			}
			return rtAt, true
		}
	}
	if !hasCreated {
		return time.Time{}, false
	}
	if createdAt.After(nowUTC) {
		createdAt = nowUTC
	}
	if strings.HasPrefix(n.ID, "node-race-") || strings.HasPrefix(n.ID, "node-adopt-") {
		return createdAt, true
	}
	return createdAt, false
}

// EstimateNodesInflightCU 逐卡汇总上次官方余额观测至今的在途未出账消耗（单卡在途窗口均受 2 小时上限保护）：
// - 对拥有可靠起算时刻的云端卡，起算点取 max(上次官方观测时刻, 开卡起算时刻, 当前时刻-2小时)；
// - 对在上次观测前即已建档的存量云端卡，起算点取 max(上次官方观测时刻, 当前时刻-2小时)；
// - 对在上次观测之后才被外部发现且缺少官方开卡时间的云端卡（起点不明），返回 hasUnknownStart=true，
//   同时仍按保守窗口 max(上次官方观测时刻, 当前时刻-2小时) 计入估算值，避免盲目乐观或将旧时段误扣给已知新卡。
func EstimateNodesInflightCU(lastObservedAt string, nodes []InflightNode, now time.Time) (inflight float64, hasUnknownStart bool) {
	obsAt, ok := core.ParseUTCTimestamp(lastObservedAt)
	if !ok {
		return 0, false
	}
	nowUTC := now.UTC()
	if !nowUTC.After(obsAt) {
		return 0, false
	}
	windowFloor := nowUTC.Add(-2 * time.Hour)
	baseStart := obsAt
	if windowFloor.After(baseStart) {
		baseStart = windowFloor
	}

	var total float64
	for _, n := range nodes {
		rate := Round(n.CUPerHour)
		if rate <= 0 {
			continue
		}
		nodeStart, exact := ResolveNodeBillingStart(n, nowUTC)
		effectiveStart := baseStart
		switch {
		case exact:
			if nodeStart.After(effectiveStart) {
				effectiveStart = nodeStart
			}
		case !nodeStart.IsZero() && !nodeStart.After(obsAt):
			// 上次官方余额观测前已存在的卡，观测前的消耗已反映在官方余额中，本次窗口从 baseStart 起算无歧义。
		default:
			// 上次官方观测之后才被发现且缺乏官方/精确开卡时刻，真实开卡起点不明。
			hasUnknownStart = true
		}
		elapsed := nowUTC.Sub(effectiveStart)
		if elapsed > 0 {
			total += elapsed.Hours() * rate
		}
	}
	return Round(total), hasUnknownStart
}

// RunwayHoursWithBatches 结合 90 天批次到期硬截断与在途消耗估算，模拟账号或单卡按 burnRatePerHour 持续运行的真实可用时长（小时）。
// 仅对 ExpiryConfirmed==true 的批次按先到期先扣（FIFO）执行到期截断；未确认到期日的自动同步批次严禁被 90 天假到期日清零或截断。
func RunwayHoursWithBatches(batches Batches, fallbackBalance float64, burnRatePerHour float64, inflightCU float64, now time.Time) *float64 {
	hours, _ := ProjectRunwayWithBatches(batches, fallbackBalance, burnRatePerHour, inflightCU, now)
	return hours
}

// ProjectRunwayWithBatches returns both display-rounded runway and the
// spendable CU at this rate, excluding in-flight spend and future expiry
// losses. Aggregate runways must weight the latter, not the raw balance.
func ProjectRunwayWithBatches(batches Batches, fallbackBalance float64, burnRatePerHour float64, inflightCU float64, now time.Time) (*float64, float64) {
	rate := Round(burnRatePerHour)
	if rate <= 0 {
		return nil, 0
	}
	nowUTC := now.UTC()
	inflight := Round(sanitizeNonNegative(inflightCU))
	if len(batches) == 0 {
		eff := sanitizeNonNegative(Round(sanitizeNonNegative(fallbackBalance)) - inflight)
		return RunwayHours(eff, rate), eff
	}

	cp := make(Batches, len(batches))
	copy(cp, batches)
	cp.Prepare(nowUTC)
	if inflight > 0 {
		cp.Deduct(inflight)
	}

	var elapsedHours float64
	for _, b := range cp {
		rem := sanitizeNonNegative(b.RemainingCU)
		if rem <= 0 || b.expired {
			continue
		}
		needHours := rem / rate
		if b.ExpiryConfirmed && !b.expires.IsZero() {
			limitHours := b.expires.Sub(nowUTC).Hours()
			windowHours := limitHours - elapsedHours
			if windowHours <= 0 {
				// 前序批次消耗完毕时，该已确认批次已到期作废。
				continue
			}
			elapsedHours += min(needHours, windowHours)
		} else {
			// 未确认到期日或无到期日批次，不按假到期日硬截断。
			elapsedHours += needHours
		}
	}

	usableCU := elapsedHours * rate
	if math.IsNaN(elapsedHours) || math.IsInf(elapsedHours, 0) || math.IsNaN(usableCU) || math.IsInf(usableCU, 0) {
		return nil, 0
	}
	if elapsedHours <= 0 {
		zero := 0.0
		return &zero, 0
	}
	if elapsedHours >= 0.1 {
		elapsedHours = math.Round(elapsedHours*10) / 10
	} else {
		elapsedHours = max(0.0001, Round(elapsedHours))
	}
	return &elapsedHours, usableCU
}

// Batch 保留原始授信，下次对账可按原到期日回补。内部标记仅用于本次事务。
// ExpiryConfirmed 区分「管理员手工确认到期日（true）」与「官方自动同步盲写参考到期日（false）」。
type Batch struct {
	ID, GrantedAt, ExpiresAt, Note string
	GrantedCU, RemainingCU         float64
	DaysLeft                       int
	ExpiryConfirmed                bool

	expires, granted                                    time.Time
	expired, timeChanged, amountChanged, grantedChanged bool
	// account 由 Load 填入；expiredCU 是本次核算因到期清零的剩余额，落库后用于抵减手工净变动。
	account   string
	expiredCU float64
}

// Batches 是单个账号在同一时刻的批次快照，按到期、授信、编号排序。
type Batches []Batch

// 到期日无法解析的历史数据沿用账号和账本的规则，缺少到期证据时不清零。
func Expired(raw string, now time.Time) bool {
	end, ok := core.ParseUTCTimestamp(raw)
	return ok && !end.After(now)
}

func (b *Batch) prepare(now time.Time) {
	b.granted, _ = core.ParseUTCTimestamp(b.GrantedAt)
	b.GrantedCU = sanitizeNonNegative(b.GrantedCU)
	if math.IsNaN(b.RemainingCU) || math.IsInf(b.RemainingCU, 0) || b.RemainingCU < 0 {
		b.RemainingCU = 0
		b.amountChanged = true
	}
	end, ok := core.ParseUTCTimestamp(b.ExpiresAt)
	if !ok {
		b.expires = time.Time{}
		b.DaysLeft = 0
		return
	}
	b.expires = end
	normalized := end.Format(time.RFC3339Nano)
	b.timeChanged = normalized != b.ExpiresAt
	b.ExpiresAt = normalized
	// 仅对管理员确认过真实到期日的批次（ExpiryConfirmed==true）执行到期静默清零与临期倒计时；
	// 对官方自动同步盲写 +90 天的未确认批次，严禁清零有效余额或误报临期。
	if !b.ExpiryConfirmed {
		b.expired = false
		b.DaysLeft = 0
		return
	}
	b.expired = !end.After(now)
	if b.expired {
		if b.RemainingCU > 0 {
			b.amountChanged = true
			b.expiredCU += b.RemainingCU
		}
		b.RemainingCU = 0
		return
	}
	// 整数向上取整，保留恰好跨过 14 天边界的小数秒。
	b.DaysLeft = 1 + int((end.Sub(now)-1)/(24*time.Hour))
}

// Prepare 将原始批次按同一时刻核算并排序，使用完毕后由事务决定是否保存。
// 已确认到期日的批次优先按到期日升序排列（先到期先扣），未确认或无到期日的批次排在其后。
func (bs Batches) Prepare(now time.Time) {
	for i := range bs {
		bs[i].prepare(now)
	}
	slices.SortFunc(bs, func(a, b Batch) int {
		aHasConfirmedExp := a.ExpiryConfirmed && !a.expires.IsZero()
		bHasConfirmedExp := b.ExpiryConfirmed && !b.expires.IsZero()
		if aHasConfirmedExp != bHasConfirmedExp {
			if aHasConfirmedExp {
				return -1
			}
			return 1
		}
		if aHasConfirmedExp {
			return cmp.Or(a.expires.Compare(b.expires), a.granted.Compare(b.granted), cmp.Compare(a.ID, b.ID))
		}
		return cmp.Or(a.granted.Compare(b.granted), a.expires.Compare(b.expires), cmp.Compare(a.ID, b.ID))
	})
}

// Totals 仅在完全没有批次时保留裸余额。已有批次全部过期或耗尽时余额为零。
// 临期总额仅统计已确认到期日且在 14 天预警窗口内的有效批次。
func (bs Batches) Totals(fallback float64) (active, soon float64) {
	if len(bs) == 0 {
		return Round(sanitizeNonNegative(fallback)), 0
	}
	for _, b := range bs {
		active += sanitizeNonNegative(b.RemainingCU)
		if b.ExpiryConfirmed && !b.expired && !b.expires.IsZero() && b.DaysLeft <= ExpiringSoonDays {
			soon += sanitizeNonNegative(b.RemainingCU)
		}
	}
	return Round(active), Round(soon)
}

// HasUnconfirmedExpiry 判断账号是否存在剩余计算单元大于 0 且到期日尚未手工确认的批次。
func (bs Batches) HasUnconfirmedExpiry() bool {
	for _, b := range bs {
		if !b.ExpiryConfirmed && sanitizeNonNegative(b.RemainingCU) > 0 {
			return true
		}
	}
	return false
}

func (bs Batches) NeedsWrite(balance, active float64) bool {
	if math.IsNaN(balance) || math.IsInf(balance, 0) || balance < 0 {
		return true
	}
	target := Round(sanitizeNonNegative(active))
	if len(bs) > 0 && (Round(balance) != target || math.Abs(balance-target) >= balanceSyncTolerance) {
		return true
	}
	for _, b := range bs {
		if b.timeChanged || b.amountChanged {
			return true
		}
	}
	return false
}

// Deduct 优先扣最先到期的批次，最多扣至余额归零，返回实际扣减额。
func (bs Batches) Deduct(amount float64) float64 {
	left := Round(amount)
	var applied float64
	for i := range bs {
		if left <= 0 {
			break
		}
		b := &bs[i]
		if b.RemainingCU <= 0 {
			continue
		}
		take := min(left, b.RemainingCU)
		b.RemainingCU = Round(b.RemainingCU - take)
		b.amountChanged = true
		left = Round(left - take)
		applied = Round(applied + take)
	}
	return applied
}

// DeductIDs 仅从指定编号集合内的未过期批次扣减最多 amount，返回实际扣减额。
// 用于官方余额同步未印证手工追加批次时优先撤回未印证手工批，避免误扣原官方临期批次或残留短效手工批。
func (bs Batches) DeductIDs(amount float64, ids map[string]bool) float64 {
	left := Round(amount)
	if left <= 0 || len(ids) == 0 {
		return 0
	}
	var applied float64
	for i := range bs {
		if left <= 0 {
			break
		}
		b := &bs[i]
		if !ids[b.ID] || b.RemainingCU <= 0 {
			continue
		}
		take := min(left, b.RemainingCU)
		b.RemainingCU = Round(b.RemainingCU - take)
		b.amountChanged = true
		left = Round(left - take)
		applied = Round(applied + take)
	}
	return applied
}

// ShrinkGrantedIDs 缩减指定编号集合内手工批次（含零余已过期批次）的已授信额度（不超过 GrantedCU-RemainingCU），
// 与账号 cu_total_granted 撤回保持严格一致，防止未印证手工批到期后永久虚高及后续手工删批双减。
func (bs Batches) ShrinkGrantedIDs(amount float64, ids map[string]bool) float64 {
	left := Round(amount)
	if left <= 0 || len(ids) == 0 {
		return 0
	}
	var shrunk float64
	for i := range bs {
		if left <= 0 {
			break
		}
		b := &bs[i]
		if !ids[b.ID] {
			continue
		}
		reducible := Round(b.GrantedCU - b.RemainingCU)
		if reducible <= 0 {
			continue
		}
		take := min(left, reducible)
		b.GrantedCU = Round(max(b.RemainingCU, b.GrantedCU-take))
		b.grantedChanged = true
		left = Round(left - take)
		shrunk = Round(shrunk + take)
	}
	return shrunk
}

// RemainingByIDs 汇总指定编号集合内未过期批次的当前剩余额度。
func (bs Batches) RemainingByIDs(ids map[string]bool) float64 {
	if len(ids) == 0 {
		return 0
	}
	var sum float64
	for _, b := range bs {
		if !b.expired && ids[b.ID] && b.RemainingCU > 0 {
			sum += b.RemainingCU
		}
	}
	return Round(sum)
}

// RestoreIDs 按扣款逆序仅向指定编号集合内的未过期原批次最多回补 amount，返回实际回补额。
// 用于手工批次获部分官方增额印证时，将手工批的回补额严格封顶在已获印证额度内。
func (bs Batches) RestoreIDs(amount float64, ids map[string]bool) float64 {
	left := Round(amount)
	if left <= 0 || len(ids) == 0 {
		return 0
	}
	var applied float64
	for i := len(bs) - 1; i >= 0 && left > 0; i-- {
		b := &bs[i]
		if b.expired || !ids[b.ID] {
			continue
		}
		add := min(left, Round(b.GrantedCU-b.RemainingCU))
		if add <= 0 {
			continue
		}
		b.RemainingCU = Round(min(b.GrantedCU, b.RemainingCU+add))
		b.amountChanged = true
		left = Round(left - add)
		applied = Round(applied + add)
	}
	return applied
}

// Restore 按扣款的严格逆序回补未过期原批次，仅返回超出原授信的增额。
func (bs Batches) Restore(amount float64) float64 {
	return bs.RestoreExcluding(amount, nil)
}

// RestoreExcluding 按扣款逆序回补未过期原批次，但跳过 exclude 集合内的批次编号，
// 防止冲回官方停机估算时重新灌入刚被撤回的未印证手工批次。
func (bs Batches) RestoreExcluding(amount float64, exclude map[string]bool) float64 {
	left := Round(amount)
	for i := len(bs) - 1; i >= 0 && left > 0; i-- {
		b := &bs[i]
		if b.expired || exclude[b.ID] {
			continue
		}
		add := min(left, Round(b.GrantedCU-b.RemainingCU))
		if add <= 0 {
			continue
		}
		b.RemainingCU = Round(min(b.GrantedCU, b.RemainingCU+add))
		b.amountChanged = true
		left = Round(left - add)
	}
	return left
}
