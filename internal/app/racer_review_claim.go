package app

import (
	"context"
	"errors"
	"net/http"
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
		if b.Kind == "cli" && !b.VerifiedAt.IsZero() &&
			!b.Uncertain && !b.UsageLagged && b.CLIInfo != nil && !b.CLIInfo.BalanceUnavailable {
			if age := time.Since(b.VerifiedAt); age >= 0 && age <= 10*time.Second {
				a.receipt.Preflight = &colab.CLIPreflightSnapshot{
					VerifiedAt: b.VerifiedAt,
					Rows:       b.CLISessions,
					Local:      b.CLILocal,
					Info:       b.CLIInfo,
				}
			}
		}
	}
	a.receipt.RouteLatencyMs = req.RouteLatencyMs
	mark := &allocationClaim{claim: c}
	a.receipt.RecordClaim = func(endpoint, op string) error {
		mark.claim.PostIntent = mark.claim.Kind == "legacy"
		if mark.claim.ObservedAt.IsZero() {
			mark.claim.ObservedAt = time.Now().UTC()
		}
		// 仅在已有已登记线索且本次显式传入空端点与空操作（例如异步 429/403 降级回退同步通道前重置绑定）
		// 时设置 ResetBinding=true，通知引擎清除旧异步 Endpoint/Operation，避免残留阻断同步无名卡认领。
		mark.claim.ResetBinding = mark.recorded && endpoint == "" && op == ""
		mark.claim.Endpoint = endpoint
		mark.claim.Operation = op
		err := req.OnReviewClaim(mark.claim)
		mark.claim.ResetBinding = false
		if err != nil {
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
		req.WebRound.Incomplete(req.AccountID)
		return errors.Join(colab.ErrRuntimeCleanupUnconfirmed, err)
	}
	return nil
}

// 已收到完整的业务拒绝或明确失败的后台操作，无需再次读取清单。
func completeWebRejection(receipt colab.AllocationReceipt, err error) bool {
	if !receipt.HTTPComplete || errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		return false
	}
	var op *colab.RuntimeOperationError
	if errors.As(err, &op) {
		return true
	}
	return receipt.HTTPStatus >= 400 && receipt.HTTPStatus < 500 || receipt.HTTPStatus == http.StatusServiceUnavailable
}

// 只有结果不明的创建才做额外只读核对。一次空清单不足以允许立即换档。
// 限流、授权错误及首胜中断仍保留持久化线索，不能因此重复创建。
func (c *allocationClaim) resolveWeb(ctx context.Context, cli *colab.Client, token string, req racer.AllocateRequest, receipt colab.AllocationReceipt, err error) error {
	if c == nil || !c.recorded || !receipt.Started || err == nil || completeWebRejection(receipt, err) {
		return c.resolve(req, receipt, err)
	}
	base := req.ReviewBaseline
	if base == nil || base.Uncertain || base.Kind != c.claim.Kind {
		req.WebRound.Incomplete(req.AccountID)
		return colab.ErrRuntimeCleanupUnconfirmed
	}
	if ctx.Err() != nil {
		req.WebRound.Recheck(req.AccountID)
		return cancelledWebClaim(ctx, err)
	}
	// 后台操作和读取连接信息也可能直接返回限流或授权失败。
	if gate := racer.WebAccountError(err); gate != nil && receipt.HTTPStatus >= 200 && receipt.HTTPStatus < 300 {
		req.WebRound.Recheck(req.AccountID)
		return gate
	}
	q := racer.ReviewRequest{AccountID: req.AccountID, Mode: req.Mode, Baseline: base, Claims: []racer.ReviewClaim{c.claim}}
	timeout, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	snap := racer.ReviewSnapshot{Kind: c.claim.Kind}
	checkErr := reviewWebWithPeers(timeout, cli, token, q, &snap, req.WebRound)
	if gate := racer.WebAccountError(checkErr); gate != nil {
		req.WebRound.Recheck(req.AccountID)
		return gate
	}
	if ctx.Err() != nil && checkErr != nil {
		req.WebRound.Recheck(req.AccountID)
		return ctx.Err()
	}
	if checkErr != nil || snap.Uncertain || len(snap.Owned) > 0 {
		req.WebRound.Incomplete(req.AccountID)
		return colab.ErrRuntimeCleanupUnconfirmed
	}
	// 还没有本次分配的证据。沿用已有的三次稳定保护，但不把同轮已知卡报成游离卡。
	if req.WebRound == nil {
		return colab.ErrRuntimeCleanupUnconfirmed
	}
	// 立即挡住同账号本轮后续出口，避免在核实之前再发出一次创建。
	req.WebRound.Incomplete(req.AccountID)
	return errors.New("创建回执不完整，等待按原线索复核")
}

