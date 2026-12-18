package app

import (
	"errors"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestS56ClaimResolvePlanBClosesProxyIdleClaimAndTracksPreflight(t *testing.T) {
	t.Run("方案B代理中断三次核清同步阻断本轮并闭合线索", func(t *testing.T) {
		round := &racer.WebRound{}
		var savedClaims []racer.ReviewClaim
		req := racer.AllocateRequest{
			AccountID:      "acc-s56-planb",
			RouteLatencyMs: 668,
			WebRound:       round,
			ReviewBaseline: &racer.ReviewSnapshot{
				Kind:          "cli",
				VerifiedAt:    time.Now().UTC(),
				VerifiedEmail: "owner@example.invalid",
				CLIInfo:       &colab.CCUInfo{CurrentBalance: 500, ConsumptionRateHourly: 0, AssignmentsCount: 0},
			},
			OnReviewClaim: func(c racer.ReviewClaim) error {
				savedClaims = append(savedClaims, c)
				return nil
			},
		}
		att := beginCardAttempt(req, []string{"G4"}, 0)
		mark := att.trackClaim(req, racer.ReviewClaim{Kind: "cli", Name: "nexus-planb", Accelerator: "G4"})
		if att.receipt.Preflight == nil || att.receipt.RouteLatencyMs != 668 {
			t.Fatalf("trackClaim 未透传新鲜预检快照或路由延迟：preflight=%+v lat=%d", att.receipt.Preflight, att.receipt.RouteLatencyMs)
		}
		if err := att.receipt.RecordClaim("", ""); err != nil {
			t.Fatalf("登记线索失败：%v", err)
		}
		got := mark.resolve(req, colab.AllocationReceipt{Started: true}, colab.ErrCLIProxyIdle)
		if !errors.Is(got, colab.ErrCLIProxyIdle) {
			t.Fatalf("方案 B 必须保留 ErrCLIProxyIdle 供上层熔断坏代理，实际=%v", got)
		}
		if !round.Blocked("acc-s56-planb") {
			t.Fatalf("方案 B 仍须同步阻断同账号本轮换档")
		}
		if len(savedClaims) < 2 || !savedClaims[len(savedClaims)-1].Resolved {
			t.Fatalf("方案 B 下三次核清后的线索应已闭合（Resolved=true），实际=%+v", savedClaims)
		}
	})
}
