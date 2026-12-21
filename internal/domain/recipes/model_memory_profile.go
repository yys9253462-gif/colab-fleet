package recipes

import (
	"math"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// 容量为默认启动器的活跃序列缓存，不含 vLLM 为后续请求预留的空闲页。
type cacheLayout struct {
	fullBytesPerToken    int
	slidingBytesPerToken int
	slidingWindow        int
	fixedBytesPerSeq     int
}

// 默认 F16/BF16 的 K、V 各占两个字节。只数生成 K/V 的层和头，排除共享层和查询头。
func attentionBytes(layers, heads, headDim int) int {
	return layers * heads * headDim * 2 * 2
}

// GatedDeltaNet / Mamba2 的矩阵状态和因果卷积历史按每序列计。
// llama.cpp 使用 FP32，vLLM 的实际状态精度依配置而定，这里按 FP32 预算。
func recurrentCacheBytes(layers, innerDim, groups, stateDim int) int {
	const convHistory = 3 // 已核对的配方卷积核宽均为 4
	return layers * (innerDim*stateDim + convHistory*(innerDim+2*groups*stateDim)) * 4
}

// 只沿用同一个实际启动模型及其运行器的布局，避免从配方标题、近似型号或自定义脚本猜测。
func memoryProfileRepo(rec RecipeOut, params map[string]any) string {
	defaultModel := resolveModelName(rec, mergeRecipeParams(rec, nil))
	activeModel := resolveModelName(rec, mergeRecipeParams(rec, params))
	if !strings.EqualFold(defaultModel, activeModel) {
		return ""
	}
	repo := strings.ToLower(activeModel)
	engine := ResolveAdapter(rec).EngineKind()
	if strings.HasSuffix(repo, "-gguf") {
		if engine == "llama-server" {
			return repo
		}
	} else if engine == "vllm" {
		return repo
	}
	return ""
}

func modelKVCacheGiB(rec RecipeOut, params map[string]any, contextTokens, sequences int) (float64, bool) {
	if contextTokens <= 0 || sequences <= 0 {
		return 0, false
	}
	repo := memoryProfileRepo(rec, params)
	layout, ok := modelCacheLayout(repo)
	if !ok {
		return 0, false
	}
	if strings.EqualFold(repo, runtimes.Qwen4NativeKVModel) && usesQwen4NativeKV(rec, params) {
		// 按瑞典 A5 实测校准（含 QSA 索引块对齐、PagedAttention 块碎片与混合状态页开销），1M 上下文单序列约 7.39 GiB。
		layout.fullBytesPerToken = 7500
	}
	contextSize := float64(contextTokens)
	activeWindow := math.Min(contextSize, float64(layout.slidingWindow))
	if layout.slidingWindow > 0 && strings.HasSuffix(repo, "-gguf") {
		// llama-kv-cache-iswa.cpp 为滑窗预留一次默认微批 512 个位置，再向上对齐 256。
		activeWindow = math.Ceil(math.Min(contextSize, float64(layout.slidingWindow+512))/256) * 256
	}
	size := contextSize*float64(layout.fullBytesPerToken) +
		activeWindow*float64(layout.slidingBytesPerToken) + float64(layout.fixedBytesPerSeq)
	return size * float64(sequences) / (1 << 30), true
}

func usesQwen4NativeKV(rec RecipeOut, params map[string]any) bool {
	return strings.EqualFold(extractStringParam(params, rec.WorkflowJSON, "quantization", rec.DefaultQuant), runtimes.Qwen4NativeKVProfile)
}

func supportsBlackwellNVFP4GPU(gpu string) bool {
	label := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(gpu)), "NVIDIA ")
	if label == "" {
		return false
	}
	if label == "G4-BLACKWELL-96GB" || label == "G4" || strings.Contains(label, "BLACKWELL") {
		return true
	}
	for _, tok := range []string{"B100", "B200", "B300", "GB200", "GB300", "RTX 50", "RTX50", "PRO 6000"} {
		if strings.Contains(label, tok) {
			return true
		}
	}
	return false
}

func supportsQwen4NativeKVGPU(gpu string) bool {
	return supportsBlackwellNVFP4GPU(gpu)
}

