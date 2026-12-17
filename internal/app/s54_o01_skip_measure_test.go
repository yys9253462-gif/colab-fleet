package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54O01ReviewRequestSkipMeasureCompat 验证 O-01：
// 强类型读取真实 racer.ReviewRequest.SkipMeasure，确保停止核对、首胜收尾与延迟补查等纯释卡路径
// 自动跳过多余的远端 A100 显存实测，常规复核则正常触发实测。
func TestS54O01ReviewRequestSkipMeasureCompat(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte("[nexus-o01] ep-o01 | Hardware: A100 | Shape: STANDARD | Variant: GPU\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := racer.ReviewRequest{
		AccountID: "acc-cli-rt",
		Mode:      "live",
		Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
		Claims: []racer.ReviewClaim{{
			Kind: "cli", Name: "nexus-o01", Accelerator: "A100", Region: "JP", ObservedAt: time.Now().UTC(),
		}},
	}

	req.SkipMeasure = true
	calls := 0
	if _, err := bridge.reviewAllocation(t.Context(), req, func(context.Context, racer.AllocateRequest, *colab.CLIProfile, *racer.AllocateResult) {
		calls++
	}); err != nil {
		t.Fatalf("SkipMeasure=true 复核失败：%v", err)
	}
	if calls != 0 {
		t.Fatalf("SkipMeasure=true 时绝不应调用远端实测，实际调用 %d 次", calls)
	}

	req.SkipMeasure = false
	if _, err := bridge.reviewAllocation(t.Context(), req, func(context.Context, racer.AllocateRequest, *colab.CLIProfile, *racer.AllocateResult) {
		calls++
	}); err != nil {
		t.Fatalf("SkipMeasure=false 复核失败：%v", err)
	}
	if calls != 1 {
		t.Fatalf("常规 ReviewRequest（SkipMeasure=false）应触发 1 次实测，实际调用 %d 次", calls)
	}
}
