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
	if engine == "strata" || engine == "basalt" {
		return repo
	}
	if strings.HasSuffix(repo, "-gguf") {
		if engine == "llama-server" {
			return repo
		}
	} else if engine == "vllm" {
		return repo
	}
	return ""
}

func kvAttnScaleForLlama(rec RecipeOut, params map[string]any, contextTokens int) float64 {
	if ResolveAdapter(rec).EngineKind() != "llama-server" {
		return 1.0
	}
	kvType := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "kv_cache_type", "")))
	switch kvType {
	case "q8_0_q4_0", "q8_0/q4_0":
		return 0.40625 // K=q8_0 (34/64) + V=q4_0 (18/64) 相对 F16 精确压缩比
	case "auto_128k_q4":
		if contextTokens >= 131072 {
			return 0.28125 // >=128K 自动切双 q4_0（18/64）
		}
		return 0.40625
	case "q4_0":
		return 0.28125
	case "q4_1":
		return 0.3125
	case "q8_0":
		return 0.53125
	default:
		return 1.0
	}
}

func kvAttnScaleForVLLM(rec RecipeOut, params map[string]any, repo string) float64 {
	if ResolveAdapter(rec).EngineKind() != "vllm" {
		return 1.0
	}
	// 旧 Qwen4 专属 bf16_nvfp4_kv 已按实测 7500 字节/词元单独口径校准，不重复缩放。
	if strings.EqualFold(repo, runtimes.Qwen4NativeKVModel) && usesQwen4NativeKV(rec, params) {
		return 1.0
	}
	kvDtype := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "kv_cache_dtype", "")))
	switch kvDtype {
	case "fp8":
		return 0.55 // FP8 键值缓存含缩放因子约占 BF16 的 55%
	case "nvfp4":
		return 0.32 // Blackwell 原生 NVFP4 键值缓存含块缩放约占 BF16 的 32%
	default:
		return 1.0
	}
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
	attnScale := kvAttnScaleForLlama(rec, params, contextTokens) * kvAttnScaleForVLLM(rec, params, repo)
	switch ResolveAdapter(rec).EngineKind() {
	case "strata":
		attnScale *= strataKVScale(extractStringParam(params, rec.WorkflowJSON, "kv_cache_type", "q8_0"))
	case "basalt":
		attnScale *= basaltKVScale(extractStringParam(params, rec.WorkflowJSON, "kv_cache_type", "int8"))
	}
	size := (contextSize*float64(layout.fullBytesPerToken)+activeWindow*float64(layout.slidingBytesPerToken))*attnScale +
		float64(layout.fixedBytesPerSeq)
	return size * float64(sequences) / (1 << 30), true
}

func usesQwen4NativeKV(rec RecipeOut, params map[string]any) bool {
	return strings.EqualFold(extractStringParam(params, rec.WorkflowJSON, "quantization", rec.DefaultQuant), runtimes.Qwen4NativeKVProfile)
}

func supportsBlackwellNVFP4GPU(gpu string) bool {
	if supportsBasaltSM120GPU(gpu) {
		return true
	}
	label := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(gpu)), "NVIDIA ")
	if label == "" {
		return false
	}
	if label == "G4-BLACKWELL-96GB" || label == "G4" || strings.Contains(label, "BLACKWELL") {
		return true
	}
	for _, tok := range []string{"B100", "B200", "B300", "GB200", "GB300", "B40", "RTX 50", "RTX50", "PRO 6000"} {
		if strings.Contains(label, tok) {
			return true
		}
	}
	return false
}

// isDataCenterSM100GPU 识别数据中心 SM100/SM103 Blackwell（B100/B200/B300/GB200/GB300/B40），
// 与 Basalt v0.12.0 仅支持消费级/工作站 SM120/SM121（compute_cap >= 12.0）严格区分。
func isDataCenterSM100GPU(label string) bool {
	for _, tok := range []string{"GB300", "GB200", "B300", "B200", "B100", "B40", "SM100", "SM_100", "SM103", "SM_103"} {
		if hasGPUModelToken(label, tok) {
			return true
		}
	}
	return false
}

