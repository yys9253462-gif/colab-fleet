package app

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestV243LegacyExactPostedEndpointWithoutURL(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint string
		posted, owned  bool
	}{
		{"精确端点已有提交", "mine", true, true},
		{"端点不符", "other", true, false},
		{"预检复用", "mine", false, false},
		{"尚未确认端点", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claim := racer.ReviewClaim{Kind: "legacy", NotebookHash: colab.GenerateNotebookHash(), Endpoint: tc.endpoint, Accelerator: "G4", PostIntent: tc.posted, ObservedAt: time.Now()}
			out, err := reviewLegacyReply(t, claim, 200, `{"endpoint":"mine","acc":"G4"}`, 1, "[]")
			if err != nil || (len(out.Owned) == 1) != tc.owned || out.Uncertain == tc.owned || len(out.BoundClaims) != len(out.Owned) {
				t.Fatalf("申请归属处理错误，已认领 %d，不确定 %t，错误 %v", len(out.Owned), out.Uncertain, err)
			}
			if tc.owned && (out.Owned[0].ColabEndpoint != "mine" || out.Owned[0].ProxyURL != "" || out.Owned[0].EndpointURL != "" || out.BoundClaims[0].Endpoint != "mine") {
				t.Fatal("认领了错误的端点或伪造连接地址")
			}
		})
	}
}

func TestV243SlowInventoryUsesOneRemainingProbe(t *testing.T) {
	for _, ok := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
			defer cancel()
			time.Sleep(31 * time.Second)
			cards := []*racer.AllocateResult{{GPUType: "T4"}, {GPUType: "A100"}, {GPUType: "A100"}}
			calls := 0
			measureReviewCards(ctx, start, cards, func(probe context.Context, card *racer.AllocateResult) {
				calls++
				deadline, _ := probe.Deadline()
				if time.Until(deadline) != 24*time.Second || card != cards[1] {
					t.Error("未使用清单剩余时间测量首张 A100")
				}
				if ok {
					card.GPUType = "A100-80GB"
				} else {
					<-probe.Done()
				}
			})
			if calls != 1 || cards[0].MeasurementDeferred || cards[1].MeasurementDeferred == ok || !cards[2].MeasurementDeferred {
				t.Fatal("慢清单不应全部延期，缩短时限未测出时不误罚")
			}
		})
	}
}