// 以下配置来自相应实际发布的 GGUF 元数据或原仓库 config.json 的 text_config。
// GGUF 固定版本见 gguf_weight_sizes.go，其他仓库的配置提交简写在对应分支。
func modelCacheLayout(repo string) (cacheLayout, bool) {
	var p cacheLayout
	switch repo {
	case "unsloth/gpt-oss-120b-gguf":
		p = cacheLayout{fullBytesPerToken: attentionBytes(18, 8, 64), slidingBytesPerToken: attentionBytes(18, 8, 64), slidingWindow: 128}
	case "unsloth/gpt-oss-20b-gguf", "bartowski/huihui-ai_huihui-gpt-oss-20b-bf16-abliterated-gguf":
		p = cacheLayout{fullBytesPerToken: attentionBytes(12, 8, 64), slidingBytesPerToken: attentionBytes(12, 8, 64), slidingWindow: 128}
	case "deepseek-ai/deepseek-r1-0528-qwen3-8b": // 6e8885a6
		p.fullBytesPerToken = attentionBytes(36, 8, 128)
	case "dphn/dolphin-mistral-24b-venice-edition", "mistralai/ministral-3-14b-reasoning-2512-gguf": // b23ff40b
		p.fullBytesPerToken = attentionBytes(40, 8, 128)
	case "thaurock-z/deepseek-r1-distill-llama-70b-abliterated-gguf":
		p.fullBytesPerToken = attentionBytes(80, 8, 128)
	case "openbmb/minicpm5-15b-a2.5b-gguf":
		p.fullBytesPerToken = attentionBytes(28, 2, 128)
	case "unsloth/glm-4.7-flash-gguf", "mradermacher/huihui-glm-4.7-flash-abliterated-gguf":
		// llama.cpp 的 MLA 缓存只存 K（512 维压缩潜变量与 64 维位置键）。
		p.fullBytesPerToken = 47 * (512 + 64) * 2
	case "unsloth/gemma-4-26b-a4b-it-gguf", "llmfan46/gemma-4-26b-a4b-it-ultra-uncensored-heretic-gguf":
		p = cacheLayout{fullBytesPerToken: attentionBytes(5, 2, 512), slidingBytesPerToken: attentionBytes(25, 8, 256), slidingWindow: 1024}
	case "google/gemma-4-e4b-it", "llmfan46/gemma-4-e4b-it-ultra-uncensored-heretic-gguf": // 4ecc2ba6
		// 后 18 层复用前层 KV，只有前 24 层独立分配。
		p = cacheLayout{fullBytesPerToken: attentionBytes(4, 2, 512), slidingBytesPerToken: attentionBytes(20, 2, 256), slidingWindow: 512}
	case "google/gemma-4-31b-it": // 842da379
		p = cacheLayout{fullBytesPerToken: attentionBytes(10, 4, 512), slidingBytesPerToken: attentionBytes(50, 16, 256), slidingWindow: 1024}
	case "unsloth/inkling-2-mini-gguf", "atomicchat/inkling-2-mini-uncensored-gguf":
		// 24 个物理层中 [6,18) 总共运行三遍，每遍保留自己的 KV 与短卷积历史。
		p = cacheLayout{fullBytesPerToken: attentionBytes(8, 8, 128), slidingBytesPerToken: attentionBytes(40, 8, 128), slidingWindow: 1024,
			fixedBytesPerSeq: 48 * 3 * (2*8*128 + 2*2304) * 4}
	case "unsloth/qwen3-coder-next-gguf", "llmfan46/qwen3-coder-next-uncensored-heretic-gguf":
		p = cacheLayout{fullBytesPerToken: attentionBytes(12, 2, 256), fixedBytesPerSeq: recurrentCacheBytes(36, 4096, 16, 128)}
	case "qwen/qwen3.8-27b-fp8", "qwen/qwen3.6-27b", "huihui-ai/huihui-qwen3.8-27b-abliterated-gguf": // c3a462cc、1cda14dd
		p = cacheLayout{fullBytesPerToken: attentionBytes(16, 4, 256), fixedBytesPerSeq: recurrentCacheBytes(48, 6144, 16, 128)}
	case "mradermacher/deepseek-v4-pro-qwen3.5-9b-uncensored-heretic-gguf":
		p = cacheLayout{fullBytesPerToken: attentionBytes(8, 4, 256), fixedBytesPerSeq: recurrentCacheBytes(24, 4096, 16, 128)}
	case "nvidia/nvidia-nemotron-3-nano-30b-a3b-bf16": // bf77c317，6 个注意力层、23 个 Mamba2 层
		p = cacheLayout{fullBytesPerToken: attentionBytes(6, 2, 128), fixedBytesPerSeq: recurrentCacheBytes(23, 4096, 8, 128)}
	case "unsloth/qwen4-35b-a3b-gguf", "atomicchat/qwen4-35b-a3b-uncensored-gguf":
		// llama_memory_hybrid_idx 在每个注意力层为每个位置并排存放原键和池化索引键。
		p = cacheLayout{fullBytesPerToken: attentionBytes(10, 2, 256) + 10*2*128*2, fixedBytesPerSeq: recurrentCacheBytes(30, 4096, 16, 128)}
	case "qwen/qwen4-35b-a3b-fp8", "openuncensored/qwen4-35b-a3b-uncensored": // 96ea0a85、0b86787a
		// 按瑞典 A6 887,808 词元实测极限校准（含 QSA 索引块对齐与 PagedAttention 页碎片，24,576 字节/词元），杜绝 900K 在 G4 误放行。
		p = cacheLayout{fullBytesPerToken: 24576, fixedBytesPerSeq: recurrentCacheBytes(30, 4096, 16, 128) + 10*4*(128*2+3*8)}
	case "meta-models/muse-glimmer-1.5-30b", "unsloth/muse-glimmer-1.5-30b-gguf", "atomicchat/muse-glimmer-1.5-30b-uncensored-gguf":
		// 52 层中 13 层全注意力、39 层滑窗 2048，每层 2 个 KV 头、头维 128。
		p = cacheLayout{fullBytesPerToken: attentionBytes(13, 2, 128), slidingBytesPerToken: attentionBytes(39, 2, 128), slidingWindow: 2048}
	default:
		return cacheLayout{}, false
	}
	return p, true
}

