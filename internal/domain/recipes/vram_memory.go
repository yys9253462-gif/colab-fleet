package recipes

import (
	"context"
	"math"
	"strconv"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// 配方基线包含运行缓冲。矩阵允许显式调整其中 2 GiB 的预留，与部署比较时用默认值。
const defaultExtraVRAMGB = 2.0
const defaultRuntimeVRAMGB = defaultExtraVRAMGB + 1.2

// multimodalRuntimeProfile 描述多模态模型（图像/视频/音频）在远端运行时的双态切换与动态激活特征：
// 1）ResidentThresholdGB > 0 时，目标卡物理显存达阈值后自动切换整卡直驻（或启用大卡扩写组件）；
// 2）PoolFraction > 0 时（如 Drama-3 SGLang-Omni），按目标卡物理显存比例动态预占显存池；
// 3）DefaultPixels / DefaultFrames / ResDeltaPerMP / FrameDeltaPer48 用于衡量热调高分辨率或超长帧时的激活峰值增量。
type multimodalRuntimeProfile struct {
	ResidentThresholdGB float64
	ResidentVRAMGB      float64
	PoolFraction        float64
	PoolFloorGB         float64
	FixedWeightsGB      float64
	DefaultPixels       float64
	DefaultFrames       int
	ResDeltaPerMP       float64
	FrameDeltaPer48     float64
	DefaultMaxNumSeqs   int
	PerSeqDeltaGB       float64
}

// multimodalRuntimeProfiles 覆盖全部大卡直驻切换、比例预占池与动态分辨率/帧数多模态模型（按 recipe.ID 与小写仓库双键检索）。
var multimodalRuntimeProfiles = map[string]multimodalRuntimeProfile{
	// 图像模型（25 款：覆盖全部存量升级与 5 款 2026 T1 L4 生图旗舰）
	"model-minimax-h3-image": {
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 2.0,
	},
	"model-flux3-image-klein": {
		ResidentThresholdGB: 34.0, ResidentVRAMGB: 19.5,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.5,
	},
	"model-flux3-image-klein-bf16": {
		ResidentThresholdGB: 34.0, ResidentVRAMGB: 24.0,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.5,
	},
	"model-ming-image-02-design": {
		ResidentThresholdGB: 36.0, ResidentVRAMGB: 24.0,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.8,
	},
	"model-qwen-image-2512-l4-gguf": {
		ResidentThresholdGB: 44.0, ResidentVRAMGB: 28.0,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.8,
	},
	"model-flux2-dev": {
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 2.6,
	},
	"model-flux2-dev-4bit": {
		ResidentThresholdGB: 42.0, ResidentVRAMGB: 38.0,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.8,
	},
	"model-krea2-raw": {
		ResidentThresholdGB: 34.0, ResidentVRAMGB: 20.5,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 2.0,
	},
	"model-krea2-turbo": {
		ResidentThresholdGB: 34.0, ResidentVRAMGB: 20.5,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.8,
	},
	"model-ideogram-46-dev": {
		ResidentThresholdGB: 36.0, ResidentVRAMGB: 21.5,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 2.0,
	},
	"model-ernie-image": {
		ResidentThresholdGB: 53.2, ResidentVRAMGB: 36.0,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.8,
	},
	"model-ernie-image-turbo": {
		ResidentThresholdGB: 42.0, ResidentVRAMGB: 28.5,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.8,
	},
	"model-qwen-image-2512": {
		ResidentThresholdGB: 92.0, ResidentVRAMGB: 62.0,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 2.5,
	},
	"model-qwen-image-21-turbo": {
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.8,
	},
	"model-qwen-image-21": {
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 2.0,
	},
	"model-flux2-klein-4b": {
		ResidentThresholdGB: 29.8, ResidentVRAMGB: 19.0,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.5,
	},
	"model-flux2-klein-9b-kv": {
		ResidentThresholdGB: 29.0, ResidentVRAMGB: 20.5,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.5,
	},
	"model-z-image-turbo": {
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.6,
	},
	"model-z-image-base": {
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.8,
	},
	"model-glm-image": {
		ResidentThresholdGB: 59.3, ResidentVRAMGB: 40.0,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 2.0,
	},
	"model-longcat-image": {
		ResidentThresholdGB: 49.7, ResidentVRAMGB: 34.0,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.8,
	},
	"model-chroma1-hd": {
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.8,
	},
	"model-p-image-oss": {
		ResidentThresholdGB: 36.0, ResidentVRAMGB: 22.0,
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.6,
	},
	"model-moss-image-kromoss": {
		DefaultPixels: 1024 * 1024, ResDeltaPerMP: 1.6,
	},
	"model-sdxl-turbo": {
		DefaultPixels: 512 * 512, ResDeltaPerMP: 1.5,
	},
	// 视频模型（11 款：4 款大卡专属 + 7 款 L4 极速路线，含全部 3 款 2026 T1 L4 新增视频旗舰）
	"model-minimax-h3": {
		DefaultPixels: 960 * 544, DefaultFrames: 124, ResDeltaPerMP: 5.0, FrameDeltaPer48: 5.5,
	},
	"model-ltx25-diffusers": {
		DefaultPixels: 768 * 512, DefaultFrames: 49, ResDeltaPerMP: 4.0, FrameDeltaPer48: 4.5,
	},
	"model-wan22-t2v-a14b": {
		DefaultPixels: 832 * 480, DefaultFrames: 49, ResDeltaPerMP: 4.0, FrameDeltaPer48: 4.5,
	},
	"model-helios-distilled": {
		DefaultPixels: 640 * 384, DefaultFrames: 49, ResDeltaPerMP: 4.0, FrameDeltaPer48: 4.0,
	},
	"model-wan22-ti2v-5b": {
		DefaultPixels: 832 * 480, DefaultFrames: 49, ResDeltaPerMP: 3.0, FrameDeltaPer48: 3.5,
	},
	"model-kandinsky5-t2v-lite": {
		DefaultPixels: 768 * 512, DefaultFrames: 49, ResDeltaPerMP: 3.0, FrameDeltaPer48: 3.5,
	},
	"model-ltx-video-2b": {
		DefaultPixels: 768 * 512, DefaultFrames: 49, ResDeltaPerMP: 2.5, FrameDeltaPer48: 3.0,
	},
	"model-wan21-t2v-13b": {
		DefaultPixels: 832 * 480, DefaultFrames: 49, ResDeltaPerMP: 2.5, FrameDeltaPer48: 3.0,
	},
	"model-wan22-t2v-a14b-l4-4step": {
		DefaultPixels: 832 * 480, DefaultFrames: 49, ResDeltaPerMP: 3.5, FrameDeltaPer48: 3.5,
	},
	"model-hunyuan-video-15-l4": {
		DefaultPixels: 848 * 480, DefaultFrames: 49, ResDeltaPerMP: 3.5, FrameDeltaPer48: 3.5,
	},
	"model-ltx-video-13b-distilled": {
		DefaultPixels: 768 * 512, DefaultFrames: 49, ResDeltaPerMP: 3.0, FrameDeltaPer48: 3.0,
	},
	// 音频与音乐特殊及 L4 并发模型（覆盖全部新增 3 款语音配方及升级后的 SGLang Omni / Diffusers 音频档）
	"model-minimax-music3": {
		ResidentThresholdGB: 38.0, ResidentVRAMGB: 28.0,
	},
	"model-minimax-music3-l4": {
		ResidentThresholdGB: 38.0, ResidentVRAMGB: 26.0,
	},
	"model-acestep-1.5-xl-turbo": {
		// 已升级官方 Diffusers BF16 全家桶（10.34 GiB），L4 即全直驻 15.0 GiB，大卡无需额外卸载翻倍
		ResidentThresholdGB: 0, ResidentVRAMGB: 15.0,
	},
	"model-fish-s2-pro": {
		ResidentThresholdGB: 36.0, ResidentVRAMGB: 22.0,
		DefaultMaxNumSeqs: 2, PerSeqDeltaGB: 0.35,
	},
	"model-zonos3-mini": {
		ResidentThresholdGB: 36.0, ResidentVRAMGB: 18.0,
		DefaultMaxNumSeqs: 6, PerSeqDeltaGB: 0.25,
	},
	"model-ming-30-tts": {
		ResidentThresholdGB: 36.0, ResidentVRAMGB: 19.5,
		DefaultMaxNumSeqs: 6, PerSeqDeltaGB: 0.25,
	},
	"model-voxcpm2-l4": {
		DefaultMaxNumSeqs: 8, PerSeqDeltaGB: 0.25,
	},
	"model-qwen3-tts-l4": {
		DefaultMaxNumSeqs: 8, PerSeqDeltaGB: 0.20,
	},
	"model-cosyvoice3-l4": {
		DefaultMaxNumSeqs: 8, PerSeqDeltaGB: 0.18,
	},
	"model-dots-tts-mf": {
		DefaultMaxNumSeqs: 8, PerSeqDeltaGB: 0.22,
	},
	"model-qwen3-tts-06b-l4": {
		DefaultMaxNumSeqs: 12, PerSeqDeltaGB: 0.12,
	},
	"model-fun-asr-nano-2512": {
		DefaultMaxNumSeqs: 8, PerSeqDeltaGB: 0.10,
	},
	"model-faster-whisper-large-v3-turbo": {
		DefaultMaxNumSeqs: 8, PerSeqDeltaGB: 0.08,
	},
	"model-drama-3-int4": {
		PoolFraction: Drama3PoolFraction, PoolFloorGB: 64.0, FixedWeightsGB: 22.40,
	},
}

var multimodalRepoToID = map[string]string{
	"minimaxai/minimax-h3-image":                            "model-minimax-h3-image",
	"black-forest-labs/flux-3-image-klein-comfy":            "model-flux3-image-klein",
	"black-forest-labs/flux-3-image-klein":                  "model-flux3-image-klein-bf16",
	"comfy-org/ming-image":                                  "model-ming-image-02-design",
	"unsloth/qwen-image-2512-gguf":                          "model-qwen-image-2512-l4-gguf",
	"unsloth/z-image-turbo-fp8":                             "model-z-image-turbo",
	"comfy-org/qwen-image-2.1":                              "model-qwen-image-21-turbo",
	"comfy-org/krea-2":                                      "model-krea2-raw",
	"ideogram-ai/ideogram-4.6-dev-comfy":                    "model-ideogram-46-dev",
	"comfy-org/z-image-turbo":                               "model-z-image-turbo",
	"comfy-org/z-image":                                     "model-z-image-base",
	"comfy-org/chroma1-hd":                                  "model-chroma1-hd",
	"baidu/ernie-image-turbo":                               "model-ernie-image-turbo",
	"black-forest-labs/flux.2-klein-9b-kv-fp8":              "model-flux2-klein-9b-kv",
	"prunaai/p-image-oss-comfy":                             "model-p-image-oss",
	"comfy-org/moss-image":                                  "model-moss-image-kromoss",
	"black-forest-labs/flux.2-dev":                          "model-flux2-dev",
	"diffusers/flux.2-dev-bnb-4bit":                         "model-flux2-dev-4bit",
	"krea/krea-2-raw":                                       "model-krea2-raw",
	"ideogram-ai/ideogram-4.6-dev":                          "model-ideogram-46-dev",
	"baidu/ernie-image":                                     "model-ernie-image",
	"qwen/qwen-image-2512":                                  "model-qwen-image-2512",
	"qwen/qwen-image-2.1-turbo":                             "model-qwen-image-21-turbo",
	"qwen/qwen-image-2.1":                                   "model-qwen-image-21",
	"black-forest-labs/flux.2-klein-4b":                     "model-flux2-klein-4b",
	"tongyi-mai/z-image-turbo":                              "model-z-image-turbo",
	"tongyi-mai/z-image":                                    "model-z-image-base",
	"zai-org/glm-image":                                     "model-glm-image",
	"meituan-longcat/longcat-image":                         "model-longcat-image",
	"lodestones/chroma1-hd":                                 "model-chroma1-hd",
	"stabilityai/sdxl-turbo":                                "model-sdxl-turbo",
	"minimaxai/minimax-h3":                                  "model-minimax-h3",
	"unsloth/ltx-2.5-fp8":                                   "model-ltx25-diffusers",
	"wan-ai/wan2.2-t2v-a14b-diffusers":                      "model-wan22-t2v-a14b",
	"bestwishysh/helios-distilled":                          "model-helios-distilled",
	"wan-ai/wan2.2-ti2v-5b-diffusers":                       "model-wan22-ti2v-5b",
	"comfy-org/wan-2.2":                                     "model-wan22-ti2v-5b",
	"comfy-org/hunyuan-video-1.5":                           "model-hunyuan-video-15-l4",
	"kandinskylab/kandinsky-5.0-t2v-lite-sft-5s-diffusers":  "model-kandinsky5-t2v-lite",
	"kandinskylab/kandinsky-5.0-t2v-lite-distilled16steps-5s": "model-kandinsky5-t2v-lite",
	"lightricks/ltx-video":                                  "model-ltx-video-2b",
	"wan-ai/wan2.1-t2v-1.3b-diffusers":                      "model-wan21-t2v-13b",
	"comfy-org/wan-2.1":                                     "model-wan21-t2v-13b",
	"minimaxai/minimax-music-3":                             "model-minimax-music3",
	"minimaxai/minimax-music3":                              "model-minimax-music3",
	"ace-music/acestep-v15-xl-turbo":                        "model-acestep-1.5-xl-turbo",
	"ace-music/acestep-v15-xl-turbo-diffusers":              "model-acestep-1.5-xl-turbo",
	"fishaudio/s2-pro":                                      "model-fish-s2-pro",
	"zyphra/zonos3-mini":                                    "model-zonos3-mini",
	"inclusionai/ming-3.0-tts-0.5b":                         "model-ming-30-tts",
	"funaudiollm/fun-asr-nano-2512-hf":                      "model-fun-asr-nano-2512",
	"dots-studio/dots.tts-mf":                               "model-dots-tts-mf",
	"qwen/qwen3-tts-12hz-0.6b-base":                         "model-qwen3-tts-06b-l4",
	"mobiuslabsgmbh/faster-whisper-large-v3-turbo":          "model-faster-whisper-large-v3-turbo",
	"fishaudio/drama-3-int4":                                "model-drama-3-int4",
}

func lookupMultimodalProfile(rec RecipeOut, params map[string]any) (multimodalRuntimeProfile, bool) {
	if isDrama3SM80Only(rec, params) {
		return multimodalRuntimeProfiles["model-drama-3-int4"], true
	}
	if prof, ok := multimodalRuntimeProfiles[strings.TrimSpace(rec.ID)]; ok {
		return prof, true
	}
	modelLow := strings.ToLower(strings.TrimSpace(resolveModelName(rec, params)))
	if id, ok := multimodalRepoToID[modelLow]; ok {
		if prof, exists := multimodalRuntimeProfiles[id]; exists {
			return prof, true
		}
	}
	return multimodalRuntimeProfile{}, false
}

// parseResolutionPixels 解析 "1024x1024" / "960×544" 形式分辨率并返回像素总数（解析失败返回 0）。
func parseResolutionPixels(raw string) float64 {
	clean := strings.ToLower(strings.TrimSpace(raw))
	clean = strings.ReplaceAll(clean, "×", "x")
	parts := strings.SplitN(clean, "x", 2)
	if len(parts) != 2 {
		return 0
	}
	w, errW := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, errH := strconv.Atoi(strings.TrimSpace(parts[1]))
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0
	}
	return float64(w) * float64(h)
}

