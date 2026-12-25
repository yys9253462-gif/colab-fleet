package recipes

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS79G4BlackwellNVFP4CatalogAndVLLMTurbo 全面验证 G4 Blackwell 96GB 满血加速升级：
// 1. 10 款原生 NVFP4 旗舰与无审查配方均锁定 G4-Blackwell-96GB，非 Blackwell（L4/A100/H100）硬件拦截，G4 绿灯通过；
// 2. vLLM 键值缓存量化（fp8 / nvfp4）在显存矩阵中真实释放显存，且跨架构硬件拦截严格生效；
// 3. 既有 4 款含原生 MTP 预测头的 vLLM 旗舰（含 Qwen4 无审查原版）默认启用 spec_mode=mtp，部署脚本正确透传。
func TestS79G4BlackwellNVFP4CatalogAndVLLMTurbo(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	cat := catalog.MustLoad()
	if cat.Len() != 116 {
		t.Fatalf("内置配方总数应为 116，实际 %d", cat.Len())
	}

	type wantG4 struct {
		cat       string
		maxVRAM   float64
		expectMTP bool
	}
	wantG4Recipes := map[string]wantG4{
		"model-nemotron3-super-120b-nvfp4":      {"llm", 80.5, true},
		"model-qwen4-35b-a3b-nvfp4":             {"llm", 31.0, true},
		"model-muse-glimmer-15-30b-nvfp4":       {"llm", 23.5, false},
		"model-qwen3-coder-next-nvfp4":          {"llm", 50.8, false},
		"model-qwen36-35b-a3b-nvfp4":            {"llm", 27.6, true},
		"model-nemotron35-lightning-30b-nvfp4":  {"llm", 25.0, true},
		"model-qwen4-35b-a3b-abliterated-nvfp4": {"uncensored", 30.2, true},
		"model-qwen36-35b-a3b-heretic-nvfp4":    {"uncensored", 27.6, true},
		"model-qwen38-27b-abliterated-nvfp4":    {"uncensored", 28.5, true},
		"model-gemma4-31b-heretic-nvfp4":        {"uncensored", 29.5, false},
	}

	for id, want := range wantG4Recipes {
		rec, err := svc.GetRecipe(ctx, id)
		if err != nil {
			t.Fatalf("读取 G4 配方 %s 失败: %v", id, err)
		}
		if rec.Category != want.cat || rec.DefaultGPU != "G4-Blackwell-96GB" || rec.DefaultQuant != "nvfp4" {
			t.Errorf("%s 基础元数据异常: cat=%q gpu=%q quant=%q", id, rec.Category, rec.DefaultGPU, rec.DefaultQuant)
		}
		if rec.DefaultVRAMGB <= 22.08 || rec.DefaultVRAMGB > 86.03 || rec.DefaultVRAMGB > want.maxVRAM {
			t.Errorf("%s 默认动态显存 %.2f GiB 越界或落入悬崖区（预期 (22.08, %.2f]）", id, rec.DefaultVRAMGB, want.maxVRAM)
		}
		if src, _ := rec.WorkflowJSON["l4_speed_source"].(string); src != "estimated" {
			t.Errorf("%s 必须标注估算来源 estimated，实际 %q", id, src)
		}

		// 验证六档显存矩阵：仅 G4-Blackwell-96GB 放行，L4/A100/H100 均因非 Blackwell 架构被硬拦截
		mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: id, BatchSize: 1, ExtraOverheadGB: 2})
		if err != nil {
			t.Fatalf("核算 %s 显存矩阵失败: %v", id, err)
		}
		if mat.EstimateBasis != "architecture" {
			t.Errorf("%s 应命中 architecture 精确架构核算，实际 %q", id, mat.EstimateBasis)
		}
		if mat.RecommendedGPU == nil || *mat.RecommendedGPU != "G4-Blackwell-96GB" {
			t.Errorf("%s 推荐显卡必须为 G4-Blackwell-96GB，实际 %v", id, mat.RecommendedGPU)
		}
		for _, tier := range mat.Tiers {
			if tier.GPUType == "G4-Blackwell-96GB" {
				if tier.Status == "blocked" {
					t.Errorf("%s 在 G4-Blackwell-96GB 不应被拦截: %s", id, tier.Reason)
				}
			} else if tier.Status != "blocked" || !strings.Contains(tier.Reason, "Blackwell") {
				t.Errorf("%s 在非 Blackwell 卡 %s 上必须触发架构硬拦截，实际 status=%s reason=%s", id, tier.GPUType, tier.Status, tier.Reason)
			}
		}

		script, err := RenderDeployScript(rec, mergeRecipeParams(rec, nil), "")
		if err != nil {
			t.Fatalf("渲染 %s 部署脚本失败: %v", id, err)
		}
		if !strings.Contains(script, `NEXUS_VLLM_KV_DTYPE="fp8"`) {
			t.Errorf("%s 部署脚本应透传默认 fp8 键值缓存", id)
		}
		if want.expectMTP {
			if !strings.Contains(script, `NEXUS_VLLM_SPEC_MODE="mtp"`) {
				t.Errorf("%s 作为原生 MTP 模型应默认启用 NEXUS_VLLM_SPEC_MODE=\"mtp\"", id)
			}
		}
	}

	// 验证既有旗舰 Qwen4 无审查版（vLLM 原版）：
	// 1. 默认启用原生 MTP 投机解码；
	// 2. 800K 下切换 kv_cache_dtype=fp8 与 nvfp4 时显存账单调大幅下降；
	// 3. 非 Blackwell 卡选 kv_cache_dtype=nvfp4 触发架构硬拦截。
	qwen4Unc, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-uncensored")
	if err != nil {
		t.Fatal(err)
	}
	if sm, _ := qwen4Unc.WorkflowJSON["spec_mode"].(string); sm != "mtp" {
		t.Fatalf("Qwen4 无审查旗舰版应默认开启 spec_mode=mtp，实际 %q", sm)
	}
	qScript, err := RenderDeployScript(qwen4Unc, mergeRecipeParams(qwen4Unc, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(qScript, `NEXUS_VLLM_SPEC_MODE="mtp"`) {
		t.Error("Qwen4 无审查旗舰版部署脚本未启用原生 MTP 投机解码")
	}

	vAuto := EstimateDynamicVRAMGB(qwen4Unc, map[string]any{"max_model_len": 819200, "kv_cache_dtype": "auto"})
	vFP8 := EstimateDynamicVRAMGB(qwen4Unc, map[string]any{"max_model_len": 819200, "kv_cache_dtype": "fp8"})
	vNVFP4 := EstimateDynamicVRAMGB(qwen4Unc, map[string]any{"max_model_len": 819200, "kv_cache_dtype": "nvfp4"})
	if !(vAuto > vFP8+5.0 && vFP8 > vNVFP4+3.0) {
		t.Fatalf("800K 下 Qwen4 KV 缓存压缩显存应显著递减: auto=%.2f fp8=%.2f nvfp4=%.2f", vAuto, vFP8, vNVFP4)
	}

	matKV, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:      "model-qwen4-35b-a3b-uncensored",
		Quantization:  "bf16",
		ContextLength: 204800,
		KVCacheDtype:  "nvfp4",
		BatchSize:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tier := range matKV.Tiers {
		if tier.GPUType == "A100-80GB" && tier.Status != "blocked" {
			t.Errorf("A100-80GB 选择 kv_cache_dtype=nvfp4 必须被架构硬拦截，实际 status=%s", tier.Status)
		}
		if tier.GPUType == "G4-Blackwell-96GB" && tier.Status == "blocked" {
			t.Errorf("G4-Blackwell-96GB 选择 kv_cache_dtype=nvfp4 应绿灯放行，实际 blocked: %s", tier.Reason)
		}
	}
}
