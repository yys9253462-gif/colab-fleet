package app

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS55M1105WebRoundIncompleteOnReusedAndUnrecordedClaim 验证 S55-P2-30（M11-05）：
// 1）旧网页/公开接口预检命中 ReusedExisting 且处于不限轮（OnReviewClaim!=nil）返回待核对前，
//
//	必须同步调用 req.WebRound.Incomplete(req.AccountID)；
//
// 2）官方命令行在 receipt.record 落盘前（c.recorded==false）预检直接返回 ErrRuntimeCleanupUnconfirmed 时，
//
//	claim.resolve 必须先同步调用 req.WebRound.Incomplete(req.AccountID) 再判未落盘提前返回，消除窄窗口抢跑。
func TestS55M1105WebRoundIncompleteOnReusedAndUnrecordedClaim(t *testing.T) {
	t.Run("旧网页预检返回ReusedExisting且不限轮时同步阻断同账号本轮其余出口", func(t *testing.T) {
		cli := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet {
				t.Errorf("预检命中已有实例不应继续 POST，实际方法=%s", r.Method)
			}
			return replyReceipt(`{"endpoint":"existing-m1105","runtimeProxyInfo":{"url":"https://example.invalid"}}`), nil
		})
		round := &racer.WebRound{}
		got, err := allocateWithColabClient(t.Context(), cli, "fixture-tok", racer.AllocateRequest{
			Mode:          "live",
			AccountID:     "acc-m1105-reused",
			GPUPriority:   []string{"T4", "L4"},
			WebRound:      round,
			OnReviewClaim: func(racer.ReviewClaim) error { return nil },
		})
		if got != nil || !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("期望返回待核对错误，实际 got=%v err=%v", got, err)
		}
		if !round.Blocked("acc-m1105-reused") {
			t.Fatal("ReusedExisting 返回待核对时未同步调用 WebRound.Incomplete 阻断同轮其余出口")
		}
	})

	t.Run("未落盘线索预检返回ErrRuntimeCleanupUnconfirmed时同步阻断同轮其余出口", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			mark *allocationClaim
			err  error
		}{
			{
				name: "recorded=false遇原始待核对错误",
				mark: &allocationClaim{recorded: false, claim: racer.ReviewClaim{Kind: "cli", Name: "nexus-unrec", Accelerator: "G4"}},
				err:  colab.ErrRuntimeCleanupUnconfirmed,
			},
			{
				name: "recorded=false遇包装待核对错误",
				mark: &allocationClaim{recorded: false, claim: racer.ReviewClaim{Kind: "cli", Name: "nexus-unrec-2", Accelerator: "G4"}},
				err:  fmt.Errorf("预检计数滞后：%w", colab.ErrRuntimeCleanupUnconfirmed),
			},
			{
				name: "claim为nil但存在WebRound遇待核对错误",
				mark: nil,
				err:  colab.ErrRuntimeCleanupUnconfirmed,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				round := &racer.WebRound{}
				req := racer.AllocateRequest{
					AccountID:     "acc-m1105-unrec",
					WebRound:      round,
					OnReviewClaim: func(racer.ReviewClaim) error { return nil },
				}
				if gotErr := tc.mark.resolve(req, colab.AllocationReceipt{Started: false}, tc.err); gotErr != nil {
					t.Fatalf("底层已返回待核对时 resolve 应返回 nil 保留原错误，实际：%v", gotErr)
				}
				if !round.Blocked("acc-m1105-unrec") {
					t.Fatalf("场景[%s] 未同步阻断同账号本轮其余出口", tc.name)
				}
			})
		}
	})

	t.Run("未落盘线索遇常规无库存或无错时绝不误阻断同轮换档", func(t *testing.T) {
		round := &racer.WebRound{}
		req := racer.AllocateRequest{
			AccountID:     "acc-m1105-normal",
			WebRound:      round,
			OnReviewClaim: func(racer.ReviewClaim) error { return nil },
		}
		mark := &allocationClaim{recorded: false, claim: racer.ReviewClaim{Kind: "cli", Name: "nexus-ok", Accelerator: "G4"}}
		_ = mark.resolve(req, colab.AllocationReceipt{Started: false}, colab.ErrNoCapacity)
		_ = mark.resolve(req, colab.AllocationReceipt{Started: false}, nil)
		if round.Blocked("acc-m1105-normal") {
			t.Fatal("未落盘线索遇非待核对错误不应误阻断同账号换档")
		}
	})
}