func hasGPUModelToken(label, tok string) bool {
	idx := 0
	for {
		pos := strings.Index(label[idx:], tok)
		if pos < 0 {
			return false
		}
		start := idx + pos
		end := start + len(tok)
		prevOK := start == 0 || !isASCIIAlphaNum(label[start-1])
		nextOK := end == len(label) || !isASCIIAlphaNum(label[end])
		if prevOK && nextOK {
			return true
		}
		idx = start + 1
	}
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// supportsBasaltSM120GPU 严格判定目标显卡是否属于 Basalt v0.12.0 合法架构 SM120/SM121（compute_cap >= 12.0）：
// 仅放行 G4 / RTX PRO 6000 / RTX 50 系列（5090/5080/5070/5060 等）/ GB10 / DGX Spark / 显式 SM120/SM121；
// 硬拒绝数据中心 SM100/SM103（B100/B200/B300/GB200/GB300/B40）、空串与泛词 "Blackwell"。
func supportsBasaltSM120GPU(gpu string) bool {
	label := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(gpu)), "NVIDIA ")
	if label == "" || isDataCenterSM100GPU(label) {
		return false
	}
	if label == "G4-BLACKWELL-96GB" || label == "G4" || hasGPUModelToken(label, "G4") {
		return true
	}
	for _, tok := range []string{"RTX PRO 6000", "PRO 6000", "SM120", "SM_120", "SM121", "SM_121", "GB10", "DGX SPARK"} {
		if strings.Contains(label, tok) {
			return true
		}
	}
	for _, pfx := range []string{"RTX 50", "RTX50"} {
		if pos := strings.Index(label, pfx); pos >= 0 {
			rest := label[pos+len(pfx):]
			if len(rest) >= 2 && rest[0] >= '0' && rest[0] <= '9' && rest[1] >= '0' && rest[1] <= '9' {
				return true
			}
			if rest == "" || rest[0] == ' ' || rest[0] == '-' {
				return true
			}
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
	case "dphn/dolphin-mistral-24b-venice-edition", "mistralai/ministral-3-14b-reasoning-2512-gguf",
		"mradermacher/huihui-devstral-small-2-24b-instruct-2512-abliterated-gguf": // b23ff40b、1e859532
		p.fullBytesPerToken = attentionBytes(40, 8, 128)
	case "thaurock-z/deepseek-r1-distill-llama-70b-abliterated-gguf":
		p.fullBytesPerToken = attentionBytes(80, 8, 128)
	case "openbmb/minicpm5-15b-a2.5b-gguf", "sc117/minicpm5-15b-a2.5b-abliterated-fit-gguf":
		p.fullBytesPerToken = attentionBytes(28, 2, 128)
	case "atomicchat/lfm2.5-24b-a2b-uncensored-gguf": // b0f357bb：10 层全注意力（8 头×64 维）+ 30 层短卷积（L_cache=3，hidden=2048）
		p = cacheLayout{fullBytesPerToken: attentionBytes(10, 8, 64), fixedBytesPerSeq: 30 * 3 * 2048 * 4}
	case "mradermacher/huihui-qwen3-coder-30b-a3b-instruct-abliterated-i1-gguf": // 1fa96afc：48 层全注意力（4 KV 头×128 维）
		p.fullBytesPerToken = attentionBytes(48, 4, 128)
	case "unsloth/glm-4.7-flash-gguf", "mradermacher/huihui-glm-4.7-flash-abliterated-gguf":
		// llama.cpp 的 MLA 缓存只存 K（512 维压缩潜变量与 64 维位置键）。
		p.fullBytesPerToken = 47 * (512 + 64) * 2
	case "unsloth/gemma-4-26b-a4b-it-gguf", "llmfan46/gemma-4-26b-a4b-it-ultra-uncensored-heretic-gguf":
		p = cacheLayout{fullBytesPerToken: attentionBytes(5, 2, 512), slidingBytesPerToken: attentionBytes(25, 8, 256), slidingWindow: 1024}
	case "google/gemma-4-e4b-it", "llmfan46/gemma-4-e4b-it-ultra-uncensored-heretic-gguf": // 4ecc2ba6
		// 后 18 层复用前层 KV，只有前 24 层独立分配。
		p = cacheLayout{fullBytesPerToken: attentionBytes(4, 2, 512), slidingBytesPerToken: attentionBytes(20, 2, 256), slidingWindow: 512}
	case "google/gemma-4-31b-it",
		"mradermacher/gemma-4-31b-it-ara-heretic-gguf",
		"bartowski/thedrummer_artemis-31b-v1.2-gguf",
		"kakrotto/gemma-4-31b-it-uncensored-heretic-fp8",
		"aeon-7/gemma-4-31b-it-deckard-heretic-uncensored-nvfp4": // 842da379、fc33534a、72c9a54c、b6d9414f
		p = cacheLayout{fullBytesPerToken: attentionBytes(10, 4, 512), slidingBytesPerToken: attentionBytes(50, 16, 256), slidingWindow: 1024}
	case "culturerevolt/gemma-4-12b-heretic-abliterated-gguf": // ca1e60be：48 层（8 全局单头×512 + 40 滑窗 1024 8×256，无共享层）
		p = cacheLayout{fullBytesPerToken: attentionBytes(8, 1, 512), slidingBytesPerToken: attentionBytes(40, 8, 256), slidingWindow: 1024}
	case "unsloth/inkling-2-mini-gguf", "atomicchat/inkling-2-mini-uncensored-gguf":
		// 24 个物理层中 [6,18) 总共运行三遍，每遍保留自己的 KV 与短卷积历史。
		p = cacheLayout{fullBytesPerToken: attentionBytes(8, 8, 128), slidingBytesPerToken: attentionBytes(40, 8, 128), slidingWindow: 1024,
			fixedBytesPerSeq: 48 * 3 * (2*8*128 + 2*2304) * 4}
	case "unsloth/qwen3-coder-next-gguf", "llmfan46/qwen3-coder-next-uncensored-heretic-gguf",
		"redhatai/qwen3-coder-next-nvfp4":
		p = cacheLayout{fullBytesPerToken: attentionBytes(12, 2, 256), fixedBytesPerSeq: recurrentCacheBytes(36, 4096, 16, 128)}
	case "qwen/qwen3.8-27b-fp8", "qwen/qwen3.6-27b", "huihui-ai/huihui-qwen3.8-27b-abliterated-gguf",
		"unsloth/qwen3.8-27b-gguf", "radixark/daisyrose-27b-gguf", "hletrd/qwen3.8-27b-uncensored-gguf",
		"sakamakismile/huihui-qwen3.8-27b-abliterated-nvfp4": // c3a462cc、1cda14dd、4af51b35、2d4e6ad9、6734f6b7、36276309
		p = cacheLayout{fullBytesPerToken: attentionBytes(16, 4, 256), fixedBytesPerSeq: recurrentCacheBytes(48, 6144, 16, 128)}
	case "mradermacher/deepseek-v4-pro-qwen3.5-9b-uncensored-heretic-gguf",
		"mradermacher/ornith-1.5-9b-uncensored-gguf": // a713868a、6fd9d4f9：8 全注意力（4×256）+ 24 线性 GatedDeltaNet
		p = cacheLayout{fullBytesPerToken: attentionBytes(8, 4, 256), fixedBytesPerSeq: recurrentCacheBytes(24, 4096, 16, 128)}
	case "nvidia/nvidia-nemotron-3-super-120b-a12b-nvfp4": // ff433f54：8 个注意力层（2×128）、40 个 Mamba2 层（128头×64维=8192）
		p = cacheLayout{fullBytesPerToken: attentionBytes(8, 2, 128), fixedBytesPerSeq: recurrentCacheBytes(40, 8192, 8, 128)}
	case "nvidia/nvidia-nemotron-3-nano-30b-a3b-bf16",
		"nvidia/nvidia-nemotron-3.5-lightning-30b-a3b-nvfp4",
		"netprojects/nemotron-labs-cascade-3-30b-a3b-gguf",
		"unsloth/nemotron-3-nano-30b-a3b-gguf",
		"synthetic0x/nemotron-labs-cascade-3-30b-a3b-heretic-gguf": // bf77c317、bee75962、93edfed3、9ad8b366、7f8e0574：6 个注意力层、23 个 Mamba2 层
		p = cacheLayout{fullBytesPerToken: attentionBytes(6, 2, 128), fixedBytesPerSeq: recurrentCacheBytes(23, 4096, 8, 128)}
	case "openbmb/minicpm-v-4.7-35b-a3b-gguf",
		"llmfan46/qwen3.6-35b-a3b-uncensored-heretic-gguf",
		"atomicchat/minicpm-v-4.7-35b-a3b-uncensored-gguf",
		"unsloth/qwen3.6-35b-a3b-nvfp4-fast",
		"nvidia/qwen3.6-35b-a3b-nvfp4",
		"aeon-7/qwen3.6-35b-a3b-heretic-nvfp4": // adc779c0、9d913f7d、e9a10697、1355db6a、0cd2beff：qwen3_5_moe_text（10 层全注意力 + 30 层线性 GatedDeltaNet）
		p = cacheLayout{fullBytesPerToken: attentionBytes(10, 2, 256), fixedBytesPerSeq: recurrentCacheBytes(30, 4096, 16, 128)}
	case "unsloth/qwen4-35b-a3b-gguf", "atomicchat/qwen4-35b-a3b-uncensored-gguf",
		"sc117/qwen4-35b-a3b-abliterated-ud-gguf":
		// llama_memory_hybrid_idx 在每个注意力层为每个位置并排存放原键和池化索引键。
		p = cacheLayout{fullBytesPerToken: attentionBytes(10, 2, 256) + 10*2*128*2, fixedBytesPerSeq: recurrentCacheBytes(30, 4096, 16, 128)}
	case "jesdga/qwen4-35b-a3b-basalt", "sc117/qwen4-35b-a3b-abliterated-basalt":
		// Basalt v0.12.0 原生 Qwen4-35B-A3B 混合注意力（10 层全注意力 + 30 层 GatedDeltaNet），128K int8×4 约 6.5 GiB。
		p = cacheLayout{fullBytesPerToken: 24576, fixedBytesPerSeq: recurrentCacheBytes(30, 4096, 16, 128)}
	case "qwen/qwen4-35b-a3b-fp8", "openuncensored/qwen4-35b-a3b-uncensored",
		"radixark/qwen4-35b-a3b-nvfp4", "satellitedown/qwen4-35b-a3b-nvfp4-abliterated": // 96ea0a85、0b86787a、b5e5f103、e0eb70d3
		// 按瑞典 A6 887,808 词元实测极限校准（含 QSA 索引块对齐与 PagedAttention 页碎片，24,576 字节/词元），杜绝 900K 在 G4 误放行。
		p = cacheLayout{fullBytesPerToken: 24576, fixedBytesPerSeq: recurrentCacheBytes(30, 4096, 16, 128) + 10*4*(128*2+3*8)}
	case "meta-models/muse-glimmer-1.5-30b", "meta-models/muse-glimmer-1.5-30b-nvfp4",
		"openuncensored/muse-glimmer-1.5-30b-uncensored", "nokeepai/muse-glimmer-1.5-30b-unbound",
		"jesdga/muse-glimmer-1.5-basalt", "nokeepai/muse-glimmer-1.5-30b-unbound-basalt",
		"pfrdn/muse-glimmer-1.5-30b-nvfp4-uncensored-basalt",
		"meta-models/muse-glimmer-1.5-30b-gguf",
		"unsloth/muse-glimmer-1.5-30b-gguf", "atomicchat/muse-glimmer-1.5-30b-uncensored-gguf":
		// 52 层中 13 层全注意力、39 层滑窗 2048，每层 2 个 KV 头、头维 128。
		p = cacheLayout{fullBytesPerToken: attentionBytes(13, 2, 128), slidingBytesPerToken: attentionBytes(39, 2, 128), slidingWindow: 2048}
	case "ista-daslab/nemochonk-nano-95b-a7b-preview-gsq-rco-gguf",
		"kujirachan/nemochonk-nano-95b-a7b-preview-chips-abliterated-strata":
		// Strata NemoChonk 95B-A7B 稀疏大专家（F16 口径约 48 KB/词元，配合 q8_0 32K 约 0.78 GiB）。
		p = cacheLayout{fullBytesPerToken: 48000}
	case "ista-daslab/qwen3.8-flash-next-gsq-rco-gguf",
		"sc117/qwen3.8-flash-next-gsq-rco-abliterated-gguf":
		// Strata Qwen3.8 Flash Next 125B 混合注意力（F16 口径约 72 KB/词元，配合 int8 32K 约 1.21 GiB）。
		p = cacheLayout{fullBytesPerToken: 72000}
	case "angelslim/hy4.1-flash-gguf",
		"kujirachan/hy4.1-flash-chips-abliterated-gguf":
		// Strata 混元 Hy4.1-Flash 155.5B 稀疏专家（F16 口径约 64 KB/词元，配合 int8 32K 约 1.05 GiB）。
		p = cacheLayout{fullBytesPerToken: 64000}
	case "strata-engine/ling-3.2-air-strata":
		// Strata 百灵 Ling-3.2-Air 104B-A7.4B 稀疏专家（F16 口径约 60 KB/词元，配合 int8 32K 约 0.98 GiB）。
		p = cacheLayout{fullBytesPerToken: 60000}
	case "ista-daslab/deepseek-v4.1-flash-1214-gsq-rco-gguf",
		"atomicchat/deepseek-v4.1-flash-1214-uncensored-gsq-rco-gguf":
		// Strata DeepSeek-V4.1-Flash-1214 763.2B 真实 MLA 压缩 KV（F16 基准 1850 字节/词元，int8 0.55 下 32K≈0.03 GiB、400K≈0.39 GiB、400K×2≈0.78 GiB、1M≈0.99 GiB）。
		p = cacheLayout{fullBytesPerToken: 1850}
	default:
		return cacheLayout{}, false
	}
	return p, true
}