// ggufFixedOverheadGiB 返回经瑞典实测三点验证的 llama-server 分档固定运行时开销（GiB）：
// 彻底废除基于 YAML 基线反推并永久固化 4~6 GiB 虚胖余量的旧逻辑。
func ggufFixedOverheadGiB(paramsB float64) float64 {
	switch {
	case paramsB <= 20.0:
		return 1.2
	case paramsB <= 60.0:
		return 1.5
	default:
		return 1.8
	}
}

// fallbackKVRatePer1K 返回未知架构/通用估算收敛后的每千词元 KV 缓存增长率（GiB / 1K tokens）：
// 采用亚线性平方根形态替代旧的线性 0.08 + 0.012*P，兼容现代 GQA/MoE/SWA 架构，不再虚高 40~73 倍。
func fallbackKVRatePer1K(paramsB float64) float64 {
	return 0.04 + 0.036*math.Sqrt(maxFloat(1.0, paramsB))
}

// 内置引擎只读取自己的启动参数。矩阵和门禁使用与启动器相同的字段优先级。
func memoryParamKeys(rec RecipeOut) (contextKey, quantKey string) {
	contextKey, quantKey = "max_model_len", "quantization"
	switch ResolveAdapter(rec).EngineKind() {
	case "llama-server":
		return "ctx_size", "quant_tag"
	case string(catalog.EngineDiffusersImage), string(catalog.EngineDiffusersVideo):
		return "max_model_len", "quant_tag"
	case string(catalog.EngineTTSServer), string(catalog.EngineAudioServer):
		if hasParamOrWorkflowKey(rec, "quant_tag") {
			return "max_num_seqs", "quant_tag"
		}
		return "max_num_seqs", "quantization"
	case string(catalog.EngineStrata):
		return "ctx_size", "strata_variant"
	case string(catalog.EngineBasalt):
		return "ctx_size", "basalt_variant"
	case "custom":
		if _, _, managed := resolveManagedASREngine(rec); managed {
			if hasParamOrWorkflowKey(rec, "compute_type") {
				return "max_num_seqs", "compute_type"
			}
			if hasParamOrWorkflowKey(rec, "quant_tag") {
				return "max_num_seqs", "quant_tag"
			}
			return "max_num_seqs", "quantization"
		}
		cmd := toString(rec.WorkflowJSON["start_command"])
		for _, key := range []string{"max_model_len", "ctx_size", "context_length"} {
			if strings.Contains(cmd, "{"+key+"}") {
				contextKey = key
				break
			}
		}
		if strings.Contains(cmd, "{quant_tag}") && !strings.Contains(cmd, "{quantization}") {
			quantKey = "quant_tag"
		}
	}
	return contextKey, quantKey
}

