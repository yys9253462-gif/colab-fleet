// 包 recipes 的 Strata 稀疏专家引擎资源画像、显存/内存/磁盘三联核算与低内存自适应收敛辅助模块。
package recipes

import (
	"fmt"
	"math"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

const (
	// strataRAMSafetyRatio 为节点可用主机内存的安全保留系数（预留 10% 给系统内核与页缓存）。
	strataRAMSafetyRatio = 0.90
	// strataEngineDiskReserveGB 为 Strata 控制台与预编译引擎二进制的固定磁盘占位（GB）。
	strataEngineDiskReserveGB = 1.2
	// strataColabSystemDiskReserveGB 为云卡系统盘非缓存基础占位保守预留（GB），防止百 GB 权重击穿 195 GB 红线。
	strataColabSystemDiskReserveGB = 35.0
)

// strataRuntimeProfile 描述单款 Strata 模型在显存弹性热专家池、KV 缓存与内存/磁盘上的实测及校准画像。
type strataRuntimeProfile struct {
	Family               string
	ResidentCoreVRAMGB   float64
	MinHotPoolVRAMGB     float64
	DefaultHotPoolVRAMGB float64
	MaxHotPoolVRAMGB     float64
	DraftVRAMGB          float64
	RuntimeOverheadGB    float64
	KVBytesPerTokenF16   float64
	MinRAMGB             float64
	LowRAMMinGB          float64
	CompanionDiskGB      float64
	TableDiskGB          float64
}

var strataProfilesByID = map[string]strataRuntimeProfile{
	"model-nemochonk-nano-95b-strata": {
		Family:               "nemochonk",
		ResidentCoreVRAMGB:   5.4,
		MinHotPoolVRAMGB:     10.5,
		DefaultHotPoolVRAMGB: 13.2,
		MaxHotPoolVRAMGB:     22.5,
		DraftVRAMGB:          1.2,
		RuntimeOverheadGB:    1.0,
		KVBytesPerTokenF16:   48000,
		MinRAMGB:             34.0,
		LowRAMMinGB:          28.0,
		CompanionDiskGB:      1.5,
		TableDiskGB:          0.0,
	},
	"model-nemochonk-nano-95b-uncensored-strata": {
		Family:               "nemochonk",
		ResidentCoreVRAMGB:   5.4,
		MinHotPoolVRAMGB:     10.5,
		DefaultHotPoolVRAMGB: 13.2,
		MaxHotPoolVRAMGB:     22.5,
		DraftVRAMGB:          1.2,
		RuntimeOverheadGB:    1.0,
		KVBytesPerTokenF16:   48000,
		MinRAMGB:             38.0,
		LowRAMMinGB:          31.0,
		CompanionDiskGB:      0.0,
		TableDiskGB:          0.0,
	},
	"model-qwen38-flash-next-125b-strata": {
		Family:               "qwen38",
		ResidentCoreVRAMGB:   8.2,
		MinHotPoolVRAMGB:     7.4,
		DefaultHotPoolVRAMGB: 21.9,
		MaxHotPoolVRAMGB:     34.0,
		DraftVRAMGB:          1.5,
		RuntimeOverheadGB:    1.2,
		KVBytesPerTokenF16:   72000,
		MinRAMGB:             46.0,
		LowRAMMinGB:          28.0,
		CompanionDiskGB:      7.5,
		TableDiskGB:          28.8,
	},
	"model-qwen38-flash-next-125b-uncensored-strata": {
		Family:               "qwen38",
		ResidentCoreVRAMGB:   8.2,
		MinHotPoolVRAMGB:     7.4,
		DefaultHotPoolVRAMGB: 21.9,
		MaxHotPoolVRAMGB:     34.0,
		DraftVRAMGB:          1.5,
		RuntimeOverheadGB:    1.2,
		KVBytesPerTokenF16:   72000,
		MinRAMGB:             46.0,
		LowRAMMinGB:          28.0,
		CompanionDiskGB:      0.8,
		TableDiskGB:          28.8,
	},
	"model-hy41-flash-155b-strata": {
		Family:               "hy4",
		ResidentCoreVRAMGB:   7.8,
		MinHotPoolVRAMGB:     9.5,
		DefaultHotPoolVRAMGB: 24.0,
		MaxHotPoolVRAMGB:     62.0,
		DraftVRAMGB:          1.0,
		RuntimeOverheadGB:    1.4,
		KVBytesPerTokenF16:   64000,
		MinRAMGB:             64.0,
		LowRAMMinGB:          34.0,
		CompanionDiskGB:      1.0,
		TableDiskGB:          63.4,
	},
	"model-hy41-flash-155b-uncensored-strata": {
		Family:               "hy4",
		ResidentCoreVRAMGB:   7.8,
		MinHotPoolVRAMGB:     9.5,
		DefaultHotPoolVRAMGB: 24.0,
		MaxHotPoolVRAMGB:     62.0,
		DraftVRAMGB:          1.0,
		RuntimeOverheadGB:    1.4,
		KVBytesPerTokenF16:   64000,
		MinRAMGB:             64.0,
		LowRAMMinGB:          34.0,
		CompanionDiskGB:      1.0,
		TableDiskGB:          63.4,
	},
	"model-ling-32-air-104b-strata": {
		Family:               "ling32",
		ResidentCoreVRAMGB:   6.8,
		MinHotPoolVRAMGB:     10.0,
		DefaultHotPoolVRAMGB: 24.8,
		MaxHotPoolVRAMGB:     76.0,
		DraftVRAMGB:          1.1,
		RuntimeOverheadGB:    1.3,
		KVBytesPerTokenF16:   60000,
		MinRAMGB:             56.0,
		LowRAMMinGB:          34.0,
		CompanionDiskGB:      1.0,
		TableDiskGB:          0.0,
	},
	"model-deepseek-v41-flash-763b-strata": {
		Family:               "dsv41",
		ResidentCoreVRAMGB:   10.5,
		MinHotPoolVRAMGB:     60.0,
		DefaultHotPoolVRAMGB: 65.5,
		MaxHotPoolVRAMGB:     74.0,
		DraftVRAMGB:          8.0,
		RuntimeOverheadGB:    2.0,
		KVBytesPerTokenF16:   1850,
		MinRAMGB:             145.0,
		LowRAMMinGB:          135.0,
		CompanionDiskGB:      8.5,
		TableDiskGB:          103.0,
	},
	"model-deepseek-v41-flash-763b-uncensored-strata": {
		Family:               "dsv41",
		ResidentCoreVRAMGB:   10.5,
		MinHotPoolVRAMGB:     62.0,
		DefaultHotPoolVRAMGB: 65.5,
		MaxHotPoolVRAMGB:     75.0,
		DraftVRAMGB:          8.0,
		RuntimeOverheadGB:    2.0,
		KVBytesPerTokenF16:   1850,
		MinRAMGB:             150.0,
		LowRAMMinGB:          140.0,
		CompanionDiskGB:      0.0,
		TableDiskGB:          103.0,
	},
	"model-qwen4-35b-a3b-strata": {
		Family:               "q4_lite",
		ResidentCoreVRAMGB:   5.2,
		MinHotPoolVRAMGB:     10.5,
		DefaultHotPoolVRAMGB: 13.4,
		MaxHotPoolVRAMGB:     33.6,
		DraftVRAMGB:          0.3,
		RuntimeOverheadGB:    1.0,
		KVBytesPerTokenF16:   25600,
		MinRAMGB:             34.0,
		LowRAMMinGB:          24.0,
		CompanionDiskGB:      0.0,
		TableDiskGB:          0.0,
	},
	"model-qwen4-35b-a3b-uncensored-strata": {
		Family:               "q4_lite",
		ResidentCoreVRAMGB:   5.2,
		MinHotPoolVRAMGB:     10.5,
		DefaultHotPoolVRAMGB: 13.4,
		MaxHotPoolVRAMGB:     33.6,
		DraftVRAMGB:          0.3,
		RuntimeOverheadGB:    1.0,
		KVBytesPerTokenF16:   25600,
		MinRAMGB:             34.0,
		LowRAMMinGB:          24.0,
		CompanionDiskGB:      0.0,
		TableDiskGB:          0.0,
	},
}

var strataRepoToID = map[string]string{
	"ista-daslab/nemochonk-nano-95b-a7b-preview-gsq-rco-gguf":            "model-nemochonk-nano-95b-strata",
	"kujirachan/nemochonk-nano-95b-a7b-preview-chips-abliterated-strata": "model-nemochonk-nano-95b-uncensored-strata",
	"ista-daslab/qwen3.8-flash-next-gsq-rco-gguf":                        "model-qwen38-flash-next-125b-strata",
	"sc117/qwen3.8-flash-next-gsq-rco-abliterated-gguf":                  "model-qwen38-flash-next-125b-uncensored-strata",
	"angelslim/hy4.1-flash-gguf":                                         "model-hy41-flash-155b-strata",
	"kujirachan/hy4.1-flash-chips-abliterated-gguf":                      "model-hy41-flash-155b-uncensored-strata",
	"strata-engine/ling-3.2-air-strata":                                  "model-ling-32-air-104b-strata",
	"ista-daslab/deepseek-v4.1-flash-1214-gsq-rco-gguf":                  "model-deepseek-v41-flash-763b-strata",
	"atomicchat/deepseek-v4.1-flash-1214-uncensored-gsq-rco-gguf":        "model-deepseek-v41-flash-763b-uncensored-strata",
	"unsloth/qwen4-35b-a3b-gguf":                                         "model-qwen4-35b-a3b-strata",
	"sc117/qwen4-35b-a3b-abliterated-ud-gguf":                            "model-qwen4-35b-a3b-uncensored-strata",
}

// strataQ4LiteVariantSpec 描述 Strata q4_lite 家族（Qwen4-35B-A3B）各 UD v3.5 权重档位的精确磁盘、主机内存与大卡热池上界。
type strataQ4LiteVariantSpec struct {
	ExactBytes  uint64
	DiskTotalGB float64
	MinRAMGB    float64
	LowRAMMinGB float64
	MaxHotVRAM  float64
}

func lookupStrataQ4LiteVariant(variant string) (strataQ4LiteVariantSpec, bool) {
	switch strings.ToUpper(strings.TrimSpace(variant)) {
	case "UD-Q3_K_XL", "Q3_K_XL":
		return strataQ4LiteVariantSpec{ExactBytes: 30881001760, DiskTotalGB: 32.0, MinRAMGB: 20.0, LowRAMMinGB: 16.0, MaxHotVRAM: 13.4}, true
	case "UD-Q4_K_XL", "Q4_K_XL":
		return strataQ4LiteVariantSpec{ExactBytes: 36616810784, DiskTotalGB: 38.0, MinRAMGB: 24.0, LowRAMMinGB: 18.0, MaxHotVRAM: 18.2}, true
	case "UD-Q6_K", "Q6_K", "":
		return strataQ4LiteVariantSpec{ExactBytes: 50947469600, DiskTotalGB: 54.0, MinRAMGB: 34.0, LowRAMMinGB: 24.0, MaxHotVRAM: 22.0}, true
	case "UD-Q8_K_XL", "Q8_K_XL":
		return strataQ4LiteVariantSpec{ExactBytes: 63411568928, DiskTotalGB: 64.0, MinRAMGB: 44.0, LowRAMMinGB: 30.0, MaxHotVRAM: 33.6}, true
	default:
		return strataQ4LiteVariantSpec{}, false
	}
}

func isStrataQ4Lite(rec RecipeOut, params map[string]any) bool {
	if !isStrataRecipe(rec) {
		return false
	}
	fam := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "strata_family", "")))
	if fam == "q4_lite" {
		return true
	}
	if prof, ok := lookupStrataProfile(rec, params); ok && prof.Family == "q4_lite" {
		return true
	}
	return false
}

