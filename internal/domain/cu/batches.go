// Package cu 提供账号、显卡停机和官方对账共用的计算单元批次规则。
package cu

import (
	"cmp"
	"math"
	"slices"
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

// Batch 保留原始授信，下次对账可按原到期日回补。内部标记仅用于本次事务。
type Batch struct {
	ID, GrantedAt, ExpiresAt, Note string
	GrantedCU, RemainingCU         float64
	DaysLeft                       int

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
func (bs Batches) Prepare(now time.Time) {
	for i := range bs {
		bs[i].prepare(now)
	}
	slices.SortFunc(bs, func(a, b Batch) int {
		if a.expires.IsZero() != b.expires.IsZero() {
			if a.expires.IsZero() {
				return 1
			}
			return -1
		}
		return cmp.Or(a.expires.Compare(b.expires), a.granted.Compare(b.granted), cmp.Compare(a.ID, b.ID))
	})
}

// Totals 仅在完全没有批次时保留裸余额。已有批次全部过期或耗尽时余额为零。
func (bs Batches) Totals(fallback float64) (active, soon float64) {
	if len(bs) == 0 {
		return Round(sanitizeNonNegative(fallback)), 0
	}
	for _, b := range bs {
		active += sanitizeNonNegative(b.RemainingCU)
		if !b.expires.IsZero() && b.DaysLeft <= ExpiringSoonDays {
			soon += sanitizeNonNegative(b.RemainingCU)
		}
	}
	return Round(active), Round(soon)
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

// ShrinkGrantedIDs 仅缩减指定编号集合内未过期手工批次的已授信额度（不超过已消耗或已扣回的差额 GrantedCU-RemainingCU），
// 与账号 cu_total_granted 撤回保持严格一致，防止后续手工删除该批时发生累计授信双减。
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
		if b.expired || !ids[b.ID] {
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
