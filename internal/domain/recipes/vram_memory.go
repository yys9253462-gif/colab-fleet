package recipes

import (
	"math"
	"strings"
)

// 配方基线包含运行缓冲。矩阵允许显式调整其中 2 GiB 的预留，与部署比较时用默认值。
const defaultExtraVRAMGB = 2.0
const defaultRuntimeVRAMGB = defaultExtraVRAMGB + 1.2

// 内置引擎只读取自己的启动参数。矩阵和门禁使用与启动器相同的字段优先级。
func memoryParamKeys(rec RecipeOut) (contextKey, quantKey string) {
	contextKey, quantKey = "max_model_len", "quantization"
	switch ResolveAdapter(rec).EngineKind() {
	case "llama-server":
		return "ctx_size", "quant_tag"
	case "custom":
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

func recipeMemoryDefaults(rec RecipeOut) (int, string) {
	defaults := mergeRecipeParams(rec, nil)
	contextKey, quantKey := memoryParamKeys(rec)
	ctx := extractIntParam(defaults, rec.WorkflowJSON, contextKey, 16384)
	quantDefault := rec.DefaultQuant
	if quantKey == "quant_tag" {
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

func recipeMemory(rec RecipeOut, params map[string]any, batch int, extra float64) (VRAMBreakdown, string) {
	base := rec.EstimatedVRAMGB
	if base <= 0 {
		base = 14
	}
	extraDelta := math.Max(0, extra) - defaultExtraVRAMGB
	batch = max(1, batch)
	params = mergeRecipeParams(rec, params)
	defaultModel := resolveModelName(rec, mergeRecipeParams(rec, nil))
	modelChanged := !strings.EqualFold(resolveModelName(rec, params), defaultModel)
	basis := "recipe_baseline"
	if modelChanged {
		basis = "generic"
	}
	switch strings.ToLower(strings.TrimSpace(rec.Category)) {
	case "image", "video", "audio":
		// 非文本模型的配方基线已包含整条管线；聊天上下文/批次不适用。
		return staticRecipeMemory(base, extraDelta), basis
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
		factor = math.Max(2, baseFactor)
	}
	if modelChanged {
		// 替换仓库后只有配方声明的参数量可用，原模型混合量化和滑窗实测均不得移用。
		approx := genericMemory(rec.ParamsB, factor, window, batch, extra)
		floor := unknownRecipeMemory(rec.ParamsB, base, baseCtx, window, batch, baseFactor, factor, extraDelta)
		if floor.totalGB() > approx.totalGB() {
			return floor, basis
		}
		return approx, basis
	}

	// 矩阵允许选通用的 GGUF Q4 标签，对已选 Q4 工作流按实际默认档位查分片。
	if strings.EqualFold(quant, "gguf_q4") && strings.Contains(strings.ToLower(baseQuant), "q4") {
		quant = baseQuant
	}
	baseWeight, baseMeasured := modelGGUFWeightGiB(rec, nil, baseQuant)
	weight, measured := modelGGUFWeightGiB(rec, params, quant)
	baseKV, baseKnown := modelKVCacheGiB(rec, nil, baseCtx, 1)
	kv, known := modelKVCacheGiB(rec, params, window, batch)
	basis = "architecture"
	if !known || !baseKnown {
		basis = "recipe_baseline"
		if !baseMeasured || !measured {
			return unknownRecipeMemory(rec.ParamsB, base, baseCtx, window, batch, baseFactor, factor, extraDelta), basis
		}
		// 只知道准确分片时，仍使用其权重。每千 token 增量沿用保守上界；
		// 缩窗时按比例回收基线已有的 KV，不把权重、缓冲一并抵消。
		kvRate := (0.08 + rec.ParamsB*0.012) / 1024
		baseKV = math.Min(float64(baseCtx)*kvRate, math.Max(0, base-baseWeight-defaultRuntimeVRAMGB))
		singleKV := math.Max(baseKV*math.Min(1, float64(window)/float64(baseCtx)), baseKV+float64(window-baseCtx)*kvRate)
		kv = singleKV * float64(batch)
	}

	// 真实分片大小和实际布局已知时，基线减去权重、KV 后的余量代表计算图等缓冲。
	overhead := defaultRuntimeVRAMGB
	if baseMeasured {
		overhead = math.Max(1.2, base-baseWeight-baseKV)
	} else {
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
	return memoryBreakdown(weight, kv, math.Max(0, overhead+extraDelta)), basis
}

func isRecognizedQuantValue(q string) bool {
	clean := strings.ToLower(strings.TrimSpace(q))
	if _, ok := quantBytesPerParam[clean]; ok {
		return true
	}
	switch clean {
	case "bf16_nvfp4_kv",
		"q8_0", "q6_k", "q5_k_m", "q5_k_s", "q5_k",
		"q4_k_m", "q4_k_s", "q4_k_xl", "ud-q4_k_xl", "iq4_xs",
		"q3_k_m", "q3_k_s", "q3_k_xl", "iq3_s", "iq3_xxs",
		"q2_k", "q2_k_xl", "iq2_xxs",
		"iq1_s", "iq1_m", "ud-iq1_s", "ud-iq1_m",
		"f16", "mxfp4", "nvfp4":
		return true
	}
	return false
}

// estimateRequiredDiskGB 结合配方静态磁盘估算与选中 GGUF 量化档位的真实分片字节体积（含 1.05 冗余，对齐远端 gguf_resolver.py），
// 防止切换高档位（如 Q8_0）时控制面仍沿用低档位静态值误放行小盘主机。
func estimateRequiredDiskGB(rec RecipeOut, params map[string]any) float64 {
	base := rec.EstimatedDiskGB
	if ResolveAdapter(rec).EngineKind() != "llama-server" {
		return base
	}
	merged := mergeRecipeParams(rec, params)
	_, defaultQuant := recipeMemoryDefaults(rec)
	quant := extractStringParam(merged, rec.WorkflowJSON, "quant_tag", defaultQuant)
	if strings.EqualFold(quant, "gguf_q4") && strings.Contains(strings.ToLower(defaultQuant), "q4") {
		quant = defaultQuant
	}
	weightGiB, ok := modelGGUFWeightGiB(rec, merged, quant)
	if !ok || weightGiB <= 0 {
		return base
	}
	// 与远端 gguf_resolver.py 下载前检查（remain_needed * 1.05，以 GiB 折算）保持一致。
	dynamicDisk := roundTo(weightGiB*1.05, 1)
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

// isBelowSM80GPU 识别算力低于 Ampere（Compute Capability < 8.0）的显卡型号（T4/V100/P100/P40/P4/K80/M40/M60/RTX 20xx/Quadro RTX 等），
// 用于统一阻断依赖 GPTQ-Marlin（sm_80+）的 Drama 3 等硬件不兼容组合。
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
	return memoryBreakdown(paramsB*factor,
		float64(window)/1024*float64(batch)*(0.08+paramsB*0.012),
		extra+1.2)
}

func staticRecipeMemory(base, extraDelta float64) VRAMBreakdown {
	overhead := math.Min(defaultRuntimeVRAMGB, base)
	return memoryBreakdown(base-overhead, 0, math.Max(0, overhead+extraDelta))
}

// 未知架构保留原部署门禁的单序列上界，不借用同名、同参数量模型的布局或实测值。
func unknownRecipeMemory(paramsB, base float64, baseCtx, window, batch int, baseFactor, factor, extraDelta float64) VRAMBreakdown {
	kvRate := 0.08 + paramsB*0.012
	kv := float64(window) / 1024 * kvRate
	kvDelta := float64(window-baseCtx) / 1024 * kvRate
	total := base
	if window != baseCtx || factor != baseFactor {
		formula := paramsB*factor + kv + defaultRuntimeVRAMGB
		calibrated := math.Max(1.5, math.Max(1, base-defaultRuntimeVRAMGB)*(factor/baseFactor)+kvDelta+defaultRuntimeVRAMGB)
		switch {
		case factor < baseFactor && window <= baseCtx:
			total = math.Min(formula, calibrated)
		case window > baseCtx || factor > baseFactor:
			capEstimate := base + math.Max(0, kvDelta) + math.Max(0, paramsB*(factor-baseFactor))
			total = math.Max(calibrated, math.Min(formula, capEstimate))
		default:
			total = calibrated
		}
	}
	overhead := math.Min(total, defaultRuntimeVRAMGB)
	singleKV := math.Min(kv, total-overhead)
	return memoryBreakdown(total-singleKV-overhead, singleKV+float64(batch-1)*kv, math.Max(0, overhead+extraDelta))
}
