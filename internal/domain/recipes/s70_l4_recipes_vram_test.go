package recipes

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestS70L4SpeedRecipesCalibrationVRAMBudgetAndArchitectureGuards(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	t.Run("全套L4双轨配方显存不超20.69GiB且准确标注实际量化与速度来源", func(t *testing.T) {
		wantRecipes := map[string]struct {
			quant       string
			speedSource string
			maxVRAM     float64
		}{
			"model-muse-glimmer-15-30b-official-gguf":   {"INT4-Q4_K", "estimated", 20.0},
			"model-muse-glimmer-15-30b-gguf":            {"UD-Q4_K_XL", "estimated", 18.0},
			"model-muse-glimmer-15-30b-uncensored-gguf": {"Q4_K_M", "measured", 19.0},
			"model-qwen4-35b-a3b-l4-gguf":               {"UD-Q3_K_XL", "estimated", 20.69},
			"model-nemotron-cascade3-30b-a3b-gguf":      {"IQ4_NL", "estimated", 19.0},
			"model-nemotron3-nano-30b-a3b-gguf":         {"IQ4_NL", "estimated", 19.2},
			"model-gemma4-26b-a4b-gguf":                 {"Q4_K_M", "measured", 18.0},
			"model-gemma4-26b-a4b-q5-gguf":              {"Q5_K_M", "estimated", 20.69},
			"model-qwen38-27b-gguf":                     {"Q4_K_M", "estimated", 20.69},
			"model-inkling2-mini-gguf":                  {"UD-Q4_K_XL", "estimated", 18.5},
			"model-daisyrose-27b-gguf":                  {"Q4_K_XL", "estimated", 20.69},
			"model-minicpm-v47-35b-a3b-gguf":            {"IQ4_XS", "estimated", 20.69},
			"model-qwen38-27b-hletrd-uncensored-gguf":   {"Q4_K_M", "estimated", 20.0},
		}
		for id, want := range wantRecipes {
			rec, err := svc.GetRecipe(ctx, id)
			if err != nil {
				t.Fatalf("缺少 L4 配方 %s: %v", id, err)
			}
			if rec.DefaultGPU != "L4-24GB" {
				t.Errorf("%s 默认推荐卡应为 L4-24GB，实际 %q", id, rec.DefaultGPU)
			}
			if rec.DefaultQuant != want.quant {
				t.Errorf("%s 实际量化标签应为 %q，实际 %q", id, want.quant, rec.DefaultQuant)
			}
			if rec.DefaultVRAMGB <= 0 || rec.DefaultVRAMGB > want.maxVRAM {
				t.Errorf("%s 默认显存估算 %.2f GiB 超出预期上限 %.2f GiB", id, rec.DefaultVRAMGB, want.maxVRAM)
			}
			if gotSrc, _ := rec.WorkflowJSON["l4_speed_source"].(string); gotSrc != want.speedSource {
				t.Errorf("%s 速度来源标记应为 %q，实际 %q", id, want.speedSource, gotSrc)
			}
			if ledger, _ := rec.WorkflowJSON["vram_ledger"].(string); !strings.Contains(ledger, "KV(") && !strings.Contains(ledger, "混合 KV") {
				t.Errorf("%s 缺少显存账 KV(32K/64K/128K) 明细，实际 %q", id, ledger)
			}
			mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: id, BatchSize: 1, ExtraOverheadGB: 2})
			if err != nil {
				t.Fatalf("核算 %s 矩阵失败: %v", id, err)
			}
			if mat.RecommendedGPU == nil || *mat.RecommendedGPU != "L4-24GB" {
				t.Errorf("%s 默认参数在矩阵中必须推荐 L4-24GB，实际 req=%.2f rec=%v", id, mat.RequiredVRAMGB, mat.RecommendedGPU)
			}
		}
	})

	t.Run("Nemotron_Cascade3与Nano的Q4_K_M在L4拦死而IQ4_NL放行", func(t *testing.T) {
		for _, id := range []string{"model-nemotron-cascade3-30b-a3b-gguf", "model-nemotron3-nano-30b-a3b-gguf"} {
			matQ4KM, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
				RecipeID: id, Quantization: "Q4_K_M", ContextLength: 65536, BatchSize: 1, ExtraOverheadGB: 2,
			})
			if err != nil {
				t.Fatalf("核算 %s Q4_K_M 失败: %v", id, err)
			}
			for _, tier := range matQ4KM.Tiers {
				if tier.GPUType == "L4-24GB" && tier.Status != "blocked" {
					t.Errorf("%s Q4_K_M (~24.5GB) 在 L4-24GB 必须拦截，实际 status=%s req=%.2f", id, tier.Status, matQ4KM.RequiredVRAMGB)
				}
			}
		}
	})

	t.Run("Qwen4_L4版GPU显存扣减10.73G_PLE词表而磁盘保护保留全量双片", func(t *testing.T) {
		rec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-l4-gguf")
		if err != nil {
			t.Fatal(err)
		}
		if rec.DefaultVRAMGB > 20.69 {
			t.Fatalf("Qwen4 L4 默认 16K 显存应 <= 20.69 GiB，实际 %.2f", rec.DefaultVRAMGB)
		}
		disk := estimateRequiredDiskGB(rec, nil)
		if disk < 30.0 {
			t.Fatalf("Qwen4 L4 磁盘预检必须含双片共 28.76 GiB，实际 %.2f GB", disk)
		}
		vram128 := EstimateDynamicVRAMGB(rec, map[string]any{"ctx_size": 131072})
		if vram128 <= rec.DefaultVRAMGB || vram128 > 22.6 {
			t.Fatalf("Qwen4 L4 128K 估算应高于默认且贴近 21.6~22.4 GiB 贴边区间，实际 %.2f GiB", vram128)
		}
	})

	t.Run("NVFP4在L4上对GGUF与vLLM统一架构拦截且Unsloth_Glimmer不再暴露NVFP4选项", func(t *testing.T) {
		rec, err := svc.GetRecipe(ctx, "model-muse-glimmer-15-30b-gguf")
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range rec.ExtractedParams {
			if toString(p["key"]) == "quant_tag" {
				if opts, ok := p["options"].([]any); ok {
					for _, o := range opts {
						if strings.EqualFold(toString(o), "NVFP4") {
							t.Errorf("L4 版 Unsloth Glimmer 不得暴露 Blackwell 专属 NVFP4 选项")
						}
					}
				}
			}
		}
		matNVFP4, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
			RecipeID: rec.ID, Quantization: "NVFP4", ContextLength: 16384, BatchSize: 1, ExtraOverheadGB: 2,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, tier := range matNVFP4.Tiers {
			if tier.GPUType == "L4-24GB" && (tier.Status != "blocked" || !strings.Contains(tier.Reason, "Blackwell")) {
				t.Errorf("NVFP4 在 L4-24GB 上必须报 Blackwell 架构拦截，实际 status=%s reason=%s", tier.Status, tier.Reason)
			}
			if tier.GPUType == "G4-Blackwell-96GB" && tier.Status == "blocked" {
				t.Errorf("NVFP4 在 G4-Blackwell-96GB 上应允许运行，实际 status=%s reason=%s", tier.Status, tier.Reason)
			}
		}
	})

	t.Run("Glimmer官方三件套无审查LoRA开关渲染正确且Qwen3.8_27B_MTP透传n_max_1", func(t *testing.T) {
		glimmer, err := svc.GetRecipe(ctx, "model-muse-glimmer-15-30b-official-gguf")
		if err != nil {
			t.Fatal(err)
		}
		offScript, err := RenderDeployScript(glimmer, map[string]any{"uncensored_lora": "off"}, "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(offScript, `NEXUS_GGUF_LORA_REPO=""`) || !strings.Contains(offScript, `_NEXUS_CFG_MMPROJ="on"`) {
			t.Errorf("默认关闭无审查 LoRA 时不应注入 LoRA 仓库且应保持 mmproj=on")
		}
		onScript, err := RenderDeployScript(glimmer, map[string]any{"uncensored_lora": "on"}, "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(onScript, `NEXUS_GGUF_LORA_REPO="AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF"`) ||
			!strings.Contains(onScript, `NEXUS_GGUF_LORA_FILE="Muse-Glimmer-1.5-30B-Uncensored-LoRA.gguf"`) {
			t.Errorf("开启无审查 LoRA 后必须注入白名单 LoRA 仓库与文件名")
		}

		q38, err := svc.GetRecipe(ctx, "model-qwen38-27b-gguf")
		if err != nil {
			t.Fatal(err)
		}
		q38Script, err := RenderDeployScript(q38, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`_NEXUS_CFG_KV_CACHE_TYPE="auto_128k_q4"`, `_NEXUS_CFG_SPEC_MODE="mtp"`, `_NEXUS_CFG_SPEC_DRAFT_N_MAX="1"`, `_NEXUS_CFG_PARALLEL="1"`} {
			if !strings.Contains(q38Script, want) {
				t.Errorf("Qwen3.8-27B GGUF 默认脚本缺少 %q", want)
			}
		}
	})
}