func hasParamOrWorkflowKey(rec RecipeOut, key string) bool {
	if rec.WorkflowJSON != nil {
		if _, ok := rec.WorkflowJSON[key]; ok {
			return true
		}
	}
	for _, p := range rec.ExtractedParams {
		if strings.EqualFold(strings.TrimSpace(toString(p["key"])), key) {
			return true
		}
	}
	return false
}

func recipeMemoryDefaults(rec RecipeOut) (int, string) {
	defaults := mergeRecipeParams(rec, nil)
	contextKey, quantKey := memoryParamKeys(rec)
	ctxFallback := 16384
	if contextKey == "max_num_seqs" {
		ctxFallback = 0
	}
	ctx := extractIntParam(defaults, rec.WorkflowJSON, contextKey, ctxFallback)
	quantDefault := rec.DefaultQuant
	if quantKey == "quant_tag" && ResolveAdapter(rec).EngineKind() == string(catalog.EngineLlamaServer) {
		quantDefault = "Q4_K_M"
	}
	return ctx, extractStringParam(defaults, rec.WorkflowJSON, quantKey, quantDefault)
}

func memoryBreakdown(weights, kv, overhead float64) VRAMBreakdown {
	// 保持界面分项相加等于总量，且分项四舍五入不会使校准总量偏离实测基线。
	total := roundTo(weights+kv+overhead, 2)
	weights = roundTo(weights, 2)
	kv = math.Min(roundTo(kv, 2), roundTo(total-weights, 2))
	return VRAMBreakdown{WeightsGB: weights, KVCacheGB: kv, RuntimeOverheadGB: roundTo(total-weights-kv, 2)}
}

