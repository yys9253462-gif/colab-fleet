package recipes

import (
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

func usesQwen4NativeKV(rec RecipeOut, params map[string]any) bool {
	return strings.EqualFold(extractStringParam(params, rec.WorkflowJSON, "quantization", rec.DefaultQuant), runtimes.Qwen4NativeKVProfile)
}

func supportsQwen4NativeKVRecipe(rec RecipeOut, params map[string]any) bool {
	return ResolveAdapter(rec).EngineKind() == "vllm" &&
		strings.EqualFold(resolveModelName(rec, mergeRecipeParams(rec, nil)), runtimes.Qwen4NativeKVModel) &&
		strings.EqualFold(resolveModelName(rec, mergeRecipeParams(rec, params)), runtimes.Qwen4NativeKVModel)
}

func supportsQwen4NativeKVGPU(gpu string) bool {
	label := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(gpu)), "NVIDIA ")
	return label == "G4-BLACKWELL-96GB" || label == "G4" || label == "RTX PRO 6000 BLACKWELL SERVER EDITION"
}

func qwen4NativeKVMemory(rec RecipeOut, tokens, sequences int, extra float64) (weights, cache, runtime float64) {
	// 十个注意力层保留 NVFP4 K/V 块（每 16 个值占 9 字节）及每四个位置一个 FP8 索引键。
	const bytesPerToken = 10*2*2*(256/16*9) + 10*128/4
	// 30 层循环矩阵及卷积历史、索引键环形缓冲和位置向量按每条活跃序列各留一份。
	const bytesPerSequence = 30*(4096*128+3*(4096+2*16*128))*4 + 10*4*(128*2+3*8)
	// 该配方 128K BF16 基线已包含原权重、BF16 缓存和 3.2 GiB 运行缓冲。
	const baselineCache = (131072.0*21120 + bytesPerSequence) / (1 << 30)
	weights = roundTo(rec.EstimatedVRAMGB-baselineCache-3.2, 2)
	if weights <= 0 {
		weights = roundTo(rec.ParamsB*2, 2)
	}
	cache = roundTo((float64(tokens)*bytesPerToken+bytesPerSequence)*float64(sequences)/(1<<30), 2)
	return weights, cache, roundTo(extra+1.2, 2)
}
