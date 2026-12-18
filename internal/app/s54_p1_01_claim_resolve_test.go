package app

import (
	"context"
	"errors"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type s54VerifiedCancelErr struct {
	err error
}

func (e s54VerifiedCancelErr) Error() string         { return e.err.Error() }
func (e s54VerifiedCancelErr) Unwrap() error         { return e.err }
func (e s54VerifiedCancelErr) VerifiedNoExtra() bool { return true }

// TestS54P101ClaimResolvePreservesProxyIdleAndVerifiedNoExtra 验证 P1-01：
// 官方命令行三次核清无新增时，代理中断（ErrCLIProxyIdle，含伴随 context.Canceled）保留线索但不改写为待核对；
// 非代理断流核清取消（VerifiedNoExtra()）直接安全闭合线索也不改写为待核对；未核清场景仍严格守住待核对。
func TestS54P101ClaimResolvePreservesProxyIdleAndVerifiedNoExtra(t *testing.T) {
	t.Run("代理中断三次核清不改写为待核对并保留线索", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			inErr        error
			wantCanceled bool
		}{
			{"纯代理空闲", colab.ErrCLIProxyIdle, false},
			{"首胜取消伴随代理空闲", errors.Join(context.Canceled, colab.ErrCLIProxyIdle), true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resolvedCalls := 0
				req := racer.AllocateRequest{
					AccountID: "acc-s54-p101",
					OnReviewClaim: func(c racer.ReviewClaim) error {
						if c.Resolved {
							resolvedCalls++
						}
						return nil
					},
				}
				mark := &allocationClaim{
					recorded: true,
					claim:    racer.ReviewClaim{Kind: "cli", Name: "nexus-p101-idle", Accelerator: "A100"},
				}
				got := mark.resolve(req, colab.AllocationReceipt{Started: true}, tc.inErr)
				if got == nil {
					t.Fatalf("代理中断核清应保留复核错误给引擎隔离复查，实际返回 nil")
				}
				if errors.Is(got, colab.ErrRuntimeCleanupUnconfirmed) {
					t.Fatalf("代理中断三次核清不得改写或包装为待核对错误，实际：%v", got)
				}
				if !errors.Is(got, colab.ErrCLIProxyIdle) {
					t.Fatalf("返回错误丢失 ErrCLIProxyIdle 语义，实际：%v", got)
				}
				if errors.Is(got, context.Canceled) != tc.wantCanceled {
					t.Fatalf("取消标记不匹配：期望 %t，实际 %t（err=%v）", tc.wantCanceled, errors.Is(got, context.Canceled), got)
				}
				// 方案 B（极致提速）：cli_concurrent.go 已完成 3/3 连续核对并确认零新增零计费，
				// 同轮通过 req.WebRound.Incomplete 阻断热切、下轮准备核对兜底，此处直接闭合线索免去 94 秒二次隔离。
				if resolvedCalls != 1 {
					t.Fatalf("代理中断三次核清后应直接闭合线索 1 次，实际闭合 %d 次", resolvedCalls)
				}
				var observed racer.AllocationAttempt
				attempt := cardAttempt{emit: func(a racer.AllocationAttempt) { observed = a }, cards: []string{"A100"}, index: 0}
				attempt.failed(got, false)
				if observed.Outcome != "checked_idle" {
					t.Fatalf("观测器应识别为 checked_idle，实际 %q（%s）", observed.Outcome, observed.Detail)
				}
			})
		}
	})

	t.Run("非代理断流核清取消安全闭合线索不改写为待核对", func(t *testing.T) {
		resolvedCalls := 0
		req := racer.AllocateRequest{
			AccountID: "acc-s54-p101",
			OnReviewClaim: func(c racer.ReviewClaim) error {
				if c.Resolved {
					resolvedCalls++
				}
				return nil
			},
		}
		mark := &allocationClaim{
			recorded: true,
			claim:    racer.ReviewClaim{Kind: "cli", Name: "nexus-p101-cancel", Accelerator: "G4"},
		}
		got := mark.resolve(req, colab.AllocationReceipt{Started: true}, s54VerifiedCancelErr{err: context.Canceled})
		if got != nil {
			t.Fatalf("三次核清无新增的取消不应改写为待核对，期望 nil，实际：%v", got)
		}
		if resolvedCalls != 1 {
			t.Fatalf("非代理断流核清取消应安全闭合线索 1 次，实际 %d 次", resolvedCalls)
		}
	})

	t.Run("未核清的取消与已发上游代理断流仍严格返回待核对", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			inErr error
		}{
			{"未核清裸取消", context.Canceled},
			{"已发上游未核清代理失败", colab.ErrCLIProxyFailed},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resolvedCalls := 0
				req := racer.AllocateRequest{
					AccountID: "acc-s54-p101",
					OnReviewClaim: func(c racer.ReviewClaim) error {
						if c.Resolved {
							resolvedCalls++
						}
						return nil
					},
				}
				mark := &allocationClaim{
					recorded: true,
					claim:    racer.ReviewClaim{Kind: "cli", Name: "nexus-p101-uncertain", Accelerator: "G4"},
				}
				got := mark.resolve(req, colab.AllocationReceipt{Started: true}, tc.inErr)
				if !errors.Is(got, colab.ErrRuntimeCleanupUnconfirmed) {
					t.Fatalf("未核清场景必须保留待核对错误，实际：%v", got)
				}
				if resolvedCalls != 0 {
					t.Fatalf("未核清场景绝不可闭合线索，实际闭合 %d 次", resolvedCalls)
				}
			})
		}
	})
}
