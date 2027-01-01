package recipes

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS86StrataExpandedNineModelsMatrixAndDiag 验证 Strata 扩容至五大家族 9 款后的三联核算、
// 默认推荐显卡、763B G4 专属拦截、部署脚本渲染与 Engram 格式不兼容诊断规则。
func TestS86StrataExpandedNineModelsMatrixAndDiag(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	cat := catalog.MustLoad()
	if cat.Len() != 144 {
		t.Fatalf("扩容后内置配方总数应为 144，实际 %d", cat.Len())
	}
	if len(cat.ByCategory("llm")) != 40 || len(cat.ByCategory("uncensored")) != 38 {
		t.Fatalf("分类分布异常: llm=%d uncensored=%d", len(cat.ByCategory("llm")), len(cat.ByCategory("uncensored")))
	}

	// 1. Hy4.1-Flash（标准+去审查）：推荐 A100-40GB，L4 自动切低内存 tight，T4 拦截
	for _, id := range []string{"model-hy41-flash-155b-strata", "model-hy41-flash-155b-uncensored-strata"} {
		rec, err := svc.GetRecipe(ctx, id)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", id, err)
		}
		if rec.EstimatedRAMGB != 64.0 || rec.MinRAMGB != 34.0 || !rec.SupportsLowRAM || !rec.ExclusiveGPU {
			t.Fatalf("%s 派生内存/独占字段异常: est=%.1f min=%.1f low=%v excl=%v", id, rec.EstimatedRAMGB, rec.MinRAMGB, rec.SupportsLowRAM, rec.ExclusiveGPU)
		}
		mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: id, LowRAMMode: "auto"})
		if err != nil {
			t.Fatalf("核算 %s 矩阵失败: %v", id, err)
		}
		if mat.RecommendedGPU == nil || *mat.RecommendedGPU != "A100-40GB" {
			t.Fatalf("%s 应默认推荐 A100-40GB，实际=%v", id, mat.RecommendedGPU)
		}
		if mat.DiskBreakdown == nil || mat.DiskBreakdown.TableGB != 63.4 || mat.DiskBreakdown.CompanionGB != 1.0 {
			t.Fatalf("%s 磁盘分项异常: %+v", id, mat.DiskBreakdown)
		}
		for _, tier := range mat.Tiers {
			if tier.GPUType == "T4-16GB" && tier.Status != "blocked" {
				t.Errorf("%s 必须拦截 T4-16GB: %+v", id, tier)
			}
			if tier.GPUType == "L4-24GB" && (tier.Status != "tight" || tier.RAMBlocked) {
				t.Errorf("%s auto 在 L4 应自动切低内存并标 tight: %+v", id, tier)
			}
		}
		sc, err := RenderDeployScript(rec, nil, "")
		if err != nil || !strings.Contains(sc, `NEXUS_STRATA_FAMILY="hy4"`) || !strings.Contains(sc, `NEXUS_STRATA_COMPANION_REPO="strata-engine/Hy4.1-Flash-Strata"`) {
			t.Fatalf("%s 脚本渲染异常: err=%v", id, err)
		}
	}

	// 2. Ling-3.2-Air 104B-A7.4B：推荐 A100-40GB，L4 auto tight，G4 绿灯，无外置查表
	ling, err := svc.GetRecipe(ctx, "model-ling-32-air-104b-strata")
	if err != nil {
		t.Fatalf("读取 Ling-3.2-Air 失败: %v", err)
	}
	matLing, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: ling.ID, LowRAMMode: "auto"})
	if err != nil {
		t.Fatalf("核算 Ling-3.2-Air 矩阵失败: %v", err)
	}
	if matLing.RecommendedGPU == nil || *matLing.RecommendedGPU != "A100-40GB" {
		t.Fatalf("Ling-3.2-Air 应默认推荐 A100-40GB，实际=%v", matLing.RecommendedGPU)
	}
	if matLing.DiskBreakdown == nil || matLing.DiskBreakdown.TableGB != 0 || matLing.DiskBreakdown.CompanionGB != 1.0 {
		t.Fatalf("Ling-3.2-Air 磁盘分项异常: %+v", matLing.DiskBreakdown)
	}
	scLing, err := RenderDeployScript(ling, nil, "")
	if err != nil || !strings.Contains(scLing, `NEXUS_STRATA_FAMILY="ling32"`) || !strings.Contains(scLing, `NEXUS_STRATA_VARIANT="SQ-96"`) {
		t.Fatalf("Ling-3.2-Air 脚本渲染异常: err=%v", err)
	}

	// 3. DeepSeek-V4.1-Flash 763B（标准+去审查）：推荐 G4-Blackwell-96GB，L4/A100-40GB 硬拦截
	for _, id := range []string{"model-deepseek-v41-flash-763b-strata", "model-deepseek-v41-flash-763b-uncensored-strata"} {
		rec, err := svc.GetRecipe(ctx, id)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", id, err)
		}
		mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: id, LowRAMMode: "auto"})
		if err != nil {
			t.Fatalf("核算 %s 矩阵失败: %v", id, err)
		}
		if mat.RecommendedGPU == nil || *mat.RecommendedGPU != "G4-Blackwell-96GB" {
			t.Fatalf("%s 应默认推荐 G4-Blackwell-96GB，实际=%v", id, mat.RecommendedGPU)
		}
		if mat.DiskBreakdown == nil || mat.DiskBreakdown.TableGB != 103.0 {
			t.Fatalf("%s 查表磁盘分项应为 103.0 GB: %+v", id, mat.DiskBreakdown)
		}
		for _, tier := range mat.Tiers {
			switch tier.GPUType {
			case "T4-16GB", "L4-24GB", "A100-40GB":
				if tier.Status != "blocked" || !tier.RAMBlocked {
					t.Errorf("%s 必须在 %s 触发显存/内存硬拦截: %+v", id, tier.GPUType, tier)
				}
			case "G4-Blackwell-96GB":
				if tier.Status == "blocked" || tier.RAMBlocked {
					t.Errorf("%s 在 G4-Blackwell-96GB 应绿灯放行: %+v", id, tier)
				}
			}
		}
		sc, err := RenderDeployScript(rec, nil, "")
		if err != nil || !strings.Contains(sc, `NEXUS_STRATA_FAMILY="dsv41"`) {
			t.Fatalf("%s 脚本渲染异常: err=%v", id, err)
		}
	}

	// 4. Engram 量化不兼容诊断规则（如误用 llama.cpp Q2_K Engram）
	reason, matched := classifyDeploymentFailure(LiveProbeParsed{
		rawLogs: []string{"fatal: unsupported engram.embed.weight dtype Q2_K"},
	})
	if !matched || !strings.Contains(reason, "IQ4_NL/Q8_0") {
		t.Fatalf("Engram 量化不兼容日志未命中精准诊断: matched=%v reason=%q", matched, reason)
	}
}