// isStrataRecipe 判断配方是否由 Strata 稀疏大专家引擎承载。
func isStrataRecipe(rec RecipeOut) bool {
	return ResolveAdapter(rec).EngineKind() == string(catalog.EngineStrata)
}

// extractFloatParam 从配方工作流映射安全读取非负有限浮点参数。
func extractFloatParam(wf map[string]any, key string) float64 {
	if wf == nil {
		return 0
	}
	raw, ok := wf[key]
	if !ok || raw == nil {
		return 0
	}
	v, okF := toFloat(raw)
	if !okF || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

// populateStrataRecipeDerivedFields 为 RecipeOut 派生只读系统内存与整卡独占元数据字段。
func populateStrataRecipeDerivedFields(out *RecipeOut) {
	if out == nil {
		return
	}
	isStrata := strings.EqualFold(extractStringParam(nil, out.WorkflowJSON, "engine", ""), string(catalog.EngineStrata))
	out.ExclusiveGPU = isStrata
	minRAM := extractFloatParam(out.WorkflowJSON, "min_ram_gb")
	lowRAM := extractFloatParam(out.WorkflowJSON, "low_ram_min_gb")
	if minRAM <= 0 {
		return
	}
	out.EstimatedRAMGB = roundTo(minRAM, 1)
	if lowRAM > 0 && lowRAM < minRAM {
		out.MinRAMGB = roundTo(lowRAM, 1)
		out.SupportsLowRAM = true
	} else {
		out.MinRAMGB = roundTo(minRAM, 1)
	}
}

func lookupStrataProfile(rec RecipeOut, params map[string]any) (strataRuntimeProfile, bool) {
	repoLow := strings.ToLower(strings.TrimSpace(resolveModelName(rec, params)))
	if id, ok := strataRepoToID[repoLow]; ok {
		if prof, exists := strataProfilesByID[id]; exists {
			return prof, true
		}
	}
	if prof, ok := strataProfilesByID[strings.TrimSpace(rec.ID)]; ok {
		return prof, true
	}
	return strataRuntimeProfile{}, false
}

func strataKVScale(kvType string) float64 {
	switch strings.ToLower(strings.TrimSpace(kvType)) {
	case "q4_0", "fp4":
		return 0.30
	case "k8v4":
		return 0.42
	case "q8_0":
		return 0.53125
	case "int8", "fp8", "auto", "":
		return 0.55
	case "fp16", "bf16":
		return 1.0
	default:
		return 0.55
	}
}

// parseStrataParallelSlots 解析 Strata 并发槽位数（仅放行白名单整数 1..4，缺省或非法输入强收敛为 1，严防命令注入）。
func parseStrataParallelSlots(params, wf map[string]any) int {
	for _, src := range []map[string]any{params, wf} {
		if src == nil {
			continue
		}
		raw, exists := src["parallel_slots"]
		if !exists || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case int:
			if v >= 1 && v <= 4 {
				return v
			}
			return 1
		case int64:
			if v >= 1 && v <= 4 {
				return int(v)
			}
			return 1
		case float64:
			if !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v && v >= 1 && v <= 4 {
				return int(v)
			}
			return 1
		case string:
			clean := strings.TrimSpace(v)
			if clean == "" {
				continue
			}
			switch clean {
			case "1":
				return 1
			case "2":
				return 2
			case "3":
				return 3
			case "4":
				return 4
			default:
				return 1
			}
		default:
			return 1
		}
	}
	return 1
}

