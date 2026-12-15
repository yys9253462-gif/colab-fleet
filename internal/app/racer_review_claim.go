package app

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 每个卡档独立登记。仅传递非敏感的资源标识，不复制命令输出或连接凭据。
type allocationClaim struct {
	claim         racer.ReviewClaim
	recorded      bool
	verifiedEmpty bool
}

func (a *cardAttempt) trackClaim(req racer.AllocateRequest, c racer.ReviewClaim) *allocationClaim {
	if req.OnReviewClaim == nil || req.ZeroCUT4 {
		return nil
	}
	c.Region = req.RegionLabel
	if c.Region == "" {
		c.Region = req.RegionCode
	}
	if b := req.ReviewBaseline; b != nil {
		a.receipt.ReviewEndpoints = b.Endpoints
		a.receipt.ReviewRate = b.Rate
	}
	mark := &allocationClaim{claim: c}
	a.receipt.RecordClaim = func(endpoint, op string) error {
		mark.claim.PostIntent = mark.claim.Kind == "legacy"
		if mark.claim.ObservedAt.IsZero() {
			mark.claim.ObservedAt = time.Now().UTC()
		}
		mark.claim.Endpoint = endpoint
		mark.claim.Operation = op
		if err := req.OnReviewClaim(mark.claim); err != nil {
			return err
		}
		mark.recorded = true
		return nil
	}
	return mark
}

func (c *allocationClaim) confirm(req racer.AllocateRequest, endpoint string) error {
	if c == nil || !c.recorded || c.claim.Endpoint == endpoint {
		return nil
	}
	c.claim.Endpoint = endpoint
	if err := req.OnReviewClaim(c.claim); err != nil {
		return errors.Join(colab.ErrRuntimeCleanupUnconfirmed, err)
	}
	return nil
}

// 已发送的网页创建请求即使收到了拒绝，也可能在网络重试前实际分配了卡。
// 必须对照原始申请清单，按本次 notebook 或运行时 ID 补查；冲突交由持续复核。
func (c *allocationClaim) resolveWeb(ctx context.Context, cli *colab.Client, token string, req racer.AllocateRequest, receipt colab.AllocationReceipt, err error) error {
	if c != nil && c.recorded && receipt.Started && err != nil && !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		base := req.ReviewBaseline
		if base == nil || base.Uncertain || base.Kind != c.claim.Kind {
			return colab.ErrRuntimeCleanupUnconfirmed
		}
		q := racer.ReviewRequest{AccountID: req.AccountID, Mode: req.Mode, Baseline: base, Claims: []racer.ReviewClaim{c.claim}}
		timeout, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		snap := racer.ReviewSnapshot{Kind: c.claim.Kind}
		if e := reviewWeb(timeout, cli, token, q, &snap); e != nil || snap.Uncertain || len(snap.Owned) > 0 || len(snap.Endpoints) > len(base.Endpoints) || snap.Rate > base.Rate {
			return colab.ErrRuntimeCleanupUnconfirmed
		}
		for _, ep := range snap.Endpoints {
			if !slices.Contains(base.Endpoints, ep) {
				return colab.ErrRuntimeCleanupUnconfirmed
			}
		}
		c.verifiedEmpty = true
	}
	return c.resolve(req, receipt, err)
}

// 只有能确认没有分配的回执才可删除申请线索。超时、断流和进程未正常返回都留给复核。
func (c *allocationClaim) resolve(req racer.AllocateRequest, receipt colab.AllocationReceipt, err error) error {
	if c == nil || !c.recorded || err == nil || errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		return nil
	}
	if receipt.Started && (c.claim.Kind == "legacy" || c.claim.Kind == "public") && !c.verifiedEmpty {
		return colab.ErrRuntimeCleanupUnconfirmed
	}
	// 超时复核暂时无新增、或代理中断，都不能证明创建请求没有到达云端。
	if errors.Is(err, colab.ErrCLIProxyFailed) || errors.Is(err, colab.ErrCLITimeoutNoAllocation) {
		return errors.Join(colab.ErrRuntimeCleanupUnconfirmed, err)
	}
	if receipt.Started && !errors.Is(err, colab.ErrNoCapacity) && !errors.Is(err, colab.ErrAuth) && !errors.Is(err, colab.ErrBillingRestricted) &&
		!errors.Is(err, colab.ErrRateLimit) && !errors.Is(err, colab.ErrTooManyAssignments) && !errors.Is(err, colab.ErrAcceleratorRejected) &&
		!(receipt.HTTPStatus >= 400 && receipt.HTTPStatus < 500) {
		var op *colab.RuntimeOperationError
		if !errors.As(err, &op) {
			return colab.ErrRuntimeCleanupUnconfirmed
		}
	}
	c.claim.Resolved = true
	if err := req.OnReviewClaim(c.claim); err != nil {
		return errors.Join(colab.ErrRuntimeCleanupUnconfirmed, err)
	}
	return nil
}