// modelGGUFHostOffloadBytes 返回 llama.cpp 默认驻留系统内存（TENSOR_READ_LAZY / mmap）而不占显存的分片字节数。
// Unsloth 与 SC117 的 Qwen4-35B-A3B UD v3.5 第 2 分片为 20B PLE/n-gram 词表：
// Q2~Q4 档固定 11520258240 B（≈10.73 GiB）、Q5 档固定 15360344256 B（≈14.31 GiB）、Q6~Q8 档固定 21760487616 B（≈20.27 GiB）。
func modelGGUFHostOffloadBytes(repo, upperTag string) uint64 {
	if repo != "unsloth/qwen4-35b-a3b-gguf" && repo != "sc117/qwen4-35b-a3b-abliterated-ud-gguf" {
		return 0
	}
	switch upperTag {
	case "IQ1_M", "IQ1_S", "UD-IQ1_M", "UD-IQ1_S", "IQ2_XXS", "Q2_K", "Q2_K_XL", "UD-Q2_K_XL",
		"IQ3_XXS", "IQ3_S", "Q3_K_XL", "UD-Q3_K_XL", "IQ4_XS", "UD-IQ4_XS", "IQ4_NL", "UD-IQ4_NL",
		"Q4_K_S", "UD-Q4_K_S", "Q4_K_M", "UD-Q4_K_M", "Q4_K_XL", "UD-Q4_K_XL":
		return 11520258240 // 10.7291 GiB（00002-of-00002 PLE 词表）
	case "Q5_K", "Q5_K_M", "UD-Q5_K_M", "Q5_K_S", "Q5_K_XL", "UD-Q5_K_XL":
		return 15360344256 // 14.3054 GiB（00002-of-00002 PLE 词表）
	case "Q6_K", "UD-Q6_K", "Q6_K_XL", "UD-Q6_K_XL", "Q8_K_XL", "UD-Q8_K_XL", "Q8_0":
		return 21760487616 // 20.2660 GiB（00002-of-00002 PLE 词表）
	default:
		return 0
	}
}

