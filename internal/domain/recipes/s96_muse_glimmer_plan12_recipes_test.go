package recipes

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS96MuseGlimmerPlan12CombinedRecipes 验证方案 1A/1B（Basalt 18G 单包）+ 方案 2A（vLLM 官方 DFlash-2）+ 方案 2B（L4 GGUF 视觉投影）全链路：
// 1. 144 款内置目录与 3 款新增配方的显存矩阵、磁盘核算、RAM 需求、SM120 架构硬拦截；
// 2. 既有 vLLM 配方动态开启 dflash 时的显存与磁盘精准加账及双助手自动配对；
// 3. L4 无审查 GGUF 动态开启 mmproj 时的显存精确增量与切 IQ4_XS 回落安全区验证。
func TestS96MuseGlimmerPlan12CombinedRecipes(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	cat := catalog.MustLoad()
	if cat.Len() != 144 {
		t.Fatalf("内置模型总数应为 144，实际=%d", cat.Len())
	}

	// 1. 方案 1A & 1B：两款 Muse Glimmer 1.5 Basalt 单包配方
	for _, id := range []string{"model-muse-glimmer-15-30b-basalt", "model-muse-glimmer-15-30b-uncensored-basalt"} {
		rec, err := svc.GetRecipe(ctx, id)
		if err != nil {
			t.Fatalf("获取配方 %s 失败: %v", id, err)
		}
		if rec.DefaultGPU != "G4-Blackwell-96GB" {
			t.Fatalf("%s 默认显卡应为 G4-Blackwell-96GB，实际=%q", id, rec.DefaultGPU)
		}
		if src, _ := rec.WorkflowJSON["l4_speed_source"].(string); src != "estimated" {
			t.Fatalf("%s 尚未实测，l4_speed_source 必须为 estimated，实际=%q", id, src)
		}
		mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: id, BatchSize: 1, ExtraOverheadGB: 2})
		if err != nil {
			t.Fatalf("核算 %s 显存矩阵失败: %v", id, err)
		}
		if mat.EstimateBasis != "architecture" {
			t.Errorf("%s 应走 architecture 精确架构核算，实际=%q", id, mat.EstimateBasis)
		}
		if mat.RequiredVRAMGB < 23.5 || mat.RequiredVRAMGB > 25.5 {
			t.Errorf("%s 默认显存应在 [23.5, 25.5] GiB（避开 L4 悬崖区），实际=%.2f", id, mat.RequiredVRAMGB)
		}
		if mat.RequiredRAMGB > 7.0 {
			t.Errorf("%s 无 PLE 词表，主机内存需求应 <= 7.0 GiB（非 Qwen4 的 16G），实际=%.2f", id, mat.RequiredRAMGB)
		}
		if mat.EstimatedDiskGB < 18.0 || mat.EstimatedDiskGB > 22.0 {
			t.Errorf("%s 单包磁盘需求应在 [18, 22] GB，实际=%.2f", id, mat.EstimatedDiskGB)
		}
		for _, tier := range mat.Tiers {
			if tier.GPUType == "G4-Blackwell-96GB" {
				if tier.Status == "blocked" {
					t.Errorf("%s 在 G4-Blackwell-96GB 不应被阻断: %s", id, tier.Reason)
				}
			} else if tier.Status != "blocked" {
				t.Errorf("%s 在非 SM120 卡 %s 上必须硬拦截，实际 status=%s", id, tier.GPUType, tier.Status)
			}
		}
		// 数据中心 SM100（B200）必须被硬拦截
		if blk := checkGPUArchitectureBlock("B200-180GB", &rec, mergeRecipeParams(rec, nil), rec.ModelRepo, false, "nvfp4"); blk == "" {
			t.Errorf("%s 必须拦截数据中心 SM100 B200", id)
		}
		script, err := RenderDeployScript(rec, mergeRecipeParams(rec, nil), "")
		if err != nil {
			t.Fatalf("渲染 %s 部署脚本失败: %v", id, err)
		}
		if !strings.Contains(script, `export NEXUS_BASALT_PLE_IO=""`) {
			t.Errorf("%s 脚本必须将 NEXUS_BASALT_PLE_IO 置空", id)
		}
		if !strings.Contains(script, `export NEXUS_BASALT_VISION="dynamic"`) {
			t.Errorf("%s 脚本应默认启用 dynamic 动态视觉", id)
		}
	}

	// 1C. 无审查 Basalt 切 STQ-3.50BPW / STQ-3.00BPW 与关草稿头显存单调递减
	uncBasalt, err := svc.GetRecipe(ctx, "model-muse-glimmer-15-30b-uncensored-basalt")
	if err != nil {
		t.Fatal(err)
	}
	vNVFP4 := EstimateDynamicVRAMGB(uncBasalt, map[string]any{"basalt_variant": "NVFP4", "basalt_drafter": "dflash2"})
	vSTQ35 := EstimateDynamicVRAMGB(uncBasalt, map[string]any{"basalt_variant": "STQ-3.50BPW", "basalt_drafter": "dflash2"})
	vSTQ30 := EstimateDynamicVRAMGB(uncBasalt, map[string]any{"basalt_variant": "STQ-3.00BPW", "basalt_drafter": "dflash2"})
	vOffDraft := EstimateDynamicVRAMGB(uncBasalt, map[string]any{"basalt_variant": "NVFP4", "basalt_drafter": "off"})
	if !(vNVFP4 > vSTQ35+2.0 && vSTQ35 > vSTQ30+1.0 && vNVFP4-vOffDraft >= 1.5) {
		t.Fatalf("Muse Glimmer Basalt 分档与草稿头减载显存单调性异常: nvfp4=%.2f stq35=%.2f stq30=%.2f offDraft=%.2f",
			vNVFP4, vSTQ35, vSTQ30, vOffDraft)
	}

	// 2. 方案 2A：无审查旗舰 vLLM（默认 BF16 + DFlash-2）及既有 2 款 vLLM 配方一键开启 DFlash-2
	uncVLLM, err := svc.GetRecipe(ctx, "model-muse-glimmer-15-30b-uncensored-vllm")
	if err != nil {
		t.Fatalf("获取无审查 vLLM 配方失败: %v", err)
	}
	matUncVLLM, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: uncVLLM.ID, BatchSize: 1, ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if matUncVLLM.RequiredVRAMGB < 60.0 || matUncVLLM.RequiredVRAMGB > 66.0 {
		t.Fatalf("无审查 vLLM（BF16+DFlash2）显存估算异常: %.2f GiB", matUncVLLM.RequiredVRAMGB)
	}
	for _, tier := range matUncVLLM.Tiers {
		if tier.GPUType == "A100-80GB" && tier.Status == "blocked" {
			t.Errorf("无审查 vLLM 默认配置应放行 A100-80GB: %s", tier.Reason)
		}
	}
	// 切在线 FP8 + 关草稿头后必须可稳跑 A100-40GB
	matUncFP8Off, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:     uncVLLM.ID,
		Quantization: "fp8",
		SpecMode:     "off",
		BatchSize:    1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if matUncFP8Off.RequiredVRAMGB >= 35.6 {
		t.Fatalf("无审查 vLLM 切 FP8+关草稿后应低于 A100-40GB 池上限 35.6 GiB，实际=%.2f", matUncFP8Off.RequiredVRAMGB)
	}
	uncVLLMScript, err := RenderDeployScript(uncVLLM, mergeRecipeParams(uncVLLM, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(uncVLLMScript, `NEXUS_VLLM_SPEC_MODEL="meta-models/Muse-Glimmer-1.5-30B-assistant"`) {
		t.Fatalf("无审查 vLLM 启动脚本未绑定官方 BF16 DFlash-2 助手")
	}

	// 2B. 既有 model-muse-glimmer-15-30b-nvfp4 动态开启 dflash 显存与磁盘精准加账
	nvfp4Rec, err := svc.GetRecipe(ctx, "model-muse-glimmer-15-30b-nvfp4")
	if err != nil {
		t.Fatal(err)
	}
	vNVBase := EstimateDynamicVRAMGB(nvfp4Rec, map[string]any{"spec_mode": "off"})
	vNVDFlash := EstimateDynamicVRAMGB(nvfp4Rec, map[string]any{"spec_mode": "dflash"})
	if delta := vNVDFlash - vNVBase; delta < 1.9 || delta > 2.2 {
		t.Fatalf("NVFP4 开启 DFlash-2 显存增量应约 +2.00 GiB，实际 +%.2f GiB (base=%.2f dflash=%.2f)", delta, vNVBase, vNVDFlash)
	}
	dNVBase := estimateRequiredDiskGB(nvfp4Rec, map[string]any{"spec_mode": "off"})
	dNVDFlash := estimateRequiredDiskGB(nvfp4Rec, map[string]any{"spec_mode": "dflash"})
	if dNVDFlash-dNVBase < 1.5 {
		t.Fatalf("NVFP4 开启 DFlash-2 磁盘增量应至少 +1.8 GB，实际 base=%.1f dflash=%.1f", dNVBase, dNVDFlash)
	}
	nvScriptOn, err := RenderDeployScript(nvfp4Rec, mergeRecipeParams(nvfp4Rec, map[string]any{"spec_mode": "dflash"}), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(nvScriptOn, `NEXUS_VLLM_SPEC_MODEL="meta-models/Muse-Glimmer-1.5-30B-NVFP4-assistant"`) {
		t.Fatalf("NVFP4 配方开启 dflash 时必须绑定 NVFP4-assistant")
	}

	// 2C. 既有 model-muse-glimmer-15-30b 动态开启 dflash 显存与磁盘精准加账
	bf16Rec, err := svc.GetRecipe(ctx, "model-muse-glimmer-15-30b")
	if err != nil {
		t.Fatal(err)
	}
	vBFBase := EstimateDynamicVRAMGB(bf16Rec, map[string]any{"spec_mode": "off"})
	vBFDFlash := EstimateDynamicVRAMGB(bf16Rec, map[string]any{"spec_mode": "dflash"})
	if delta := vBFDFlash - vBFBase; delta < 5.3 || delta > 5.7 {
		t.Fatalf("BF16 开启 DFlash-2 显存增量应约 +5.50 GiB，实际 +%.2f GiB", delta)
	}

	// 3. 方案 2B：L4 无审查 GGUF 补齐可选视觉投影 mmproj（F16 3.58G + 0.40G 缓冲）
	uncGGUF, err := svc.GetRecipe(ctx, "model-muse-glimmer-15-30b-uncensored-gguf")
	if err != nil {
		t.Fatal(err)
	}
	vGGUFOff := EstimateDynamicVRAMGB(uncGGUF, map[string]any{"quant_tag": "Q4_K_M", "mmproj": "off"})
	vGGUFOn := EstimateDynamicVRAMGB(uncGGUF, map[string]any{"quant_tag": "Q4_K_M", "mmproj": "on"})
	vGGUFIQ4On := EstimateDynamicVRAMGB(uncGGUF, map[string]any{"quant_tag": "IQ4_XS", "mmproj": "on"})
	if delta := vGGUFOn - vGGUFOff; delta < 3.8 || delta > 4.2 {
		t.Fatalf("AtomicChat 无审查 GGUF 开启 F16 mmproj 显存增量应约 +3.98 GiB，实际 +%.2f GiB", delta)
	}
	if vGGUFIQ4On > 20.69 {
		t.Fatalf("AtomicChat 无审查 GGUF 切 IQ4_XS + mmproj=on 应稳进 L4 真机安全线 20.69 GiB，实际=%.2f GiB", vGGUFIQ4On)
	}
	// 矩阵接口透传 mmproj=on 联动验证
	matGGUFOn, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:  uncGGUF.ID,
		QuantTag:  "IQ4_XS",
		MMProj:    "on",
		BatchSize: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if matGGUFOn.RequiredVRAMGB < 20.0 || matGGUFOn.RequiredVRAMGB > 20.69 {
		t.Fatalf("矩阵接口透传 IQ4_XS + mmproj=on 显存应精准落在 [20.0, 20.69] GiB，实际=%.2f", matGGUFOn.RequiredVRAMGB)
	}
}