func (b VRAMBreakdown) totalGB() float64 {
	return roundTo(b.WeightsGB+b.KVCacheGB+b.RuntimeOverheadGB, 2)
}

// applyLlamaGPULayers 按 llama-server 的 gpu_layers / ngl 参数折算 GPU 驻留权重与 KV 缓存。
// ngl < 0 或 ngl >= totalLayers 表示全层加载至 GPU（系数 1.0）；0 <= ngl < totalLayers 时按比例卸载至内存。
func applyLlamaGPULayers(rec RecipeOut, params map[string]any, weight, kv, overhead float64) (float64, float64, float64) {
	if ResolveAdapter(rec).EngineKind() != string(catalog.EngineLlamaServer) {
		return weight, kv, overhead
	}
	ngl := extractIntParamAny(params, rec.WorkflowJSON, []string{"ngl", "gpu_layers"}, -1)
	if ngl < 0 {
		return weight, kv, overhead
	}
	totalLayers := modelTotalLayers(memoryProfileRepo(rec, params))
	if totalLayers <= 0 {
		totalLayers = estimateLayersForParamsB(rec.ParamsB)
	}
	if totalLayers <= 0 || ngl >= totalLayers {
		return weight, kv, overhead
	}
	if ngl == 0 {
		return 0, 0, math.Min(overhead, 0.5)
	}
	layerRatio := float64(ngl) / float64(totalLayers)
	// 保留约 5% 非层常驻投影/输出头缓冲在 GPU 上，避免低 ngl 估算过于乐观。
	return weight * (0.05 + 0.95*layerRatio), kv * layerRatio, overhead
}