// strataRecipeMemory 独立核算 Strata 热专家缓存池 + 常驻非专家主干 + 上下文 KV + 运行开销，
// 彻底防止 95B~125B 稀疏模型跌入 unknownRecipeMemory 按 paramsB * factor 倒推 50~100 GiB 显存误杀 L4/A100-40G。
func strataRecipeMemory(rec RecipeOut, params map[string]any, batch int, extraDelta, targetVRAMGB float64) (VRAMBreakdown, string) {
	prof, known := lookupStrataProfile(rec, params)
	basis := "architecture"
	if !known {
		basis = "recipe_baseline"
		base := rec.EstimatedVRAMGB
		if base <= 0 {
			base = 20.4
		}
		core := roundTo(maxFloat(4.0, base*0.28), 2)
		overhead := 1.2
		defaultHot := maxFloat(6.0, base-core-overhead-1.0)
		prof = strataRuntimeProfile{
			Family:               strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "strata_family", "nemochonk"))),
			ResidentCoreVRAMGB:   core,
			MinHotPoolVRAMGB:     maxFloat(5.0, defaultHot*0.65),
			DefaultHotPoolVRAMGB: defaultHot,
			MaxHotPoolVRAMGB:     maxFloat(defaultHot, defaultHot*1.6),
			DraftVRAMGB:          1.2,
			RuntimeOverheadGB:    overhead,
			KVBytesPerTokenF16:   56000,
		}
	}

	ctxTokens := extractIntParam(params, rec.WorkflowJSON, "ctx_size", 32768)
	if ctxTokens <= 0 {
		ctxTokens = 32768
	}
	kvType := extractStringParam(params, rec.WorkflowJSON, "kv_cache_type", "q8_0")
	specMode := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "spec_mode", "off")))
	draftVRAM := 0.0
	if specMode != "" && specMode != "off" {
		draftVRAM = prof.DraftVRAMGB
	}
	visionVRAM := 0.0
	if strings.EqualFold(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "vision_mode", "off")), "on") {
		visionVRAM = 1.2
	}

	effectiveSlots := max(max(1, batch), parseStrataParallelSlots(params, rec.WorkflowJSON))
	var kvGiB float64
	if archKV, ok := modelKVCacheGiB(rec, params, ctxTokens, effectiveSlots); ok {
		kvGiB = archKV
	} else {
		kvGiB = float64(ctxTokens) * prof.KVBytesPerTokenF16 * strataKVScale(kvType) * float64(effectiveSlots) / (1 << 30)
	}

	overhead := math.Max(0.8, prof.RuntimeOverheadGB+extraDelta)
	fixedWeights := prof.ResidentCoreVRAMGB + draftVRAM + visionVRAM
	maxHotPool := prof.MaxHotPoolVRAMGB
	if prof.Family == "q4_lite" {
		variant := extractStringParam(params, rec.WorkflowJSON, "strata_variant", rec.DefaultQuant)
		if spec, ok := lookupStrataQ4LiteVariant(variant); ok && spec.MaxHotVRAM > 0 {
			maxHotPool = spec.MaxHotVRAM
		}
	}

	hotPool := math.Min(maxHotPool, prof.DefaultHotPoolVRAMGB)
	if targetVRAMGB > 0 {
		safeCap := targetVRAMGB*VRAMHardLimitRatio - 0.25
		// 在大卡上允许按卡容适度扩展热专家缓存池；在小卡（如 L4）上允许弹性收缩至 MinHotPoolVRAMGB，
		// 若仍超出 safeCap 则返回包含 MinHotPoolVRAMGB 的真实下限以触发防爆拦截（例如拦截 T4-16GB）。
		desiredCap := safeCap
		if targetVRAMGB >= 38.0 && targetVRAMGB <= 45.0 {
			// A100-40GB 档保持默认高命中池口径（~86%），避免虚拉至 91% 贴边
			desiredCap = minFloat(safeCap, targetVRAMGB*0.86)
		}
		availForHot := desiredCap - fixedWeights - kvGiB - overhead
		if availForHot < prof.MinHotPoolVRAMGB {
			// 尝试放宽至安全线上限（92% - 0.25）再测一次，适配 L4 24GB 紧凑场景
			availForHot = safeCap - fixedWeights - kvGiB - overhead
		}
		hotPool = math.Min(maxHotPool, math.Max(prof.MinHotPoolVRAMGB, availForHot))
	}

	return memoryBreakdown(fixedWeights+hotPool, kvGiB, overhead), basis
}

