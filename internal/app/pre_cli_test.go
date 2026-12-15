package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func TestR43VisibleSessionBeforeUsage(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprintf("并发=%t", parallel), func(t *testing.T) {
			app, dir := cliRuntimeFixture(t)
			b := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
			for name, data := range map[string]string{"fixture-usage-behind": "", "fixture-command-log": "", "fixture-sessions": "[?] new-user-ep | Hardware: T4 | Shape: STANDARD | Variant: GPU\n"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var claims int
			req := racer.AllocateRequest{AccountID: "acc-cli-rt", Mode: "live", GPUPriority: []string{"T4"}, ConcurrentCLI: parallel, ReviewBaseline: &racer.ReviewSnapshot{Kind: "cli"}, OnReviewClaim: func(racer.ReviewClaim) error { claims++; return nil }}
			card, err := b.Allocate(t.Context(), req)
			log, readErr := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
			if readErr != nil || card != nil || claims != 0 || strings.Contains(string(log), "new\n") {
				t.Fatal("计费读数滞后时不能派发")
			}
			if !errors.Is(err, colab.ErrAllocationPreflight) || !errors.Is(err, colab.ErrCLIUsageRead) || errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
				t.Errorf("锁内计数小于清单被误判为已创建待核对，待核对=%t，读取失败=%t", errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed), errors.Is(err, colab.ErrCLIUsageRead))
			} else if !parallel {
				testUsagePauses(t, err)
			}
			q := racer.ReviewRequest{AccountID: req.AccountID, Mode: req.Mode}
			if _, err := b.ReviewAllocation(t.Context(), q); !errors.Is(err, colab.ErrCLIUsageRead) {
				t.Error("下一轮准备仍然无法累计读取失败")
			}
			if err := os.Remove(filepath.Join(dir, "fixture-usage-behind")); err != nil {
				t.Fatal(err)
			}
			snap, err := b.ReviewAllocation(t.Context(), q)
			if err != nil || len(snap.Endpoints) != 1 || snap.Endpoints[0] != "new-user-ep" {
				t.Fatal("恢复后无法把用户会话识别为本轮已有清单")
			}
			req.ReviewBaseline = &snap
			card, err = b.Allocate(t.Context(), req)
			log, readErr = os.ReadFile(filepath.Join(dir, "fixture-command-log"))
			if err != nil || readErr != nil || card == nil || card.ColabEndpoint == "new-user-ep" || strings.Count(string(log), "new\n") != 1 {
				t.Fatal("恢复后应正常派发一次且不认领用户会话")
			}
		})
	}
}