// modelGGUFHostOffloadMiB 返回已知默认驻留系统内存而不占显存的分片体积（MiB，向下取整），
// 透传给远端 gguf_vram_guard.sh 在评估 --n-cpu-moe auto、投机草稿、双槽与视觉投影显存余量时扣除。
func modelGGUFHostOffloadMiB(rec RecipeOut, params map[string]any, quantTag string) int {
	repo, tag, diskBytes, ok := resolveGGUFWeightBytes(rec, params, quantTag)
	if !ok {
		return 0
	}
	offload := modelGGUFHostOffloadBytes(repo, tag)
	if offload == 0 || offload >= diskBytes {
		return 0
	}
	return int(offload >> 20)
}

func resolveGGUFWeightBytes(rec RecipeOut, params map[string]any, quantTag string) (repo, upperTag string, diskBytes uint64, ok bool) {
	repo = memoryProfileRepo(rec, params)
	sizes := ggufWeightBytes[repo]
	if sizes == nil {
		return "", "", 0, false
	}
	tag := strings.ToUpper(strings.TrimSpace(quantTag))
	if tag == "" || tag == "GGUF_Q4" {
		tag = "Q4_K_M"
	}
	size, found := sizes[tag]
	if !found {
		// 已核对的档位如果缺失，启动器选择仓库默认主权重；其他输入可能匹配新版或自定义标签。
		switch tag {
		case "BF16", "F16", "IQ1_M", "IQ1_S", "IQ2_XXS", "IQ3_S", "IQ3_XXS", "IQ4_XS", "IQ4_NL", "LAYERFIT-IQ4_NL",
			"INT4-Q4_K", "Q4_K", "Q2_K", "Q2_K_XL", "Q3_K_M", "Q3_K_S", "Q3_K_XL",
			"Q4_K_M", "Q4_K_S", "Q4_K_XL", "Q5_K", "Q5_K_M", "Q5_K_S", "Q5_K_XL", "Q6_K", "Q6_K_XL", "Q8_0", "Q8_K_XL",
			"UD-IQ1_M", "UD-IQ1_S", "UD-Q2_K_XL", "UD-Q3_K_XL", "UD-IQ4_XS", "UD-IQ4_NL",
			"UD-Q4_K_M", "UD-Q4_K_S", "UD-Q4_K_XL", "UD-Q5_K_M", "UD-Q5_K_XL", "UD-Q6_K", "UD-Q6_K_XL", "UD-Q8_K_XL",
			"MXFP4", "NVFP4":
			size = sizes["default"]
		default:
			return "", "", 0, false
		}
	}
	return repo, tag, size, true
}

