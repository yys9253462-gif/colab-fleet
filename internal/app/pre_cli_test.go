package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestV242InventoryChangedBeforeCLISubmission(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprintf("并发=%t", parallel), func(t *testing.T) {
			app, dir := cliRuntimeFixture(t)
			b := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
			if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte("[?] other-ep | Hardware: T4 | Shape: STANDARD | Variant: GPU\n"), 0600); err != nil {
				t.Fatal(err)
			}
			n := 0
			req := racer.AllocateRequest{AccountID: "acc-cli-rt", Mode: "live", GPUPriority: []string{"T4"}, ConcurrentCLI: parallel, ReviewBaseline: &racer.ReviewSnapshot{Kind: "cli"}, OnReviewClaim: func(racer.ReviewClaim) error { n++; return nil }}
			card, err := b.Allocate(t.Context(), req)
			if card != nil || n != 0 || !errors.Is(err, colab.ErrAllocationPreflight) || errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
				t.Fatalf("派发前清单变化被当成待退卡，创建线索 %d，未确认 %v", n, errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed))
			}
			snap, err := b.ReviewAllocation(t.Context(), racer.ReviewRequest{AccountID: req.AccountID, Mode: req.Mode})
			if err != nil {
				t.Fatal("刷新清单失败")
			}
			req.ReviewBaseline = &snap
			card, err = b.Allocate(t.Context(), req)
			if err != nil || card == nil || card.ColabEndpoint == "other-ep" {
				t.Error("基线刷新后仍无法派发")
			}
		})
	}
}