// strataDiskBreakdown 计算 Strata 模型的四项磁盘明细（主权重 / 查表 / 伴生 / 引擎）及总磁盘需求（GB）。
func strataDiskBreakdown(rec RecipeOut, params map[string]any) (DiskBreakdown, float64) {
	prof, known := lookupStrataProfile(rec, params)
	compGB := extractFloatParam(rec.WorkflowJSON, "companion_disk_gb")
	tableGB := extractFloatParam(rec.WorkflowJSON, "table_disk_gb")
	if known {
		if compGB <= 0 {
			compGB = prof.CompanionDiskGB
		}
		if tableGB <= 0 {
			tableGB = prof.TableDiskGB
		}
	}
	engineGB := strataEngineDiskReserveGB
	if isStrataQ4Lite(rec, params) {
		variant := extractStringParam(params, rec.WorkflowJSON, "strata_variant", rec.DefaultQuant)
		if spec, ok := lookupStrataQ4LiteVariant(variant); ok {
			total := roundTo(maxFloat(spec.DiskTotalGB, compGB+tableGB+engineGB), 1)
			weightsGB := roundTo(maxFloat(0, total-compGB-tableGB-engineGB), 1)
			compGB = roundTo(compGB, 1)
			tableGB = roundTo(tableGB, 1)
			total = roundTo(weightsGB+tableGB+compGB+engineGB, 1)
			return DiskBreakdown{
				WeightsGB:   weightsGB,
				TableGB:     tableGB,
				CompanionGB: compGB,
				EngineGB:    engineGB,
			}, total
		}
	}
	total := maxFloat(rec.EstimatedDiskGB, compGB+tableGB+engineGB)
	if total <= 0 {
		total = 40.0
	}
	weightsGB := roundTo(maxFloat(0, total-compGB-tableGB-engineGB), 1)
	compGB = roundTo(compGB, 1)
	tableGB = roundTo(tableGB, 1)
	total = roundTo(weightsGB+tableGB+compGB+engineGB, 1)
	return DiskBreakdown{
		WeightsGB:   weightsGB,
		TableGB:     tableGB,
		CompanionGB: compGB,
		EngineGB:    engineGB,
	}, total
}

