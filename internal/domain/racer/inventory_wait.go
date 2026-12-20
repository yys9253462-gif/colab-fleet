package racer

import (
	"errors"
	"fmt"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

const (
	countConflict          = "count"
	rateConflict           = "rate"
	usageFailure           = "usage"
	releaseGrace           = "release-grace"
	billingSettlementDelay = 3 * time.Minute
	unlocatedWait          = "等待人工处理未定位实例"
	unlocatedAction        = "云端存在未列出的计费实例，请到 Colab 管理会话手动终止"
)

// 只在相同账号、相同失败类型之间累计，不将并发出口共享的一次读数重复计数。
type inventoryFailures struct {
	Kind  string
	Count int
}

func inventoryIssue(err error) string {
	switch {
	case errors.Is(err, colab.ErrUnlocatedCount):
		return countConflict
	case errors.Is(err, colab.ErrUnlocatedRate):
		return rateConflict
	case errors.Is(err, colab.ErrCLIUsageRead):
		return usageFailure
	default:
		return ""
	}
}

func inventoryError(s ReviewSnapshot, err error) error {
	if s.BillingConflict != nil {
		return s.BillingConflict
	}
	if inventoryIssue(err) != "" {
		return err
	}
	if err == nil && len(s.Endpoints) == 0 && s.Rate > 0 {
		return colab.ErrUnlocatedRate
	}
	return nil
}

func (f inventoryFailures) threshold() int {
	if f.Kind == usageFailure {
		return 5
	}
	return 3
}

func (f inventoryFailures) isolated() bool { return f.Kind != "" && f.Count >= f.threshold() }

func (f inventoryFailures) unlocated() bool { return f.isolated() && f.Kind != usageFailure }

// 只对本任务、本账号的已确认退卡放宽计费延迟。期间仍需重新读清单，不能以此放行创建。
func (f *inventoryFailures) observe(kind string, releasedAt, now time.Time) {
	if (kind == countConflict || kind == rateConflict) && !releasedAt.IsZero() && now.Before(releasedAt.Add(billingSettlementDelay)) {
		*f = inventoryFailures{Kind: releaseGrace}
		return
	}
	if f.Kind != kind || kind == "" {
		*f = inventoryFailures{Kind: kind}
	}
	if kind != "" {
		f.Count = min(f.Count+1, 10)
	}
}

func (f inventoryFailures) delay() time.Duration {
	if !f.isolated() {
		return 30 * time.Second
	}
	return min(10*time.Minute, time.Minute<<min(f.Count-f.threshold(), 4))
}

func (f inventoryFailures) message() string {
	if f.Kind == releaseGrace {
		return "刚确认退卡，等待官方清单和用量同步，本次未申请"
	}
	if f.unlocated() {
		return unlocatedAction
	}
	if f.isolated() {
		return "连续 5 次未能读取官方 CLI 用量，已隔离账号，待核对用量后恢复"
	}
	if f.Kind == usageFailure {
		return fmt.Sprintf("未能读取官方 CLI 用量（%d/5），本次未申请", f.Count)
	}
	return fmt.Sprintf("官方计费与可见实例不一致（%d/3），本次未申请", f.Count)
}

// 预检阶段没有发出申请，到期后必须重新经过准备清单及账号锁内的核对。
func (c *continuousRun) deferInventory(id, kind string) (inventoryFailures, bool) {
	c.mu.Lock()
	r := c.record(id)
	if r.Isolated || r.Until.After(c.svc.nowUTC()) {
		inv := r.Inventory
		c.mu.Unlock()
		return inv, false
	}
	r.Inventory.observe(kind, r.ReleasedAt, c.svc.nowUTC())
	r.Until = c.svc.nowUTC().Add(r.Inventory.delay())
	r.Isolated = r.Inventory.isolated()
	inv := r.Inventory
	c.rev++
	targetRev := c.rev
	c.mu.Unlock()
	if c.flushCheckpoint(c.ctx, targetRev) != nil {
		c.mu.Lock()
		c.record(id).Isolated = true
		c.mu.Unlock()
	}
	return inv, true
}

func (c *continuousRun) clearInventory(id string) bool {
	c.mu.Lock()
	r := c.records[id]
	if r == nil || r.Inventory.Kind == "" || r.Isolated || r.Until.After(c.svc.nowUTC()) {
		c.mu.Unlock()
		return false
	}
	isolated := r.Inventory.isolated()
	r.Inventory = inventoryFailures{}
	c.rev++
	targetRev := c.rev
	c.mu.Unlock()
	if c.flushCheckpoint(c.ctx, targetRev) != nil {
		c.mu.Lock()
		c.record(id).Isolated = true
		c.mu.Unlock()
	}
	return isolated
}

// 保留正在复核创建回执的账号隔离状态。只有纯预检失败才能在下轮重新取基线。
func (c *continuousRun) waitingInventory(eligible []candidateAccount) (string, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.svc.nowUTC()
	allUnlocated := len(eligible) > 0
	var earliest time.Duration
	for _, a := range eligible {
		r := c.records[a.id]
		if r == nil || !r.Inventory.unlocated() {
			allUnlocated = false
		}
		if r != nil && r.Inventory.Kind != "" && r.Until.After(now) {
			d := r.Until.Sub(now)
			if earliest == 0 || d < earliest {
				earliest = d
			}
		}
	}
	if allUnlocated {
		return unlocatedWait, earliest
	}
	if earliest > 0 {
		return "等待核对，暂缓申请并重新读取实例与用量", earliest
	}
	return "", 0
}

// 未决申请仍由原复核协程处理，不能因为预检计数到期而跳过三次稳定读数。
func (c *continuousRun) trackReviewInventory(item reviewOutcome) {
	if item.gate != nil {
		return
	}
	c.mu.Lock()
	r := c.record(item.id)
	if r.Inventory == item.inventory {
		c.mu.Unlock()
		return
	}
	r.Inventory = item.inventory
	c.rev++
	targetRev := c.rev
	c.mu.Unlock()
	if c.flushCheckpoint(c.ctx, targetRev) != nil {
		c.mu.Lock()
		c.record(item.id).Isolated = true
		c.mu.Unlock()
	}
}