// 分配器自身因取消而无法确认创建结果（公开接口停止任务时已登记后台操作名）时，不能抹成纯取消，
// 否则停止任务后连自动核对都不会执行。已收到 5xx 等回执、仅补查被首胜打断的仍交给胜出后补查。
func cancelledWebClaim(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) && errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		return errors.Join(ctx.Err(), colab.ErrRuntimeCleanupUnconfirmed)
	}
	return ctx.Err()
}

// isVerifiedNoExtra 识别经官方命令行批组连续三次核清无新增且非代理断流（如他路胜出或同批已认领触发取消）的错误。
func isVerifiedNoExtra(err error) bool {
	var verified interface{ VerifiedNoExtra() bool }
	return errors.As(err, &verified) && verified.VerifiedNoExtra()
}

func isUnstructuredAPIError(err error) bool {
	var apiErr *colab.APIError
	return errors.As(err, &apiErr) && apiErr.IsUnstructuredBody()
}

// 只有能确认没有分配的回执才可删除申请线索。超时、断流和进程未正常返回都留给复核。
func (c *allocationClaim) resolve(req racer.AllocateRequest, receipt colab.AllocationReceipt, err error) error {
	if err != nil && errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		// 底层已判定待核对（含官方命令行在 receipt.record 落盘前即返回预检待核对的场景）：
		// 立即同步阻断同账号本轮其余出口，消除主循环隔离落地前的抢跑下档窗口。
		req.WebRound.Incomplete(req.AccountID)
		return nil
	}
	if c == nil || !c.recorded || err == nil {
		return nil
	}
	if receipt.Started && (c.claim.Kind == "legacy" || c.claim.Kind == "public") && !completeWebRejection(receipt, err) {
		req.WebRound.Incomplete(req.AccountID)
		return colab.ErrRuntimeCleanupUnconfirmed
	}
	// 官方命令行代理中断但已连续三次核清无新增：按方案 B（极致提速）同步阻断同账号本轮其余出口防抢跑下档，
	// 并安全闭合已核清的线索，使上层可直接熔断坏代理继续下轮而不强拖 94 秒二次隔离（落盘失败时退回待核对）。
	if c.claim.Kind == "cli" && errors.Is(err, colab.ErrCLIProxyIdle) && !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
		req.WebRound.Incomplete(req.AccountID)
		c.claim.Resolved = true
		if saveErr := req.OnReviewClaim(c.claim); saveErr != nil {
			return errors.Join(colab.ErrRuntimeCleanupUnconfirmed, saveErr)
		}
		return err
	}
	// 非代理断流且经批组三次核清无新增（如他路胜出或同批已认领引起的取消）：不再覆写为待核对，直接安全闭合线索。
	if c.claim.Kind == "cli" && isVerifiedNoExtra(err) {
		c.claim.Resolved = true
		if saveErr := req.OnReviewClaim(c.claim); saveErr != nil {
			req.WebRound.Incomplete(req.AccountID)
			return errors.Join(colab.ErrRuntimeCleanupUnconfirmed, saveErr)
		}
		return nil
	}
	// 已发往上游后的代理中断或超时复核暂时无新增，都不能证明创建请求未到达云端；
	// 但代理桥确凿未转发上游（receipt.Started == false）时，可安全闭合未发出线索并交由上层触发代理熔断。
	if (receipt.Started && errors.Is(err, colab.ErrCLIProxyFailed)) || errors.Is(err, colab.ErrCLITimeoutNoAllocation) {
		req.WebRound.Incomplete(req.AccountID)
		return errors.Join(colab.ErrRuntimeCleanupUnconfirmed, err)
	}
	unstructured := isUnstructuredAPIError(err)
	validClientRejection := !unstructured &&
		receipt.HTTPComplete &&
		receipt.HTTPStatus >= 400 && receipt.HTTPStatus < 500 &&
		receipt.HTTPStatus != http.StatusRequestTimeout
	trustedBusinessReject := !unstructured &&
		(errors.Is(err, colab.ErrNoCapacity) || errors.Is(err, colab.ErrAuth) || errors.Is(err, colab.ErrBillingRestricted) ||
			errors.Is(err, colab.ErrRateLimit) || errors.Is(err, colab.ErrTooManyAssignments) || errors.Is(err, colab.ErrAcceleratorRejected))
	if receipt.Started && !trustedBusinessReject && !validClientRejection {
		var op *colab.RuntimeOperationError
		if unstructured || !errors.As(err, &op) {
			req.WebRound.Incomplete(req.AccountID)
			return errors.Join(colab.ErrRuntimeCleanupUnconfirmed, err)
		}
	}
	c.claim.Resolved = true
	if err := req.OnReviewClaim(c.claim); err != nil {
		req.WebRound.Incomplete(req.AccountID)
		return errors.Join(colab.ErrRuntimeCleanupUnconfirmed, err)
	}
	return nil
}