type strataRAMEval struct {
	RequiredRAMGB float64
	MinRAMGB      float64
	LowRAMMinGB   float64
	RAMModeUsed   string // resident | low_ram
	AutoSwitched  bool
	SafeAvailRAM  float64
	Blocked       bool
	Reason        string
}

func strataRAMFloorBounds(rec RecipeOut, params map[string]any) (minRAMGB, lowRAMMinGB float64) {
	if isStrataQ4Lite(rec, params) {
		variant := extractStringParam(params, rec.WorkflowJSON, "strata_variant", rec.DefaultQuant)
		if spec, ok := lookupStrataQ4LiteVariant(variant); ok {
			return roundTo(spec.MinRAMGB, 1), roundTo(spec.LowRAMMinGB, 1)
		}
	}
	minRAMGB = extractFloatParam(rec.WorkflowJSON, "min_ram_gb")
	lowRAMMinGB = extractFloatParam(rec.WorkflowJSON, "low_ram_min_gb")
	if prof, ok := lookupStrataProfile(rec, params); ok {
		if minRAMGB <= 0 {
			minRAMGB = prof.MinRAMGB
		}
		if lowRAMMinGB <= 0 {
			lowRAMMinGB = prof.LowRAMMinGB
		}
	}
	if lowRAMMinGB <= 0 || lowRAMMinGB > minRAMGB {
		lowRAMMinGB = minRAMGB
	}
	return roundTo(minRAMGB, 1), roundTo(lowRAMMinGB, 1)
}