func multimodalRecipeMemory(rec RecipeOut, params map[string]any, base, extraDelta, targetVRAMGB float64, modelChanged bool) VRAMBreakdown {
	prof, hasProf := lookupMultimodalProfile(rec, params)
	if modelChanged && !isDrama3SM80Only(rec, params) {
		// 换仓为未登记的新多模态模型时，仅保留静态基线与分类级通用分辨率/帧数缩放，不移用原模型直驻阈值。
		prof, hasProf = multimodalRuntimeProfile{}, false
	}

	// 1. 整卡比例预占引擎（Drama-3 SGLang-Omni 82% 显存池）
	if hasProf && prof.PoolFraction > 0 {
		total := base
		if targetVRAMGB > 0 {
			total = maxFloat(prof.PoolFloorGB, roundTo(targetVRAMGB*prof.PoolFraction, 2))
		}
		if extraDelta > 0 {
			total += extraDelta
		}
		overhead := math.Min(defaultRuntimeVRAMGB, total*0.25)
		weights := prof.FixedWeightsGB
		if weights <= 0 || weights > total-overhead {
			weights = math.Max(0, (total-overhead)*0.65)
		}
		kv := math.Max(0, total-weights-overhead)
		return memoryBreakdown(weights, kv, overhead)
	}

	// 2. 区分小卡卸载态与大卡自动整卡直驻态（或 FLUX-3 >=34G 启用 9B 扩写器），
	// 生图与视频多档位配方优先读取量化路线决议器返回的动态显存与直驻阈值。
	effectiveBase := base
	residentThreshold := prof.ResidentThresholdGB
	residentVRAM := prof.ResidentVRAMGB
	adapterKind := ResolveAdapter(rec).EngineKind()
	if !modelChanged && adapterKind == string(catalog.EngineDiffusersImage) {
		if route, ok := resolveImageQuantRouteForRecipe(rec, params); ok {
			if route.VRAMGB > 0 {
				effectiveBase = route.VRAMGB
			}
			residentThreshold = route.ResidentThresholdGB
			residentVRAM = route.ResidentVRAMGB
		}
	} else if !modelChanged && adapterKind == string(catalog.EngineDiffusersVideo) {
		if route, ok := resolveVideoQuantRouteForRecipe(rec, params); ok {
			if route.VRAMGB > 0 {
				effectiveBase = route.VRAMGB
			}
			residentThreshold = route.ResidentThresholdGB
			residentVRAM = route.ResidentVRAMGB
		}
	}
	if residentThreshold > 0 && targetVRAMGB >= residentThreshold {
		effectiveBase = maxFloat(effectiveBase, residentVRAM)
	}

	// 2.5 音频与语音转写动态显存重算：联动 max_num_seqs 并发槽位与 quant_tag / compute_type 精度档位。
	cat := strings.ToLower(strings.TrimSpace(rec.Category))
	if cat == "audio" && !modelChanged {
		defSeqs := prof.DefaultMaxNumSeqs
		if defSeqs <= 0 {
			defSeqs = extractIntParam(nil, rec.WorkflowJSON, "max_num_seqs", 0)
		}
		perSeqDelta := prof.PerSeqDeltaGB
		if perSeqDelta <= 0 && (defSeqs > 0 || isSGLangOmniPipelineOrModel(resolveModelName(rec, params), params, rec.WorkflowJSON)) {
			perSeqDelta = 0.20
		}
		if defSeqs > 0 && perSeqDelta > 0 {
			curSeqs := extractIntParam(params, rec.WorkflowJSON, "max_num_seqs", defSeqs)
			if curSeqs > 0 && curSeqs != defSeqs {
				delta := float64(curSeqs-defSeqs) * perSeqDelta
				floorVRAM := maxFloat(2.0, roundTo(effectiveBase*0.65, 2))
				effectiveBase = maxFloat(floorVRAM, roundTo(effectiveBase+delta, 2))
			}
		}
		// CTranslate2 faster-whisper compute_type 或显式音频量化档位联动显存核算
		audioQuant := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "compute_type", "")))
		if audioQuant == "" {
			audioQuant = strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "quant_tag", "")))
		}
		if audioQuant == "" {
			audioQuant = strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "quantization", "")))
		}
		defAudioQuant := strings.ToLower(strings.TrimSpace(rec.DefaultQuant))
		if audioQuant != "" && audioQuant != defAudioQuant {
			switch audioQuant {
			case "int8_float16", "int8":
				if strings.Contains(strings.ToLower(rec.ID+rec.ModelRepo), "faster-whisper") {
					effectiveBase = maxFloat(1.8, roundTo(effectiveBase-0.6, 2))
				} else if !isSGLangOmniPipelineOrModel(resolveModelName(rec, params), params, rec.WorkflowJSON) {
					effectiveBase = maxFloat(2.0, roundTo(effectiveBase*0.85, 2))
				}
			case "float32", "fp32":
				if strings.Contains(strings.ToLower(rec.ID+rec.ModelRepo), "faster-whisper") {
					effectiveBase = roundTo(effectiveBase+1.5, 2)
				}
			case "bf16_offload", "int8_offload":
				if defAudioQuant == "bf16" || defAudioQuant == "fp16" {
					effectiveBase = maxFloat(2.0, roundTo(effectiveBase*0.75, 2))
				}
			case "bf16", "fp16":
				if defAudioQuant == "bf16_offload" || defAudioQuant == "int8_offload" {
					effectiveBase = roundTo(effectiveBase*1.30, 2)
				}
			}
		}
	}

	// 3. 动态激活峰值增量（高分辨率 / 超长帧数 / 多张批量出图）
	defPixels := prof.DefaultPixels
	resDeltaPerMP := prof.ResDeltaPerMP
	defFrames := prof.DefaultFrames
	frameDeltaPer48 := prof.FrameDeltaPer48
	if !hasProf {
		if cat == "image" {
			defPixels, resDeltaPerMP = 1024*1024, 1.8
		} else if cat == "video" {
			defPixels, resDeltaPerMP, defFrames, frameDeltaPer48 = 768*512, 3.0, 49, 3.5
		}
	}
	var actDelta float64
	if (cat == "image" || cat == "video") && defPixels > 0 && resDeltaPerMP > 0 {
		resStr := extractStringParam(params, rec.WorkflowJSON, "resolution", "")
		if px := parseResolutionPixels(resStr); px > defPixels {
			actDelta += ((px - defPixels) / 1_000_000.0) * resDeltaPerMP
		}
	}
	if cat == "video" && defFrames > 0 && frameDeltaPer48 > 0 {
		frames := extractIntParam(params, rec.WorkflowJSON, "frames", defFrames)
		if frames > defFrames {
			actDelta += (float64(frames-defFrames) / 48.0) * frameDeltaPer48
		}
	}
	if cat == "image" {
		nImages := extractIntParam(params, nil, "n", 1)
		if nImages > 1 {
			pxScale := 1.0
			if resStr := extractStringParam(params, rec.WorkflowJSON, "resolution", ""); resStr != "" && defPixels > 0 {
				if px := parseResolutionPixels(resStr); px > defPixels {
					pxScale = math.Min(4.0, px/defPixels)
				}
			}
			actDelta += float64(nImages-1) * 1.2 * pxScale
		}
	}
	return staticRecipeMemory(effectiveBase+actDelta, extraDelta)
}

func recipeMemory(rec RecipeOut, params map[string]any, batch int, extra float64) (VRAMBreakdown, string) {
	return recipeMemoryForTargetVRAM(rec, params, batch, extra, 0)
}

