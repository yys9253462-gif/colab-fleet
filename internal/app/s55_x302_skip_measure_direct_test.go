package app

import (
	"context"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS55X302ReviewAllocationDirectSkipMeasure 验证 S55-P2-11（M03-07/X3-02）：
// 1）internal/app/racer_review.go 不得再导入 reflect 或依赖字符串反射探测 SkipMeasure；
// 2）真实 racer.ReviewRequest{SkipMeasure: true} 走 reviewAllocation 必须跳过 A100 显存实测回调，
//
//	SkipMeasure=false 时正常触发实测回调。
func TestS55X302ReviewAllocationDirectSkipMeasure(t *testing.T) {
	t.Run("racer_review.go不得再导入reflect反射包", func(t *testing.T) {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "racer_review.go", nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("解析 racer_review.go 导入声明失败：%v", err)
		}
		for _, imp := range file.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if path == "reflect" {
				t.Fatalf("racer_review.go 仍导入 reflect，未收敛为强类型直读 req.SkipMeasure")
			}
		}
	})

	t.Run("真实racer.ReviewRequest直读SkipMeasure控制是否触发A100显存实测", func(t *testing.T) {
		app, dir := cliRuntimeFixture(t)
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte("[nexus-x302] ep-x302 | Hardware: A100 | Shape: STANDARD | Variant: GPU\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		baseReq := racer.ReviewRequest{
			AccountID: "acc-cli-rt",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
			Claims: []racer.ReviewClaim{{
				Kind: "cli", Name: "nexus-x302", Accelerator: "A100", Region: "JP", ObservedAt: time.Now().UTC(),
			}},
		}

		// SkipMeasure=true：绝不调用 measure 回调。
		skipReq := baseReq
		skipReq.SkipMeasure = true
		skipCalls := 0
		snapSkip, err := bridge.reviewAllocation(t.Context(), skipReq, func(context.Context, racer.AllocateRequest, *colab.CLIProfile, *racer.AllocateResult) {
			skipCalls++
		})
		if err != nil || len(snapSkip.Owned) != 1 || skipCalls != 0 {
			t.Fatalf("SkipMeasure=true 应认领 A100 且跳过实测，实际 err=%v owned=%d measureCalls=%d", err, len(snapSkip.Owned), skipCalls)
		}

		// SkipMeasure=false：正常触发 1 次 measure 回调。
		normalReq := baseReq
		normalReq.SkipMeasure = false
		normalCalls := 0
		snapNormal, err := bridge.reviewAllocation(t.Context(), normalReq, func(context.Context, racer.AllocateRequest, *colab.CLIProfile, *racer.AllocateResult) {
			normalCalls++
		})
		if err != nil || len(snapNormal.Owned) != 1 || normalCalls != 1 {
			t.Fatalf("SkipMeasure=false 应认领 A100 并执行 1 次实测，实际 err=%v owned=%d measureCalls=%d", err, len(snapNormal.Owned), normalCalls)
		}
	})
}