// resolveStrataRAMRequirement 按可用系统内存（留 10% 余量）与 low_ram_mode（auto/on/off）裁决 Strata 内存准入。
func resolveStrataRAMRequirement(rec RecipeOut, params map[string]any, availRAMGB float64) strataRAMEval {
	minRAM, lowMin := strataRAMFloorBounds(rec, params)
	if minRAM <= 0 {
		return strataRAMEval{RAMModeUsed: "resident", SafeAvailRAM: roundTo(maxFloat(0, availRAMGB)*strataRAMSafetyRatio, 1)}
	}
	mode := strings.ToLower(strings.TrimSpace(extractStringParam(params, rec.WorkflowJSON, "low_ram_mode", "auto")))
	if mode == "" {
		mode = "auto"
	}
	safeAvail := roundTo(maxFloat(0, availRAMGB)*strataRAMSafetyRatio, 1)
	const eps = 1e-6

	switch mode {
	case "on":
		ev := strataRAMEval{
			RequiredRAMGB: lowMin,
			MinRAMGB:      minRAM,
			LowRAMMinGB:   lowMin,
			RAMModeUsed:   "low_ram",
			SafeAvailRAM:  safeAvail,
		}
		if safeAvail+eps < lowMin {
			ev.Blocked = true
			ev.Reason = fmt.Sprintf("主机系统内存不足：已开启低内存模式仍需至少 %.1f GiB，当前安全可用仅 %.1f GiB（缺口 %.1f GiB，已预留 10%% 系统余量），请更换更高内存云卡",
				lowMin, safeAvail, roundTo(lowMin-safeAvail, 1))
		} else {
			ev.Reason = fmt.Sprintf("已启用低内存专家映射模式（需 %.1f GiB，安全可用 %.1f GiB）", lowMin, safeAvail)
		}
		return ev

	case "off":
		ev := strataRAMEval{
			RequiredRAMGB: minRAM,
			MinRAMGB:      minRAM,
			LowRAMMinGB:   lowMin,
			RAMModeUsed:   "resident",
			SafeAvailRAM:  safeAvail,
		}
		if safeAvail+eps < minRAM {
			ev.Blocked = true
			if lowMin < minRAM && safeAvail+eps >= lowMin {
				ev.Reason = fmt.Sprintf("主机系统内存不足：常规常驻模式需 %.1f GiB，当前安全可用仅 %.1f GiB（缺口 %.1f GiB）；请将 low_ram_mode 设为 auto 或 on 以切换低内存模式（最低 %.1f GiB）",
					minRAM, safeAvail, roundTo(minRAM-safeAvail, 1), lowMin)
			} else {
				ev.Reason = fmt.Sprintf("主机系统内存不足：常规常驻模式需 %.1f GiB，当前安全可用仅 %.1f GiB（缺口 %.1f GiB，已预留 10%% 系统余量），请更换更高内存云卡",
					minRAM, safeAvail, roundTo(minRAM-safeAvail, 1))
			}
		} else {
			ev.Reason = fmt.Sprintf("常规内存常驻模式（需 %.1f GiB，安全可用 %.1f GiB）", minRAM, safeAvail)
		}
		return ev

	default: // auto
		if safeAvail+eps >= minRAM {
			return strataRAMEval{
				RequiredRAMGB: minRAM,
				MinRAMGB:      minRAM,
				LowRAMMinGB:   lowMin,
				RAMModeUsed:   "resident",
				SafeAvailRAM:  safeAvail,
				Reason:        fmt.Sprintf("常规内存常驻模式就绪（需 %.1f GiB，安全可用 %.1f GiB）", minRAM, safeAvail),
			}
		}
		if lowMin > 0 && lowMin < minRAM && safeAvail+eps >= lowMin {
			return strataRAMEval{
				RequiredRAMGB: lowMin,
				MinRAMGB:      minRAM,
				LowRAMMinGB:   lowMin,
				RAMModeUsed:   "low_ram",
				AutoSwitched:  true,
				SafeAvailRAM:  safeAvail,
				Reason:        fmt.Sprintf("系统内存不足常规 %.1f GiB（安全可用 %.1f GiB），部署时将自动收敛为 low_ram_mode=on 低内存模式（最低 %.1f GiB）", minRAM, safeAvail, lowMin),
			}
		}
		return strataRAMEval{
			RequiredRAMGB: lowMin,
			MinRAMGB:      minRAM,
			LowRAMMinGB:   lowMin,
			RAMModeUsed:   "low_ram",
			SafeAvailRAM:  safeAvail,
			Blocked:       true,
			Reason:        fmt.Sprintf("主机系统内存不足：即使自动切换低内存模式仍需 %.1f GiB，当前安全可用仅 %.1f GiB（缺口 %.1f GiB，已预留 10%% 系统余量），请更换更高内存云卡", lowMin, safeAvail, roundTo(lowMin-safeAvail, 1)),
		}
	}
}