func modelGGUFDiskWeightGiB(rec RecipeOut, params map[string]any, quantTag string) (float64, bool) {
	_, _, size, ok := resolveGGUFWeightBytes(rec, params, quantTag)
	if !ok {
		return 0, false
	}
	return float64(size) / (1 << 30), true
}

func modelGGUFWeightGiB(rec RecipeOut, params map[string]any, quantTag string) (float64, bool) {
	repo, tag, size, ok := resolveGGUFWeightBytes(rec, params, quantTag)
	if !ok {
		return 0, false
	}
	offload := modelGGUFHostOffloadBytes(repo, tag)
	if offload > 0 && size > offload {
		size -= offload
	}
	return float64(size) / (1 << 30), true
}

func isCompact4BitGGUFTag(quantTag string) bool {
	low := strings.ToLower(strings.TrimSpace(quantTag))
	return low == "" || low == "gguf_q4" || strings.Contains(low, "q4") || strings.Contains(low, "iq4") || strings.Contains(low, "int4") || strings.Contains(low, "q3") || strings.Contains(low, "iq3") || strings.Contains(low, "q2") || strings.Contains(low, "iq2")
}

// modelGGUFAuxMemory 返回启用视觉投影（mmproj）或投机解码草稿头（DFlash/MTP）时额外的显存与磁盘占用（GiB）。
func modelGGUFAuxMemory(rec RecipeOut, params map[string]any, quantTag string) (vramGiB, diskGiB float64) {
	repo := memoryProfileRepo(rec, params)
	if repo == "" {
		return 0, 0
	}
	mmproj := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "mmproj", "")))
	if mmproj == "on" || mmproj == "auto" {
		switch repo {
		case "meta-models/muse-glimmer-1.5-30b-gguf", "unsloth/muse-glimmer-1.5-30b-gguf":
			diskGiB += 1.55
			vramGiB += 1.95 // 1.55 GiB INT4/Q4 mmproj + 0.40 GiB 视觉编码临时缓冲
		case "atomicchat/muse-glimmer-1.5-30b-uncensored-gguf":
			diskGiB += 3.58
			vramGiB += 3.98 // 3.58 GiB F16 mmproj + 0.40 GiB 视觉编码临时缓冲
		case "openbmb/minicpm-v-4.7-35b-a3b-gguf":
			diskGiB += 0.85
			vramGiB += 1.25 // 0.85 GiB mmproj-f16-4x + 0.40 GiB 视觉编码缓冲
		case "hletrd/qwen3.8-27b-uncensored-gguf":
			diskGiB += 0.59
			vramGiB += 0.95
		case "unsloth/qwen3.8-27b-gguf", "radixark/daisyrose-27b-gguf":
			diskGiB += 0.87
			vramGiB += 1.25
		case "unsloth/gemma-4-26b-a4b-it-gguf", "llmfan46/gemma-4-26b-a4b-it-ultra-uncensored-heretic-gguf":
			diskGiB += 1.11
			vramGiB += 1.50
		case "atomicchat/inkling-2-mini-uncensored-gguf":
			diskGiB += 0.60
			vramGiB += 0.95 // 0.60 GiB mmproj-F16 + 0.35 GiB 视觉编码缓冲
		case "llmfan46/qwen3.6-35b-a3b-uncensored-heretic-gguf":
			diskGiB += 0.84
			vramGiB += 1.24 // 0.84 GiB mmproj-BF16 + 0.40 GiB 视觉编码缓冲
		case "atomicchat/minicpm-v-4.7-35b-a3b-uncensored-gguf":
			diskGiB += 1.04
			vramGiB += 1.44 // 1.04 GiB mmproj-BF16 + 0.40 GiB 视觉编码缓冲
		case "mradermacher/gemma-4-31b-it-ara-heretic-gguf":
			diskGiB += 0.75
			vramGiB += 1.10 // 0.75 GiB mmproj-Q8_0 + 0.35 GiB 视觉编码缓冲
		case "bartowski/thedrummer_artemis-31b-v1.2-gguf":
			diskGiB += 1.12
			vramGiB += 1.52 // 1.12 GiB mmproj-bf16 + 0.40 GiB 视觉编码缓冲
		case "mradermacher/huihui-devstral-small-2-24b-instruct-2512-abliterated-gguf":
			diskGiB += 0.45
			vramGiB += 0.80 // 0.45 GiB mmproj-Q8_0 + 0.35 GiB 视觉编码缓冲
		case "culturerevolt/gemma-4-12b-heretic-abliterated-gguf":
			diskGiB += 0.16
			vramGiB += 0.46 // 0.16 GiB mmproj-f16 + 0.30 GiB 视觉编码缓冲
		case "mradermacher/ornith-1.5-9b-uncensored-gguf":
			diskGiB += 0.58
			vramGiB += 0.93 // 0.58 GiB mmproj-Q8_0 + 0.35 GiB 视觉编码缓冲
		}
	}
	if uncLoRA := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "uncensored_lora", ""))); uncLoRA == "on" {
		if spec, ok := runtimes.LookupUncensoredLoRA(repo); ok {
			vramGiB += spec.VRAMDeltaGB
			diskGiB += spec.DiskDeltaGB
		}
	}
	specMode := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "spec_mode", "")))
	if specMode == "" {
		legacy := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "spec_dflash", "")))
		if legacy == "off" || legacy == "none" {
			specMode = "off"
		} else if legacy == "on" {
			specMode = "dflash"
		}
	}
	if specMode == "off" {
		return vramGiB, diskGiB
	}
	switch repo {
	case "meta-models/muse-glimmer-1.5-30b-gguf":
		if specMode == "" || specMode == "auto" || specMode == "dflash" {
			diskGiB += 1.75
			vramGiB += 1.75
		}
	case "unsloth/muse-glimmer-1.5-30b-gguf":
		if (specMode == "dflash" || specMode == "auto") && isCompact4BitGGUFTag(quantTag) {
			diskGiB += 1.75
			vramGiB += 1.75
		}
	case "atomicchat/muse-glimmer-1.5-30b-uncensored-gguf":
		if (specMode == "dflash" || specMode == "auto") && isCompact4BitGGUFTag(quantTag) {
			diskGiB += 1.47
			vramGiB += 1.47
		}
	case "unsloth/qwen3.8-27b-gguf":
		if specMode == "mtp" {
			diskGiB += 1.28
			vramGiB += 1.28
		}
	}
	return vramGiB, diskGiB
}

