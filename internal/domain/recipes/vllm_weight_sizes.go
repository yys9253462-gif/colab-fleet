package recipes

import (
	"math"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// vllmWeightProfile 描述单款内置 vLLM 模型经实测或仓库权重统计校准的显存静态分量：
// 将文本主干、多模态编码器与已卸载至主机内存的词表权重解耦，消除基于 YAML 基线反推导致的权重倒挂与切量化剧烈偏差。
type vllmWeightProfile struct {
	DefaultQuant    string  // 仓库原生权重精度（bf16 或 fp8）
	TextWeightsGiB  float64 // 文本主干常驻 GPU 权重（GiB，不含已卸载 CPU 的大词表）
	VisionAudioGiB  float64 // 视觉/音频多模态编码器常驻 GPU 权重（GiB，不随文本在线量化缩放）
	CPUOffloadedGiB float64 // 已由引擎卸载至系统内存的权重（GiB，如 Qwen4 20B n-gram 词表）
	BaseOverheadGiB float64 // CUDA 上下文 + CUDA Graph + Logits + VLM 预检基础运行开销（GiB）
	IsVLM           bool    // 是否包含视觉或全模态编码器
}

// vllmWeightProfiles 登记全部 10 款内置 vLLM 文本/多模态模型的精确权重与开销画像（键为小写仓库标识）。
var vllmWeightProfiles = map[string]vllmWeightProfile{
	"qwen/qwen4-35b-a3b-fp8": {
		// 瑞典工作台实测：全仓 56.07 GiB，其中 ~24.27 GiB 为卸载至主机内存的 20B n-gram 词表，常驻 GPU 约 31.80 GiB。
		DefaultQuant:    "fp8",
		TextWeightsGiB:  31.80,
		VisionAudioGiB:  0,
		CPUOffloadedGiB: 24.27,
		BaseOverheadGiB: 3.00,
		IsVLM:           false,
	},
	"openuncensored/qwen4-35b-a3b-uncensored": {
		// 瑞典 A6 实测非 KV 显存 65.12 GiB（含卸载 20B n-gram 词表后常驻 GPU 文本主干 ~65.00 GiB）。
		DefaultQuant:    "bf16",
		TextWeightsGiB:  65.00,
		VisionAudioGiB:  0,
		CPUOffloadedGiB: 40.87,
		BaseOverheadGiB: 3.20,
		IsVLM:           false,
	},
	"meta-models/muse-glimmer-1.5-30b": {
		// 瑞典 B2 G4 实测全仓 51.68 GiB（55.49 GB），拆分文本主干 50.18 GiB + 视觉编码器 1.50 GiB。
		DefaultQuant:    "bf16",
		TextWeightsGiB:  50.18,
		VisionAudioGiB:  1.50,
		BaseOverheadGiB: 3.80,
		IsVLM:           true,
	},
	"openuncensored/muse-glimmer-1.5-30b-uncensored": {
		// OpenUncensored 消融无审查原版（全仓 55.47 GiB / 51.66 GiB 文本+视觉），拆分文本主干 50.16 GiB + 视觉编码器 1.50 GiB。
		DefaultQuant:    "bf16",
		TextWeightsGiB:  50.16,
		VisionAudioGiB:  1.50,
		BaseOverheadGiB: 3.80,
		IsVLM:           true,
	},
	"qwen/qwen3.8-27b-fp8": {
		// 全仓实测 28.77 GiB，拆分文本主干 27.27 GiB + 视觉编码器 1.50 GiB。
		DefaultQuant:    "fp8",
		TextWeightsGiB:  27.27,
		VisionAudioGiB:  1.50,
		BaseOverheadGiB: 3.50,
		IsVLM:           true,
	},
	"qwen/qwen3.6-27b": {
		// 全仓实测 51.77 GiB（BF16 原仓），拆分文本主干 50.27 GiB + 视觉编码器 1.50 GiB；默认在线 fp8 仅缩放文本主干。
		DefaultQuant:    "bf16",
		TextWeightsGiB:  50.27,
		VisionAudioGiB:  1.50,
		BaseOverheadGiB: 3.50,
		IsVLM:           true,
	},
	"google/gemma-4-31b-it": {
		// 全仓实测 58.28 GiB，拆分文本主干 56.78 GiB + 视觉编码器 1.50 GiB。
		DefaultQuant:    "bf16",
		TextWeightsGiB:  56.78,
		VisionAudioGiB:  1.50,
		BaseOverheadGiB: 3.60,
		IsVLM:           true,
	},
	"google/gemma-4-e4b-it": {
		// 全模态（图文音）全仓实测 14.92 GiB，拆分文本主干 12.72 GiB + 视觉/音频编码器 2.20 GiB。
		DefaultQuant:    "bf16",
		TextWeightsGiB:  12.72,
		VisionAudioGiB:  2.20,
		BaseOverheadGiB: 3.40,
		IsVLM:           true,
	},
	"deepseek-ai/deepseek-r1-0528-qwen3-8b": {
		// 纯文本稠密 8.2B，BF16 全仓实测 15.26 GiB。
		DefaultQuant:    "bf16",
		TextWeightsGiB:  15.26,
		VisionAudioGiB:  0,
		BaseOverheadGiB: 3.20,
		IsVLM:           false,
	},
	"nvidia/nvidia-nemotron-3-nano-30b-a3b-bf16": {
		// 混合 Mamba2 + MoE 31.6B，BF16 全仓实测 58.84 GiB。
		DefaultQuant:    "bf16",
		TextWeightsGiB:  58.84,
		VisionAudioGiB:  0,
		BaseOverheadGiB: 3.20,
		IsVLM:           false,
	},
	"dphn/dolphin-mistral-24b-venice-edition": {
		// 24B 稠密纯文本，BF16 全仓实测 44.76 GiB；默认在线 fp8 缩放至约 23.07 GiB。
		DefaultQuant:    "bf16",
		TextWeightsGiB:  44.76,
		VisionAudioGiB:  0,
		BaseOverheadGiB: 3.20,
		IsVLM:           false,
	},
	// 2026-12 G4 Blackwell 96GB 原生 NVFP4 旗舰与无审查大模型（10 款，逐仓实测 safetensors 精确体积）
	"nvidia/nvidia-nemotron-3-super-120b-a12b-nvfp4": {
		// NVIDIA 官方 120B-A12B LatentMoE+Mamba2，实测 17 片 74.80 GiB，纯文本自带 MTP。
		DefaultQuant:    "nvfp4",
		TextWeightsGiB:  74.80,
		VisionAudioGiB:  0,
		BaseOverheadGiB: 3.60,
		IsVLM:           false,
	},
	"radixark/qwen4-35b-a3b-nvfp4": {
		// 全仓实测 43.66 GiB，其中约 19.82 GiB 为卸载内存的 FP8 PLE/n-gram 词表，常驻 GPU 约 23.84 GiB。
		DefaultQuant:    "nvfp4",
		TextWeightsGiB:  23.84,
		VisionAudioGiB:  0,
		CPUOffloadedGiB: 19.82,
		BaseOverheadGiB: 3.40,
		IsVLM:           false,
	},
	"satellitedown/qwen4-35b-a3b-nvfp4-abliterated": {
		// 全仓实测 42.91 GiB，实测独立分片 model-fp8-mtp-ple.safetensors 为 19.82 GiB（卸载内存），常驻 GPU 23.09 GiB。
		DefaultQuant:    "nvfp4",
		TextWeightsGiB:  23.09,
		VisionAudioGiB:  0,
		CPUOffloadedGiB: 19.82,
		BaseOverheadGiB: 3.40,
		IsVLM:           false,
	},
	"meta-models/muse-glimmer-1.5-30b-nvfp4": {
		// Meta 官方 QAT NVFP4 全仓实测 16.21 GiB（拆分文本主干 14.71 GiB + 视觉编码器 1.50 GiB）。
		DefaultQuant:    "nvfp4",
		TextWeightsGiB:  14.71,
		VisionAudioGiB:  1.50,
		BaseOverheadGiB: 3.60,
		IsVLM:           true,
	},
	"redhatai/qwen3-coder-next-nvfp4": {
		// RedHatAI 官方 80B 代码巨模 NVFP4 全仓实测 44.30 GiB（纯文本）。
		DefaultQuant:    "nvfp4",
		TextWeightsGiB:  44.30,
		VisionAudioGiB:  0,
		BaseOverheadGiB: 3.60,
		IsVLM:           false,
	},
	"unsloth/qwen3.6-35b-a3b-nvfp4-fast": {
		// Unsloth 91 万下载 Qwen3.6-35B-A3B 多模态 MoE 原生 NVFP4（A6 实测加载 22.10 GiB，拆分文本 20.60 GiB + 视觉 1.50 GiB）。
		DefaultQuant:    "nvfp4",
		TextWeightsGiB:  20.60,
		VisionAudioGiB:  1.50,
		BaseOverheadGiB: 3.50,
		IsVLM:           true,
	},
	"nvidia/qwen3.6-35b-a3b-nvfp4": {
		// NVIDIA ModelOpt 官方 250 万下载 MoE NVFP4，全仓实测 21.82 GiB（文本 20.32 GiB + 视觉 1.50 GiB）。
		DefaultQuant:    "nvfp4",
		TextWeightsGiB:  20.32,
		VisionAudioGiB:  1.50,
		BaseOverheadGiB: 3.50,
		IsVLM:           true,
	},
	"nvidia/nvidia-nemotron-3.5-lightning-30b-a3b-nvfp4": {
		// NVIDIA 官方 1M 混合 Mamba2+MoE NVFP4，全仓实测 20.08 GiB（纯文本自带 MTP）。
		DefaultQuant:    "nvfp4",
		TextWeightsGiB:  20.08,
		VisionAudioGiB:  0,
		BaseOverheadGiB: 3.40,
		IsVLM:           false,
	},
	"aeon-7/qwen3.6-35b-a3b-heretic-nvfp4": {
		// AEON-7 多模态无审查 Heretic NVFP4，全仓实测 21.75 GiB（文本 20.25 GiB + 视觉 1.50 GiB）。
		DefaultQuant:    "nvfp4",
		TextWeightsGiB:  20.25,
		VisionAudioGiB:  1.50,
		BaseOverheadGiB: 3.50,
		IsVLM:           true,
	},
	"sakamakismile/huihui-qwen3.8-27b-abliterated-nvfp4": {
		// Huihui Qwen3.8-27B 精准层去审查多模态 NVFP4，全仓实测 19.15 GiB（文本 17.65 GiB + 视觉 1.50 GiB）。
		DefaultQuant:    "nvfp4",
		TextWeightsGiB:  17.65,
		VisionAudioGiB:  1.50,
		BaseOverheadGiB: 3.50,
		IsVLM:           true,
	},
	"kakrotto/gemma-4-31b-it-uncensored-heretic-fp8": {
		// Gemma 4 31B Heretic 无审查多模态 FP8（compressed-tensors，A6 实测加载 31.92 GiB，文本 30.42 GiB + 视觉 1.50 GiB）。
		DefaultQuant:    "fp8",
		TextWeightsGiB:  30.42,
		VisionAudioGiB:  1.50,
		BaseOverheadGiB: 3.60,
		IsVLM:           true,
	},
	"aeon-7/gemma-4-31b-it-deckard-heretic-uncensored-nvfp4": {
		// Gemma 4 31B DECKARD Heretic 无审查 NVFP4-AWQ，全仓实测 19.05 GiB（文本 17.55 GiB + 视觉 1.50 GiB）。
		DefaultQuant:    "nvfp4",
		TextWeightsGiB:  17.55,
		VisionAudioGiB:  1.50,
		BaseOverheadGiB: 3.60,
		IsVLM:           true,
	},
}

// qwen4VisionWeightsGiB 为四款 Qwen4-35B-A3B 仓库实测的 333 个 BF16 视觉编码器张量体积（893,142,496 字节 ≈ 0.8318 GiB，向上取整 0.84 GiB）。
// qwen4VisionOverheadGiB 为取消 --language-model-only 后 vLLM 视觉编码器预检与图像前向激活工作区缓冲。
const (
	qwen4VisionWeightsGiB  = 0.84
	qwen4VisionOverheadGiB = 1.80
)

// modelVLLMWeightAndOverhead 查询内置 vLLM 模型在指定量化档位下的常驻 GPU 权重与引擎基础开销（GiB）。
// 在线切换量化档位时仅按二进制字节比缩放文本主干，保持多模态视觉/音频编码器权重独立不被误缩放。
func modelVLLMWeightAndOverhead(rec RecipeOut, params map[string]any, quant string) (weightGiB, overheadGiB float64, ok bool) {
	repo := memoryProfileRepo(rec, params)
	prof, found := vllmWeightProfiles[repo]
	if !found {
		return 0, 0, false
	}
	targetQuant := strings.ToLower(strings.TrimSpace(quant))
	if targetQuant == "" {
		targetQuant = prof.DefaultQuant
	}
	if strings.EqualFold(targetQuant, runtimes.Qwen4NativeKVProfile) {
		targetQuant = "bf16"
	}
	baseFactor, _ := resolveQuantBytesFactor(prof.DefaultQuant)
	reqFactor, normalized := resolveQuantBytesFactor(targetQuant)
	textW := prof.TextWeightsGiB
	switch {
	case strings.EqualFold(normalized, prof.DefaultQuant):
		// 与原仓权重精度一致时直接采用实测值，零浮点缩放误差。
	case !isRecognizedQuantValue(normalized):
		// 未识别的自定义量化标签保守取不低于原精度与 BF16 的较大值。
		bf16Factor, _ := resolveQuantBytesFactor("bf16")
		textW = prof.TextWeightsGiB * math.Max(1.0, bf16Factor/baseFactor)
	default:
		textW = prof.TextWeightsGiB * (reqFactor / baseFactor)
	}
	visionW := prof.VisionAudioGiB
	overhead := prof.BaseOverheadGiB
	if visionW == 0 && runtimes.IsVerifiedQwen4VisionRepo(repo) {
		visionMode := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "vision_mode", "")))
		if visionMode == "on" {
			visionW = qwen4VisionWeightsGiB
			overhead += qwen4VisionOverheadGiB
		}
	}
	specMode := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "spec_mode", "")))
	if specMode == "dflash" {
		if _, draftVRAM, _, okDraft := runtimes.LookupVLLMDFlashAssistant(repo, targetQuant); okDraft {
			textW += draftVRAM
		}
	}
	return textW + visionW, overhead, true
}