func recipeMemoryForTargetVRAM(rec RecipeOut, params map[string]any, batch int, extra, targetVRAMGB float64) (VRAMBreakdown, string) {
	base := rec.EstimatedVRAMGB
	if base <= 0 {
		base = 14
	}
	extraDelta := math.Max(0, extra) - defaultExtraVRAMGB
	batch = max(1, batch)
	params = mergeRecipeParams(rec, params)
	defaultModel := resolveModelName(rec, mergeRecipeParams(rec, nil))
	modelChanged := !strings.EqualFold(resolveModelName(rec, params), defaultModel)
	if ResolveAdapter(rec).EngineKind() == string(catalog.EngineDiffusersImage) {
		modelChanged = !isImageRouteModelRepo(rec, rawModelName(rec, params))
	} else if ResolveAdapter(rec).EngineKind() == string(catalog.EngineDiffusersVideo) {
		modelChanged = !isVideoRouteModelRepo(rec, rawModelName(rec, params))
	}
	basis := "recipe_baseline"

	switch strings.ToLower(strings.TrimSpace(rec.Category)) {
	case "image", "video", "audio":
		// 非文本模型按双态直驻/卸载与分辨率帧数激活建模；换仓不谎报文本通用估算 "generic"。
		return multimodalRecipeMemory(rec, params, base, extraDelta, targetVRAMGB, modelChanged), basis
	}
	if ResolveAdapter(rec).EngineKind() == string(catalog.EngineStrata) {
		return strataRecipeMemory(rec, params, batch, extraDelta, targetVRAMGB)
	}
	if ResolveAdapter(rec).EngineKind() == string(catalog.EngineBasalt) {
		return basaltRecipeMemory(rec, params, batch, extraDelta)
	}
	if rec.ParamsB <= 0 {
		return staticRecipeMemory(base, extraDelta), basis
	}

	baseCtx, baseQuant := recipeMemoryDefaults(rec)
	contextKey, quantKey := memoryParamKeys(rec)
	window := extractIntParam(params, nil, contextKey, baseCtx)
	quant := extractStringParam(params, nil, quantKey, baseQuant)
	baseFactor, _ := resolveQuantBytesFactor(baseQuant)
	factor, normalized := resolveQuantBytesFactor(quant)
	if !isRecognizedQuantValue(normalized) {
		factor = math.Max(quantBytesPerParam["bf16"], baseFactor)
	}
	if modelChanged {
		// 替换文本仓库后不再用原模型静态基线作 floor 污染新模型，直接按通用二进制系数与收敛 KV 公式估算。
		basis = "generic"
		approx := genericMemory(rec.ParamsB, factor, window, batch, extra)
		if ResolveAdapter(rec).EngineKind() == string(catalog.EngineLlamaServer) {
			w, kv, oh := applyLlamaGPULayers(rec, params, approx.WeightsGB, approx.KVCacheGB, approx.RuntimeOverheadGB)
			return memoryBreakdown(w, kv, oh), basis
		}
		return approx, basis
	}

	// 矩阵允许选通用的 GGUF Q4 标签，对已选 Q4 工作流按实际默认档位查分片。
	if strings.EqualFold(quant, "gguf_q4") && strings.Contains(strings.ToLower(baseQuant), "q4") {
		quant = baseQuant
	}

	// 1. 内置 vLLM 实测权重表优先：直接拆分文本主干 + 多模态编码器 + 基础开销，杜绝反推权重倒挂。
	if vllmWeight, vllmOverhead, vllmMeasured := modelVLLMWeightAndOverhead(rec, params, quant); vllmMeasured {
		kv, known := modelKVCacheGiB(rec, params, window, batch)
		if known {
			basis = "architecture"
			if !isRecognizedQuantValue(normalized) {
				basis = "recipe_baseline"
			}
			effOverhead := math.Max(0.8, vllmOverhead+extraDelta)
			return memoryBreakdown(vllmWeight, kv, effOverhead), basis
		}
	}

	baseWeight, baseMeasured := modelGGUFWeightGiB(rec, nil, baseQuant)
	weight, measured := modelGGUFWeightGiB(rec, params, quant)
	baseKV, baseKnown := modelKVCacheGiB(rec, nil, baseCtx, 1)
	kv, known := modelKVCacheGiB(rec, params, window, batch)
	basis = "architecture"
	if !known || !baseKnown {
		basis = "recipe_baseline"
		if !baseMeasured || !measured {
			fallback := unknownRecipeMemory(rec.ParamsB, base, baseCtx, window, batch, baseFactor, factor, extraDelta)
			if ResolveAdapter(rec).EngineKind() == string(catalog.EngineLlamaServer) {
				w, k, oh := applyLlamaGPULayers(rec, params, fallback.WeightsGB, fallback.KVCacheGB, fallback.RuntimeOverheadGB)
				return memoryBreakdown(w, k, oh), basis
			}
			return fallback, basis
		}
		// 只知道准确分片时，仍使用其权重与收敛后的每千词元 KV 增量。
		kvRate := fallbackKVRatePer1K(rec.ParamsB) / 1024
		baseKV = math.Min(float64(baseCtx)*kvRate, math.Max(0, base-baseWeight-ggufFixedOverheadGiB(rec.ParamsB)))
		singleKV := math.Max(baseKV*math.Min(1, float64(window)/float64(baseCtx)), baseKV+float64(window-baseCtx)*kvRate)
		kv = singleKV * float64(batch)
	}

	// 2. GGUF 实测分片路径：解除 YAML 虚胖余量固化，改用经真机验证的分档固定运行开销；
	// 显式启用混合/四比特 KV 量化 + 单槽 -fa on 的 L4 配方采用瑞典 A6 实测 0.70 GiB 计算图开销。
	var overhead float64
	if baseMeasured {
		overhead = ggufFixedOverheadGiB(rec.ParamsB)
		kvCfg := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "kv_cache_type", "")))
		if batch == 1 && (kvCfg == "q8_0_q4_0" || kvCfg == "q8_0/q4_0" || kvCfg == "auto_128k_q4" || kvCfg == "q4_0" || kvCfg == "q4_1") {
			overhead = 0.70
		}
	} else {
		overhead = defaultRuntimeVRAMGB
		baseWeight = base - baseKV - overhead
		if baseWeight <= 0 {
			baseWeight = rec.ParamsB * baseFactor
		}
	}
	if !measured {
		if !isRecognizedQuantValue(normalized) {
			basis = "recipe_baseline"
		}
		ratio := factor / baseFactor
		if baseMeasured {
			// 此仓库有分片清单，目标档缺证据时不假设能缩减权重。
			basis = "recipe_baseline"
			ratio = math.Max(1, ratio)
		}
		weight = baseWeight * ratio
	}
	if auxVRAM, _ := modelGGUFAuxMemory(rec, params, quant); auxVRAM > 0 {
		weight += auxVRAM
	}
	weight, kv, overhead = applyLlamaGPULayers(rec, params, weight, kv, overhead)
	minOverhead := 0.4
	if !baseMeasured {
		minOverhead = 0.8
	}
	effOverhead := math.Max(minOverhead, overhead+extraDelta)
	if weight == 0 && kv == 0 {
		effOverhead = math.Max(0.2, math.Min(overhead, overhead+extraDelta))
	}
	return memoryBreakdown(weight, kv, effOverhead), basis
}

func isRecognizedQuantValue(q string) bool {
	clean := strings.ToLower(strings.TrimSpace(q))
	if _, ok := quantBytesPerParam[clean]; ok {
		return true
	}
	switch clean {
	case "bf16_nvfp4_kv",
		"q8_0", "q8_k_xl", "ud-q8_k_xl",
		"q6_k", "ud-q6_k", "q6_k_xl", "ud-q6_k_xl",
		"q5_k_m", "q5_k_s", "q5_k", "q5_k_xl", "ud-q5_k_m", "ud-q5_k_xl",
		"q4_k_m", "q4_k_s", "q4_k_xl", "q4_k", "int4-q4_k", "ud-q4_k_m", "ud-q4_k_s", "ud-q4_k_xl",
		"iq4_xs", "iq4_nl", "layerfit-iq4_nl", "ud-iq4_xs", "ud-iq4_nl",
		"q3_k_m", "q3_k_s", "q3_k_xl", "ud-q3_k_xl", "iq3_s", "iq3_xxs",
		"q2_k", "q2_k_xl", "ud-q2_k_xl", "iq2_xxs", "iq2_xs", "iq2_s", "iq2_ch", "gsq-rco-iq2_s", "chips-compact", "sq-96",
		"iq1_s", "iq1_m", "ud-iq1_s", "ud-iq1_m", "gsq-rco-iq1_s", "gsq-rco-iq1_m",
		"f16", "mxfp4", "nvfp4", "mxfp8",
		"stq-3.50bpw", "stq-3.00bpw", "stq-2.50bpw", "stq-2.00bpw",
		"int8-convrot", "int8_convrot", "w4a8", "w4a8_int8", "comfy_int8_w4a8", "fp8_mixed",
		"q4_k_m_4step", "q4_k_m_8step", "int8_dmd_8step", "int8_sft_25step",
		"fp16_4step", "bf16_4step", "bf16_16step", "bf16_distilled_8step",
		"fp8_4step", "fp8_cfg_distilled", "fp8_distilled_8step",
		"diffusers_sft", "diffusers_bf16", "diffusers_fp32", "bf16_offload",
		"float16", "int8_float16", "bfloat16", "float32", "fp32",
		"gguf_q8_0", "int8_offload", "faster-whisper":
		return true
	}
	return false
}

