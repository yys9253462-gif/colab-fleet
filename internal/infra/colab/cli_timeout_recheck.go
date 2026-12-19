package colab

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	// 覆盖 60 秒跨时间窗采样及最多 9 次只读命令与 2 次换路的时间预算上限。
	cliTimeoutRecheckBudget  = 60*time.Second + 11*cliReadWindow
	cliTimeoutSampleInterval = 20 * time.Second
)

type timeoutNoAllocationError struct{}

func (*timeoutNoAllocationError) Error() string {
	return "分配超时，连续核对实例与用量确认未分配"
}
func (*timeoutNoAllocationError) Is(target error) bool { return target == ErrNoCapacity }

// ErrCLITimeoutNoAllocation 允许调度层按无库存继续，但不能伪造 HTTP 503 回执。
var ErrCLITimeoutNoAllocation error = &timeoutNoAllocationError{}

func cliNewTimedOut(err error) bool {
	// 只有进程自行报告的远端请求超时允许进入连续空读复核。控制面截止或停机杀掉 new 时可能已分配。
	return !errors.Is(err, errCLINotStarted) && errors.Is(err, ErrCLIAllocationTimeout)
}

type cliBillingBaseline struct {
	known map[string]string // 申请前的端点与会话名
	rate  float64
	info  *CCUInfo // 刚核验通过的官方用量快照，供剪除过期本地别名复用
}

// isCLIUsagePassthroughErr 判断用量读取错误是否属于认证失效、账单受限、代理中断或上下文终止，
// 这类明确错误必须原样透传，绝不能抹平为普通用量滞后重读。
func isCLIUsagePassthroughErr(err error) bool {
	return errors.Is(err, ErrAuth) ||
		errors.Is(err, ErrBillingRestricted) ||
		errors.Is(err, ErrCLIProxyFailed) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

func (r *cliRecheckReader) readUsage(ctx context.Context) (*CCUInfo, error) {
	if r.profile.nativeTransportEnabled() {
		var info *CCUInfo
		err := r.runNative(ctx, func(c context.Context, dial DialContextFunc) error {
			var e error
			info, e = r.profile.nativeUsage(c, dial)
			return e
		})
		if err != nil {
			if isCLIUsagePassthroughErr(err) {
				return nil, err
			}
			return nil, errCLIUsageUnavailable
		}
		if info == nil {
			return nil, errCLIUsageUnavailable
		}
		return info, nil
	}
	out, err := r.run(ctx, "usage")
	if err != nil {
		if isCLIUsagePassthroughErr(err) {
			return nil, err
		}
		return nil, errCLIUsageUnavailable
	}
	info, err := parseCLIUsage(out)
	if err != nil {
		return nil, errCLIUsageUnavailable
	}
	return info, nil
}

func (r *cliRecheckReader) billingBaseline(ctx context.Context, rows []CLIListedSession) *cliBillingBaseline {
	b, _ := r.readBaseline(ctx, rows, false)
	return b
}

func (r *cliRecheckReader) readBaseline(ctx context.Context, rows []CLIListedSession, knownAnonymous bool) (*cliBillingBaseline, error) {
	info, err := r.readUsage(ctx)
	if err != nil {
		if isCLIUsagePassthroughErr(err) {
			return nil, err
		}
		return nil, errors.Join(ErrAllocationPreflight, ErrCLIUsageRead)
	}
	if _, err := LegacyInventoryEndpoints(info, CLIAssignments(rows)); err != nil {
		if conflict := UnlocatedBilling(info, len(rows)); conflict != nil {
			return nil, errors.Join(ErrRuntimeCleanupUnconfirmed, conflict)
		}
		// 锁内清单先出现用户会话而用量计数还没追上。本次尚未创建，重读两份
		// 快照，不要拿旧基线把用户会话永久当作本任务无法归属的卡。
		return nil, errors.Join(ErrAllocationPreflight, ErrCLIUsageRead)
	}
	b := &cliBillingBaseline{known: make(map[string]string, len(rows)), rate: info.ConsumptionRateHourly, info: info}
	for _, s := range rows {
		if s.Name == "" && !knownAnonymous {
			return nil, errCLIUsageConflict
		}
		b.known[s.Endpoint] = s.Name
	}
	return b, nil
}

// 超时不能等同于拒绝。第 0、20、40、60 秒核对同一账号的清单及用量。
// 读到新会话时立即交回批组核对归属。任一计费冲突均保留，避免下一次空读掩盖异常。
func (r *cliRecheckReader) checkTimeout(ctx context.Context, rows []CLIListedSession, b *cliBillingBaseline, interval time.Duration) ([]CLIListedSession, bool, error) {
	if !matchesKnownSessions(rows, b.known) {
		return rows, false, errCLIUsageConflict
	}
	start := time.Now()
	if err := r.verifyIdentity(ctx); err != nil {
		return rows, false, err
	}
	var conflict error
	for i := 0; i < 4; i++ {
		if i > 0 {
			if interval > 0 {
				wait := time.Until(start.Add(time.Duration(i) * interval))
				minGap := interval / 2
				if minGap <= 0 {
					minGap = time.Millisecond
				}
				if wait < minGap {
					wait = minGap
				}
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return rows, false, ctx.Err()
				case <-timer.C:
				}
			}
			var err error
			rows, err = r.sessions(ctx)
			if err != nil {
				return rows, false, err
			}
			if !matchesKnownSessions(rows, b.known) {
				return rows, false, errCLIUsageConflict
			}
		}
		info, err := r.readUsage(ctx)
		if err != nil {
			return rows, false, err
		}
		if info.AssignmentsCount != len(b.known) || info.ConsumptionRateHourly != b.rate {
			conflict = errCLIUsageConflict
		}
	}
	if conflict != nil {
		return rows, false, conflict
	}
	local, err := r.profile.localSessionIndex()
	if err != nil {
		return rows, false, err
	}
	if !onlyKnownLocal(local, b.known) {
		return rows, false, errCLIUsageConflict
	}
	if err := ctx.Err(); err != nil {
		return rows, false, err
	}
	return rows, true, nil
}

// 区分官方计费与清单本身冲突、以及两份可信快照跨时间发生正常变化。
// 前者仍需按未定位消费隔离，后者没有发出创建请求，下轮重新准备即可。
func (r *AllocationReceipt) checkDispatchBaseline(b *cliBillingBaseline, local map[string]CLIListedSession) error {
	if !r.canReview() {
		return nil
	}
	if b == nil {
		return fmt.Errorf("%w：派发前无法确认清单与官方计费一致", ErrRuntimeCleanupUnconfirmed)
	}
	if !r.baselineMatches(b, local) {
		return ErrAllocationPreflight
	}
	return nil
}

// 持有账号锁时再比对完整的端点集合与官方费率。未提供基线的旧调用方仍然要求空清单。
func (r *AllocationReceipt) baselineMatches(b *cliBillingBaseline, local map[string]CLIListedSession) bool {
	if b == nil || len(b.known) != len(r.ReviewEndpoints) || b.rate != r.ReviewRate {
		return false
	}
	for _, ep := range r.ReviewEndpoints {
		if _, ok := b.known[ep]; !ok {
			return false
		}
	}
	for name, row := range local {
		// 经锁内检查后仍保留的别名都必须在云端清单中找到精确匹配。
		if server, ok := b.known[row.Endpoint]; !ok || server != name {
			return false
		}
	}
	return true
}
