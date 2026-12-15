package colab

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// 已确认没有发出创建请求，不能送入云端待核对或归咎于代理。
var ErrAllocationSuspended = errors.New("抢卡任务挂起中，未发出申请")
var ErrAllocationClaimBusy = errors.New("暂时无法写入申请线索，未发出申请")

// ErrAllocationPreflight 表示尚未创建实例，需重新读取账号清单后再申请。
var ErrAllocationPreflight = errors.New("申请前的清单或用量暂时无法确认，未发出申请")

// AllocationReceipt 只记录一次创建操作实际观察到的回执。不包含 URL、正文或账号数据。
type AllocationReceipt struct {
	// 仅不限轮数的抢卡任务启用。创建前落盘身份线索，失败必须阻断创建。
	ReviewEndpoints []string                               `json:"-"`
	ReviewRate      float64                                `json:"-"`
	RecordClaim     func(endpoint, operation string) error `json:"-"`
	LateReleases    []CLIListedSession                     `json:"-"` // 本次申请前已按归属核对和释放的上一档或上一轮迟到卡
	CleanupWarning  string                                 // 归属确认之外的额外风险，不包含实例标识
	StopRetry       bool                                   // 同批仍有待核对、命中配额/限流或已有胜者，不得换档或热切
	TimedOut        bool                                   // 已发出的 CLI 分配超时，核对结果另行判定
	Started         bool
	HTTPStatus      int
	HTTPComplete    bool // 创建回执状态码和响应体均读取完整；仅看到响应头不能确定拒绝。
}

// readReply 读取到 EOF 后才确认完整性。限流或无库存的错误 JSON 之后也可能断流。
func (r *AllocationReceipt) readReply(resp *http.Response, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%w：响应超出大小限制", ErrInvalidAllocationReply)
	}
	if resp.ContentLength > 0 && int64(len(raw)) != resp.ContentLength {
		return nil, io.ErrUnexpectedEOF
	}
	if r != nil {
		r.HTTPComplete = true
	}
	return raw, nil
}

func (r *AllocationReceipt) canReview() bool { return r != nil && r.RecordClaim != nil }

func (r *AllocationReceipt) record(endpoint, operation string) error {
	if !r.canReview() {
		return nil
	}
	if err := r.RecordClaim(endpoint, operation); err != nil {
		r.StopRetry = true
		if !r.Started && (errors.Is(err, ErrAllocationSuspended) || errors.Is(err, ErrAllocationClaimBusy)) {
			return err
		}
		return errors.Join(ErrRuntimeCleanupUnconfirmed, err)
	}
	return nil
}

func (r *AllocationReceipt) send(client *http.Client, req *http.Request) (*http.Response, error) {
	if r != nil {
		r.Started = true
		r.HTTPStatus = 0
		r.HTTPComplete = false
	}
	resp, err := client.Do(req)
	if r != nil && err == nil {
		r.HTTPStatus = resp.StatusCode
	}
	return resp, err
}

// 官方 CLI 有些分配命令只回传会话，没有给出成功的 HTTP 状态码。
func (r *AllocationReceipt) observeCLI(err error) {
	if r == nil || errors.Is(err, errCLINotStarted) {
		return
	}
	r.Started = true
	r.TimedOut = cliNewTimedOut(err)
	var apiErr *APIError
	switch {
	case errors.As(err, &apiErr):
		if apiErr.Method != http.MethodGet {
			r.HTTPStatus = apiErr.StatusCode
		}
	case errors.Is(err, ErrNoCapacity):
		r.HTTPStatus = http.StatusServiceUnavailable
	case errors.Is(err, ErrTooManyAssignments):
		r.HTTPStatus = http.StatusPreconditionFailed
	}
}

// 创建一经发出，仍须收到回执以便按实例归属回收。保留服务关停和原请求的更早截止时间。
func allocationReceiptContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	return context.WithDeadline(cliLifetime(ctx), deadline)
}