// estimateRequiredDiskGB 结合配方静态磁盘估算与选中 GGUF 量化档位的真实分片字节体积（含 1.05 冗余，对齐远端 gguf_resolver.py），
// 防止切换高档位（如 Q8_0 / BF16）时控制面与远端磁盘清理仍沿用低档位静态值误放行或免清理爆盘。
func estimateRequiredDiskGB(rec RecipeOut, params map[string]any) float64 {
	base := maxFloat(0, rec.EstimatedDiskGB)
	engine := ResolveAdapter(rec).EngineKind()
	if engine == string(catalog.EngineStrata) {
		_, total := strataDiskBreakdown(rec, params)
		if isStrataQ4Lite(rec, params) && total > 0 {
			return total
		}
		return maxFloat(base, total)
	}
	if engine == string(catalog.EngineBasalt) {
		_, total := basaltDiskBreakdown(rec, params)
		if total > 0 {
			return total
		}
		return base
	}
	if engine == string(catalog.EngineDiffusersImage) {
		merged := mergeRecipeParams(rec, params)
		if isImageRouteModelRepo(rec, rawModelName(rec, merged)) {
			if route, ok := resolveImageQuantRouteForRecipe(rec, merged); ok && route.DiskGB > 0 {
				return route.DiskGB
			}
		}
		return base
	}
	if engine == string(catalog.EngineDiffusersVideo) {
		merged := mergeRecipeParams(rec, params)
		if isVideoRouteModelRepo(rec, rawModelName(rec, merged)) {
			if route, ok := resolveVideoQuantRouteForRecipe(rec, merged); ok && route.DiskGB > 0 {
				return route.DiskGB
			}
		}
		return base
	}
	if engine == string(catalog.EngineVLLM) {
		merged := mergeRecipeParams(rec, params)
		specMode := strings.ToLower(strings.TrimSpace(extractStringParam(merged, rec.WorkflowJSON, "spec_mode", "")))
		if specMode == "dflash" {
			modelID := resolveModelName(rec, merged)
			quant := extractStringParam(merged, rec.WorkflowJSON, "quantization", rec.DefaultQuant)
			if _, _, draftDisk, ok := runtimes.LookupVLLMDFlashAssistant(modelID, quant); ok && draftDisk > 0 {
				// 仅在配方默认未开启 dflash（如默认 off 的既有配方动态开启 dflash）时在基线上叠加草稿盘占位，避免对默认已计入草稿盘的配方重复累加。
				defaultSpec := strings.ToLower(strings.TrimSpace(extractStringParam(nil, rec.WorkflowJSON, "spec_mode", "")))
				if defaultSpec != "dflash" {
					return roundTo(base+draftDisk, 1)
				}
			}
		}
		return base
	}
	if engine != "llama-server" {
		return base
	}
	merged := mergeRecipeParams(rec, params)
	_, defaultQuant := recipeMemoryDefaults(rec)
	quant := extractStringParam(merged, rec.WorkflowJSON, "quant_tag", defaultQuant)
	if strings.EqualFold(quant, "gguf_q4") && strings.Contains(strings.ToLower(defaultQuant), "q4") {
		quant = defaultQuant
	}
	weightGiB, ok := modelGGUFDiskWeightGiB(rec, merged, quant)
	if !ok || weightGiB <= 0 {
		return base
	}
	_, auxDiskGiB := modelGGUFAuxMemory(rec, merged, quant)
	// 与远端 gguf_resolver.py 下载前检查（remain_needed * 1.05，以 GiB 折算）保持一致。
	dynamicDisk := roundTo((weightGiB+auxDiskGiB)*1.05, 1)
	if dynamicDisk > base {
		return dynamicDisk
	}
	return base
}

func isDrama3ModelName(model string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(model)), "drama-3")
}

// isDrama3PipelineOrModel 联合识别 pipeline_kind == "drama3_sglang_omni" 与模型名包含 drama-3，
// 防止用户自定义镜像仓名不含 drama-3 时漏判其 SGLang Omni 探活契约。
func isDrama3PipelineOrModel(model string, params, workflow map[string]any) bool {
	pk := strings.ToLower(strings.TrimSpace(extractStringParam(params, workflow, "pipeline_kind", "")))
	if pk == "drama3_sglang_omni" {
		return true
	}
	return isDrama3ModelName(model)
}

// isSGLangOmniPipelineOrModel 识别全部由 SGLang Omni 承载的音频部署（Drama 3 / ZONOS3-Mini /
// Ming-3.0-tts / Fish S2-Pro / VoxCPM2 L4 / Qwen3-TTS L4 / Fun-CosyVoice3 L4）。
// SGLang Omni 的 /health 仅返回 {"status":"healthy"} 而不携带 model 字段，/v1/models 才返回 --model-name；
// 因此探活契约必须统一走 /v1/models 并在回退 /health 200 时允许无 model 字段就绪确认。
func isSGLangOmniPipelineOrModel(model string, params, workflow map[string]any) bool {
	if isDrama3PipelineOrModel(model, params, workflow) {
		return true
	}
	backend := strings.ToLower(strings.TrimSpace(extractStringParam(params, workflow, "audio_backend", "")))
	if backend == "sglang-omni" {
		return true
	}
	pk := strings.ToLower(strings.TrimSpace(extractStringParam(params, workflow, "pipeline_kind", "")))
	switch pk {
	case "zonos3_mini", "ming3_tts", "fish_s2_pro",
		"voxcpm2_sglang_omni", "qwen3_tts_sglang_omni", "qwen3_tts_06b_sglang_omni",
		"cosyvoice3_sglang_omni", "dots_tts_sglang_omni", "fun_asr_nano_sglang_omni":
		return true
	}
	low := strings.ToLower(strings.TrimSpace(model))
	return strings.Contains(low, "zonos3") || strings.Contains(low, "ming-3.0-tts") ||
		strings.Contains(low, "fishaudio/s2-pro") || strings.HasSuffix(low, "/s2-pro") ||
		strings.Contains(low, "dots.tts")
}

