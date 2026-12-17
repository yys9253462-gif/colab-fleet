package app

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
)

// TestS54P107MeasureReviewCardsSkipsAnonymousCLIA100 验证 P1-07：
// 复核测卡窗口绝不对无会话名的官方命令行 A100 发起实测或标记延期，也不消耗慢清单唯一探测名额。
func TestS54P107MeasureReviewCardsSkipsAnonymousCLIA100(t *testing.T) {
	t.Run("慢清单下跳过无名命令行A100且不挤占后续具名A100槽位", func(t *testing.T) {
		parent, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		started := time.Now().Add(-35 * time.Second)

		anon := &racer.AllocateResult{
			ColabEndpoint:  "ep-anon-a100",
			ManagedCLI:     true,
			CLISessionName: "",
			GPUType:        "A100",
		}
		named := &racer.AllocateResult{
			ColabEndpoint:  "ep-named-a100",
			ManagedCLI:     true,
			CLISessionName: "nexus-named",
			GPUType:        "A100",
		}
		var probed []string
		measureReviewCards(parent, started, []*racer.AllocateResult{anon, named}, func(_ context.Context, card *racer.AllocateResult) {
			probed = append(probed, card.ColabEndpoint)
			if card.CLISessionName != "" {
				card.GPUType = "A100-80GB"
				card.VRAMTotalGB, card.VerifiedVRAMGB = 80, 80
			}
		})
		if !reflect.DeepEqual(probed, []string{"ep-named-a100"}) {
			t.Fatalf("无名命令行 A100 不应被实测或挤占慢清单名额，期望实测=[ep-named-a100]，实际=%v", probed)
		}
		if anon.MeasurementDeferred {
			t.Fatalf("无名命令行 A100 绝不可标记延期实测，实际 MeasurementDeferred=true")
		}
		if named.MeasurementDeferred || named.GPUType != "A100-80GB" {
			t.Fatalf("后续具名 A100 应获得慢清单探测名额并完成实测，实际 Deferred=%t GPUType=%q", named.MeasurementDeferred, named.GPUType)
		}
	})

	t.Run("余量不足或上下文已取消时无名命令行A100仍不标记延期", func(t *testing.T) {
		parent, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		started := time.Now().Add(-40 * time.Second)

		anon := &racer.AllocateResult{ColabEndpoint: "ep-anon-short", ManagedCLI: true, CLISessionName: "   ", GPUType: "A100"}
		named := &racer.AllocateResult{ColabEndpoint: "ep-named-short", ManagedCLI: true, CLISessionName: "nexus-named", GPUType: "A100"}
		web := &racer.AllocateResult{ColabEndpoint: "ep-web-short", ManagedCLI: false, CLISessionName: "", GPUType: "A100"}

		measureReviewCards(parent, started, []*racer.AllocateResult{anon, named, web}, func(_ context.Context, card *racer.AllocateResult) {
			t.Fatalf("余量不足 5 秒不应发起实测，却实测了 %s", card.ColabEndpoint)
		})
		if anon.MeasurementDeferred {
			t.Fatalf("余量不足时无名命令行 A100 仍绝不可标记延期")
		}
		if !named.MeasurementDeferred || !web.MeasurementDeferred {
			t.Fatalf("具名命令行与旧网页 A100 余量不足时应正常延期，实际 named=%t web=%t", named.MeasurementDeferred, web.MeasurementDeferred)
		}
	})
}