// modelTotalLayers 返回内置 GGUF 模型已核对的物理层总数，供 llama-server 的 gpu_layers (-ngl) 按层卸载折算使用。
func modelTotalLayers(repo string) int {
	switch strings.ToLower(strings.TrimSpace(repo)) {
	case "unsloth/gpt-oss-120b-gguf":
		return 36
	case "unsloth/gpt-oss-20b-gguf", "bartowski/huihui-ai_huihui-gpt-oss-20b-bf16-abliterated-gguf":
		return 24
	case "mistralai/ministral-3-14b-reasoning-2512-gguf",
		"mradermacher/huihui-devstral-small-2-24b-instruct-2512-abliterated-gguf",
		"atomicchat/lfm2.5-24b-a2b-uncensored-gguf":
		return 40
	case "thaurock-z/deepseek-r1-distill-llama-70b-abliterated-gguf":
		return 80
	case "openbmb/minicpm5-15b-a2.5b-gguf",
		"sc117/minicpm5-15b-a2.5b-abliterated-fit-gguf":
		return 28
	case "unsloth/glm-4.7-flash-gguf", "mradermacher/huihui-glm-4.7-flash-abliterated-gguf":
		return 47
	case "unsloth/gemma-4-26b-a4b-it-gguf", "llmfan46/gemma-4-26b-a4b-it-ultra-uncensored-heretic-gguf":
		return 30
	case "llmfan46/gemma-4-e4b-it-ultra-uncensored-heretic-gguf":
		return 42
	case "unsloth/inkling-2-mini-gguf", "atomicchat/inkling-2-mini-uncensored-gguf":
		return 24
	case "unsloth/qwen3-coder-next-gguf", "llmfan46/qwen3-coder-next-uncensored-heretic-gguf",
		"mradermacher/huihui-qwen3-coder-30b-a3b-instruct-abliterated-i1-gguf",
		"culturerevolt/gemma-4-12b-heretic-abliterated-gguf":
		return 48
	case "mradermacher/gemma-4-31b-it-ara-heretic-gguf",
		"bartowski/thedrummer_artemis-31b-v1.2-gguf":
		return 60
	case "huihui-ai/huihui-qwen3.8-27b-abliterated-gguf", "unsloth/qwen3.8-27b-gguf",
		"radixark/daisyrose-27b-gguf", "hletrd/qwen3.8-27b-uncensored-gguf":
		return 64
	case "mradermacher/deepseek-v4-pro-qwen3.5-9b-uncensored-heretic-gguf",
		"mradermacher/ornith-1.5-9b-uncensored-gguf":
		return 32
	case "unsloth/qwen4-35b-a3b-gguf", "atomicchat/qwen4-35b-a3b-uncensored-gguf",
		"sc117/qwen4-35b-a3b-abliterated-ud-gguf",
		"openbmb/minicpm-v-4.7-35b-a3b-gguf",
		"llmfan46/qwen3.6-35b-a3b-uncensored-heretic-gguf",
		"atomicchat/minicpm-v-4.7-35b-a3b-uncensored-gguf":
		return 40
	case "meta-models/muse-glimmer-1.5-30b-gguf", "unsloth/muse-glimmer-1.5-30b-gguf",
		"atomicchat/muse-glimmer-1.5-30b-uncensored-gguf",
		"netprojects/nemotron-labs-cascade-3-30b-a3b-gguf",
		"unsloth/nemotron-3-nano-30b-a3b-gguf",
		"synthetic0x/nemotron-labs-cascade-3-30b-a3b-heretic-gguf":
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
