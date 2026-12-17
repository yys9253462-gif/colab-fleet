package app

import (
	"context"
	"errors"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54P201ClaimResolveBlocksSameRoundPeersImmediately 验证 P2-01：
// 不限轮模式下命令行代理中断三次核清（ErrCLIProxyIdle）或底层直接回报待核对（ErrRuntimeCleanupUnconfirmed）时，
// claim.resolve 必须立即同步调用 req.WebRound.Incomplete(req.AccountID)，消除主循环隔离落地前同账号同伴出口抢跑下档的竞态窗口。
func TestS54P201ClaimResolveBlocksSameRoundPeersImmediately(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"代理中断三次核清", colab.ErrCLIProxyIdle},
		{"首胜取消伴随代理中断三次核清", errors.Join(context.Canceled, colab.ErrCLIProxyIdle)},
		{"底层直接返回待核对错误", colab.ErrRuntimeCleanupUnconfirmed},
		{"应用层判定已发上游代理断流待核对", colab.ErrCLIProxyFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			round := &racer.WebRound{}
			req := racer.AllocateRequest{
				AccountID:     "acc-s54-p201",
				WebRound:      round,
				OnReviewClaim: func(racer.ReviewClaim) error { return nil },
			}
			mark := &allocationClaim{
				recorded: true,
				claim:    racer.ReviewClaim{Kind: "cli", Name: "nexus-p201", Accelerator: "G4"},
			}
			_ = mark.resolve(req, colab.AllocationReceipt{Started: true}, tc.err)
			if !round.Blocked("acc-s54-p201") {
				t.Fatalf("命中 %s 后未同步阻断同轮同伴出口（WebRound.Blocked=false），存在抢跑下档窗口", tc.name)
			}
		})
	}

	t.Run("明确无库存闭合线索不得误阻断同轮正常换档", func(t *testing.T) {
		round := &racer.WebRound{}
		req := racer.AllocateRequest{
			AccountID:     "acc-s54-p201-ok",
			WebRound:      round,
			OnReviewClaim: func(racer.ReviewClaim) error { return nil },
		}
		mark := &allocationClaim{
			recorded: true,
			claim:    racer.ReviewClaim{Kind: "cli", Name: "nexus-p201-ok", Accelerator: "G4"},
		}
		if err := mark.resolve(req, colab.AllocationReceipt{Started: true}, colab.ErrNoCapacity); err != nil {
			t.Fatalf("无库存闭合不应报错：%v", err)
		}
		if round.Blocked("acc-s54-p201-ok") {
			t.Fatalf("正常 503 无库存闭合线索后不应阻断同账号换档")
		}
	})
}