// recipeWorkflowForProbe 按 recipeID 查找对应配方工作流定义，
// 使默认空 params 部署（如 model-voxcpm2-l4 / model-qwen3-tts-l4 / model-cosyvoice3-l4）也能准确识别 SGLang Omni 探活契约。
func (s *Service) recipeWorkflowForProbe(ctx context.Context, recipeID string) map[string]any {
	id := strings.TrimSpace(recipeID)
	if id == "" || s == nil {
		return nil
	}
	if rec, err := s.GetRecipe(ctx, id); err == nil {
		return rec.WorkflowJSON
	}
	return nil
}

// isBelowSM80GPU 识别算力低于 Ampere（Compute Capability < 8.0）的显卡型号（T4/V100/P100/P40/P4/K80/M40/M60/RTX 20xx/Quadro RTX 等），
// 用于统一阻断依赖 sm_80+ 的 FP8 量化与 Fish Audio Drama 3 INT4（GPTQ-Marlin）等硬件不兼容组合。
func isBelowSM80GPU(gpuType string) bool {
	up := strings.ToUpper(strings.TrimSpace(gpuType))
	if up == "" {
		return false
	}
	for _, tok := range []string{
		"T4", "V100", "P100", "P40", "P4", "K80", "M40", "M60",
		"RTX 20", "RTX20", "2080", "2070", "2060", "TITAN RTX", "TITAN V", "GTX 10", "GTX 16",
		"QUADRO RTX 4000", "QUADRO RTX 5000", "QUADRO RTX 6000", "QUADRO RTX 8000",
	} {
		if strings.Contains(up, tok) {
			return true
		}
	}
	return false
}

// isDrama3SM80Only 判断当前配方或目标模型是否为依赖 GPTQ-Marlin（Compute Capability >= 8.0）的 Fish Audio Drama 3 INT4。
func isDrama3SM80Only(rec RecipeOut, params map[string]any) bool {
	return isDrama3PipelineOrModel(resolveModelName(rec, params), params, rec.WorkflowJSON)
}

func genericMemory(paramsB, factor float64, window, batch int, extra float64) VRAMBreakdown {
	return memoryBreakdown(
		paramsB*factor,
		float64(window)/1024*float64(batch)*fallbackKVRatePer1K(paramsB),
		extra+1.2,
	)
}

// staticRecipeMemory 拆分非文本或零参数量模型的显存分项：
// 小模型（<= 4.0 GiB，如 kokoro-82m / sensevoice-small / qwen3-asr-0.6b）按比例分配运行开销，彻底消除 weights_gb=0.00 缺陷。
func staticRecipeMemory(base, extraDelta float64) VRAMBreakdown {
	var overhead float64
	if base <= 4.0 {
		overhead = math.Min(1.5, roundTo(base*0.35, 2))
	} else {
		overhead = math.Min(defaultRuntimeVRAMGB, roundTo(base*0.40, 2))
	}
	weights := math.Max(0, base-overhead)
	minOverhead := math.Min(overhead, 0.4)
	effOverhead := math.Max(minOverhead, overhead+extraDelta)
	return memoryBreakdown(weights, 0, effOverhead)
}

// unknownRecipeMemory 为未知架构文本模型提供保守且物理合理的显存核算：
// 1）采用收敛后的亚线性 KV 系数，避免现代架构虚高 40~73 倍；
// 2）缩窗时严守权重下界 V_total >= W_est + KV(L) + O_min，彻底杜绝负 kvDelta 倒扣模型权重骗过小卡。
func unknownRecipeMemory(paramsB, base float64, baseCtx, window, batch int, baseFactor, factor, extraDelta float64) VRAMBreakdown {
	kvRate := fallbackKVRatePer1K(paramsB)
	kv := float64(window) / 1024 * kvRate
	baseKVEst := float64(baseCtx) / 1024 * kvRate
	kvDelta := float64(window-baseCtx) / 1024 * kvRate
	total := base
	if window != baseCtx || factor != baseFactor {
		formula := paramsB*factor + kv + defaultRuntimeVRAMGB
		// 权重物理下界：不少于按目标量化计算的二进制权重的 90%，绝不允许缩窗把权重扣穿。
		weightFloor := math.Max(1.0, paramsB*factor*0.90)
		baseKVPart := math.Min(baseKVEst, math.Max(0, (base-defaultRuntimeVRAMGB)*0.35))
		baseWeights := math.Max(1.0, base-defaultRuntimeVRAMGB-baseKVPart)
		scaledWeights := math.Max(weightFloor, baseWeights*(factor/baseFactor))
		floorTotal := weightFloor + kv + defaultRuntimeVRAMGB
		calibrated := math.Max(floorTotal, scaledWeights+kv+defaultRuntimeVRAMGB)
		switch {
		case factor < baseFactor && window <= baseCtx:
			total = math.Max(floorTotal, math.Min(formula, calibrated))
		case window > baseCtx || factor > baseFactor:
			capEstimate := base + math.Max(0, kvDelta) + math.Max(0, paramsB*(factor-baseFactor))
			total = math.Max(calibrated, math.Min(formula, capEstimate))
		default:
			total = calibrated
		}
	}
	overhead := math.Min(total, defaultRuntimeVRAMGB)
	singleKV := math.Min(kv, math.Max(0, total-overhead))
	weights := math.Max(0, total-singleKV-overhead)
	effOverhead := math.Max(0.8, overhead+extraDelta)
	return memoryBreakdown(weights, singleKV+float64(batch-1)*kv, effOverhead)
}