// effectiveNodeAvailRAMGB 返回用于系统内存三联预检的节点当前可用内存（GiB，不含 10% 扣减）：
// 1）已实测观测（ram_observed=true）的节点严格采信实测 ram_avail_gb；
// 2）未观测云卡回退包 A 权威基线 colab.UsableRAMForGPU；
// 3）自有主机在未观测时若声明了总内存则采用总内存。
func effectiveNodeAvailRAMGB(node candidateNode) float64 {
	if node.RAMObserved {
		return maxFloat(0, node.RAMAvailGB)
	}
	if node.RAMAvailGB > 0 {
		return node.RAMAvailGB
	}
	if strings.EqualFold(strings.TrimSpace(node.SourceType), "ssh") && node.RAMTotalGB > 0 {
		return node.RAMTotalGB
	}
	return colab.UsableRAMForGPU(node.GPUType)
}

// effectiveNodeDiskLimitForRecipe 针对 Strata 引擎加固协作云卡磁盘上限口径，
// 扣除云卡非缓存系统基础占位（至少 35 GB）或实报已用空间 + 10 GB 安全缓冲，严防 195 GB 红线击穿。
func effectiveNodeDiskLimitForRecipe(node candidateNode, rec *RecipeOut) float64 {
	base := effectiveNodeDiskLimitGB(node)
	if rec == nil || !isStrataRecipe(*rec) {
		return base
	}
	if strings.EqualFold(strings.TrimSpace(node.SourceType), "ssh") {
		return base
	}
	total := node.DiskTotalGB
	if total <= 0 {
		total = colab.UsableDiskForGPU(node.GPUType)
	}
	if total <= 0 {
		total = DiskLimitGB
	}
	capBySystem := maxFloat(0, total-strataColabSystemDiskReserveGB)
	if node.DiskUsedGB > 0 {
		capByUsed := maxFloat(0, total-node.DiskUsedGB-SSHDiskSafetyBufferGB)
		return roundTo(minFloat(capBySystem, capByUsed), 1)
	}
	return roundTo(capBySystem, 1)
}