func modelGGUFWeightGiB(rec RecipeOut, params map[string]any, quantTag string) (float64, bool) {
	sizes := ggufWeightBytes[memoryProfileRepo(rec, params)]
	if sizes == nil {
		return 0, false
	}
	tag := strings.ToUpper(strings.TrimSpace(quantTag))
	if tag == "" || tag == "GGUF_Q4" {
		tag = "Q4_K_M"
	}
	size, ok := sizes[tag]
	if !ok {
		// 已核对的档位如果缺失，启动器选择仓库默认主权重；其他输入可能匹配新版或自定义标签。
		switch tag {
		case "BF16", "F16", "IQ1_M", "IQ1_S", "IQ2_XXS", "IQ3_S", "IQ3_XXS", "IQ4_XS", "Q2_K", "Q2_K_XL",
			"Q3_K_M", "Q3_K_S", "Q3_K_XL", "Q4_K_M", "Q4_K_S", "Q4_K_XL", "Q5_K", "Q5_K_M", "Q5_K_S",
			"Q6_K", "Q8_0", "UD-IQ1_M", "UD-IQ1_S", "UD-Q4_K_XL", "UD-Q5_K_M", "UD-Q6_K_XL", "MXFP4", "NVFP4":
			size = sizes["default"]
		default:
			return 0, false
		}
	}
	return float64(size) / (1 << 30), true
}

// modelTotalLayers 返回内置 GGUF 模型已核对的物理层总数，供 llama-server 的 gpu_layers (-ngl) 按层卸载折算使用。
func modelTotalLayers(repo string) int {
	switch strings.ToLower(strings.TrimSpace(repo)) {
	case "unsloth/gpt-oss-120b-gguf":
		return 36
	case "unsloth/gpt-oss-20b-gguf", "bartowski/huihui-ai_huihui-gpt-oss-20b-bf16-abliterated-gguf":
		return 24
	case "mistralai/ministral-3-14b-reasoning-2512-gguf":
		return 40
	case "thaurock-z/deepseek-r1-distill-llama-70b-abliterated-gguf":
		return 80
	case "openbmb/minicpm5-15b-a2.5b-gguf":
		return 28
	case "unsloth/glm-4.7-flash-gguf", "mradermacher/huihui-glm-4.7-flash-abliterated-gguf":
		return 47
	case "unsloth/gemma-4-26b-a4b-it-gguf", "llmfan46/gemma-4-26b-a4b-it-ultra-uncensored-heretic-gguf":
		return 30
	case "llmfan46/gemma-4-e4b-it-ultra-uncensored-heretic-gguf":
		return 42
	case "unsloth/inkling-2-mini-gguf", "atomicchat/inkling-2-mini-uncensored-gguf":
		return 24
	case "unsloth/qwen3-coder-next-gguf", "llmfan46/qwen3-coder-next-uncensored-heretic-gguf":
		return 48
	case "huihui-ai/huihui-qwen3.8-27b-abliterated-gguf":
		return 64
	case "mradermacher/deepseek-v4-pro-qwen3.5-9b-uncensored-heretic-gguf":
		return 32
	case "unsloth/qwen4-35b-a3b-gguf", "atomicchat/qwen4-35b-a3b-uncensored-gguf":
		return 40
	case "unsloth/muse-glimmer-1.5-30b-gguf", "atomicchat/muse-glimmer-1.5-30b-uncensored-gguf":
		return 52
	default:
		return 0
	}
}

// estimateLayersForParamsB 为未知架构 GGUF 模型提供保守的物理层数估算，用于 -ngl 半卸载折算。
func estimateLayersForParamsB(paramsB float64) int {
	switch {
	case paramsB >= 65:
		return 80
	case paramsB >= 25:
		return 48
	case paramsB >= 12:
		return 40
	default:
		return 32
	}
}
