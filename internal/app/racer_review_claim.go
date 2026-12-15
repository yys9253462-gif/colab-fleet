package app

import (
	"errors"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 每个卡档独立登记。仅传递非敏感的资源标识，不复制命令输出或连接凭据。
type allocationClaim struct {
	claim    racer.ReviewClaim
	recorded bool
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

// 只有能确认没有分配的回执才可删除申请线索。超时、断流和进程未正常返回都留给复核。
func (c *allocationClaim) resolve(req racer.AllocateRequest, receipt colab.AllocationReceipt, err error) error {
	if c == nil || !c.recorded || err == nil || errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		return nil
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
