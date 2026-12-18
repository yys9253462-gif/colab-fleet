package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// cardAttempt 属于单个账号、出口和卡型，仅通过分配器的观察回调上报。
type cardAttempt struct {
	emit    func(racer.AllocationAttempt)
	cards   []string
	index   int
	receipt colab.AllocationReceipt
}

func beginCardAttempt(req racer.AllocateRequest, cards []string, index int) cardAttempt {
	return beginCardAttemptWithChannel(req, cards, index, "")
}

func beginCardAttemptWithChannel(req racer.AllocateRequest, cards []string, index int, detail string) cardAttempt {
	a := cardAttempt{emit: req.OnAttempt, cards: cards, index: index}
	a.report("started", detail, false)
	return a
}

func skipCardAttempts(req racer.AllocateRequest, cards []string, index int, reason string) {
	a := cardAttempt{emit: req.OnAttempt, cards: cards, index: index}
	a.report("skipped", reason, false)
}

func (a *cardAttempt) report(outcome, detail string, retry bool) {
	if a.emit == nil {
		return
	}
	e := racer.AllocationAttempt{
		Accelerator: a.cards[a.index], Position: a.index + 1, Total: len(a.cards),
		Outcome: outcome, HTTPStatus: a.receipt.HTTPStatus, Detail: detail, SlowRoute: a.receipt.TimedOut,
	}
	if outcome != "started" {
		remaining := a.cards[a.index+1:]
		if retry && len(remaining) > 0 {
			e.NextAccelerator = remaining[0]
		} else {
			e.Remaining = remaining
		}
	}
	a.emit(e)
}

func (a *cardAttempt) allocated(model, source string) {
	// 回执文本和运行时标识不写日志。只有受支持的官方硬件标识可以附在结果后面。
	accelerator := strings.ToUpper(strings.TrimSpace(model))
	detail := source + "确认已分配"
	if slices.Contains([]string{"G4", "H100", "A100", "L4", "T4"}, accelerator) {
		detail += " " + accelerator
	}
	a.report("allocated", detail, false)
}

func (a *cardAttempt) failed(err error, retry bool) {
	var apiErr *colab.APIError
	var opErr *colab.RuntimeOperationError
	outcome, detail := "error", "未取得可确认的分配结果"
	switch {
	case errors.Is(err, colab.ErrCLIProxyIdle):
		outcome, detail = "checked_idle", "代理中断，已连续三次核对，未发现运行实例或计费。本轮停用该出口"
	case errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed):
		outcome, detail = "unconfirmed", "云端分配或释放未确认，需核对实例"
	case errors.Is(err, context.Canceled):
		outcome, detail = "cancelled", "尝试已取消"
	case errors.Is(err, racer.ErrAccountRechecking):
		outcome, detail = "skipped", "同账号本轮有创建回执不完整，等待核对，本次申请未发出"
	case errors.Is(err, colab.ErrAllocationSuspended):
		outcome, detail = "skipped", "任务挂起中，本次申请未发出"
	case errors.Is(err, colab.ErrAllocationPeerPreflightSkipped):
		outcome, detail = "skipped", "同批首个出口预检未通过，本出口未拨号跳过"
	case !a.receipt.Started && errors.As(err, &apiErr):
		detail = fmt.Sprintf("准备申请时官方接口返回 HTTP %d，未发出创建请求", apiErr.StatusCode)
	case errors.As(err, &opErr):
		if errors.Is(err, colab.ErrNoCapacity) {
			outcome = "no_capacity"
		}
		detail = fmt.Sprintf("官方创建操作失败（Google RPC %d）", opErr.Code)
	case errors.Is(err, colab.ErrCLITimeoutNoAllocation):
		outcome, detail = "no_capacity", "分配超时，连续复核实例与用量，已确认未分配"
	case errors.Is(err, colab.ErrNoCapacity) && a.receipt.HTTPStatus == 503:
		outcome, detail = "no_capacity", "官方返回无库存"
	case errors.Is(err, colab.ErrRateLimit), errors.Is(err, colab.ErrTooManyAssignments):
		detail = "官方报告限流或账号实例配额已满"
	case errors.Is(err, colab.ErrAuth):
		detail = "账号授权失效或访问被拒绝"
	case errors.Is(err, colab.ErrGeoRestricted):
		detail = "当前出口地区不受支持"
	case errors.Is(err, colab.ErrBillingRestricted):
		detail = "账号账单或订阅受限"
	case errors.Is(err, colab.ErrAcceleratorRejected):
		detail = "官方拒绝所选卡型或账号没有该卡型权限"
	case errors.Is(err, colab.ErrCLIProxyFailed):
		detail = "代理连接失败"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, colab.ErrCLIAllocationTimeout):
		detail = "尝试超时"
	case !a.receipt.Started:
		detail = "申请准备失败，未取得创建回执"
	}
	if a.receipt.QuotaProjectStale && outcome != "skipped" {
		detail = "异步通道配额失效已回退同步通道 · " + detail
	} else if a.receipt.AllocChannel == colab.AllocChannelAsyncV1Beta && outcome != "skipped" && !strings.Contains(detail, "异步通道") {
		detail = "异步通道 · " + detail
	}
	a.report(outcome, detail, retry)
}
